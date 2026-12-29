import { useQuery, useQueryClient, type QueryClient } from '@tanstack/react-query';
import { useEffect, useMemo, useRef, type ReactNode } from 'react';
import { cancelScopeRequests, onApiAuthFailure, setConsoleRequestContext, type ApiError } from '../api/client';
import { clearPlatformScope } from '../organizations/platform-scope';
import { fetchBootstrap, logout, type BootstrapResponse } from './api';
import { AuthContext, type AuthContextValue, type AuthStatus } from './context';

export const STARTUP_BOOTSTRAP_MAX_AGE_MS = 15_000;

const bootstrapQueryKey = ['auth', 'bootstrap'] as const;

function isBootstrapAuthUnauthorized(error: unknown): boolean {
  return Boolean(error && typeof error === 'object' && (error as Partial<ApiError>).status === 401);
}

function clearUnauthorizedScopeState() {
  clearPlatformScope();
  cancelScopeRequests();
  setConsoleRequestContext({});
}

function clearUnauthorizedBootstrapState(queryClient: QueryClient) {
  clearUnauthorizedScopeState();
  queryClient.setQueryData<BootstrapResponse>(bootstrapQueryKey, { account: null });
}

export async function fetchStartupBootstrap(): Promise<BootstrapResponse> {
  try {
    return await fetchBootstrap();
  } catch (error) {
    if (isBootstrapAuthUnauthorized(error)) {
      clearUnauthorizedScopeState();
    }
    throw error;
  }
}

export function discardExpiredStartupBootstrap(queryClient: QueryClient, now: number = Date.now()): boolean {
  const state = queryClient.getQueryState<BootstrapResponse>(bootstrapQueryKey);
  if (!state || state.fetchStatus === 'fetching') {
    return false;
  }
  const settledAt = state.status === 'error' ? state.errorUpdatedAt : state.dataUpdatedAt;
  if (settledAt > 0 && now - settledAt >= STARTUP_BOOTSTRAP_MAX_AGE_MS) {
    queryClient.removeQueries({ queryKey: bootstrapQueryKey, exact: true });
    return true;
  }
  return false;
}

export function AuthProvider({ children }: { children: ReactNode }) {
  const queryClient = useQueryClient();
  const initializedRef = useRef(false);
  if (!initializedRef.current) {
    initializedRef.current = true;
    discardExpiredStartupBootstrap(queryClient);
  }

  const bootstrapQuery = useQuery({
    queryKey: bootstrapQueryKey,
    queryFn: () => fetchStartupBootstrap(),
    retry: false,
    retryOnMount: false,
    staleTime: STARTUP_BOOTSTRAP_MAX_AGE_MS,
  });

  const account = bootstrapQuery.data?.account ?? null;
  useEffect(
    () =>
      onApiAuthFailure((status) => {
        if (status !== 401) return;
        clearUnauthorizedBootstrapState(queryClient);
      }),
    [queryClient],
  );
  useEffect(() => {
    if (bootstrapQuery.isError && isBootstrapAuthUnauthorized(bootstrapQuery.error)) {
      clearUnauthorizedBootstrapState(queryClient);
    }
  }, [bootstrapQuery.error, bootstrapQuery.isError, queryClient]);

  const failed = bootstrapQuery.isError && !isBootstrapAuthUnauthorized(bootstrapQuery.error);
  const status: AuthStatus = bootstrapQuery.isLoading
    ? 'loading'
    : account
      ? 'authenticated'
      : failed
        ? 'error'
        : 'anonymous';

  const value = useMemo<AuthContextValue>(
    () => ({
      account,
      platformAccess: bootstrapQuery.data?.platform_access,
      status,
      csrfToken: bootstrapQuery.data?.csrf_token,
      refresh: async () => {
        const result = await bootstrapQuery.refetch({ throwOnError: true });
        return result.data;
      },
      logout: async () => {
        await logout();
        clearPlatformScope();
        cancelScopeRequests();
        setConsoleRequestContext({});
        queryClient.removeQueries({ predicate: (query) => query.queryKey[0] !== 'auth' });
        queryClient.setQueryData<BootstrapResponse>(bootstrapQueryKey, {
          account: null,
        });
      },
    }),
    [account, bootstrapQuery, queryClient, status],
  );

  return <AuthContext.Provider value={value}>{children}</AuthContext.Provider>;
}
