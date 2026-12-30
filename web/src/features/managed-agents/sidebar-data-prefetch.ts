import type { QueryClient } from '@tanstack/react-query';
import { getConsoleRequestContext } from '../../shared/api/client';
import { consoleResourceListLimit } from '../../shared/console-list';
import { defaultAgentFilters, listAgents, listConsoleSessions, listManagedEntities } from './api';
import {
  DEFAULT_DEPLOYMENTS_LIST_FILTERS,
  DEFAULT_SESSIONS_LIST_FILTERS,
  MANAGED_AGENTS_LOOKUP_STALE_TIME_MS,
  MANAGED_LIST_STALE_TIME_MS,
  managedAgentsListScopePrefix,
  managedAgentsLookupQueryKey,
  managedEntitiesQueryKey,
} from './query-keys';

export type ManagedPrefetchScopeGuard = {
  scopeSignal?: AbortSignal;
  isScopeActive?: () => boolean;
};

function resolvePrefetchSignal(querySignal: AbortSignal, guard?: ManagedPrefetchScopeGuard) {
  if (guard?.scopeSignal?.aborted || (guard?.isScopeActive && !guard.isScopeActive())) {
    throw new DOMException('Aborted', 'AbortError');
  }
  return guard?.scopeSignal ? AbortSignal.any([querySignal, guard.scopeSignal]) : querySignal;
}

function prefetchAgentsLookup(
  queryClient: QueryClient,
  orgUuid: string,
  workspaceId: string,
  guard?: ManagedPrefetchScopeGuard,
) {
  const requestOrgUuid = orgUuid || undefined;
  return queryClient.prefetchQuery({
    queryKey: managedAgentsLookupQueryKey(orgUuid, workspaceId),
    queryFn: ({ signal }) =>
      listAgents(workspaceId, undefined, undefined, undefined, resolvePrefetchSignal(signal, guard), requestOrgUuid),
    staleTime: MANAGED_AGENTS_LOOKUP_STALE_TIME_MS,
  });
}

export function prefetchSessionsList(
  queryClient: QueryClient,
  orgUuid: string,
  workspaceId: string,
  guard?: ManagedPrefetchScopeGuard,
) {
  if (!workspaceId) return Promise.resolve();
  const resolvedOrgUuid = orgUuid || getConsoleRequestContext().organizationUuid || '';
  const tasks: Promise<unknown>[] = [prefetchAgentsLookup(queryClient, orgUuid, workspaceId, guard)];
  if (resolvedOrgUuid) {
    tasks.push(
      queryClient.prefetchQuery({
        queryKey: managedEntitiesQueryKey(orgUuid, workspaceId, 'sessions', null, DEFAULT_SESSIONS_LIST_FILTERS),
        queryFn: ({ signal }) =>
          listConsoleSessions(
            resolvedOrgUuid,
            workspaceId,
            null,
            DEFAULT_SESSIONS_LIST_FILTERS,
            resolvePrefetchSignal(signal, guard),
          ),
        staleTime: MANAGED_LIST_STALE_TIME_MS,
      }),
    );
  }
  return Promise.all(tasks);
}

export function prefetchAgentsList(
  queryClient: QueryClient,
  orgUuid: string,
  workspaceId: string,
  guard?: ManagedPrefetchScopeGuard,
) {
  if (!workspaceId) return Promise.resolve();
  const requestOrgUuid = orgUuid || undefined;
  return queryClient.prefetchQuery({
    queryKey: [
      ...managedAgentsListScopePrefix(orgUuid, workspaceId),
      'list',
      '',
      defaultAgentFilters.created,
      defaultAgentFilters.status,
      null,
    ],
    queryFn: async ({ signal }) => {
      const page = await listAgents(
        workspaceId,
        null,
        defaultAgentFilters,
        consoleResourceListLimit,
        resolvePrefetchSignal(signal, guard),
        requestOrgUuid,
      );
      return { ...page, data: page.data ?? [], truncated: false };
    },
    staleTime: MANAGED_LIST_STALE_TIME_MS,
  });
}

export function prefetchDeploymentsList(
  queryClient: QueryClient,
  orgUuid: string,
  workspaceId: string,
  guard?: ManagedPrefetchScopeGuard,
) {
  if (!workspaceId) return Promise.resolve();
  const requestOrgUuid = orgUuid || undefined;
  return Promise.all([
    queryClient.prefetchQuery({
      queryKey: managedEntitiesQueryKey(orgUuid, workspaceId, 'deployments', null, DEFAULT_DEPLOYMENTS_LIST_FILTERS),
      queryFn: ({ signal }) =>
        listManagedEntities(
          'deployments',
          workspaceId,
          null,
          DEFAULT_DEPLOYMENTS_LIST_FILTERS,
          resolvePrefetchSignal(signal, guard),
          requestOrgUuid,
        ),
      staleTime: MANAGED_LIST_STALE_TIME_MS,
    }),
    prefetchAgentsLookup(queryClient, orgUuid, workspaceId, guard),
  ]);
}
