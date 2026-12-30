import type { QueryClient } from '@tanstack/react-query';
import type {
  AgentApiResponse,
  ManagedEntityApiResponse,
  ManagedEntityListFilters,
  ManagedEntitySection,
  PageCursor,
  PageResponse,
} from './types';

export const MANAGED_LIST_STALE_TIME_MS = 15_000;
export const MANAGED_AGENTS_LOOKUP_STALE_TIME_MS = 60_000;
export const QUICKSTART_MODELS_STALE_TIME_MS = 60_000;

export const DEFAULT_DEPLOYMENTS_LIST_FILTERS: ManagedEntityListFilters = {
  agentId: undefined,
  status: 'all',
};

export const DEFAULT_SESSIONS_LIST_FILTERS: ManagedEntityListFilters = {
  agentId: undefined,
  created: 'all_time',
  deploymentId: undefined,
  includeArchived: false,
  sortBy: 'updated_at',
  statuses: ['running', 'idle', 'rescheduling'],
};

export function quickstartModelsQueryKey(
  accountId: string | undefined,
  orgUuid: string | undefined,
  workspaceId: string,
) {
  return ['agent-quickstart', 'models', accountId, orgUuid ?? '', workspaceId] as const;
}

export function managedEntitiesScopePrefix(orgUuid: string, workspaceId: string, section: ManagedEntitySection) {
  return ['managed-agents', 'entities', orgUuid, workspaceId, section] as const;
}

export function managedEntitiesFilterScopePrefix(
  orgUuid: string,
  workspaceId: string,
  section: ManagedEntitySection,
  filters?: ManagedEntityListFilters,
) {
  return [...managedEntitiesScopePrefix(orgUuid, workspaceId, section), JSON.stringify(filters ?? null)] as const;
}

export function managedEntitiesQueryKey(
  orgUuid: string,
  workspaceId: string,
  section: ManagedEntitySection,
  cursor: PageCursor,
  filters?: ManagedEntityListFilters,
) {
  return [...managedEntitiesFilterScopePrefix(orgUuid, workspaceId, section, filters), cursor] as const;
}

export function managedAgentsLookupQueryKey(orgUuid: string, workspaceId: string) {
  return ['managed-agents', 'agents-lookup', orgUuid, workspaceId] as const;
}

export function managedAgentsListScopePrefix(orgUuid: string, workspaceId: string) {
  return ['managed-agents', 'agents-list', orgUuid, workspaceId] as const;
}

export function agentDetailScopePrefix(orgUuid: string, workspaceId: string, agentId: string) {
  return ['managed-agents', 'agent-detail', orgUuid, workspaceId, agentId] as const;
}

export function sessionFileOptionsQueryKey(workspaceId: string) {
  return ['managed-agents', 'session-file-options', workspaceId] as const;
}

export function keepScopedPreviousData<TData>(scopeValues: readonly unknown[]) {
  return (
    previousData: TData | undefined,
    previousQuery: { queryKey: readonly unknown[] } | undefined,
  ): TData | undefined => {
    if (!previousData || !previousQuery) {
      return undefined;
    }
    const key = previousQuery.queryKey;
    for (let index = 0; index < scopeValues.length; index += 1) {
      if (key[index] !== scopeValues[index]) {
        return undefined;
      }
    }
    return previousData;
  };
}

function matchesWorkspaceSection(queryKey: readonly unknown[], workspaceId: string, section: ManagedEntitySection) {
  return (
    queryKey[0] === 'managed-agents' &&
    queryKey[1] === 'entities' &&
    queryKey[3] === workspaceId &&
    queryKey[4] === section
  );
}

export function cancelManagedEntitiesQueries(
  queryClient: QueryClient,
  workspaceId: string,
  section: ManagedEntitySection,
) {
  return queryClient.cancelQueries({
    predicate: (query) => matchesWorkspaceSection(query.queryKey, workspaceId, section),
  });
}

export function pruneManagedEntityFromCache(
  queryClient: QueryClient,
  workspaceId: string,
  section: ManagedEntitySection,
  entityId: string,
) {
  queryClient.setQueriesData<PageResponse<ManagedEntityApiResponse>>(
    { predicate: (query) => matchesWorkspaceSection(query.queryKey, workspaceId, section) },
    (current) =>
      current ? { ...current, data: (current.data ?? []).filter((item) => item.id !== entityId) } : current,
  );
}

export function invalidateManagedEntitiesCache(
  queryClient: QueryClient,
  workspaceId: string,
  section: ManagedEntitySection,
) {
  return queryClient.invalidateQueries({
    predicate: (query) => matchesWorkspaceSection(query.queryKey, workspaceId, section),
    refetchType: 'none',
  });
}

export function invalidateAgentsCaches(queryClient: QueryClient, workspaceId: string) {
  return queryClient.invalidateQueries({
    predicate: (query) =>
      query.queryKey[0] === 'managed-agents' &&
      (query.queryKey[1] === 'agents-list' || query.queryKey[1] === 'agents-lookup') &&
      query.queryKey[3] === workspaceId,
    refetchType: 'none',
  });
}

