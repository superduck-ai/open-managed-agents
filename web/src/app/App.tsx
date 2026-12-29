import { lazy, useEffect, type ComponentType } from 'react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { RouterProvider } from '@tanstack/react-router';
import { router } from './router';
import { preloadRouteForHref } from './route-preload';
import { AuthProvider, STARTUP_BOOTSTRAP_MAX_AGE_MS } from '../shared/auth/AuthProvider';
import { fetchBootstrap } from '../shared/auth/api';
import { I18nProvider, useI18n, type Locale } from '../shared/i18n';
import { registerSpaNavigator, registerSpaPreloader } from '../shared/navigation/spa-navigation';
import { ThemeProvider } from '../shared/theme/ThemeProvider';
import { OptionalLazyBoundary } from '../shared/ui/optional-lazy-boundary';
import { WorkspaceProvider } from '../shared/workspaces/WorkspaceProvider';
import { startupWorkspaceId } from '../shared/workspaces/workspace-link';
import { workspaceIdFromPath, workspaceSwitchPath } from '../shared/workspaces/presentation';

const LazyToaster = lazy(() => import('../shared/ui/sonner').then((module) => ({ default: module.Toaster })));

async function navigateScope(workspaceId: string) {
  if (workspaceIdFromPath(router.state.location.pathname) === workspaceId) return;
  const href = workspaceSwitchPath(router.state.location.pathname, workspaceId);
  if (href === router.state.location.pathname) return;
  await router.navigate({ href, replace: true, ignoreBlocker: true });
}

const queryClient = new QueryClient({
  defaultOptions: {
    queries: {
      refetchOnWindowFocus: false,
      retry: 1,
      staleTime: 15_000,
    },
  },
});

export function prefetchInitialBootstrap(client: QueryClient = queryClient) {
  return client.prefetchQuery({
    queryKey: ['auth', 'bootstrap'],
    queryFn: () => fetchBootstrap(),
    retry: false,
    staleTime: STARTUP_BOOTSTRAP_MAX_AGE_MS,
  });
}

function currentWorkspaceTarget() {
  const location = router.state.location;
  return startupWorkspaceId({ pathname: location.pathname, search: location.searchStr });
}

export function App({ initialLocale }: { initialLocale?: Locale } = {}) {
  useEffect(() => {
    registerSpaNavigator((href, options) => router.navigate({ href, replace: options?.replace }));
    registerSpaPreloader(preloadRouteForHref);
    return () => {
      registerSpaNavigator(null);
      registerSpaPreloader(null);
    };
  }, []);

  return (
    <I18nProvider initialLocale={initialLocale}>
      <ThemeProvider>
        <AppToaster />
        <QueryClientProvider client={queryClient}>
          <AuthProvider>
            <WorkspaceProvider navigateScope={navigateScope} currentWorkspaceTarget={currentWorkspaceTarget}>
              <RouterProvider router={router} />
            </WorkspaceProvider>
          </AuthProvider>
        </QueryClientProvider>
      </ThemeProvider>
    </I18nProvider>
  );
}

export function AppToaster({
  ToasterComponent = LazyToaster,
}: {
  ToasterComponent?: ComponentType<{
    duration?: number;
    closeButton?: boolean;
    containerAriaLabel?: string;
    toastOptions?: { closeButtonAriaLabel?: string };
  }>;
} = {}) {
  const { msg } = useI18n();

  return (
    <OptionalLazyBoundary>
      <ToasterComponent
        duration={4000}
        closeButton
        containerAriaLabel={msg('common.notifications', 'Notifications')}
        toastOptions={{ closeButtonAriaLabel: msg('common.close', 'Close') }}
      />
    </OptionalLazyBoundary>
  );
}
