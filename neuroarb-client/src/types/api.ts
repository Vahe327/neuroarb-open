import type { User, Chain, TradeStatus, OpportunityType } from './models';

export interface ApiResponse<T> {
  success: boolean;
  data: T;
  error?: string;
  code?: string;
  time?: string;
}

export interface PaginatedResponse<T> {
  items: T[];
  total: number;
  page: number;
  pageSize: number;
  totalPages: number;
}

export interface LoginRequest {
  email: string;
  password: string;
}

export interface RegisterRequest {
  email: string;
  password: string;
  confirmPassword: string;
}

export interface AuthResponse {
  token: string;
  refreshToken?: string;
  user: User;
}

export interface TradeFilters {
  chain?: Chain;
  status?: TradeStatus;
  type?: OpportunityType;
  dateFrom?: string;
  dateTo?: string;
  page?: number;
  pageSize?: number;
}

export interface OpportunityFilters {
  chain?: Chain;
  type?: OpportunityType;
  minProfit?: number;
  page?: number;
  pageSize?: number;
}

export interface AnalyticsFilters {
  days?: number;
  chain?: Chain;
}
