import type { QueryClient } from '@tanstack/react-query';
import type { AuthAccount } from '../shared/auth/api';
import { getPrimaryOrganizationUuid } from '../shared/workspaces/context';
import { workspaceIdFromPath } from '../shared/workspaces/presentation';
import { loadCachedModule } from './lazy-route';

export type RouteDataPrefetchContext = {
  queryClient: QueryClient;
  account?: AuthAccount | null;
  orgUuid?: string;
  workspaceId?: string;
};

const loadOverviewApi = () => import('../features/dashboard/overview-api');
const loadManagedSidebarPrefetch = () => import('../features/managed-agents/sidebar-data-prefetch');
const loadEnvironmentsData = () => import('../features/managed-agents/environments/data');
const loadCreateAgentModels = () => import('../features/managed-agents/agents/create-dialog-models');
const loadManagedQueryKeys = () => import('../features/managed-agents/query-keys');

const OVERVIEW_PATH_PATTERN = /^(?:\/workspaces\/[^/]+)?\/(?:dashboard)?$/;
const SESSIONS_PATH_PATTERN = /^(?:\/workspaces\/[^/]+)?\/sessions$/;
const AGENTS_PATH_PATTERN = /^(?:\/workspaces\/[^/]+)?\/agents$/;
const DEPLOYMENTS_PATH_PATTERN = /^(?:\/workspaces\/[^/]+)?\/deployments$/;
const ENVIRONMENTS_PATH_PATTERN = /^(?:\/workspaces\/[^/]+)?\/environments$/;
const QUICKSTART_PATH_PATTERN = /^(?:\/workspaces\/[^/]+)?\/(?:agent-quickstart|quickstart)$/;

export async function prefetchRouteData(path: string, context: RouteDataPrefetchContext): Promise<void> {
  const workspaceId = workspaceIdFromPath(path) || context.workspaceId || '';
  if (!workspaceId) {
    return;
  }
  const orgKey = context.orgUuid ?? '';

  if (OVERVIEW_PATH_PATTERN.test(path)) {
    const organizationUuid = context.orgUuid || getPrimaryOrganizationUuid(context.account) || '';
    if (!organizationUuid) return;
    const overviewApi = await loadCachedModule(loadOverviewApi);
    const timezone = Intl.DateTimeFormat().resolvedOptions().timeZone;
    await context.queryClient.prefetchQuery({
      queryKey: overviewApi.workspaceOverviewQueryKey(
        context.account?.uuid,
        organizationUuid,
        workspaceId,
        '30',
        timezone,
      ),
      queryFn: ({ signal }) => overviewApi.loadWorkspaceOverview(organizationUuid, workspaceId, '30', timezone, signal),
      staleTime: overviewApi.WORKSPACE_OVERVIEW_STALE_TIME_MS,
    });
    return;
  }

  if (SESSIONS_PATH_PATTERN.test(path)) {
    const prefetch = await loadCachedModule(loadManagedSidebarPrefetch);
    await prefetch.prefetchSessionsList(context.queryClient, orgKey, workspaceId);
    return;
  }

  if (AGENTS_PATH_PATTERN.test(path)) {
    const prefetch = await loadCachedModule(loadManagedSidebarPrefetch);
    await prefetch.prefetchAgentsList(context.queryClient, orgKey, workspaceId);
    return;
  }

  if (DEPLOYMENTS_PATH_PATTERN.test(path)) {
    const prefetch = await loadCachedModule(loadManagedSidebarPrefetch);
    await prefetch.prefetchDeploymentsList(context.queryClient, orgKey, workspaceId);
    return;
  }

  if (ENVIRONMENTS_PATH_PATTERN.test(path)) {
    const environmentsData = await loadCachedModule(loadEnvironmentsData);
    await environmentsData.prefetchEnvironmentsList(context.queryClient, workspaceId);
    return;
  }

  if (QUICKSTART_PATH_PATTERN.test(path)) {
    const [modelsApi, queryKeys] = await Promise.all([
      loadCachedModule(loadCreateAgentModels),
      loadCachedModule(loadManagedQueryKeys),
    ]);
    await context.queryClient.prefetchQuery({
      queryKey: queryKeys.quickstartModelsQueryKey(context.account?.uuid, workspaceId),
      queryFn: ({ signal }) => modelsApi.listCreateAgentModels(workspaceId, undefined, signal),
      staleTime: queryKeys.QUICKSTART_MODELS_STALE_TIME_MS,
    });
  }
}
