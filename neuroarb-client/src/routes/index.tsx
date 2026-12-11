import { createBrowserRouter, Navigate } from 'react-router-dom';
import { RootLayout } from '@/components/layout/RootLayout';
import { DashboardLayout } from '@/components/layout/DashboardLayout';
import { AuthLayout } from '@/components/layout/AuthLayout';
import { ProtectedRoute } from '@/components/auth/ProtectedRoute';
import {
  LoginPage,
  ForgotPasswordPage,
  DashboardPage,
  BalancesPage,
  ChainBalancePage,
  TradesPage,
  TradeDetailsPage,
  ExecutionsPage,
  OpportunitiesPage,
  OpportunityDetailsPage,
  PricesPage,
  WalletsPage,
  AnalyticsPage,
  SettingsPage,
  BrainPage,
  MonitorPage,
  LiquidationsPage,
  ContractsPage,
  SonicPage,
  LogsPage,
  NotFoundPage,
} from '@/pages';
import { ErrorPage } from '@/pages/ErrorPage';

export const router = createBrowserRouter([
  {
    path: '/',
    element: <RootLayout />,
    errorElement: <ErrorPage />,
    children: [
      // Auth routes (public)
      {
        element: <AuthLayout />,
        children: [
          {
            path: 'login',
            element: <LoginPage />,
          },
          {
            path: 'register',
            element: <Navigate to="/login" replace />,
          },
          {
            path: 'forgot-password',
            element: <ForgotPasswordPage />,
          },
        ],
      },
      // Redirect /dashboard to /
      {
        path: 'dashboard',
        element: <Navigate to="/" replace />,
      },
      // Protected routes
      {
        element: (
          <ProtectedRoute>
            <DashboardLayout />
          </ProtectedRoute>
        ),
        children: [
          {
            index: true,
            element: <DashboardPage />,
          },
          {
            path: 'balances',
            element: <BalancesPage />,
          },
          {
            path: 'balances/:chain',
            element: <ChainBalancePage />,
          },
          {
            path: 'trades',
            element: <TradesPage />,
          },
          {
            path: 'trades/:id',
            element: <TradeDetailsPage />,
          },
          {
            path: 'executions',
            element: <ExecutionsPage />,
          },
          {
            path: 'opportunities',
            element: <OpportunitiesPage />,
          },
          {
            path: 'opportunities/:id',
            element: <OpportunityDetailsPage />,
          },
          {
            path: 'prices',
            element: <PricesPage />,
          },
          {
            path: 'wallets',
            element: <WalletsPage />,
          },
          {
            path: 'analytics',
            element: <AnalyticsPage />,
          },
          {
            path: 'settings',
            element: <SettingsPage />,
          },
          {
            path: 'brain',
            element: <BrainPage />,
          },
          {
            path: 'monitor',
            element: <MonitorPage />,
          },
          {
            path: 'liquidations',
            element: <LiquidationsPage />,
          },
          {
            path: 'sonic',
            element: <SonicPage />,
          },
          {
            path: 'contracts',
            element: <ContractsPage />,
          },
          {
            path: 'logs',
            element: <LogsPage />,
          },
        ],
      },
      // Fallback
      {
        path: '*',
        element: <NotFoundPage />,
      },
    ],
  },
]);
