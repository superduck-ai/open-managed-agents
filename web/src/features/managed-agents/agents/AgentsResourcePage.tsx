import { useQuery, useQueryClient } from '@tanstack/react-query';
import { type ApiError } from '../../../shared/api/client';
import { useI18n } from '../../../shared/i18n';
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '../../../shared/ui/table';
import { ResourceFilterDropdown, ResourceSearchField } from '../../../shared/ui/resource-list-controls';
import {
  ResourceListPagination,
  resourceListPageCount,
  resourceListTotalCount,
} from '../../../shared/ui/resource-list-pagination';
import { useWorkspace } from '../../../shared/workspaces/context';
import { Search, TriangleAlert } from 'lucide-react';
import { useEffect, useMemo, useRef, useState } from 'react';
import { consoleResourceListLimit } from '../../../shared/console-list';
import {
  createAgent,
  defaultAgentFilters,
  exactAgentIdPattern,
  listAgents,
  retrieveAgent,
  searchAgentsByName,
} from '../api';
import {
  AgentsEmptyState,
  AgentsListState,
  ConfirmAgentsArchiveDialog,
  CreateResourceDialog,
  EmptyState,
  ManagedErrorAlert,
  ManagedRetryErrorAlert,
  ManagedWarningAlert,
  useScopedLastSuccessfulPage,
} from '../components/common';
import {
  createdFilterLabel,
  createdFilterOptionsFor,
  managedColumnLabel,
  resourceCreateLabel,
  resourceSearchPlaceholder,
  resourceTitle,
  statusFilterLabel,
  statusFilterOptionsFor,
} from '../labels';
import {
  type AgentApiResponse,
  type AgentCreatedFilter,
  type AgentFilterMenu,
  type AgentLoadMode,
  type AgentStatusFilter,
  type CreateAgentInput,
  type PageCursor,
  type ResourceConfig,
} from '../types';
import { lazyRoute } from '../../../app/lazy-route';
import { errorMessage, navigateToInternalHref } from '../utils';
import { agentCreateHref } from './creation-route';
import { AgentListTable } from './AgentListTable';
import { AgentListHeader } from './AgentListHeader';
import { AgentListOverlays } from './AgentListOverlays';
import {
  keepScopedPreviousData,
  MANAGED_LIST_STALE_TIME_MS,
  managedAgentsListScopePrefix,
  managedAgentsLookupQueryKey,
  syncArchivedAgentDetailCache,
} from '../query-keys';
import { agentMatchesClientFilters, emptyAgents, rowFromAgent } from './model';
import { archiveAgentBatch } from './archive';

type AgentsQueryResult = {
  data: AgentApiResponse[];
  next_page?: PageCursor;
  truncated: boolean;
  total_count?: number | null;
};

async function fetchAgentsPage(
  workspaceId: string,
  mode: AgentLoadMode,
  normalizedSearch: string,
  cursor: PageCursor,
  filters: { created: AgentCreatedFilter; status: AgentStatusFilter },
): Promise<AgentsQueryResult> {
  if (mode === 'retrieve') {
    try {
      const agent = await retrieveAgent(normalizedSearch, workspaceId);
      return { data: [agent], next_page: null, truncated: false, total_count: 1 };
    } catch (error: unknown) {
      if ((error as ApiError)?.status === 404) {
        return { data: [], next_page: null, truncated: false, total_count: 0 };
      }
      throw error;
    }
  }
  if (mode === 'search') {
    const page = await searchAgentsByName(workspaceId, normalizedSearch, filters);
    return { ...page, data: page.data ?? [], truncated: Boolean(page.truncated) };
  }
  const page = await listAgents(workspaceId, cursor, filters, consoleResourceListLimit);
  return { ...page, data: page.data ?? [], truncated: false };
}

const LazyAgentCreatePage = lazyRoute(
  () => import('./AgentCreatePage'),
  (m) => m.AgentCreatePage,
);

export {
  agentDetailCreatedRange,
  agentDetailStatusValues,
  agentModelName,
  compactAgentId,
  relativeTime,
} from './model';
export { BUILT_IN_AGENT_TOOLSETS } from './tools/model';

function agentListPager(
  mode: AgentLoadMode,
  historyLength: number,
  localPage: number,
  listTotalCount: number | null,
  loadedCount: number,
) {
  return {
    currentPage: mode === 'search' ? localPage + 1 : historyLength + 1,
    totalPages: resourceListPageCount(mode === 'list' ? listTotalCount : loadedCount, consoleResourceListLimit),
  };
}

