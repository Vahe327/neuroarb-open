import { config } from '@/config';

export class ApiError extends Error {
  constructor(
    public status: number,
    message: string,
    public data?: unknown
  ) {
    super(message);
    this.name = 'ApiError';
  }
}

class ApiClient {
  private baseUrl: string;
  private token: string | null = null;
  private requestTimeout = 15000; // 15 seconds - wallet operations on TON/Arbitrum can be slow

  constructor(baseUrl: string) {
    this.baseUrl = baseUrl;
    // The token is set after a refresh token exchange or login, not read from localStorage.
  }

  getBaseUrl(): string {
    return this.baseUrl;
  }

  setToken(token: string | null) {
    this.token = token;
  }

  getToken(): string | null {
    return this.token;
  }

  private async request<T>(endpoint: string, options: RequestInit = {}): Promise<T> {
    const url = `${this.baseUrl}${endpoint}`;

    const headers: HeadersInit = {
      'Content-Type': 'application/json',
      ...options.headers,
    };

    if (this.token) {
      (headers as Record<string, string>)['Authorization'] = `Bearer ${this.token}`;
    }

    // Add timeout using AbortController
    const controller = new AbortController();
    const timeoutId = setTimeout(() => controller.abort(), this.requestTimeout);

    try {
      const response = await fetch(url, {
        ...options,
        headers,
        signal: controller.signal,
      });

      clearTimeout(timeoutId);

      if (!response.ok) {
        const error = await response.json().catch(() => ({ error: 'Request failed' }));

        // Handle 401 - notify app to attempt refresh or logout
        // Don't fire if token was already null (request fired before refresh completed)
        if (response.status === 401 && this.token) {
          this.token = null;
          // Dispatch event for auth store to handle (will attempt refresh first)
          window.dispatchEvent(new CustomEvent('auth:unauthorized'));
        }

        throw new ApiError(response.status, error.error || 'Request failed', error);
      }

      // Handle empty responses (204 No Content or empty body)
      if (response.status === 204) {
        return {} as T;
      }

      // Check Content-Length before parsing
      const contentLength = response.headers.get('Content-Length');
      if (contentLength === '0') {
        return {} as T;
      }

      // Try to parse JSON, handle empty body gracefully
      const text = await response.text();
      if (!text || text.trim() === '') {
        return {} as T;
      }

      let json: unknown;
      try {
        json = JSON.parse(text);
      } catch {
        throw new ApiError(0, 'Invalid server response');
      }

      // If response has standard wrapper format, unwrap it
      if (json && typeof json === 'object' && 'success' in json && 'data' in json) {
        return (json as { data: T }).data;
      }

      // Otherwise return as-is (for non-standard endpoints)
      return json as T;
    } catch (error) {
      clearTimeout(timeoutId);
      if (error instanceof ApiError) {
        throw error;
      }
      // Handle abort/timeout
      if (error instanceof Error && error.name === 'AbortError') {
        throw new ApiError(0, 'Request timeout. Server may be unavailable.');
      }
      throw new ApiError(
        0,
        error instanceof Error ? `Network error: ${error.message}` : 'Network error. Please check your connection.'
      );
    }
  }

  get<T>(endpoint: string): Promise<T> {
    return this.request<T>(endpoint, { method: 'GET' });
  }

  post<T>(endpoint: string, data?: unknown): Promise<T> {
    return this.request<T>(endpoint, {
      method: 'POST',
      body: data ? JSON.stringify(data) : undefined,
    });
  }

  put<T>(endpoint: string, data?: unknown): Promise<T> {
    return this.request<T>(endpoint, {
      method: 'PUT',
      body: data ? JSON.stringify(data) : undefined,
    });
  }

  patch<T>(endpoint: string, data?: unknown): Promise<T> {
    return this.request<T>(endpoint, {
      method: 'PATCH',
      body: data ? JSON.stringify(data) : undefined,
    });
  }

  delete<T>(endpoint: string): Promise<T> {
    return this.request<T>(endpoint, { method: 'DELETE' });
  }
}

export const apiClient = new ApiClient(config.apiUrl);