export function invalidateScopedSiblingQueries(
  queryClient: QueryClient,
  scopePrefix: readonly unknown[],
  keepKey?: readonly unknown[],
  staleOnlyKey?: readonly unknown[],
) {
  const keepSerialized = keepKey ? JSON.stringify(keepKey) : null;
  const staleOnlySerialized = staleOnlyKey ? JSON.stringify(staleOnlyKey) : null;
  if (staleOnlySerialized && staleOnlySerialized !== keepSerialized) {
    void queryClient.invalidateQueries({
      queryKey: staleOnlyKey,
      exact: true,
      refetchType: 'none',
    });
  }
  return queryClient.invalidateQueries({
    queryKey: scopePrefix,
    predicate: (query) => {
      const serialized = JSON.stringify(query.queryKey);
      return serialized !== keepSerialized && serialized !== staleOnlySerialized;
    },
    refetchType: 'active',
  });
}

type AgentDetailSnapshotLike = {
  agent: AgentApiResponse;
  configAgent: AgentApiResponse | null;
};

export async function syncArchivedAgentDetailCache(
  queryClient: QueryClient,
  orgUuid: string,
  workspaceId: string,
  agentId: string,
  archivedAt: string,
  archivedAgent?: AgentApiResponse,
) {
  const scopeKey = agentDetailScopePrefix(orgUuid, workspaceId, agentId);
  await queryClient.cancelQueries({ queryKey: scopeKey });
  queryClient.setQueriesData<AgentDetailSnapshotLike>({ queryKey: scopeKey }, (current) => {
    if (!current) {
      return current;
    }
    const nextArchivedAt = archivedAgent?.archived_at ?? archivedAt;
    const nextAgent = archivedAgent
      ? { ...archivedAgent, archived_at: nextArchivedAt }
      : { ...current.agent, archived_at: current.agent.archived_at ?? nextArchivedAt, updated_at: nextArchivedAt };
    const nextConfigAgent =
      archivedAgent && current.configAgent?.version === archivedAgent.version
        ? { ...archivedAgent, archived_at: nextArchivedAt }
        : current.configAgent
          ? { ...current.configAgent, archived_at: current.configAgent.archived_at ?? nextArchivedAt }
          : current.configAgent;
    return {
      ...current,
      agent: nextAgent,
      configAgent: nextConfigAgent,
    };
  });
  void queryClient.invalidateQueries({ queryKey: scopeKey, refetchType: 'none' });
}

function agentDetailSessionsPrefix(workspaceId: string, agentId?: string) {
  return agentId
    ? (['managed-agents', 'agent-detail-sessions', workspaceId, agentId] as const)
    : (['managed-agents', 'agent-detail-sessions', workspaceId] as const);
}

function agentDetailDeploymentsPrefix(workspaceId: string, agentId?: string) {
  return agentId
    ? (['managed-agents', 'agent-detail-deployments', workspaceId, agentId] as const)
    : (['managed-agents', 'agent-detail-deployments', workspaceId] as const);
}

export function invalidateAgentDetailSessionsCache(queryClient: QueryClient, workspaceId: string, agentId?: string) {
  return queryClient.invalidateQueries({
    queryKey: agentDetailSessionsPrefix(workspaceId, agentId),
    refetchType: 'none',
  });
}

export async function syncArchivedAgentDetailSessionCache(
  queryClient: QueryClient,
  workspaceId: string,
  agentId?: string,
) {
  const queryKey = agentDetailSessionsPrefix(workspaceId, agentId);
  await queryClient.cancelQueries({ queryKey });
  void queryClient.invalidateQueries({ queryKey, refetchType: 'none' });
}

export async function syncDeletedAgentDetailSessionCache(
  queryClient: QueryClient,
  workspaceId: string,
  sessionId: string,
  agentId?: string,
) {
  const queryKey = agentDetailSessionsPrefix(workspaceId, agentId);
  await queryClient.cancelQueries({ queryKey });
  queryClient.setQueriesData<PageResponse<ManagedEntityApiResponse>>({ queryKey }, (current) =>
    current ? { ...current, data: (current.data ?? []).filter((item) => item.id !== sessionId) } : current,
  );
  void queryClient.invalidateQueries({ queryKey, refetchType: 'none' });
}

export async function syncArchivedAgentDetailDeploymentCache(
  queryClient: QueryClient,
  workspaceId: string,
  agentIds?: ReadonlyArray<string | null | undefined>,
) {
  const uniqueIds = [...new Set((agentIds ?? []).filter((id): id is string => Boolean(id)))];
  const prefixes = uniqueIds.length
    ? uniqueIds.map((agentId) => agentDetailDeploymentsPrefix(workspaceId, agentId))
    : [agentDetailDeploymentsPrefix(workspaceId)];
  await Promise.all(prefixes.map((queryKey) => queryClient.cancelQueries({ queryKey })));
  prefixes.forEach((queryKey) => {
    void invalidateScopedSiblingQueries(queryClient, queryKey);
  });
}

export function invalidateSessionFileOptionsCache(queryClient: QueryClient, workspaceId: string) {
  return queryClient.invalidateQueries({
    queryKey: sessionFileOptionsQueryKey(workspaceId),
    refetchType: 'none',
  });
}