async function fetchRefilledAgentsPage(
  workspaceId: string,
  initialCursor: PageCursor,
  initialHistory: PageCursor[],
  filters: { created: AgentCreatedFilter; status: AgentStatusFilter },
) {
  let cursor = initialCursor;
  let history = initialHistory;
  let page = await listAgents(workspaceId, cursor, filters, consoleResourceListLimit);
  if ((page.data ?? []).length === 0 && history.length > 0) {
    cursor = history[history.length - 1];
    history = history.slice(0, -1);
    page = await listAgents(workspaceId, cursor, filters, consoleResourceListLimit);
  }
  return { cursor, history, page };
}

function invalidateOtherAgentQueries(
  queryClient: ReturnType<typeof useQueryClient>,
  orgKey: string,
  workspaceId: string,
  scopePrefix: readonly unknown[],
  keepKey?: readonly unknown[],
) {
  const keepSerialized = keepKey ? JSON.stringify(keepKey) : null;
  void queryClient.invalidateQueries({
    queryKey: scopePrefix,
    predicate: keepSerialized ? (query) => JSON.stringify(query.queryKey) !== keepSerialized : undefined,
    refetchType: 'none',
  });
  void queryClient.invalidateQueries({
    queryKey: managedAgentsLookupQueryKey(orgKey, workspaceId),
    refetchType: 'none',
  });
}

async function syncArchivedAgentsDetailCaches(
  queryClient: ReturnType<typeof useQueryClient>,
  orgKey: string,
  workspaceId: string,
  archivedIds: string[],
  archivedAgents: AgentApiResponse[],
) {
  const archivedById = new Map(archivedAgents.map((agent) => [agent.id, agent]));
  const fallbackArchivedAt = new Date().toISOString();
  await Promise.all(
    archivedIds.map((agentId) => {
      const archived = archivedById.get(agentId);
      return syncArchivedAgentDetailCache(
        queryClient,
        orgKey,
        workspaceId,
        agentId,
        archived?.archived_at ?? fallbackArchivedAt,
        archived,
      );
    }),
  );
}

function selectAgentsQueryView(
  agentsQuery: {
    data?: AgentsQueryResult;
    isPending: boolean;
    isPlaceholderData: boolean;
    isError: boolean;
    error: unknown;
  },
  mode: AgentLoadMode,
  lastSuccessfulPage: {
    data: AgentsQueryResult;
    pageNumber: number;
    cursor: PageCursor;
    history: PageCursor[];
  } | null,
  currentPage: { pageNumber: number; cursor: PageCursor; history: PageCursor[] },
) {
  const effectiveData = agentsQuery.data ?? lastSuccessfulPage?.data;
  const usingFallbackPage = !agentsQuery.data && Boolean(lastSuccessfulPage);
  const showingPreviousPage = (!agentsQuery.data || agentsQuery.isPlaceholderData) && Boolean(lastSuccessfulPage);
  const remoteAgents = effectiveData ? effectiveData.data : null;
  const hasRows = Boolean(remoteAgents?.length);
  return {
    remoteAgents,
    remoteAgentsTruncated: Boolean(effectiveData?.truncated),
    agentNextPage: effectiveData?.next_page ?? null,
    agentListTotalCount: resourceListTotalCount(effectiveData?.total_count),
    displayedPageNumber:
      showingPreviousPage && lastSuccessfulPage ? lastSuccessfulPage.pageNumber : currentPage.pageNumber,
    displayedCursor: showingPreviousPage && lastSuccessfulPage ? lastSuccessfulPage.cursor : currentPage.cursor,
    displayedHistory: showingPreviousPage && lastSuccessfulPage ? lastSuccessfulPage.history : currentPage.history,
    usingFallbackPage,
    pagingBusy: mode === 'list' && (agentsQuery.isPending || agentsQuery.isPlaceholderData),
    loadError:
      agentsQuery.isError && !hasRows
        ? { mode: (mode === 'list' ? 'list' : 'search') as 'list' | 'search', message: errorMessage(agentsQuery.error) }
        : null,
    refreshError: agentsQuery.isError && hasRows ? errorMessage(agentsQuery.error) : null,
  };
}

function patchCachedAgentsInScope(
  queryClient: ReturnType<typeof useQueryClient>,
  scopePrefix: readonly unknown[],
  archivedIds: string[],
  archivedAgents: AgentApiResponse[],
) {
  const archivedSet = new Set(archivedIds);
  const archivedById = new Map(archivedAgents.map((agent) => [agent.id, agent]));
  const fallbackArchivedAt = new Date().toISOString();
  queryClient.setQueriesData<AgentsQueryResult>({ queryKey: scopePrefix }, (current) => {
    if (!current) {
      return current;
    }
    return {
      ...current,
      data: current.data.map((agent) => {
        if (!archivedSet.has(agent.id)) {
          return agent;
        }
        const updated = archivedById.get(agent.id);
        return {
          ...agent,
          archived_at: updated?.archived_at ?? agent.archived_at ?? fallbackArchivedAt,
          updated_at: updated?.updated_at ?? fallbackArchivedAt,
        };
      }),
    };
  });
}

