import { create } from 'zustand';
import { persist } from 'zustand/middleware';
import { apiClient } from '@/lib/api/client';
import type { User } from '@/types';

/**
 * SECURITY: Access token is stored ONLY in memory (Zustand state, NOT persisted).
 * Refresh token is stored in localStorage (longer-lived, can be rotated).
 * On page reload, the refresh token is used to obtain a new access token.
 */

const REFRESH_TOKEN_KEY = 'neuroarb-refresh';

function getStoredRefreshToken(): string | null {
  try {
    const stored = localStorage.getItem(REFRESH_TOKEN_KEY);
    return stored || null;
  } catch {
    return null;
  }
}

function storeRefreshToken(token: string | null): void {
  try {
    if (token) {
      localStorage.setItem(REFRESH_TOKEN_KEY, token);
    } else {
      localStorage.removeItem(REFRESH_TOKEN_KEY);
    }
  } catch {
    // Ignore storage errors
  }
}

// Shared promise so concurrent callers wait for the same refresh
let _refreshPromise: Promise<boolean> | null = null;

interface AuthState {
  user: User | null;
  token: string | null; // Access token - in memory ONLY, not persisted
  refreshToken: string | null;
  isAuthenticated: boolean;
  isLoading: boolean;
  _hasHydrated: boolean;

  setAuth: (user: User, token: string, refreshToken?: string) => void;
  logout: () => void;
  setLoading: (loading: boolean) => void;
  setUser: (user: User) => void;
  setHasHydrated: (state: boolean) => void;
  refreshAccessToken: () => Promise<boolean>;
}

export const useAuthStore = create<AuthState>()(
  persist(
    (set, get) => ({
      user: null,
      token: null, // SECURITY: Never persisted to localStorage
      refreshToken: null,
      isAuthenticated: false,
      isLoading: false,
      _hasHydrated: false,

      setAuth: (user, token, refreshToken) => {
        apiClient.setToken(token);
        // Store refresh token in localStorage (safe - it's long-lived and rotatable)
        if (refreshToken) {
          storeRefreshToken(refreshToken);
        }
        set({
          user,
          token,
          refreshToken: refreshToken || get().refreshToken,
          isAuthenticated: true,
          isLoading: false,
        });
      },

      logout: () => {
        apiClient.setToken(null);
        // Clear refresh token from localStorage
        storeRefreshToken(null);
        // Also clear the legacy auth storage key if it exists
        try {
          localStorage.removeItem('neuroarb-auth');
        } catch {
          // Ignore storage errors
        }
        set({
          user: null,
          token: null,
          refreshToken: null,
          isAuthenticated: false,
          isLoading: false,
        });
      },

      setLoading: (loading) => set({ isLoading: loading }),

      setUser: (user) => set({ user }),

      setHasHydrated: (state) => set({ _hasHydrated: state }),

      /**
       * Attempt to refresh the access token using the stored refresh token.
       * Returns true if successful, false otherwise.
       * Uses a shared promise so concurrent callers wait for the same refresh
       * instead of starting their own.
       */
      refreshAccessToken: async () => {
        // If a refresh is already in progress, wait for it
        if (_refreshPromise) {
          return _refreshPromise;
        }

        const storedRefresh = get().refreshToken || getStoredRefreshToken();
        if (!storedRefresh) {
          return false;
        }

        _refreshPromise = (async () => {
          try {
            const controller = new AbortController();
            const timeoutId = setTimeout(() => controller.abort(), 10000);

            const response = await fetch(`${apiClient.getBaseUrl()}/auth/refresh`, {
              method: 'POST',
              headers: {
                'Content-Type': 'application/json',
                Authorization: `Bearer ${storedRefresh}`,
              },
              signal: controller.signal,
            });

            clearTimeout(timeoutId);

            if (!response.ok) {
              // Refresh failed - clear everything
              get().logout();
              return false;
            }

            const json = await response.json();
            // Handle standard wrapper format
            const data = json?.data || json;

            if (data?.token && data?.user) {
              apiClient.setToken(data.token);
              const newRefreshToken = data.refreshToken || storedRefresh;
              storeRefreshToken(newRefreshToken);
              set({
                user: data.user,
                token: data.token,
                refreshToken: newRefreshToken,
                isAuthenticated: true,
                isLoading: false,
              });
              return true;
            }

            // Unexpected response format
            get().logout();
            return false;
          } catch {
            // Network error or timeout - don't logout, just report failure
            set({ isLoading: false });
            return false;
          } finally {
            _refreshPromise = null;
          }
        })();

        return _refreshPromise;
      },
    }),
    {
      name: 'neuroarb-auth',
      // SECURITY: Only persist user info, NOT the access token
      partialize: (state) => ({
        user: state.user,
        isAuthenticated: state.isAuthenticated,
        // token is deliberately excluded - stored in memory only
      }),
      onRehydrateStorage: () => (state, error) => {
        // Use setTimeout to avoid "Cannot access before initialization" error
        setTimeout(() => {
          if (error) {
            // On error, reset to clean state
            useAuthStore.setState({
              isLoading: false,
              isAuthenticated: false,
              token: null,
              user: null,
              _hasHydrated: true,
            });
            return;
          }

          // Load refresh token from its own storage
          const refreshToken = getStoredRefreshToken();

          if (state?.isAuthenticated && refreshToken) {
            // We have persisted auth state + refresh token: attempt to refresh
            useAuthStore.setState({
              refreshToken,
              isLoading: true,
              _hasHydrated: true,
            });

            // Attempt token refresh
            useAuthStore
              .getState()
              .refreshAccessToken()
              .then((success) => {
                if (!success) {
                  // Refresh failed, redirect will happen via ProtectedRoute
                  useAuthStore.setState({
                    isLoading: false,
                    isAuthenticated: false,
                  });
                }
              });
          } else {
            // No auth or no refresh token
            useAuthStore.setState({
              isLoading: false,
              _hasHydrated: true,
            });
          }
        }, 0);
      },
    }
  )
);

// Fallback: ensure loading is false after a generous delay (handles edge cases)
if (typeof window !== 'undefined') {
  setTimeout(() => {
    const state = useAuthStore.getState();
    if (state.isLoading) {
      useAuthStore.setState({ isLoading: false });
    }
  }, 8000); // 8s - give enough time for token refresh on slow networks

  // Listen for unauthorized events from API client
  window.addEventListener('auth:unauthorized', () => {
    // If a refresh is already in progress (e.g. page reload), wait for it
    // instead of starting a new one or immediately logging out.
    const state = useAuthStore.getState();
    if (state.refreshToken || getStoredRefreshToken()) {
      // Concurrent callers await the same refresh.
      state.refreshAccessToken().then((success) => {
        if (!success) {
          useAuthStore.getState().logout();
        }
      });
    } else {
      state.logout();
    }
  });
}
