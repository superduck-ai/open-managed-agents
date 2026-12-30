import { type QueryClient, useQuery, useQueryClient } from '@tanstack/react-query';
import { consoleResourceListLimit } from '../../../shared/console-list';
import type { AnthropicPageResponse } from '../../../shared/api/anthropic';
import { anthropicBetaApi } from '../../../shared/api/anthropic';
import { getConsoleRequestContext } from '../../../shared/api/client';
import { keepScopedPreviousData, MANAGED_LIST_STALE_TIME_MS } from '../query-keys';
import type { EnvironmentApiResponse, PageCursor } from '../types';

export function environmentQueryKey(workspaceId: string) {
  return ['environments', getConsoleRequestContext().organizationUuid, workspaceId] as const;
}

export function useEnvironment(workspaceId: string, id?: string) {
  return useQuery({
    queryKey: [...environmentQueryKey(workspaceId), 'detail', id],
    queryFn: ({ signal }) => anthropicBetaApi.environments.retrieve<EnvironmentApiResponse>(id!, workspaceId, signal),
    enabled: Boolean(id),
    retry: false,
  });
}

export function useEnvironments(workspaceId: string, page: PageCursor, search = '', status = 'all') {
  const scopePrefix = [...environmentQueryKey(workspaceId), 'list'] as const;
  return useQuery<AnthropicPageResponse<EnvironmentApiResponse>>({
    queryKey: [...scopePrefix, { page, search, status }],
    queryFn: ({ signal }) =>
      anthropicBetaApi.environments.list<EnvironmentApiResponse>(
        {
          limit: consoleResourceListLimit,
          include_archived: status !== 'active',
          status,
          ...(search ? { search } : {}),
          ...(page ? { page } : {}),
        },
        workspaceId,
        signal,
      ),
    staleTime: MANAGED_LIST_STALE_TIME_MS,
    placeholderData: keepScopedPreviousData<AnthropicPageResponse<EnvironmentApiResponse>>(scopePrefix),
    retry: false,
  });
}

export function prefetchEnvironmentsList(
  queryClient: QueryClient,
  workspaceId: string,
  organizationUuid?: string,
  scopeSignal?: AbortSignal,
  isScopeActive?: () => boolean,
) {
  if (!workspaceId) return Promise.resolve();
  const resolvedOrgUuid = organizationUuid ?? getConsoleRequestContext().organizationUuid;
  const scopePrefix = ['environments', resolvedOrgUuid, workspaceId, 'list'] as const;
  return queryClient.prefetchQuery<AnthropicPageResponse<EnvironmentApiResponse>>({
    queryKey: [...scopePrefix, { page: null, search: '', status: 'all' }],
    queryFn: ({ signal }) => {
      if (scopeSignal?.aborted || (isScopeActive && !isScopeActive())) {
        throw new DOMException('Aborted', 'AbortError');
      }
      const requestSignal = scopeSignal ? AbortSignal.any([signal, scopeSignal]) : signal;
      return anthropicBetaApi.environments.list<EnvironmentApiResponse>(
        {
          limit: consoleResourceListLimit,
          include_archived: true,
          status: 'all',
        },
        workspaceId,
        requestSignal,
        resolvedOrgUuid,
      );
    },
    staleTime: MANAGED_LIST_STALE_TIME_MS,
  });
}

export function useEnvironmentRefresh(workspaceId: string) {
  const client = useQueryClient();
  return (entity?: EnvironmentApiResponse) => {
    if (entity) client.setQueryData([...environmentQueryKey(workspaceId), 'detail', entity.id], entity);
    void client.invalidateQueries({ queryKey: environmentQueryKey(workspaceId) });
  };
}
