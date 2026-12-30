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

function prefetchAgentsLookup(queryClient: QueryClient, orgUuid: string, workspaceId: string) {
  return queryClient.prefetchQuery({
    queryKey: managedAgentsLookupQueryKey(orgUuid, workspaceId),
    queryFn: ({ signal }) => listAgents(workspaceId, undefined, undefined, undefined, signal),
    staleTime: MANAGED_AGENTS_LOOKUP_STALE_TIME_MS,
  });
}

export function prefetchSessionsList(queryClient: QueryClient, orgUuid: string, workspaceId: string) {
  if (!workspaceId) return Promise.resolve();
  const resolvedOrgUuid = orgUuid || getConsoleRequestContext().organizationUuid || '';
  const tasks: Promise<unknown>[] = [prefetchAgentsLookup(queryClient, orgUuid, workspaceId)];
  if (resolvedOrgUuid) {
    tasks.push(
      queryClient.prefetchQuery({
        queryKey: managedEntitiesQueryKey(orgUuid, workspaceId, 'sessions', null, DEFAULT_SESSIONS_LIST_FILTERS),
        queryFn: ({ signal }) => listConsoleSessions(orgUuid, workspaceId, null, DEFAULT_SESSIONS_LIST_FILTERS, signal),
        staleTime: MANAGED_LIST_STALE_TIME_MS,
      }),
    );
  }
  return Promise.all(tasks);
}

export function prefetchAgentsList(queryClient: QueryClient, orgUuid: string, workspaceId: string) {
  if (!workspaceId) return Promise.resolve();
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
      const page = await listAgents(workspaceId, null, defaultAgentFilters, consoleResourceListLimit, signal);
      return { ...page, data: page.data ?? [], truncated: false };
    },
    staleTime: MANAGED_LIST_STALE_TIME_MS,
  });
}

export function prefetchDeploymentsList(queryClient: QueryClient, orgUuid: string, workspaceId: string) {
  if (!workspaceId) return Promise.resolve();
  return Promise.all([
    queryClient.prefetchQuery({
      queryKey: managedEntitiesQueryKey(orgUuid, workspaceId, 'deployments', null, DEFAULT_DEPLOYMENTS_LIST_FILTERS),
      queryFn: ({ signal }) =>
        listManagedEntities('deployments', workspaceId, null, DEFAULT_DEPLOYMENTS_LIST_FILTERS, signal),
      staleTime: MANAGED_LIST_STALE_TIME_MS,
    }),
    prefetchAgentsLookup(queryClient, orgUuid, workspaceId),
  ]);
}
