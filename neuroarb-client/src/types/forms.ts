import type {
  TradingSettings,
  RiskSettings,
  SecuritySettings,
  AISettings,
  NotificationSettings,
} from './models';

export interface LoginFormData {
  email: string;
  password: string;
}

export interface RegisterFormData {
  email: string;
  password: string;
  confirmPassword: string;
}

export interface ForgotPasswordFormData {
  email: string;
}

export type TradingSettingsFormData = TradingSettings;
export type RiskSettingsFormData = RiskSettings;
export type SecuritySettingsFormData = SecuritySettings;
export type AISettingsFormData = AISettings;
export type NotificationSettingsFormData = NotificationSettings;

export interface AddTokenFormData {
  chain: string;
  address: string;
}