function resolveAgentsBannerErrors(
  isAgentsPage: boolean,
  archiveError: string | null,
  refillError: { queryKey: string; message: string } | null,
  displayedQueryKeySerialized: string,
  refreshError: string | null,
) {
  const scopedRefillError = refillError?.queryKey === displayedQueryKeySerialized ? refillError.message : null;
  const retryableError = isAgentsPage ? (scopedRefillError ?? refreshError) : null;
  if (retryableError) {
    return { retryError: archiveError ?? retryableError, plainArchiveError: null };
  }
  return { retryError: null, plainArchiveError: archiveError };
}

function invalidateAgentScopeAndRefetchActive(
  queryClient: ReturnType<typeof useQueryClient>,
  orgKey: string,
  workspaceId: string,
  scopePrefix: readonly unknown[],
  mutatedKey: readonly unknown[],
  activeKey: readonly unknown[],
) {
  if (JSON.stringify(activeKey) === JSON.stringify(mutatedKey)) {
    return;
  }
  const activeInScope =
    scopePrefix.length <= activeKey.length && scopePrefix.every((part, index) => activeKey[index] === part);
  if (!activeInScope) {
    void queryClient.invalidateQueries({ queryKey: scopePrefix, refetchType: 'none' });
    void queryClient.invalidateQueries({
      queryKey: managedAgentsLookupQueryKey(orgKey, workspaceId),
      refetchType: 'none',
    });
    return;
  }
  invalidateOtherAgentQueries(queryClient, orgKey, workspaceId, scopePrefix, activeKey);
  void queryClient.invalidateQueries({
    queryKey: activeKey,
    exact: true,
    refetchType: 'active',
  });
}

function resolveAgentPageState(
  state: { workspaceId: string; requestKey: string; cursor: PageCursor; history: PageCursor[]; localPage: number },
  workspaceId: string,
  requestKey: string,
) {
  if (state.workspaceId === workspaceId && state.requestKey === requestKey) {
    return state;
  }
  return { workspaceId, requestKey, cursor: null as PageCursor, history: [] as PageCursor[], localPage: 0 };
}

