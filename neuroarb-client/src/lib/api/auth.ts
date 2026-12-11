import { apiClient } from './client';
import type { AuthResponse, LoginRequest, RegisterRequest } from '@/types';
import type { User } from '@/types';

export const authApi = {
  login: (data: LoginRequest) => apiClient.post<AuthResponse>('/auth/login', data),

  register: (data: RegisterRequest) => apiClient.post<AuthResponse>('/auth/register', data),

  logout: () => apiClient.post<void>('/auth/logout'),

  me: () => apiClient.get<{ user: User }>('/auth/me'),

  refreshToken: () => apiClient.post<AuthResponse>('/auth/refresh'),

  forgotPassword: (email: string) => apiClient.post<{ message: string }>('/auth/forgot-password', { email }),

  resetPassword: (token: string, password: string) =>
    apiClient.post<{ message: string }>('/auth/reset-password', { token, password }),
};
