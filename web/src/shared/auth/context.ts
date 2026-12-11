import { createContext, useContext } from 'react';
import type {
  AuthAccount,
  BootstrapResponse,
  OrganizationAccess,
  PlatformAccess,
  SessionExecutionRuntimes,
} from './api';

export type AuthStatus = 'loading' | 'authenticated' | 'anonymous' | 'error';

export type AuthContextValue = {
  organizationAccess?: OrganizationAccess | null;
  platformAccess?: PlatformAccess;
  sessionExecutionRuntimes?: SessionExecutionRuntimes;
  account: AuthAccount | null;
  status: AuthStatus;
  csrfToken?: string;
  refresh: () => Promise<BootstrapResponse | undefined>;
  logout: () => Promise<void>;
};

export const AuthContext = createContext<AuthContextValue | null>(null);

export function useOptionalAuth() {
  return useContext(AuthContext);
}

export function useAuth() {
  const context = useContext(AuthContext);
  if (!context) {
    throw new Error('useAuth must be used within AuthProvider');
  }
  return context;
}
