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
  ManagedWarningAlert,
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
import { agentMatchesClientFilters, emptyAgents, rowFromAgent } from './model';
import { archiveAgentBatch } from './archive';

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

function scopedAgentTotalCount(
  state: { workspaceId: string; requestKey: string; totalCount: number | null },
  workspaceId: string,
  requestKey: string,
) {
  if (state.workspaceId !== workspaceId || state.requestKey !== requestKey) {
    return null;
  }
  return state.totalCount;
}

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

export function AgentsResourcePage({
  config,
  routeWorkspaceId,
}: {
  config: ResourceConfig;
  routeWorkspaceId?: string;
}) {
  const { msg } = useI18n();
  const { activeWorkspaceId, orgUuid } = useWorkspace();
  const workspaceId = routeWorkspaceId || activeWorkspaceId;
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
  const [remoteAgentsState, setRemoteAgentsState] = useState<{
    workspaceId: string;
    requestKey: string;
    mode: AgentLoadMode;
    data: AgentApiResponse[] | null;
    truncated: boolean;
  }>({
    workspaceId: '',
    requestKey: '',
    mode: 'list',
    data: null,
    truncated: false,
  });
  const [loadError, setLoadError] = useState<{ mode: 'list' | 'search'; message: string } | null>(null);
  const [refreshKey, setRefreshKey] = useState(0);
  const [archiveError, setArchiveError] = useState<string | null>(null);
  const [archivingIds, setArchivingIds] = useState<Set<string>>(() => new Set());
  const [confirmArchiveAgentIds, setConfirmArchiveAgentIds] = useState<string[] | null>(null);
  const previousWorkspaceIdRef = useRef(workspaceId);
  const [agentPageState, setAgentPageState] = useState<{
    workspaceId: string;
    requestKey: string;
    cursor: PageCursor;
    history: PageCursor[];
    nextPage: PageCursor;
    localPage: number;
    totalCount: number | null;
  }>({
    workspaceId: '',
    requestKey: '',
    cursor: null,
    history: [],
    nextPage: null,
    localPage: 0,
    totalCount: null,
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
  const remoteAgents =
    remoteAgentsState.workspaceId === workspaceId && remoteAgentsState.requestKey === agentRequestKey
      ? remoteAgentsState.data
      : null;
  const remoteAgentsTruncated =
    remoteAgentsState.workspaceId === workspaceId && remoteAgentsState.requestKey === agentRequestKey
      ? remoteAgentsState.truncated
      : false;
  const agentPageCursor =
    agentPageState.workspaceId === workspaceId && agentPageState.requestKey === agentRequestKey
      ? agentPageState.cursor
      : null;
  const agentPageHistory =
    agentPageState.workspaceId === workspaceId && agentPageState.requestKey === agentRequestKey
      ? agentPageState.history
      : [];
  const agentNextPage =
    agentPageState.workspaceId === workspaceId && agentPageState.requestKey === agentRequestKey
      ? agentPageState.nextPage
      : null;
  const agentLocalPage =
    agentPageState.workspaceId === workspaceId && agentPageState.requestKey === agentRequestKey
      ? agentPageState.localPage
      : 0;
  const agentListTotalCount = scopedAgentTotalCount(agentPageState, workspaceId, agentRequestKey);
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
  const hasPreviousAgentsPage = agentLoadMode === 'search' ? agentLocalPage > 0 : Boolean(agentPageHistory.length);
  const hasNextAgentsPage =
    agentLoadMode === 'search'
      ? (agentLocalPage + 1) * consoleResourceListLimit < visibleAgents.length
      : Boolean(agentNextPage);

  useEffect(() => {
    if (previousWorkspaceIdRef.current === workspaceId) {
      return;
    }
    previousWorkspaceIdRef.current = workspaceId;
    setRemoteAgentsState({ workspaceId, requestKey: '', mode: 'list', data: null, truncated: false });
    setOpenFilterMenu(null);
    setConfirmArchiveAgentIds(null);
    setQuickViewAgentId(null);
    setSessionAgent(null);
    setArchiveError(null);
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

  useEffect(() => {
    if (!isAgentsPage) {
      return;
    }

    let active = true;
    const requestWorkspaceId = workspaceId;
    const pageCursor = agentLoadMode === 'list' ? agentPageCursor : null;
    const requestKey = agentRequestKey;
    setRemoteAgentsState({
      workspaceId: requestWorkspaceId,
      requestKey,
      mode: agentLoadMode,
      data: null,
      truncated: false,
    });
    const request =
      agentLoadMode === 'retrieve'
        ? retrieveAgent(normalizedSearch, requestWorkspaceId)
            .then((agent) => ({ data: [agent], next_page: null, truncated: false, total_count: 1 }))
            .catch((error: unknown) => {
              const apiError = error as ApiError;
              if (apiError?.status === 404) {
                return { data: [], next_page: null, truncated: false, total_count: 0 };
              }
              throw error;
            })
        : agentLoadMode === 'search'
          ? searchAgentsByName(requestWorkspaceId, normalizedSearch, agentListFilters)
          : listAgents(requestWorkspaceId, pageCursor, agentListFilters, consoleResourceListLimit).then((page) => ({
              ...page,
              truncated: false,
            }));

    request
      .then((page) => {
        if (active) {
          setLoadError(null);
          setArchiveError(null);
          setRemoteAgentsState({
            workspaceId: requestWorkspaceId,
            requestKey,
            mode: agentLoadMode,
            data: page.data ?? [],
            truncated: Boolean(page.truncated),
          });
          setAgentPageState((current) => ({
            workspaceId: requestWorkspaceId,
            requestKey,
            cursor: pageCursor,
            history:
              current.workspaceId === requestWorkspaceId && current.requestKey === requestKey ? current.history : [],
            nextPage: page.next_page ?? null,
            localPage:
              current.workspaceId === requestWorkspaceId && current.requestKey === requestKey ? current.localPage : 0,
            totalCount: resourceListTotalCount(page.total_count),
          }));
        }
      })
      .catch((error: unknown) => {
        if (active) {
          setLoadError({ mode: agentLoadMode === 'list' ? 'list' : 'search', message: errorMessage(error) });
          setRemoteAgentsState({
            workspaceId: requestWorkspaceId,
            requestKey,
            mode: agentLoadMode,
            data: [],
            truncated: false,
          });
          setAgentPageState((current) => ({
            workspaceId: requestWorkspaceId,
            requestKey,
            cursor: pageCursor,
            history:
              current.workspaceId === requestWorkspaceId && current.requestKey === requestKey ? current.history : [],
            nextPage: null,
            localPage: 0,
            totalCount: null,
          }));
        }
      });

    return () => {
      active = false;
    };
  }, [
    agentListFilters,
    agentLoadMode,
    agentPageCursor,
    agentRequestKey,
    isAgentsPage,
    normalizedSearch,
    refreshKey,
    workspaceId,
  ]);

  const resetAgentsPage = () => {
    setAgentPageState({
      workspaceId,
      requestKey: agentRequestKey,
      cursor: null,
      history: [],
      nextPage: null,
      localPage: 0,
      totalCount: null,
    });
    setArchiveError(null);
  };

  const retryAgentsLoad = () => {
    setLoadError(null);
    setRemoteAgentsState({
      workspaceId,
      requestKey: agentRequestKey,
      mode: agentLoadMode,
      data: null,
      truncated: false,
    });
    setRefreshKey((value) => value + 1);
  };

  const resetAgentFilters = () => {
    setSearch('');
    setDebouncedSearch('');
    setCreatedFilter(defaultAgentFilters.created);
    setStatusFilter(defaultAgentFilters.status);
    setOpenFilterMenu(null);
    setArchiveError(null);
    setAgentPageState({
      workspaceId,
      requestKey: '',
      cursor: null,
      history: [],
      nextPage: null,
      localPage: 0,
      totalCount: null,
    });
  };

  const handleSearchChange = (value: string) => {
    setSearch(value);
    setArchiveError(null);
    setAgentPageState({
      workspaceId,
      requestKey: '',
      cursor: null,
      history: [],
      nextPage: null,
      localPage: 0,
      totalCount: null,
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
    return createAgent(input, workspaceId);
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
        nextPage: agentNextPage,
        localPage: agentLocalPage + 1,
        totalCount: agentListTotalCount,
      });
      setArchiveError(null);
      return;
    }
    if (!agentNextPage) {
      return;
    }
    setAgentPageState({
      workspaceId,
      requestKey: agentRequestKey,
      cursor: agentNextPage,
      history: [...agentPageHistory, agentPageCursor],
      nextPage: null,
      localPage: 0,
      totalCount: agentListTotalCount,
    });
    setArchiveError(null);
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
        nextPage: agentNextPage,
        localPage: agentLocalPage - 1,
        totalCount: agentListTotalCount,
      });
      setArchiveError(null);
      return;
    }
    if (!agentPageHistory.length) {
      return;
    }
    setAgentPageState({
      workspaceId,
      requestKey: agentRequestKey,
      cursor: agentPageHistory[agentPageHistory.length - 1],
      history: agentPageHistory.slice(0, -1),
      nextPage: null,
      localPage: 0,
      totalCount: agentListTotalCount,
    });
    setArchiveError(null);
  };

  const removeArchivedAgents = (ids: string[]) => {
    const archived = new Set(ids);
    const archivedAt = new Date().toISOString();
    setRemoteAgentsState((current) =>
      current.workspaceId === workspaceId && current.data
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
  };

  const handleArchiveAgents = async (agentIds: string[]) => {
    const ids = [...new Set(agentIds)].filter(Boolean);
    if (!ids.length) {
      return;
    }

    setArchiveError(null);
    setArchivingIds((current) => new Set([...current, ...ids]));
    try {
      const { archivedIds, error: archiveFailure } = await archiveAgentBatch(ids, workspaceId);
      setArchiveError(archiveFailure);
      if (!archivedIds.length) {
        return;
      }
      if (agentLoadMode === 'list' && statusFilter !== 'all') {
        try {
          let cursor = agentPageCursor;
          let history = agentPageHistory;
          let page = await listAgents(workspaceId, cursor, agentListFilters, consoleResourceListLimit);
          if ((page.data ?? []).length === 0 && history.length > 0) {
            cursor = history[history.length - 1];
            history = history.slice(0, -1);
            page = await listAgents(workspaceId, cursor, agentListFilters, consoleResourceListLimit);
          }
          setRemoteAgentsState({
            workspaceId,
            requestKey: agentRequestKey,
            mode: 'list',
            data: page.data ?? [],
            truncated: false,
          });
          setAgentPageState((current) =>
            current.workspaceId === workspaceId && current.requestKey === agentRequestKey
              ? {
                  ...current,
                  cursor,
                  history,
                  nextPage: page.next_page ?? null,
                  totalCount: resourceListTotalCount(page.total_count),
                }
              : current,
          );
        } catch (error) {
          removeArchivedAgents(archivedIds);
          setArchiveError(archiveFailure ?? errorMessage(error));
        }
      } else {
        removeArchivedAgents(archivedIds);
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
        {archiveError ? <ManagedErrorAlert className="mb-3">{archiveError}</ManagedErrorAlert> : null}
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
          canPrevious={hasPreviousAgentsPage}
          canNext={hasNextAgentsPage}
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
