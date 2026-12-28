import { consoleApi, getConsoleRequestContext } from './client';
import type { AsyncResourcePage } from '../hooks/use-async-resource-picker';

type ConsoleSelectorSearchOptions = {
  search: string;
  page?: string | null;
  limit?: number;
  includeArchived?: boolean;
};

type ConsoleSkillCatalogResponse<TItem> = {
  data: TItem[];
  total_count: number;
};

export function resolveConsoleOrganizationUuid(explicitOrgUuid?: string, workspaceOrgUuid?: string) {
  return explicitOrgUuid || workspaceOrgUuid || getConsoleRequestContext().organizationUuid || '';
}

export function consolePickerScopeKey(orgUuid: string, workspaceId: string) {
  if (!workspaceId) return '';
  return orgUuid ? `${orgUuid}:${workspaceId}` : workspaceId;
}

function workspaceConsolePath(orgUuid: string, workspaceId: string, resource: string, params: URLSearchParams) {
  const base = `/api/console/organizations/${encodeURIComponent(orgUuid)}/workspaces/${encodeURIComponent(workspaceId)}/${resource}`;
  const query = params.toString();
  return query ? `${base}?${query}` : base;
}

function requestConsoleResource<TResponse>(
  orgUuid: string,
  workspaceId: string,
  resource: string,
  params: URLSearchParams,
) {
  const context = { ...getConsoleRequestContext(), organizationUuid: orgUuid, workspaceId };
  return consoleApi<TResponse>(workspaceConsolePath(orgUuid, workspaceId, resource, params), { context });
}

function buildCursorSearchParams(options: ConsoleSelectorSearchOptions) {
  const params = new URLSearchParams();
  const trimmedSearch = options.search.trim();
  if (trimmedSearch) params.set('search', trimmedSearch);
  if (options.limit !== undefined) params.set('limit', String(options.limit));
  if (options.includeArchived !== undefined) params.set('include_archived', String(options.includeArchived));
  if (options.page) params.set('page', options.page);
  return params;
}

export function searchConsoleVaults<TItem>(
  orgUuid: string,
  workspaceId: string,
  options: ConsoleSelectorSearchOptions,
): Promise<AsyncResourcePage<TItem>> {
  return requestConsoleResource<AsyncResourcePage<TItem>>(
    orgUuid,
    workspaceId,
    'vaults',
    buildCursorSearchParams(options),
  );
}

export function searchConsoleMemoryStores<TItem>(
  orgUuid: string,
  workspaceId: string,
  options: ConsoleSelectorSearchOptions,
): Promise<AsyncResourcePage<TItem>> {
  return requestConsoleResource<AsyncResourcePage<TItem>>(
    orgUuid,
    workspaceId,
    'memory_stores',
    buildCursorSearchParams(options),
  );
}

export function searchConsoleFiles<TItem>(
  orgUuid: string,
  workspaceId: string,
  options: Omit<ConsoleSelectorSearchOptions, 'includeArchived'>,
): Promise<AsyncResourcePage<TItem>> {
  return requestConsoleResource<AsyncResourcePage<TItem>>(
    orgUuid,
    workspaceId,
    'files',
    buildCursorSearchParams(options),
  );
}

export async function searchConsoleSkills<TItem>(
  orgUuid: string,
  workspaceId: string,
  options: { query: string; page?: string | null; limit?: number },
): Promise<AsyncResourcePage<TItem>> {
  const limit = options.limit ?? 20;
  const parsedOffset = options.page ? Number.parseInt(options.page, 10) : 0;
  const offset = Number.isFinite(parsedOffset) && parsedOffset > 0 ? parsedOffset : 0;
  const params = new URLSearchParams({ limit: String(limit), offset: String(offset) });
  const trimmedQuery = options.query.trim();
  if (trimmedQuery) params.set('query', trimmedQuery);
  const response = await requestConsoleResource<ConsoleSkillCatalogResponse<TItem>>(
    orgUuid,
    workspaceId,
    'skills',
    params,
  );
  const data = response.data ?? [];
  const nextOffset = offset + data.length;
  return {
    data,
    next_page: data.length > 0 && nextOffset < response.total_count ? String(nextOffset) : null,
  };
}
