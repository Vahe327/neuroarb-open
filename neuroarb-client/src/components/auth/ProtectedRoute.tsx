import { useEffect, useState } from 'react';
import { Navigate, useLocation } from 'react-router-dom';
import { useAuthStore } from '@/store/authStore';
import { LoadingScreen } from '@/components/ui/Spinner';
import { logger } from '@/lib/logger';

interface ProtectedRouteProps {
  children: React.ReactNode;
}

// Set to true to skip auth check during development
const DEV_MODE = import.meta.env.DEV && import.meta.env.VITE_SKIP_AUTH === 'true';

export function ProtectedRoute({ children }: ProtectedRouteProps) {
  const isAuthenticated = useAuthStore((s) => s.isAuthenticated);
  const isLoading = useAuthStore((s) => s.isLoading);
  const _hasHydrated = useAuthStore((s) => s._hasHydrated);
  const location = useLocation();
  const [loadingTimeout, setLoadingTimeout] = useState(false);

  // Timeout for loading state - prevent infinite loading
  useEffect(() => {
    if ((isLoading || !_hasHydrated) && !DEV_MODE) {
      const timer = setTimeout(() => {
        logger.warn('[ProtectedRoute] Loading timeout, forcing redirect check');
        setLoadingTimeout(true);
      }, 8000); // 8s - must match authStore fallback to allow token refresh

      return () => clearTimeout(timer);
    }
  }, [isLoading, _hasHydrated]);

  // DEV MODE: Skip auth check
  if (DEV_MODE) {
    return <>{children}</>;
  }

  // Show loading only for a short time while hydrating
  if ((isLoading || !_hasHydrated) && !loadingTimeout) {
    return <LoadingScreen message="Loading..." />;
  }

  // Redirect to login if not authenticated
  if (!isAuthenticated) {
    return <Navigate to="/login" state={{ from: location }} replace />;
  }

  return <>{children}</>;
}
