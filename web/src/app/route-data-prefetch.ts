import type { QueryClient } from '@tanstack/react-query';
import { getConsoleRequestContext, getScopeSignal } from '../shared/api/client';
import type { AuthAccount } from '../shared/auth/api';
import { getPrimaryOrganizationUuid } from '../shared/workspaces/context';
import { workspaceIdFromPath } from '../shared/workspaces/presentation';
import { loadCachedModule } from './lazy-route';

export type RouteDataPrefetchContext = {
  queryClient: QueryClient;
  account?: AuthAccount | null;
  orgUuid?: string;
  workspaceId?: string;
  scopeSignal?: AbortSignal;
};

type ResolvedScope = {
  queryClient: QueryClient;
  account?: AuthAccount | null;
  workspaceId: string;
  expectedOrgUuid: string | undefined;
  orgKey: string;
  scopeSignal: AbortSignal;
  isScopeActive: () => boolean;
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

function isScopeStillActive(
  scopeSignal: AbortSignal,
  expectedOrgUuid: string | undefined,
  expectedWorkspaceId: string | undefined,
) {
  if (scopeSignal.aborted || scopeSignal !== getScopeSignal()) {
    return false;
  }
  const active = getConsoleRequestContext();
  if (expectedOrgUuid && active.organizationUuid && active.organizationUuid !== expectedOrgUuid) {
    return false;
  }
  if (expectedWorkspaceId && active.workspaceId && active.workspaceId !== expectedWorkspaceId) {
    return false;
  }
  return true;
}

async function prefetchOverviewRoute(scope: ResolvedScope) {
  const organizationUuid = scope.expectedOrgUuid || getPrimaryOrganizationUuid(scope.account) || '';
  if (!organizationUuid) return;
  const overviewApi = await loadCachedModule(loadOverviewApi);
  if (!scope.isScopeActive()) return;
  const timezone = Intl.DateTimeFormat().resolvedOptions().timeZone;
  await scope.queryClient.prefetchQuery({
    queryKey: overviewApi.workspaceOverviewQueryKey(
      scope.account?.uuid,
      organizationUuid,
      scope.workspaceId,
      '30',
      timezone,
    ),
    queryFn: ({ signal }) => {
      if (!scope.isScopeActive()) throw new DOMException('Aborted', 'AbortError');
      return overviewApi.loadWorkspaceOverview(
        organizationUuid,
        scope.workspaceId,
        '30',
        timezone,
        AbortSignal.any([signal, scope.scopeSignal]),
      );
    },
    staleTime: overviewApi.WORKSPACE_OVERVIEW_STALE_TIME_MS,
  });
}

async function prefetchQuickstartModelsRoute(scope: ResolvedScope) {
  const [modelsApi, queryKeys] = await Promise.all([
    loadCachedModule(loadCreateAgentModels),
    loadCachedModule(loadManagedQueryKeys),
  ]);
  if (!scope.isScopeActive()) return;
  await scope.queryClient.prefetchQuery({
    queryKey: queryKeys.quickstartModelsQueryKey(scope.account?.uuid, scope.orgKey, scope.workspaceId),
    queryFn: ({ signal }) => {
      if (!scope.isScopeActive()) throw new DOMException('Aborted', 'AbortError');
      return modelsApi.listCreateAgentModels(
        scope.workspaceId,
        undefined,
        AbortSignal.any([signal, scope.scopeSignal]),
        scope.expectedOrgUuid,
      );
    },
    staleTime: queryKeys.QUICKSTART_MODELS_STALE_TIME_MS,
  });
}

async function prefetchManagedSidebarRoute(path: string, scope: ResolvedScope) {
  const guard = { scopeSignal: scope.scopeSignal, isScopeActive: scope.isScopeActive };
  if (ENVIRONMENTS_PATH_PATTERN.test(path)) {
    const environmentsData = await loadCachedModule(loadEnvironmentsData);
    if (!scope.isScopeActive()) return;
    await environmentsData.prefetchEnvironmentsList(
      scope.queryClient,
      scope.workspaceId,
      scope.expectedOrgUuid,
      scope.scopeSignal,
      scope.isScopeActive,
    );
    return;
  }
  const prefetch = await loadCachedModule(loadManagedSidebarPrefetch);
  if (!scope.isScopeActive()) return;
  if (SESSIONS_PATH_PATTERN.test(path)) {
    await prefetch.prefetchSessionsList(scope.queryClient, scope.orgKey, scope.workspaceId, guard);
    return;
  }
  if (AGENTS_PATH_PATTERN.test(path)) {
    await prefetch.prefetchAgentsList(scope.queryClient, scope.orgKey, scope.workspaceId, guard);
    return;
  }
  if (DEPLOYMENTS_PATH_PATTERN.test(path)) {
    await prefetch.prefetchDeploymentsList(scope.queryClient, scope.orgKey, scope.workspaceId, guard);
  }
}

export async function prefetchRouteData(path: string, context: RouteDataPrefetchContext): Promise<void> {
  const scopeSignal = context.scopeSignal ?? getScopeSignal();
  const activeContext = getConsoleRequestContext();
  const workspaceId = workspaceIdFromPath(path) || context.workspaceId || activeContext.workspaceId || '';
  if (!workspaceId) {
    return;
  }
  const expectedOrgUuid = context.orgUuid ?? activeContext.organizationUuid;
  const expectedWorkspaceId = context.workspaceId ?? activeContext.workspaceId ?? workspaceId;
  const isScopeActive = () => isScopeStillActive(scopeSignal, expectedOrgUuid, expectedWorkspaceId);
  if (!isScopeActive()) {
    return;
  }
  const scope: ResolvedScope = {
    queryClient: context.queryClient,
    account: context.account,
    workspaceId,
    expectedOrgUuid,
    orgKey: expectedOrgUuid ?? '',
    scopeSignal,
    isScopeActive,
  };

  if (OVERVIEW_PATH_PATTERN.test(path)) {
    await prefetchOverviewRoute(scope);
    return;
  }
  if (QUICKSTART_PATH_PATTERN.test(path)) {
    await prefetchQuickstartModelsRoute(scope);
    return;
  }
  await prefetchManagedSidebarRoute(path, scope);
}
