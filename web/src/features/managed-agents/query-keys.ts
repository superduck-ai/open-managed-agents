import type { ManagedEntityListFilters, ManagedEntitySection, PageCursor } from './types';

export const MANAGED_LIST_STALE_TIME_MS = 15_000;

export function managedEntitiesScopePrefix(orgUuid: string, workspaceId: string, section: ManagedEntitySection) {
  return ['managed-agents', 'entities', orgUuid, workspaceId, section] as const;
}

export function managedEntitiesQueryKey(
  orgUuid: string,
  workspaceId: string,
  section: ManagedEntitySection,
  cursor: PageCursor,
  filters?: ManagedEntityListFilters,
) {
  return [...managedEntitiesScopePrefix(orgUuid, workspaceId, section), cursor, filters ?? null] as const;
}

export function managedAgentsLookupQueryKey(orgUuid: string, workspaceId: string) {
  return ['managed-agents', 'agents-lookup', orgUuid, workspaceId] as const;
}

export function managedAgentsListScopePrefix(orgUuid: string, workspaceId: string) {
  return ['managed-agents', 'agents-list', orgUuid, workspaceId] as const;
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