export function AgentsResourcePage({
  config,
  routeWorkspaceId,
}: {
  config: ResourceConfig;
  routeWorkspaceId?: string;
}) {
  const { msg } = useI18n();
  const queryClient = useQueryClient();
  const { activeWorkspaceId, orgUuid } = useWorkspace();
  const workspaceId = routeWorkspaceId || activeWorkspaceId;
  const orgKey = orgUuid ?? '';
  const [quickViewAgentId, setQuickViewAgentId] = useState<string | null>(null);
  const [sessionAgent, setSessionAgent] = useState<AgentApiResponse | null>(null);
  const [search, setSearch] = useState('');
  const [debouncedSearch, setDebouncedSearch] = useState('');
  const [createdFilter, setCreatedFilter] = useState<AgentCreatedFilter>(defaultAgentFilters.created);
  const [statusFilter, setStatusFilter] = useState<AgentStatusFilter>(defaultAgentFilters.status);
  const [openFilterMenu, setOpenFilterMenu] = useState<AgentFilterMenu | null>(null);
  const [createOpen, setCreateOpen] = useState(
    () =>
      config.section === 'agents' &&
      typeof window !== 'undefined' &&
      new URLSearchParams(window.location.search).get('create_agent') === '1',
  );
  const [archiveError, setArchiveError] = useState<string | null>(null);
  const [refillError, setRefillError] = useState<{ queryKey: string; message: string } | null>(null);
  const [archivingIds, setArchivingIds] = useState<Set<string>>(() => new Set());
  const [confirmArchiveAgentIds, setConfirmArchiveAgentIds] = useState<string[] | null>(null);
  const previousWorkspaceIdRef = useRef(workspaceId);
  const listRequestGeneration = useRef(0);
  const [agentPageState, setAgentPageState] = useState<{
    workspaceId: string;
    requestKey: string;
    cursor: PageCursor;
    history: PageCursor[];
    localPage: number;
  }>({
    workspaceId: '',
    requestKey: '',
    cursor: null,
    history: [],
    localPage: 0,
  });
  const isAgentsPage = config.section === 'agents';
  const normalizedSearch = debouncedSearch.trim();
  const agentLoadMode: AgentLoadMode = normalizedSearch
    ? exactAgentIdPattern.test(normalizedSearch)
      ? 'retrieve'
      : 'search'
    : 'list';
  const agentListFilters = useMemo(
    () => ({ created: createdFilter, status: statusFilter }),
    [createdFilter, statusFilter],
  );
  const agentRequestKey = `${workspaceId}:${agentLoadMode}:${normalizedSearch}:${createdFilter}:${statusFilter}`;
  const resolvedPageState = resolveAgentPageState(agentPageState, workspaceId, agentRequestKey);
  const agentPageCursor = resolvedPageState.cursor;
  const agentPageHistory = resolvedPageState.history;
  const agentLocalPage = resolvedPageState.localPage;
  const activeCursor = agentLoadMode === 'list' ? agentPageCursor : null;
  const agentsScopeKey = useMemo(
    () => [
      ...managedAgentsListScopePrefix(orgKey, workspaceId),
      agentLoadMode,
      normalizedSearch,
      createdFilter,
      statusFilter,
    ],
    [orgKey, workspaceId, agentLoadMode, normalizedSearch, createdFilter, statusFilter],
  );
  const agentsQueryKey = useMemo(() => [...agentsScopeKey, activeCursor] as const, [agentsScopeKey, activeCursor]);
  const activeAgentsQueryKeyRef = useRef(agentsQueryKey);
  activeAgentsQueryKeyRef.current = agentsQueryKey;
  const agentsQuery = useQuery({
    queryKey: agentsQueryKey,
    queryFn: () => fetchAgentsPage(workspaceId, agentLoadMode, normalizedSearch, activeCursor, agentListFilters),
    enabled: isAgentsPage,
    staleTime: MANAGED_LIST_STALE_TIME_MS,
    retry: false,
    placeholderData: keepScopedPreviousData(agentsScopeKey),
  });
  const agentsFilterScopeKey = JSON.stringify(agentsScopeKey);
  const currentAgentPageNumber = agentLoadMode === 'search' ? agentLocalPage + 1 : agentPageHistory.length + 1;
  const currentAgentPage = { pageNumber: currentAgentPageNumber, cursor: activeCursor, history: agentPageHistory };
  const lastSuccessfulPage = useScopedLastSuccessfulPage(
    agentsFilterScopeKey,
    agentsQuery.data,
    agentsQuery.isPlaceholderData,
    currentAgentPage,
  );
  const {
    remoteAgents,
    remoteAgentsTruncated,
    agentNextPage,
    agentListTotalCount,
    displayedPageNumber,
    displayedCursor,
    displayedHistory,
    usingFallbackPage,
    pagingBusy,
    loadError,
    refreshError,
  } = selectAgentsQueryView(agentsQuery, agentLoadMode, lastSuccessfulPage, currentAgentPage);
  const displayedAgentsQueryKey = useMemo(
    () => [...agentsScopeKey, displayedCursor] as const,
    [agentsScopeKey, displayedCursor],
  );
  const displayedAgentsQueryKeySerialized = JSON.stringify(displayedAgentsQueryKey);
  const agentsFromApi = remoteAgents ?? emptyAgents;
  const agentRowsFromApi = useMemo(() => agentsFromApi.map(rowFromAgent), [agentsFromApi]);
  const rows = isAgentsPage ? agentRowsFromApi : (config.rows ?? []);
  const filteredRows = rows.filter((row) =>
    Object.values(row)
      .map((value) => (typeof value === 'string' ? value : ''))
      .join(' ')
      .toLowerCase()
      .includes(search.toLowerCase()),
  );
  const visibleRows = rows.length ? filteredRows : [];
  const visibleAgents = useMemo(
    () => agentsFromApi.filter((agent) => agentMatchesClientFilters(agent, agentListFilters, agentLoadMode !== 'list')),
    [agentListFilters, agentLoadMode, agentsFromApi],
  );
  const displayedAgents =
    agentLoadMode === 'search'
      ? visibleAgents.slice(agentLocalPage * consoleResourceListLimit, (agentLocalPage + 1) * consoleResourceListLimit)
      : visibleAgents;
  const title = resourceTitle(config, msg);
  const createLabel = resourceCreateLabel(config, msg);
  const searchPlaceholder = resourceSearchPlaceholder(config, msg);
  const createdOptions = createdFilterOptionsFor(msg);
  const statusOptions = statusFilterOptionsFor(msg);
  const hasActiveAgentFilters = Boolean(search.trim()) || createdFilter !== 'all' || statusFilter !== 'active';
  const searchResultsTruncated = agentLoadMode === 'search' && remoteAgentsTruncated;
  const hasPreviousAgentsPage = agentLoadMode === 'search' ? agentLocalPage > 0 : Boolean(displayedHistory.length);
  const hasNextAgentsPage =
    agentLoadMode === 'search'
      ? (agentLocalPage + 1) * consoleResourceListLimit < visibleAgents.length
      : Boolean(agentNextPage);

  useEffect(() => {
    listRequestGeneration.current += 1;
    if (previousWorkspaceIdRef.current === workspaceId) {
      return;
    }
    previousWorkspaceIdRef.current = workspaceId;
    setOpenFilterMenu(null);
    setConfirmArchiveAgentIds(null);
    setQuickViewAgentId(null);
    setSessionAgent(null);
    setArchiveError(null);
    setRefillError(null);
    setArchivingIds(new Set());
  }, [workspaceId]);

  useEffect(() => {
    if (!createOpen || typeof window === 'undefined') {
      return;
    }
    const url = new URL(window.location.href);
    if (url.searchParams.get('create_agent') !== '1') {
      return;
    }
    url.searchParams.delete('create_agent');
    window.history.replaceState(window.history.state, '', `${url.pathname}${url.search}${url.hash}`);
  }, [createOpen]);

  useEffect(() => {
    const timer = window.setTimeout(() => setDebouncedSearch(search), 300);
    return () => window.clearTimeout(timer);
  }, [search]);

  const resetAgentsPage = () => {
    listRequestGeneration.current += 1;
    setAgentPageState({
      workspaceId,
      requestKey: agentRequestKey,
      cursor: null,
      history: [],
      localPage: 0,
    });
    setArchiveError(null);
    setRefillError(null);
  };

  const retryAgentsLoad = () => {
    setRefillError(null);
    void agentsQuery.refetch();
  };

  const resetAgentFilters = () => {
    listRequestGeneration.current += 1;
    setSearch('');
    setDebouncedSearch('');
    setCreatedFilter(defaultAgentFilters.created);
    setStatusFilter(defaultAgentFilters.status);
    setOpenFilterMenu(null);
    setArchiveError(null);
    setRefillError(null);
    setAgentPageState({
      workspaceId,
      requestKey: '',
      cursor: null,
      history: [],
      localPage: 0,
    });
  };

  const handleSearchChange = (value: string) => {
    listRequestGeneration.current += 1;
    setSearch(value);
    setArchiveError(null);
    setRefillError(null);
    setAgentPageState({
      workspaceId,
      requestKey: '',
      cursor: null,
      history: [],
      localPage: 0,
    });
  };

  const handleCreatedFilterChange = (value: AgentCreatedFilter) => {
    setCreatedFilter(value);
    setOpenFilterMenu(null);
    resetAgentsPage();
  };

  const handleStatusFilterChange = (value: AgentStatusFilter) => {
    setStatusFilter(value);
    setOpenFilterMenu(null);
    resetAgentsPage();
  };

  const handleCreateAgent = async (input: CreateAgentInput) => {
    const created = await createAgent(input, workspaceId);
    void queryClient.invalidateQueries({
      queryKey: managedAgentsListScopePrefix(orgKey, workspaceId),
      refetchType: 'none',
    });
    void queryClient.invalidateQueries({
      queryKey: managedAgentsLookupQueryKey(orgKey, workspaceId),
      refetchType: 'none',
    });
    return created;
  };

  const goToNextAgentsPage = () => {
    if (agentLoadMode === 'search') {
      if (!hasNextAgentsPage) {
        return;
      }
      setAgentPageState({
        workspaceId,
        requestKey: agentRequestKey,
        cursor: null,
        history: [],
        localPage: agentLocalPage + 1,
      });
      setArchiveError(null);
      return;
    }
    if (pagingBusy || usingFallbackPage || !agentNextPage) {
      return;
    }
    listRequestGeneration.current += 1;
    setAgentPageState({
      workspaceId,
      requestKey: agentRequestKey,
      cursor: agentNextPage,
      history: [...agentPageHistory, agentPageCursor],
      localPage: 0,
    });
    setArchiveError(null);
    setRefillError(null);
  };

  const goToPreviousAgentsPage = () => {
    if (agentLoadMode === 'search') {
      if (agentLocalPage <= 0) {
        return;
      }
      setAgentPageState({
        workspaceId,
        requestKey: agentRequestKey,
        cursor: null,
        history: [],
        localPage: agentLocalPage - 1,
      });
      setArchiveError(null);
      setRefillError(null);
      return;
    }
    if (pagingBusy || !displayedHistory.length) {
      return;
    }
    listRequestGeneration.current += 1;
    setAgentPageState({
      workspaceId,
      requestKey: agentRequestKey,
      cursor: displayedHistory[displayedHistory.length - 1],
      history: displayedHistory.slice(0, -1),
      localPage: 0,
    });
    setArchiveError(null);
    setRefillError(null);
  };

  const removeArchivedAgents = (ids: string[]) => {
    const archived = new Set(ids);
    const archivedAt = new Date().toISOString();
    queryClient.setQueryData<AgentsQueryResult>(displayedAgentsQueryKey, (current) =>
      current
        ? {
            ...current,
            data:
              statusFilter === 'all'
                ? current.data.map((agent) =>
                    archived.has(agent.id)
                      ? { ...agent, archived_at: agent.archived_at ?? archivedAt, updated_at: archivedAt }
                      : agent,
                  )
                : current.data.filter((agent) => !archived.has(agent.id)),
          }
        : current,
    );
    if (usingFallbackPage) {
      setAgentPageState({
        workspaceId,
        requestKey: agentRequestKey,
        cursor: displayedCursor,
        history: displayedHistory,
        localPage: 0,
      });
    }
  };

  const handleArchiveAgents = async (agentIds: string[]) => {
    const ids = [...new Set(agentIds)].filter(Boolean);
    if (!ids.length) {
      return;
    }

    setArchiveError(null);
    setRefillError(null);
    setArchivingIds((current) => new Set([...current, ...ids]));
    const scopePrefix = managedAgentsListScopePrefix(orgKey, workspaceId);
    const mutationGeneration = ++listRequestGeneration.current;
    try {
      const { archivedIds, archivedAgents, error: archiveFailure } = await archiveAgentBatch(ids, workspaceId);
      setArchiveError(archiveFailure);
      if (!archivedIds.length) {
        return;
      }
      await syncArchivedAgentsDetailCaches(queryClient, orgKey, workspaceId, archivedIds, archivedAgents);
      await queryClient.cancelQueries({ queryKey: scopePrefix });
      patchCachedAgentsInScope(queryClient, scopePrefix, archivedIds, archivedAgents);
      if (mutationGeneration !== listRequestGeneration.current) {
        invalidateAgentScopeAndRefetchActive(
          queryClient,
          orgKey,
          workspaceId,
          scopePrefix,
          displayedAgentsQueryKey,
          activeAgentsQueryKeyRef.current,
        );
        return;
      }
      if (agentLoadMode === 'list' && statusFilter !== 'all') {
        removeArchivedAgents(archivedIds);
        invalidateOtherAgentQueries(queryClient, orgKey, workspaceId, scopePrefix, displayedAgentsQueryKey);
        try {
          const { cursor, history, page } = await fetchRefilledAgentsPage(
            workspaceId,
            displayedCursor,
            displayedHistory,
            agentListFilters,
          );
          if (mutationGeneration !== listRequestGeneration.current) {
            invalidateAgentScopeAndRefetchActive(
              queryClient,
              orgKey,
              workspaceId,
              scopePrefix,
              displayedAgentsQueryKey,
              activeAgentsQueryKeyRef.current,
            );
            return;
          }
          const refilledKey = [...agentsScopeKey, cursor];
          await queryClient.cancelQueries({ queryKey: scopePrefix });
          queryClient.setQueryData<AgentsQueryResult>(refilledKey, {
            ...page,
            data: page.data ?? [],
            truncated: false,
          });
          setAgentPageState({
            workspaceId,
            requestKey: agentRequestKey,
            cursor,
            history,
            localPage: 0,
          });
          invalidateOtherAgentQueries(queryClient, orgKey, workspaceId, scopePrefix, refilledKey);
        } catch (error) {
          if (mutationGeneration !== listRequestGeneration.current) {
            return;
          }
          setRefillError({ queryKey: displayedAgentsQueryKeySerialized, message: errorMessage(error) });
        }
      } else {
        removeArchivedAgents(archivedIds);
        invalidateOtherAgentQueries(queryClient, orgKey, workspaceId, scopePrefix, displayedAgentsQueryKey);
      }
    } finally {
      setArchivingIds((current) => {
        const next = new Set(current);
        ids.forEach((id) => next.delete(id));
        return next;
      });
    }
  };

  const requestArchiveAgents = (agentIds: string[]) => {
    const ids = [...new Set(agentIds)].filter((id) => agentsFromApi.some((agent) => agent.id === id));
    if (!ids.length) {
      return;
    }
    setArchiveError(null);
    setConfirmArchiveAgentIds(ids);
  };

  const confirmArchiveAgentsAction = async () => {
    const ids = confirmArchiveAgentIds ?? [];
    if (!ids.length) {
      return;
    }
    await handleArchiveAgents(ids);
    setConfirmArchiveAgentIds(null);
  };

  if (isAgentsPage && createOpen) {
    return (
      <LazyAgentCreatePage
        workspaceId={workspaceId}
        onCreate={handleCreateAgent}
        onClose={() => setCreateOpen(false)}
      />
    );
  }

  const { retryError, plainArchiveError } = resolveAgentsBannerErrors(
    isAgentsPage,
    archiveError,
    refillError,
    displayedAgentsQueryKeySerialized,
    refreshError,
  );
  return (
    <section className="min-h-[calc(100vh-48px)] text-foreground">
      <AgentListHeader
        title={title}
        createLabel={createLabel}
        onCreate={() => {
          setCreateOpen(true);
          if (isAgentsPage) navigateToInternalHref(agentCreateHref(workspaceId));
        }}
      />

      <div className="mb-7 flex flex-wrap items-center gap-2">
        <ResourceSearchField
          id={`${config.section}-search`}
          value={search}
          placeholder={searchPlaceholder}
          prefix={config.searchPrefix}
          onChange={handleSearchChange}
        />
        <ResourceFilterDropdown
          label={msg('managedAgents.filters.created', 'Created')}
          valueLabel={createdFilterLabel(createdFilter, msg)}
          options={createdOptions}
          value={createdFilter}
          menu="created"
          open={openFilterMenu === 'created'}
          menuWidthClass="w-[380px]"
          onOpenChange={setOpenFilterMenu}
          onSelect={handleCreatedFilterChange}
        />
        <ResourceFilterDropdown
          label={msg('managedAgents.filters.status', 'Status')}
          valueLabel={statusFilterLabel(statusFilter, msg)}
          options={statusOptions}
          value={statusFilter}
          menu="status"
          open={openFilterMenu === 'status'}
          menuWidthClass="w-[230px]"
          onOpenChange={setOpenFilterMenu}
          onSelect={handleStatusFilterChange}
        />
      </div>

      <div className="overflow-visible">
        <ManagedRetryErrorAlert
          error={retryError}
          retryLabel={msg('common.retry', 'Retry')}
          onRetry={retryAgentsLoad}
        />
        {plainArchiveError ? <ManagedErrorAlert className="mb-3">{plainArchiveError}</ManagedErrorAlert> : null}
        {searchResultsTruncated && visibleAgents.length ? (
          <ManagedWarningAlert className="mb-3">
            {msg(
              'managedAgents.agents.searchTruncated',
              "Couldn't search every agent. Narrow the search or paste an exact ID.",
            )}
          </ManagedWarningAlert>
        ) : null}

        {loadError && isAgentsPage ? (
          <AgentsListState
            icon={loadError.mode === 'list' ? TriangleAlert : Search}
            title={
              loadError.mode === 'list'
                ? msg('managedAgents.agents.loadFailed', 'Could not load agents')
                : msg('managedAgents.agents.searchFailed', 'Search failed')
            }
            body={loadError.message}
            actionLabel={msg('common.retry', 'Retry')}
            onAction={retryAgentsLoad}
          />
        ) : (
          <AgentsResourceBody
            isAgentsPage={isAgentsPage}
            config={config}
            workspaceId={workspaceId}
            remoteAgents={remoteAgents}
            displayedAgents={displayedAgents}
            visibleAgents={visibleAgents}
            visibleRows={visibleRows}
            archivingIds={archivingIds}
            quickViewAgentId={quickViewAgentId}
            hasActiveAgentFilters={hasActiveAgentFilters}
            searchResultsTruncated={searchResultsTruncated}
            onQuickView={setQuickViewAgentId}
            onStartSession={setSessionAgent}
            onArchive={requestArchiveAgents}
            onResetFilters={resetAgentFilters}
            onCreateAgent={() => {
              setCreateOpen(true);
              navigateToInternalHref(agentCreateHref(workspaceId));
            }}
            msg={msg}
          />
        )}
      </div>

      {shouldShowAgentsPagination(isAgentsPage, hasPreviousAgentsPage, hasNextAgentsPage) ? (
        <ResourceListPagination
          {...agentListPager(
            agentLoadMode,
            agentPageHistory.length,
            agentLocalPage,
            agentListTotalCount,
            visibleAgents.length,
          )}
          currentPage={displayedPageNumber}
          canPrevious={hasPreviousAgentsPage && !pagingBusy}
          canNext={hasNextAgentsPage && !pagingBusy && !usingFallbackPage}
          onPrevious={goToPreviousAgentsPage}
          onNext={goToNextAgentsPage}
        />
      ) : null}

      {createOpen && createLabel ? (
        <CreateResourceDialog title={createLabel} onClose={() => setCreateOpen(false)} />
      ) : null}

      {isAgentsPage ? (
        <AgentListOverlays
          key={workspaceId}
          workspaceId={workspaceId}
          orgUuid={orgUuid}
          agents={displayedAgents}
          quickViewAgentId={quickViewAgentId}
          sessionAgent={sessionAgent}
          onSelect={setQuickViewAgentId}
          onStartSession={setSessionAgent}
        />
      ) : null}

      {isAgentsPage && confirmArchiveAgentIds?.length ? (
        <ConfirmAgentsArchiveDialog
          count={confirmArchiveAgentIds.length}
          busy={confirmArchiveAgentIds.some((id) => archivingIds.has(id))}
          onCancel={() => setConfirmArchiveAgentIds(null)}
          onConfirm={() => void confirmArchiveAgentsAction()}
        />
      ) : null}
    </section>
  );
}

function shouldShowAgentsPagination(isAgentsPage: boolean, hasPrevious: boolean, hasNext: boolean) {
  return !isAgentsPage || hasPrevious || hasNext;
}

function AgentsResourceBody({
  isAgentsPage,
  config,
  workspaceId,
  remoteAgents,
  displayedAgents,
  visibleAgents,
  visibleRows,
  archivingIds,
  quickViewAgentId,
  hasActiveAgentFilters,
  searchResultsTruncated,
  onQuickView,
  onStartSession,
  onArchive,
  onResetFilters,
  onCreateAgent,
  msg,
}: {
  isAgentsPage: boolean;
  config: ResourceConfig;
  workspaceId: string;
  remoteAgents: AgentApiResponse[] | null;
  displayedAgents: AgentApiResponse[];
  visibleAgents: AgentApiResponse[];
  visibleRows: NonNullable<ResourceConfig['rows']>;
  archivingIds: Set<string>;
  quickViewAgentId: string | null;
  hasActiveAgentFilters: boolean;
  searchResultsTruncated: boolean;
  onQuickView: (agentId: string) => void;
  onStartSession: (agent: AgentApiResponse) => void;
  onArchive: (agentIds: string[]) => void;
  onResetFilters: () => void;
  onCreateAgent: () => void;
  msg: ReturnType<typeof useI18n>['msg'];
}) {
  if (isAgentsPage) {
    return (
      <>
        {remoteAgents === null || displayedAgents.length > 0 ? (
          <AgentListTable
            agents={displayedAgents}
            loading={remoteAgents === null}
            workspaceId={workspaceId}
            archivingIds={archivingIds}
            quickViewAgentId={quickViewAgentId}
            onQuickView={onQuickView}
            onStartSession={onStartSession}
            onArchive={onArchive}
          />
        ) : null}
        {remoteAgents !== null && !visibleAgents.length ? (
          <AgentsEmptyState
            trueEmpty={!hasActiveAgentFilters}
            truncated={searchResultsTruncated}
            onReset={onResetFilters}
            onCreate={onCreateAgent}
          />
        ) : null}
      </>
    );
  }

  return (
    <>
      <Table className="table-fixed border-collapse text-left">
        <TableHeader>
          <TableRow className="border-border text-muted-foreground hover:bg-transparent">
            {config.columns.map((column) => (
              <TableHead key={column || 'select'} className="px-3 text-muted-foreground">
                {column ? (
                  managedColumnLabel(column, msg)
                ) : (
                  <span className="block size-4 rounded border-[0.5px] border-border" aria-hidden />
                )}
              </TableHead>
            ))}
          </TableRow>
        </TableHeader>
        <TableBody>
          {visibleRows.map((row, index) => (
            <TableRow key={`${config.section}-${index}`} className="border-border text-foreground">
              {config.columns.map((column) => (
                <TableCell key={column || 'select'} className="h-11 truncate px-3">
                  {column ? (
                    row[column]
                  ) : (
                    <span className="block size-4 rounded border-[0.5px] border-border" aria-hidden />
                  )}
                </TableCell>
              ))}
            </TableRow>
          ))}
        </TableBody>
      </Table>
      {!visibleRows.length && <EmptyState config={config} />}
    </>
  );
}
