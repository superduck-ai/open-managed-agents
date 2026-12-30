import { useI18n } from '../../../shared/i18n';
import { cn } from '../../../shared/lib/utils';
import { Button } from '../../../shared/ui/button';
import {
  CopyIdCell,
  DataTableCell,
  DataTableResourceLink,
  DataTableRow,
  MoreActionsButton,
  dataTableActionsColumnClassName,
  dataTableClassName,
  dataTableHeaderCellClassName,
  dataTableHeaderRowClassName,
} from '../../../shared/ui/data-table-interactions';
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from '../../../shared/ui/dropdown-menu';
import { toast } from '../../../shared/ui/sonner';
import { TableSkeletonRows } from '../../../shared/ui/resource-table';
import { RelativeTimeText } from '../../../shared/ui/resource-time-cell';
import { Table, TableBody, TableHead, TableHeader, TableRow } from '../../../shared/ui/table';
import { ResourceFilterDropdown, ResourceSearchField } from '../../../shared/ui/resource-list-controls';
import {
  ResourceListPagination,
  resourceListPageCount,
  resourceListTotalCount,
} from '../../../shared/ui/resource-list-pagination';
import { ResourcePageHeader } from '../../../shared/ui/resource-page-header';
import { useWorkspace } from '../../../shared/workspaces/context';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { Archive, Bot, Copy, Pencil, Play, Plus, X } from 'lucide-react';
import { lazy, useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { OptionalLazyBoundary } from '../../../shared/ui/optional-lazy-boundary';
import { agentDetailStatusValues } from '../agents/model';
import {
  archiveManagedEntity,
  createManagedEntity,
  deleteManagedEntity,
  listAgents,
  listConsoleSessions,
  listManagedEntities,
  managedEntityListLimit,
  pauseDeployment,
  runDeployment,
  unpauseDeployment,
  updateManagedEntity,
} from '../api';
import {
  AgentSelectionCheckbox,
  ConfirmEntityDialog,
  EmptyState,
  ManagedErrorAlert,
  ManagedRetryErrorAlert,
  useScopedLastSuccessfulPage,
} from '../components/common';
import { AgentFilterSelect } from './async-pickers';
import {
  entityActionLabel,
  entityKindLabel,
  managedColumnLabel,
  managedMessage,
  managedToastMessage,
  resourceCreateLabel,
  resourceDescription,
  resourceSearchPlaceholder,
  resourceTitle,
} from '../labels';
import {
  type AgentDetailCreatedFilter,
  type AgentDetailStatusFilter,
  type AgentStatusFilter,
  type DeploymentApiResponse,
  type ManagedEntityApiResponse,
  type ManagedEntityFormValues,
  type ManagedEntityListFilters,
  type ManagedEntitySection,
  type PageCursor,
  type PageResponse,
  type ResourceConfig,
  type SessionApiResponse,
  type SessionSortBy,
} from '../types';
import {
  agentDetailHref,
  compactEntityId,
  copyText,
  errorMessage,
  handleInternalLinkClick,
  managedEntityDetailHref,
  navigateToInternalHref,
} from '../utils';
import { DeploymentEmptyState } from './deployment-list';
import { SessionListContent } from '../sessions/SessionListContent';
import { SessionListHeader } from '../sessions/SessionListHeader';
import { useSessionIdSearch } from '../sessions/useSessionIdSearch';
import { useSessionListTitleRefresh } from '../sessions/useSessionListTitleRefresh';
import { useManagedEntityCells } from './environment-list';
import { managedEntityErrorMessage } from './environment-model';
import { columnWidth, entityAgentId, entityAgentLabel, entityDisplayName, entityStatusLabel } from './model';
import {
  invalidateScopedSiblingQueries,
  keepScopedPreviousData,
  MANAGED_AGENTS_LOOKUP_STALE_TIME_MS,
  MANAGED_LIST_STALE_TIME_MS,
  managedAgentsLookupQueryKey,
  managedEntitiesFilterScopePrefix,
  managedEntitiesQueryKey,
  managedEntitiesScopePrefix,
  pruneManagedEntityFromCache,
  syncArchivedAgentDetailDeploymentCache,
  syncArchivedAgentDetailSessionCache,
  syncDeletedAgentDetailSessionCache,
} from '../query-keys';

const emptyManagedEntities: ManagedEntityApiResponse[] = [];

const LazySessionQuickView = lazy(() =>
  import('../sessions/SessionQuickView').then((module) => ({ default: module.SessionQuickView })),
);
const LazyManagedEntityDialog = lazy(() =>
  import('./dialogs').then((module) => ({ default: module.ManagedEntityDialog })),
);

type ManagedFilterMenu = 'agent' | 'created' | 'deployment' | 'status';
type DeploymentStatusFilter = NonNullable<ManagedEntityListFilters['status']>;
type ManagedEntityPageState = {
  orgUuid: string;
  workspaceId: string;
  section: ManagedEntitySection;
  cursor: PageCursor;
  history: PageCursor[];
};

function workspaceOrgUuid(orgUuid?: string) {
  return orgUuid || '';
}

function hasNonInitialPage(cursor: PageCursor, historyLength: number) {
  return cursor !== null || historyLength > 0;
}

function clearBusyAction(actionKey: string) {
  return (current: string | null) => (current === actionKey ? null : current);
}

async function refillAfterDroppedRow({
  section,
  orgUuid,
  workspaceId,
  cursor,
  history,
  filters,
}: {
  section: ManagedEntitySection;
  orgUuid: string;
  workspaceId: string;
  cursor: PageCursor;
  history: PageCursor[];
  filters?: ManagedEntityListFilters;
}) {
  let nextCursor = cursor;
  let nextHistory = history;
  let page = await fetchManagedEntityListPage(section, orgUuid, workspaceId, nextCursor, filters);
  while ((page.data ?? []).length === 0 && nextHistory.length > 0) {
    nextCursor = nextHistory[nextHistory.length - 1];
    nextHistory = nextHistory.slice(0, -1);
    page = await fetchManagedEntityListPage(section, orgUuid, workspaceId, nextCursor, filters);
  }
  return { page, cursor: nextCursor, history: nextHistory };
}

function fetchManagedEntityListPage(
  section: ManagedEntitySection,
  orgUuid: string,
  workspaceId: string,
  pageCursor: PageCursor,
  filters?: ManagedEntityListFilters,
  signal?: AbortSignal,
): Promise<PageResponse<ManagedEntityApiResponse>> {
  if (section === 'sessions') {
    return listConsoleSessions(orgUuid, workspaceId, pageCursor, filters, signal);
  }
  return listManagedEntities(section, workspaceId, pageCursor, filters, signal);
}

function defaultGenericStatusFilter(section: ManagedEntitySection): AgentStatusFilter {
  switch (section) {
    case 'environments':
    case 'credential-vaults':
      return 'all';
    case 'sessions':
    case 'deployments':
    case 'memory-stores':
      return 'active';
  }
}

function currentManagedEntityPageState(
  state: ManagedEntityPageState,
  orgUuid: string,
  workspaceId: string,
  section: ManagedEntitySection,
) {
  if (state.orgUuid === orgUuid && state.workspaceId === workspaceId && state.section === section) {
    return state;
  }
  return { cursor: null, history: [] };
}

type EntityListMutationAction = 'archive' | 'delete' | 'edit' | 'pause' | 'unpause';

function deploymentMatchesListFilters(
  deployment: DeploymentApiResponse,
  filters: ManagedEntityListFilters | undefined,
) {
  const filterAgentId = filters?.agentId;
  if (filterAgentId && entityAgentId(deployment) !== filterAgentId) {
    return false;
  }
  if (filters?.status === 'active') {
    return !deployment.archived_at && deployment.status === 'active';
  }
  if (filters?.status === 'paused') {
    return !deployment.archived_at && deployment.status === 'paused';
  }
  return true;
}

function entityMutationDropsListRow(
  action: EntityListMutationAction,
  section: ManagedEntitySection,
  filters: ManagedEntityListFilters | undefined,
  returnedEntity?: ManagedEntityApiResponse | null,
) {
  if (action === 'delete') {
    return true;
  }
  if (section === 'deployments') {
    if (action === 'archive' && filters?.status && filters.status !== 'all') {
      return true;
    }
    return Boolean(returnedEntity && !deploymentMatchesListFilters(returnedEntity as DeploymentApiResponse, filters));
  }
  return action === 'archive' && filters?.includeArchived !== true;
}

function managedFilterValueLabel(
  options: ReadonlyArray<{ value: string; label: string }>,
  value: string,
  fallback: string,
) {
  return options.find((option) => option.value === value)?.label ?? fallback;
}

async function syncAfterInPlaceEntityMutation(
  queryClient: ReturnType<typeof useQueryClient>,
  scopePrefix: readonly unknown[],
  mutatedKey: readonly unknown[],
  isStillShowingTarget: () => boolean,
  getRequestedKey: () => readonly unknown[],
  applyUpdate: () => void,
) {
  await queryClient.cancelQueries({ queryKey: scopePrefix });
  if (isStillShowingTarget()) {
    applyUpdate();
    void invalidateScopedSiblingQueries(queryClient, scopePrefix, mutatedKey, getRequestedKey());
    return;
  }
  void invalidateScopedSiblingQueries(queryClient, scopePrefix);
}

function resolveEntityBannerError(
  section: ManagedEntitySection,
  loadError: string | null,
  refreshError: string | null,
) {
  return section !== 'sessions' ? (loadError ?? refreshError) : refreshError;
}

function selectManagedEntityListState({
  section,
  listQuery,
  lastSuccessfulPage,
  currentPageNumber,
  currentCursor,
  currentHistory,
  refillError,
  msg,
}: {
  section: ManagedEntitySection;
  listQuery: {
    data?: PageResponse<ManagedEntityApiResponse>;
    isPending: boolean;
    isPlaceholderData: boolean;
    isError: boolean;
    error: unknown;
  };
  lastSuccessfulPage: {
    data: PageResponse<ManagedEntityApiResponse>;
    pageNumber: number;
    cursor: PageCursor;
    history: PageCursor[];
  } | null;
  currentPageNumber: number;
  currentCursor: PageCursor;
  currentHistory: PageCursor[];
  refillError: string | null;
  msg: ReturnType<typeof useI18n>['msg'];
}) {
  const effectivePage = listQuery.data ?? lastSuccessfulPage?.data;
  const usingFallbackPage = !listQuery.data && Boolean(lastSuccessfulPage);
  const showingPreviousPage = (!listQuery.data || listQuery.isPlaceholderData) && Boolean(lastSuccessfulPage);
  const rows = effectivePage?.data ?? emptyManagedEntities;
  const queryError = listQuery.isError ? managedEntityErrorMessage(section, listQuery.error, 'list', msg) : null;
  const activeError = refillError ?? queryError;
  return {
    entities: rows,
    entityNextPage: effectivePage?.next_page ?? null,
    entityTotalCount: resourceListTotalCount(effectivePage?.total_count),
    displayedPageNumber: showingPreviousPage && lastSuccessfulPage ? lastSuccessfulPage.pageNumber : currentPageNumber,
    displayedCursor: showingPreviousPage && lastSuccessfulPage ? lastSuccessfulPage.cursor : currentCursor,
    displayedHistory: showingPreviousPage && lastSuccessfulPage ? lastSuccessfulPage.history : currentHistory,
    usingFallbackPage,
    loading: listQuery.isPending && !lastSuccessfulPage,
    suspendTitleRefresh:
      (listQuery.isPending && !lastSuccessfulPage) || usingFallbackPage || listQuery.isPlaceholderData,
    pagingBusy: listQuery.isPending || listQuery.isPlaceholderData,
    loadError: rows.length === 0 ? activeError : null,
    refreshError: rows.length > 0 ? activeError : null,
  };
}

async function syncRelatedAgentDetailCaches(
  queryClient: ReturnType<typeof useQueryClient>,
  section: ManagedEntitySection,
  action: 'archive' | 'delete',
  workspaceId: string,
  entityId: string,
  agentIds?: ReadonlyArray<string | null | undefined>,
) {
  if (section === 'sessions') {
    if (action === 'delete') {
      await syncDeletedAgentDetailSessionCache(queryClient, workspaceId, entityId);
    } else {
      await syncArchivedAgentDetailSessionCache(queryClient, workspaceId);
    }
  } else if (section === 'deployments') {
    await syncArchivedAgentDetailDeploymentCache(queryClient, workspaceId, agentIds);
  }
}

function shouldResetEmptyNonInitialPage(
  listQuery: { isPlaceholderData: boolean; data?: PageResponse<ManagedEntityApiResponse> },
  cursor: PageCursor,
  historyLength: number,
  refillInFlight: boolean,
  refillError: string | null,
) {
  return (
    !refillInFlight &&
    !refillError &&
    !listQuery.isPlaceholderData &&
    Boolean(listQuery.data) &&
    (listQuery.data?.data ?? []).length === 0 &&
    hasNonInitialPage(cursor, historyLength)
  );
}

function agentNameLookupMap(agents?: ReadonlyArray<{ id: string; name?: string | null }>) {
  return new Map((agents ?? []).map((agent) => [agent.id, agent.name || agent.id]));
}

function shouldFetchAgentsLookup(section: ManagedEntitySection) {
  return section === 'deployments' || section === 'sessions';
}

export function ManagedEntitiesPage({ config }: { config: ResourceConfig & { section: ManagedEntitySection } }) {
  const { msg } = useI18n();
  const queryClient = useQueryClient();
  const workspace = useWorkspace();
  const orgUuid = workspaceOrgUuid(workspace.orgUuid);
  const activeWorkspaceId = workspace.activeWorkspaceId;
  const [search, setSearch] = useState('');
  const [previewSession, setPreviewSession] = useState<{ workspaceId: string; session: SessionApiResponse } | null>(
    null,
  );
  const pageRevision = useRef(0);
  const listRequestGeneration = useRef(0);
  const refillInFlightRef = useRef<{
    generation: number;
    queryKey: readonly unknown[];
    serializedKey: string;
  } | null>(null);
  const [refillError, setRefillError] = useState<string | null>(null);
  const [mutationError, setMutationError] = useState<string | null>(null);
  const [dialogState, setDialogState] = useState<{ mode: 'create' | 'edit'; entity?: ManagedEntityApiResponse } | null>(
    null,
  );
  const [confirmState, setConfirmState] = useState<{
    action: 'archive' | 'delete';
    entity: ManagedEntityApiResponse;
  } | null>(null);
  const [busyAction, setBusyAction] = useState<string | null>(null);
  const [selectedEntityIds, setSelectedEntityIds] = useState<Set<string>>(() => new Set());
  const [createdFilter, setCreatedFilter] = useState<AgentDetailCreatedFilter>('all_time');
  const [deploymentAgentFilter, setDeploymentAgentFilter] = useState('');
  const [deploymentStatusFilter, setDeploymentStatusFilter] = useState<DeploymentStatusFilter>('all');
  const [genericStatusFilter, setGenericStatusFilter] = useState<AgentStatusFilter>(
    defaultGenericStatusFilter(config.section),
  );
  const [openFilterMenu, setOpenFilterMenu] = useState<ManagedFilterMenu | null>(null);
  const [sessionAgentFilter, setSessionAgentFilter] = useState('');
  const [sessionDeploymentFilter, setSessionDeploymentFilter] = useState('');
  const [sessionStatusFilter, setSessionStatusFilter] = useState<AgentDetailStatusFilter>('active');
  const [sessionSort, setSessionSort] = useState<SessionSortBy>('updated_at');
  const [entityPageState, setEntityPageState] = useState<ManagedEntityPageState>({
    orgUuid: '',
    workspaceId: '',
    section: config.section,
    cursor: null,
    history: [],
  });
  const currentPage = currentManagedEntityPageState(entityPageState, orgUuid, activeWorkspaceId, config.section);
  const entityPageCursor = currentPage.cursor;
  const entityPageHistory = currentPage.history;
  const title = resourceTitle(config, msg);
  const description = resourceDescription(config, msg);
  const createLabel = resourceCreateLabel(config, msg);
  const createTriggerRef = useRef<HTMLButtonElement>(null);
  const searchPlaceholder = resourceSearchPlaceholder(config, msg);
  const managedEntityListFilters = useMemo<ManagedEntityListFilters | undefined>(() => {
    switch (config.section) {
      case 'deployments':
        return {
          agentId: deploymentAgentFilter || undefined,
          status: deploymentStatusFilter,
        };
      case 'sessions':
        return {
          agentId: sessionAgentFilter || undefined,
          created: createdFilter,
          deploymentId: sessionDeploymentFilter || undefined,
          includeArchived: sessionStatusFilter === 'all' || sessionStatusFilter === 'terminated',
          sortBy: sessionSort,
          statuses: agentDetailStatusValues(sessionStatusFilter),
        };
      case 'environments':
      case 'credential-vaults':
        return {
          includeArchived: genericStatusFilter === 'all',
        };
      case 'memory-stores':
        return {
          created: createdFilter,
          includeArchived: genericStatusFilter === 'all',
        };
    }
  }, [
    config.section,
    createdFilter,
    deploymentAgentFilter,
    deploymentStatusFilter,
    genericStatusFilter,
    sessionAgentFilter,
    sessionDeploymentFilter,
    sessionSort,
    sessionStatusFilter,
  ]);
  const createdFilterOptions = useMemo(
    () => [
      { value: 'all_time' as const, label: msg('managedAgents.filters.allTime', 'All time') },
      { value: 'today' as const, label: msg('managedAgents.filters.today', 'Today') },
      { value: 'last_hour' as const, label: msg('managedAgents.filters.lastHour', 'Last hour') },
      { value: 'last_day' as const, label: msg('managedAgents.filters.lastDay', 'Last day') },
      { value: 'last_7_days' as const, label: msg('managedAgents.filters.last7Days', 'Last 7 days') },
      { value: 'last_30_days' as const, label: msg('managedAgents.filters.last30Days', 'Last 30 days') },
    ],
    [msg],
  );
  const sessionStatusFilterOptions = useMemo(
    () => [
      { value: 'all' as const, label: msg('common.all', 'All') },
      { value: 'active' as const, label: msg('managedAgents.sessions.statusActive', 'Active') },
      { value: 'running' as const, label: msg('managedAgents.sessions.statusRunning', 'Running') },
      { value: 'idle' as const, label: msg('managedAgents.sessions.statusIdle', 'Idle') },
      { value: 'rescheduling' as const, label: msg('managedAgents.sessions.statusRescheduling', 'Rescheduling') },
      { value: 'terminated' as const, label: msg('managedAgents.sessions.statusTerminated', 'Terminated') },
    ],
    [msg],
  );
  const genericStatusFilterOptions = useMemo(
    () => [
      { value: 'all' as const, label: msg('common.all', 'All') },
      { value: 'active' as const, label: msg('common.active', 'Active') },
    ],
    [msg],
  );
  const deploymentStatusFilterOptions = useMemo(
    () => [
      { value: 'all' as const, label: msg('common.all', 'All') },
      { value: 'active' as const, label: msg('common.active', 'Active') },
      { value: 'paused' as const, label: msg('managedAgents.filters.paused', 'Paused') },
    ],
    [msg],
  );
  const filterScopePrefix = useMemo(
    () => managedEntitiesFilterScopePrefix(orgUuid, activeWorkspaceId, config.section, managedEntityListFilters),
    [orgUuid, activeWorkspaceId, config.section, managedEntityListFilters],
  );
  const listQueryKey = useMemo(
    () =>
      managedEntitiesQueryKey(orgUuid, activeWorkspaceId, config.section, entityPageCursor, managedEntityListFilters),
    [orgUuid, activeWorkspaceId, config.section, entityPageCursor, managedEntityListFilters],
  );
  const activeListQueryKeyRef = useRef(listQueryKey);
  activeListQueryKeyRef.current = listQueryKey;
  const retirePendingRefill = useCallback(
    (invalidatePartialPage: boolean) => {
      const pending = refillInFlightRef.current;
      refillInFlightRef.current = null;
      if (invalidatePartialPage && pending) {
        void queryClient.invalidateQueries({ queryKey: pending.queryKey, exact: true, refetchType: 'none' });
      }
    },
    [queryClient],
  );
  const mountedRef = useRef(true);
  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      retirePendingRefill(true);
    };
  }, [retirePendingRefill]);
  const listQuery = useQuery<PageResponse<ManagedEntityApiResponse>>({
    queryKey: listQueryKey,
    queryFn: ({ signal }) =>
      fetchManagedEntityListPage(
        config.section,
        orgUuid,
        activeWorkspaceId,
        entityPageCursor,
        managedEntityListFilters,
        signal,
      ),
    staleTime: MANAGED_LIST_STALE_TIME_MS,
    retry: false,
    placeholderData: keepScopedPreviousData<PageResponse<ManagedEntityApiResponse>>(filterScopePrefix),
  });
  const agentsLookupQuery = useQuery({
    queryKey: managedAgentsLookupQueryKey(orgUuid, activeWorkspaceId),
    queryFn: ({ signal }) => listAgents(activeWorkspaceId, undefined, undefined, undefined, signal),
    enabled: shouldFetchAgentsLookup(config.section),
    staleTime: MANAGED_AGENTS_LOOKUP_STALE_TIME_MS,
    retry: false,
  });
  const entityFilterScopeKey = JSON.stringify(filterScopePrefix);
  const currentEntityPageNumber = entityPageHistory.length + 1;
  const lastSuccessfulPage = useScopedLastSuccessfulPage(
    entityFilterScopeKey,
    listQuery.data,
    listQuery.isPlaceholderData,
    { pageNumber: currentEntityPageNumber, cursor: entityPageCursor, history: entityPageHistory },
  );
  const {
    entities,
    entityNextPage,
    entityTotalCount,
    displayedPageNumber,
    displayedCursor,
    displayedHistory,
    usingFallbackPage,
    loading,
    suspendTitleRefresh,
    pagingBusy,
    loadError,
    refreshError,
  } = selectManagedEntityListState({
    section: config.section,
    listQuery,
    lastSuccessfulPage,
    currentPageNumber: currentEntityPageNumber,
    currentCursor: entityPageCursor,
    currentHistory: entityPageHistory,
    refillError,
    msg,
  });
  const displayedQueryKey = useMemo(
    () =>
      managedEntitiesQueryKey(orgUuid, activeWorkspaceId, config.section, displayedCursor, managedEntityListFilters),
    [orgUuid, activeWorkspaceId, config.section, displayedCursor, managedEntityListFilters],
  );
  const activeDisplayedQueryKeyRef = useRef(displayedQueryKey);
  activeDisplayedQueryKeyRef.current = displayedQueryKey;
  const isShowingQueryKey = useCallback(
    (targetKey: readonly unknown[]) =>
      mountedRef.current && JSON.stringify(activeDisplayedQueryKeyRef.current) === JSON.stringify(targetKey),
    [],
  );
  const setEntities = useCallback(
    (updater: (current: ManagedEntityApiResponse[]) => ManagedEntityApiResponse[]) => {
      pageRevision.current += 1;
      if (JSON.stringify(activeListQueryKeyRef.current) !== JSON.stringify(displayedQueryKey)) {
        setEntityPageState({
          orgUuid,
          workspaceId: activeWorkspaceId,
          section: config.section,
          cursor: displayedCursor,
          history: displayedHistory,
        });
      }
      queryClient.setQueryData<PageResponse<ManagedEntityApiResponse>>(displayedQueryKey, (current) => ({
        ...(current ?? { data: [], next_page: null }),
        data: updater(current?.data ?? []),
      }));
    },
    [activeWorkspaceId, config.section, displayedCursor, displayedHistory, displayedQueryKey, orgUuid, queryClient],
  );
  const sessionDeploymentFilterOptions = useMemo(() => {
    const options: Array<{ value: string; label: string }> = [{ value: '', label: msg('common.all', 'All') }];
    const seen = new Set(options.map((option) => option.value));
    for (const entity of entities) {
      if (entity.type !== 'session') {
        continue;
      }
      const deploymentId = (entity as SessionApiResponse).deployment_id ?? '';
      if (!deploymentId || seen.has(deploymentId)) {
        continue;
      }
      seen.add(deploymentId);
      options.push({ value: deploymentId, label: compactEntityId(deploymentId) });
    }
    if (sessionDeploymentFilter && !seen.has(sessionDeploymentFilter)) {
      options.push({ value: sessionDeploymentFilter, label: compactEntityId(sessionDeploymentFilter) });
    }
    return options;
  }, [entities, msg, sessionDeploymentFilter]);
  const createdFilterValueLabel = managedFilterValueLabel(
    createdFilterOptions,
    createdFilter,
    msg('managedAgents.filters.allTime', 'All time'),
  );
  const deploymentStatusValueLabel = managedFilterValueLabel(
    deploymentStatusFilterOptions,
    deploymentStatusFilter,
    msg('common.all', 'All'),
  );
  const genericStatusValueLabel = managedFilterValueLabel(
    genericStatusFilterOptions,
    genericStatusFilter,
    msg('common.all', 'All'),
  );
  const sessionDeploymentValueLabel = managedFilterValueLabel(
    sessionDeploymentFilterOptions,
    sessionDeploymentFilter,
    msg('common.all', 'All'),
  );
  const sessionStatusValueLabel = managedFilterValueLabel(
    sessionStatusFilterOptions,
    sessionStatusFilter,
    msg('managedAgents.sessions.statusActive', 'Active'),
  );

  useEffect(() => {
    listRequestGeneration.current += 1;
    retirePendingRefill(true);
    pageRevision.current += 1;
    setCreatedFilter('all_time');
    setPreviewSession(null);
    setRefillError(null);
    setDeploymentAgentFilter('');
    setDeploymentStatusFilter('all');
    setGenericStatusFilter(defaultGenericStatusFilter(config.section));
    setOpenFilterMenu(null);
    setSessionAgentFilter('');
    setSessionDeploymentFilter('');
    setSessionStatusFilter('active');
    setSessionSort('updated_at');
  }, [orgUuid, activeWorkspaceId, config.section, retirePendingRefill]);

  const selectEntityPage = useCallback(
    (page: ManagedEntityPageState) => {
      pageRevision.current += 1;
      listRequestGeneration.current += 1;
      retirePendingRefill(true);
      setRefillError(null);
      setEntityPageState(page);
    },
    [retirePendingRefill],
  );

  const resetEntityPage = useCallback(() => {
    selectEntityPage({
      orgUuid,
      workspaceId: activeWorkspaceId,
      section: config.section,
      cursor: null,
      history: [],
    });
  }, [orgUuid, activeWorkspaceId, config.section, selectEntityPage]);

  const applyEntityPage = useCallback(
    (page: PageResponse<ManagedEntityApiResponse>) => {
      const rows = page.data ?? [];
      if (rows.length === 0 && hasNonInitialPage(entityPageCursor, entityPageHistory.length)) {
        resetEntityPage();
        void queryClient.invalidateQueries({
          queryKey: managedEntitiesScopePrefix(orgUuid, activeWorkspaceId, config.section),
        });
        return false;
      }
      setRefillError(null);
      queryClient.setQueryData(displayedQueryKey, page);
      return true;
    },
    [
      orgUuid,
      activeWorkspaceId,
      config.section,
      entityPageCursor,
      entityPageHistory.length,
      displayedQueryKey,
      queryClient,
      resetEntityPage,
    ],
  );

  useEffect(() => {
    if (
      shouldResetEmptyNonInitialPage(
        listQuery,
        entityPageCursor,
        entityPageHistory.length,
        Boolean(refillInFlightRef.current),
        refillError,
      )
    ) {
      resetEntityPage();
      void queryClient.invalidateQueries({
        queryKey: managedEntitiesScopePrefix(orgUuid, activeWorkspaceId, config.section),
      });
    }
  }, [
    orgUuid,
    activeWorkspaceId,
    config.section,
    listQuery,
    entityPageCursor,
    entityPageHistory.length,
    refillError,
    queryClient,
    resetEntityPage,
  ]);

  useEffect(() => {
    setSelectedEntityIds(new Set());
  }, [activeWorkspaceId, config.section]);

  const sessionAgentNames = useMemo(() => agentNameLookupMap(agentsLookupQuery.data?.data), [agentsLookupQuery.data]);

  const visibleEntities = useMemo(() => {
    const normalized = search.trim().toLowerCase();
    return entities.filter((entity) => {
      if (
        config.section === 'deployments' &&
        !deploymentMatchesListFilters(entity as DeploymentApiResponse, managedEntityListFilters)
      ) {
        return false;
      }
      if (!normalized) {
        return true;
      }
      const agentId = entityAgentId(entity);
      return [
        entity.id,
        entityDisplayName(config.section, entity),
        entityStatusLabel(entity),
        entityAgentLabel(entity),
        agentId ? sessionAgentNames.get(agentId) : undefined,
      ]
        .filter(Boolean)
        .join(' ')
        .toLowerCase()
        .includes(normalized);
    });
  }, [config.section, entities, managedEntityListFilters, search, sessionAgentNames]);
  const sessionIdSearch = useSessionIdSearch(
    activeWorkspaceId,
    search,
    config.section === 'sessions',
    entities.some((entity) => entity.id === search.trim()),
  );
  useSessionListTitleRefresh({
    section: config.section,
    loading: suspendTitleRefresh,
    searching: sessionIdSearch.handled,
    entities,
    orgUuid,
    workspaceId: activeWorkspaceId,
    cursor: displayedCursor,
    filters: managedEntityListFilters,
    pageRevision,
    onPage: applyEntityPage,
  });
  const sessionListEntities = sessionIdSearch.handled
    ? sessionIdSearch.session
      ? [sessionIdSearch.session]
      : []
    : (visibleEntities as SessionApiResponse[]);
  const visibleEntityIds = useMemo(() => visibleEntities.map((entity) => entity.id), [visibleEntities]);
  const hasSelectionColumn = config.columns.some((column) => !column);
  const allVisibleEntitiesSelected =
    hasSelectionColumn && visibleEntityIds.length > 0 && visibleEntityIds.every((id) => selectedEntityIds.has(id));
  const someVisibleEntitiesSelected = hasSelectionColumn && visibleEntityIds.some((id) => selectedEntityIds.has(id));

  useEffect(() => {
    setSelectedEntityIds((current) => {
      const entityIds = new Set(entities.map((entity) => entity.id));
      const next = new Set([...current].filter((id) => entityIds.has(id)));
      return next.size === current.size ? current : next;
    });
  }, [entities]);

  const toggleAllVisibleEntities = () => {
    setSelectedEntityIds((current) => {
      const next = new Set(current);
      if (visibleEntityIds.every((id) => next.has(id))) {
        visibleEntityIds.forEach((id) => next.delete(id));
      } else {
        visibleEntityIds.forEach((id) => next.add(id));
      }
      return next;
    });
  };

  const toggleEntitySelection = (id: string) => {
    setSelectedEntityIds((current) => {
      const next = new Set(current);
      if (next.has(id)) {
        next.delete(id);
      } else {
        next.add(id);
      }
      return next;
    });
  };

  const reload = (resetPage = false) => {
    listRequestGeneration.current += 1;
    retirePendingRefill(false);
    setRefillError(null);
    if (resetPage) {
      const scopePrefix = managedEntitiesScopePrefix(orgUuid, activeWorkspaceId, config.section);
      const firstPageKey = managedEntitiesQueryKey(
        orgUuid,
        activeWorkspaceId,
        config.section,
        null,
        managedEntityListFilters,
      );
      const firstPageSerialized = JSON.stringify(firstPageKey);
      resetEntityPage();
      void queryClient.invalidateQueries({
        queryKey: scopePrefix,
        predicate: (query) => JSON.stringify(query.queryKey) !== firstPageSerialized,
        refetchType: 'none',
      });
      void queryClient.invalidateQueries({
        queryKey: firstPageKey,
        exact: true,
        refetchType: 'active',
      });
      return;
    }
    void listQuery.refetch();
  };

  const applyFilterChange = <T,>(current: T, next: T, setter: (value: T) => void) => {
    setOpenFilterMenu(null);
    if (next === current) {
      return;
    }
    setter(next);
    resetEntityPage();
  };

  const handleDeploymentAgentFilterChange = (value: string) =>
    applyFilterChange(deploymentAgentFilter, value, setDeploymentAgentFilter);

  const handleDeploymentStatusFilterChange = (value: DeploymentStatusFilter) =>
    applyFilterChange(deploymentStatusFilter, value, setDeploymentStatusFilter);

  const handleCreatedFilterChange = (value: AgentDetailCreatedFilter) =>
    applyFilterChange(createdFilter, value, setCreatedFilter);

  const handleGenericStatusFilterChange = (value: AgentStatusFilter) =>
    applyFilterChange(genericStatusFilter, value, setGenericStatusFilter);

  const handleSessionAgentFilterChange = (value: string) =>
    applyFilterChange(sessionAgentFilter, value, setSessionAgentFilter);

  const handleSessionDeploymentFilterChange = (value: string) =>
    applyFilterChange(sessionDeploymentFilter, value, setSessionDeploymentFilter);

  const handleSessionStatusFilterChange = (value: AgentDetailStatusFilter) =>
    applyFilterChange(sessionStatusFilter, value, setSessionStatusFilter);

  const handleSessionSortChange = (value: SessionSortBy) => applyFilterChange(sessionSort, value, setSessionSort);

  const renderManagedFilter = (filter: string) => {
    switch (filter) {
      case 'Created  All time':
        return (
          <ResourceFilterDropdown
            key={`${config.section}-created`}
            label={msg('managedAgents.filters.created', 'Created')}
            valueLabel={createdFilterValueLabel}
            options={createdFilterOptions}
            value={createdFilter}
            menu="created"
            open={openFilterMenu === 'created'}
            menuWidthClass="w-[220px]"
            onOpenChange={setOpenFilterMenu}
            onSelect={handleCreatedFilterChange}
          />
        );
      case 'Agent  All':
        return (
          <AgentFilterSelect
            key={`${config.section}-agent`}
            workspaceId={activeWorkspaceId}
            label={msg('managedAgents.common.agent', 'Agent')}
            allLabel={msg('common.all', 'All')}
            value={(config.section === 'sessions' ? sessionAgentFilter : deploymentAgentFilter) || 'all'}
            open={openFilterMenu === 'agent'}
            menuWidthClass={config.section === 'sessions' ? 'w-[240px]' : 'w-[280px]'}
            onOpenChange={(nextOpen) => setOpenFilterMenu(nextOpen ? 'agent' : null)}
            onSelect={(nextValue) => {
              const normalizedValue = nextValue === 'all' ? '' : nextValue;
              if (config.section === 'sessions') handleSessionAgentFilterChange(normalizedValue);
              else handleDeploymentAgentFilterChange(normalizedValue);
            }}
          />
        );
      case 'Deployment  All':
        return (
          <ResourceFilterDropdown
            key={`${config.section}-deployment`}
            label={msg('managedAgents.deployments.kind', 'Deployment')}
            valueLabel={sessionDeploymentValueLabel}
            options={sessionDeploymentFilterOptions}
            value={sessionDeploymentFilter}
            menu="deployment"
            open={openFilterMenu === 'deployment'}
            menuWidthClass="w-[240px]"
            onOpenChange={setOpenFilterMenu}
            onSelect={handleSessionDeploymentFilterChange}
          />
        );
      case 'Status  Active':
        if (config.section === 'sessions') {
          return (
            <ResourceFilterDropdown
              key={`${config.section}-status`}
              label={msg('managedAgents.filters.status', 'Status')}
              valueLabel={sessionStatusValueLabel}
              options={sessionStatusFilterOptions}
              value={sessionStatusFilter}
              menu="status"
              open={openFilterMenu === 'status'}
              menuWidthClass="w-[220px]"
              onOpenChange={setOpenFilterMenu}
              onSelect={handleSessionStatusFilterChange}
            />
          );
        }
        return (
          <ResourceFilterDropdown
            key={`${config.section}-status`}
            label={msg('managedAgents.filters.status', 'Status')}
            valueLabel={genericStatusValueLabel}
            options={genericStatusFilterOptions}
            value={genericStatusFilter}
            menu="status"
            open={openFilterMenu === 'status'}
            menuWidthClass="w-[220px]"
            onOpenChange={setOpenFilterMenu}
            onSelect={handleGenericStatusFilterChange}
          />
        );
      case 'Status  All':
        if (config.section === 'deployments') {
          return (
            <ResourceFilterDropdown
              key={`${config.section}-status`}
              label={msg('managedAgents.filters.status', 'Status')}
              valueLabel={deploymentStatusValueLabel}
              options={deploymentStatusFilterOptions}
              value={deploymentStatusFilter}
              menu="status"
              open={openFilterMenu === 'status'}
              menuWidthClass="w-[220px]"
              onOpenChange={setOpenFilterMenu}
              onSelect={handleDeploymentStatusFilterChange}
            />
          );
        }
        return (
          <ResourceFilterDropdown
            key={`${config.section}-status`}
            label={msg('managedAgents.filters.status', 'Status')}
            valueLabel={genericStatusValueLabel}
            options={genericStatusFilterOptions}
            value={genericStatusFilter}
            menu="status"
            open={openFilterMenu === 'status'}
            menuWidthClass="w-[220px]"
            onOpenChange={setOpenFilterMenu}
            onSelect={handleGenericStatusFilterChange}
          />
        );
      default:
        return null;
    }
  };

  const goToNextEntityPage = () => {
    if (pagingBusy || usingFallbackPage || !entityNextPage) {
      return;
    }
    selectEntityPage({
      orgUuid,
      workspaceId: activeWorkspaceId,
      section: config.section,
      cursor: entityNextPage,
      history: [...entityPageHistory, entityPageCursor],
    });
  };

  const goToPreviousEntityPage = () => {
    if (pagingBusy || !displayedHistory.length) {
      return;
    }
    selectEntityPage({
      orgUuid,
      workspaceId: activeWorkspaceId,
      section: config.section,
      cursor: displayedHistory[displayedHistory.length - 1],
      history: displayedHistory.slice(0, -1),
    });
  };

  const captureMutationScope = () => ({
    scopePrefix: managedEntitiesScopePrefix(orgUuid, activeWorkspaceId, config.section),
    scopeCursor: displayedCursor,
    scopeHistory: displayedHistory,
    scopeFilters: managedEntityListFilters,
    targetQueryKey: displayedQueryKey,
  });

  const runGuardedPageRefill = async (
    scope: ReturnType<typeof captureMutationScope>,
    applyOptimisticUpdate: () => void,
  ) => {
    const { scopePrefix, targetQueryKey, scopeCursor, scopeHistory, scopeFilters } = scope;
    const serializedTargetKey = JSON.stringify(targetQueryKey);
    const refillGeneration = ++listRequestGeneration.current;
    refillInFlightRef.current = {
      generation: refillGeneration,
      queryKey: targetQueryKey,
      serializedKey: serializedTargetKey,
    };
    applyOptimisticUpdate();
    void invalidateScopedSiblingQueries(queryClient, scopePrefix, targetQueryKey, activeListQueryKeyRef.current);
    const isStaleRefill = () =>
      !isShowingQueryKey(targetQueryKey) || refillGeneration !== listRequestGeneration.current;
    try {
      const refilled = await refillAfterDroppedRow({
        section: config.section,
        orgUuid,
        workspaceId: activeWorkspaceId,
        cursor: scopeCursor,
        history: scopeHistory,
        filters: scopeFilters,
      });
      if (isStaleRefill()) {
        return;
      }
      if (refilled.cursor !== scopeCursor) {
        pageRevision.current += 1;
      }
      setRefillError(null);
      const refilledKey = managedEntitiesQueryKey(
        orgUuid,
        activeWorkspaceId,
        config.section,
        refilled.cursor,
        scopeFilters,
      );
      await queryClient.cancelQueries({ queryKey: scopePrefix });
      if (isStaleRefill()) {
        return;
      }
      queryClient.setQueryData(refilledKey, refilled.page);
      setEntityPageState({
        orgUuid,
        workspaceId: activeWorkspaceId,
        section: config.section,
        cursor: refilled.cursor,
        history: refilled.history,
      });
      void invalidateScopedSiblingQueries(queryClient, scopePrefix, refilledKey, activeListQueryKeyRef.current);
    } catch (error) {
      if (isStaleRefill()) {
        return;
      }
      setRefillError(errorMessage(error));
    } finally {
      if (refillInFlightRef.current?.generation === refillGeneration) {
        refillInFlightRef.current = null;
      }
    }
  };

  const syncAfterEntityRowMutation = async (
    action: EntityListMutationAction,
    entity: ManagedEntityApiResponse,
    scope: ReturnType<typeof captureMutationScope>,
    returnedEntity?: ManagedEntityApiResponse | null,
    patchedEntity?: ManagedEntityApiResponse | null,
  ) => {
    await queryClient.cancelQueries({ queryKey: scope.scopePrefix });
    if (!isShowingQueryKey(scope.targetQueryKey)) {
      void invalidateScopedSiblingQueries(queryClient, scope.scopePrefix);
      return false;
    }
    const dropsRow = entityMutationDropsListRow(action, config.section, scope.scopeFilters, returnedEntity);
    const hasPendingRefill = refillInFlightRef.current?.serializedKey === JSON.stringify(scope.targetQueryKey);
    const applyRowPatch = () => {
      if (dropsRow || !patchedEntity) {
        setEntities((current) => current.filter((item) => item.id !== entity.id));
        return;
      }
      setEntities((current) => current.map((item) => (item.id === entity.id ? patchedEntity : item)));
    };
    if (dropsRow || hasPendingRefill) {
      await runGuardedPageRefill(scope, applyRowPatch);
      return true;
    }
    applyRowPatch();
    void invalidateScopedSiblingQueries(
      queryClient,
      scope.scopePrefix,
      scope.targetQueryKey,
      activeListQueryKeyRef.current,
    );
    return false;
  };

  const handleSubmitEntity = async (
    values: ManagedEntityFormValues,
    entity?: ManagedEntityApiResponse,
    onSaved?: () => void,
  ): Promise<'handled' | 'reload-current' | 'reload-reset'> => {
    setMutationError(null);
    const scope = captureMutationScope();
    if (entity) {
      const updated = await updateManagedEntity(config.section, entity.id, values, activeWorkspaceId);
      if (config.section === 'sessions') {
        await sessionIdSearch.syncSession(entity.id, updated as SessionApiResponse);
      }
      if (config.section === 'deployments') {
        await syncArchivedAgentDetailDeploymentCache(queryClient, activeWorkspaceId, [
          entityAgentId(entity),
          entityAgentId(updated),
        ]);
      }
      toast.success(managedToastMessage(config.section, 'updated', msg));
      onSaved?.();
      const refilled = await syncAfterEntityRowMutation('edit', entity, scope, updated, updated);
      return refilled ? 'handled' : 'reload-current';
    }
    const created = await createManagedEntity(config.section, values, activeWorkspaceId);
    await syncAfterInPlaceEntityMutation(
      queryClient,
      scope.scopePrefix,
      scope.targetQueryKey,
      () => isShowingQueryKey(scope.targetQueryKey),
      () => activeListQueryKeyRef.current,
      () => setEntities((current) => [created, ...current.filter((item) => item.id !== created.id)]),
    );
    if (config.section === 'deployments') {
      await syncArchivedAgentDetailDeploymentCache(queryClient, activeWorkspaceId, [entityAgentId(created)]);
    }
    toast.success(managedToastMessage(config.section, 'created', msg));
    onSaved?.();
    if (config.section === 'credential-vaults') {
      navigateToInternalHref(
        `${managedEntityDetailHref(activeWorkspaceId, config.section, created.id)}?addCredential=1`,
      );
      return 'reload-reset';
    }
    if (config.section === 'sessions') {
      navigateToInternalHref(
        `${managedEntityDetailHref(activeWorkspaceId, config.section, created.id)}?interactive=true`,
      );
      return 'handled';
    }
    return 'reload-reset';
  };

  const handleConfirm = async () => {
    if (!confirmState) {
      return;
    }
    const { action, entity } = confirmState;
    const actionKey = `${action}:${entity.id}`;
    setBusyAction(actionKey);
    setMutationError(null);
    const scope = captureMutationScope();
    let archivedEntity: ManagedEntityApiResponse | null = null;
    try {
      try {
        if (action === 'archive') {
          archivedEntity = await archiveManagedEntity(config.section, entity.id, activeWorkspaceId);
        } else {
          await deleteManagedEntity(config.section, entity.id, activeWorkspaceId);
        }
        if (config.section === 'sessions') {
          await sessionIdSearch.syncSession(entity.id, archivedEntity as SessionApiResponse | null);
        }
      } catch (error) {
        setMutationError(managedEntityErrorMessage(config.section, error, action, msg));
        return;
      }
      toast.success(managedToastMessage(config.section, action === 'archive' ? 'archived' : 'deleted', msg));
      setConfirmState(null);
      await queryClient.cancelQueries({ queryKey: scope.scopePrefix });
      await syncRelatedAgentDetailCaches(queryClient, config.section, action, activeWorkspaceId, entity.id, [
        entityAgentId(entity),
        archivedEntity ? entityAgentId(archivedEntity) : '',
      ]);
      if (action === 'delete') {
        pruneManagedEntityFromCache(queryClient, activeWorkspaceId, config.section, entity.id);
      }
      const archivedAt = archivedEntity?.archived_at ?? new Date().toISOString();
      const patchedArchivedDeployment =
        action === 'archive' && config.section === 'deployments'
          ? archivedEntity
            ? { ...archivedEntity, archived_at: archivedAt }
            : { ...entity, archived_at: archivedAt, updated_at: archivedAt }
          : null;
      await syncAfterEntityRowMutation(action, entity, scope, archivedEntity, patchedArchivedDeployment);
    } finally {
      setBusyAction(clearBusyAction(actionKey));
    }
  };

  const handleDeploymentAction = async (action: 'run' | 'pause' | 'unpause', entity: ManagedEntityApiResponse) => {
    const actionKey = `${action}:${entity.id}`;
    setBusyAction(actionKey);
    setMutationError(null);
    const scope = captureMutationScope();
    try {
      if (action === 'run') {
        await runDeployment(entity.id, activeWorkspaceId);
        toast.success(msg('managedAgents.deployments.toastRunStarted', 'Deployment run started'));
      } else {
        const updated =
          action === 'pause'
            ? await pauseDeployment(entity.id, activeWorkspaceId)
            : await unpauseDeployment(entity.id, activeWorkspaceId);
        await syncArchivedAgentDetailDeploymentCache(queryClient, activeWorkspaceId, [
          entityAgentId(entity),
          entityAgentId(updated),
        ]);
        toast.success(
          action === 'pause'
            ? msg('managedAgents.deployments.toastPaused', 'Deployment paused')
            : msg('managedAgents.deployments.toastUnpaused', 'Deployment unpaused'),
        );
        await syncAfterEntityRowMutation(action, entity, scope, updated, updated);
      }
    } catch (error) {
      setMutationError(errorMessage(error));
    } finally {
      setBusyAction(clearBusyAction(actionKey));
    }
  };

  const listFilters = (
    <>
      <ResourceSearchField
        id={`${config.section}-search`}
        value={search}
        placeholder={searchPlaceholder}
        prefix={config.section === 'sessions' ? undefined : config.searchPrefix}
        onChange={setSearch}
      />
      {config.filters.map((filter) => renderManagedFilter(filter))}
    </>
  );
  const sessionListActions = useMemo(
    () => ({
      onQuickView: (session: SessionApiResponse) => setPreviewSession({ workspaceId: activeWorkspaceId, session }),
      onEdit: (session: SessionApiResponse) => setDialogState({ mode: 'edit' as const, entity: session }),
      onArchive: (session: SessionApiResponse) => setConfirmState({ action: 'archive' as const, entity: session }),
      onDelete: (session: SessionApiResponse) => setConfirmState({ action: 'delete' as const, entity: session }),
    }),
    [activeWorkspaceId],
  );
  const resetSessionFilters = () => {
    setSearch('');
    setCreatedFilter('all_time');
    setSessionAgentFilter('');
    setSessionDeploymentFilter('');
    setSessionStatusFilter('active');
    resetEntityPage();
  };
  const sessionListFiltered = Boolean(
    search ||
    createdFilter !== 'all_time' ||
    sessionAgentFilter ||
    sessionDeploymentFilter ||
    sessionStatusFilter !== 'active',
  );
  return (
    <section className="relative min-h-[calc(100vh-48px)] text-foreground">
      {config.section === 'sessions' ? (
        <SessionListHeader
          title={title}
          sort={sessionSort}
          loading={listQuery.isFetching || sessionIdSearch.loading}
          filters={listFilters}
          onSortChange={handleSessionSortChange}
          onCreate={() => setDialogState({ mode: 'create' })}
          onRefresh={() => (sessionIdSearch.handled ? sessionIdSearch.refresh() : reload())}
        />
      ) : (
        <>
          <ResourcePageHeader
            title={title}
            description={
              ['credential-vaults', 'memory-stores', 'deployments'].includes(config.section) ? undefined : description
            }
            actions={
              createLabel ? (
                <Button
                  ref={createTriggerRef}
                  type="button"
                  size="lg"
                  onClick={() => setDialogState({ mode: 'create' })}
                >
                  <Plus className="size-4" aria-hidden />
                  {createLabel}
                </Button>
              ) : null
            }
          />
          <div className="mb-7 flex flex-wrap items-center gap-2">{listFilters}</div>
        </>
      )}

      <ManagedRetryErrorAlert
        error={resolveEntityBannerError(config.section, loadError, refreshError)}
        retryLabel={msg('common.retry', 'Retry')}
        onRetry={() => reload()}
      />
      {mutationError ? <ManagedErrorAlert className="mb-3">{mutationError}</ManagedErrorAlert> : null}

      {config.section === 'sessions' ? (
        <SessionListContent
          sessions={sessionListEntities}
          agentNames={sessionAgentNames}
          workspaceId={activeWorkspaceId}
          loading={loading || sessionIdSearch.loading}
          busyAction={busyAction}
          actions={sessionListActions}
          filtered={sessionListFiltered}
          error={sessionIdSearch.error || loadError}
          onCreate={() => setDialogState({ mode: 'create' })}
          onReset={resetSessionFilters}
          onRetry={() => (sessionIdSearch.handled ? sessionIdSearch.refresh() : reload())}
        />
      ) : (
        <div>
          <Table className={dataTableClassName}>
            <TableHeader>
              <TableRow className={dataTableHeaderRowClassName}>
                {config.columns.map((column) => (
                  <TableHead
                    key={column || 'select'}
                    className={cn(dataTableHeaderCellClassName, columnWidth(config.section, column))}
                  >
                    {column ? (
                      managedColumnLabel(column, msg)
                    ) : (
                      <AgentSelectionCheckbox
                        checked={allVisibleEntitiesSelected}
                        indeterminate={!allVisibleEntitiesSelected && someVisibleEntitiesSelected}
                        disabled={!visibleEntityIds.length || loading}
                        label={msg('managedAgents.common.selectAllRows', 'Select all rows')}
                        onClick={toggleAllVisibleEntities}
                      />
                    )}
                  </TableHead>
                ))}
                <TableHead
                  className={cn(dataTableHeaderCellClassName, dataTableActionsColumnClassName)}
                  aria-label={managedColumnLabel('Actions', msg)}
                />
              </TableRow>
            </TableHeader>
            <TableBody>
              {loading ? (
                <TableSkeletonRows
                  colCount={config.columns.length + 1}
                  label={managedMessage(msg, config.section, 'loading', `Loading ${config.title.toLowerCase()}...`)}
                />
              ) : (
                visibleEntities.map((entity) => (
                  <ManagedEntityRow
                    key={entity.id}
                    config={config}
                    entity={entity}
                    workspaceId={activeWorkspaceId}
                    agentNames={sessionAgentNames}
                    busyAction={busyAction}
                    selected={selectedEntityIds.has(entity.id)}
                    onCopy={() => void copyText(entity.id)}
                    onToggleSelect={() => toggleEntitySelection(entity.id)}
                    onEdit={() => setDialogState({ mode: 'edit', entity })}
                    onArchive={() => setConfirmState({ action: 'archive', entity })}
                    onDelete={() => setConfirmState({ action: 'delete', entity })}
                    onRunDeployment={() => void handleDeploymentAction('run', entity)}
                    onPauseDeployment={() => void handleDeploymentAction('pause', entity)}
                    onUnpauseDeployment={() => void handleDeploymentAction('unpause', entity)}
                  />
                ))
              )}
            </TableBody>
          </Table>

          {!loading && !loadError && !visibleEntities.length ? (
            config.section === 'deployments' ? (
              <DeploymentEmptyState
                filtered={Boolean(search || deploymentAgentFilter || deploymentStatusFilter !== 'all')}
              />
            ) : (
              <EmptyState config={config} />
            )
          ) : null}
        </div>
      )}

      <div
        hidden={shouldHideEntityPagination(
          sessionIdSearch.handled,
          config.section,
          sessionListEntities.length,
          entityPageHistory.length,
          Boolean(entityNextPage),
        )}
      >
        <ResourceListPagination
          currentPage={displayedPageNumber}
          totalPages={resourceListPageCount(entityTotalCount, managedEntityListLimit)}
          canPrevious={displayedHistory.length > 0 && !pagingBusy}
          canNext={Boolean(entityNextPage) && !pagingBusy && !usingFallbackPage}
          onPrevious={goToPreviousEntityPage}
          onNext={goToNextEntityPage}
        />
      </div>

      {previewSession?.workspaceId === activeWorkspaceId ? (
        <OptionalLazyBoundary>
          <LazySessionQuickView
            key={`${activeWorkspaceId}:${previewSession.session.id}`}
            session={previewSession.session}
            workspaceId={activeWorkspaceId}
            onClose={() => setPreviewSession(null)}
          />
        </OptionalLazyBoundary>
      ) : null}

      {dialogState ? (
        <OptionalLazyBoundary>
          <LazyManagedEntityDialog
            key={dialogState.entity ? `${dialogState.mode}:${dialogState.entity.id}` : dialogState.mode}
            section={config.section}
            title={
              dialogState.mode === 'create'
                ? createLabel ||
                  msg('managedAgents.common.createEntity', 'Create {label}', {
                    label: entityKindLabel(config.section, msg),
                  })
                : msg('managedAgents.common.editEntity', 'Edit {label}', {
                    label: entityKindLabel(config.section, msg),
                  })
            }
            entity={dialogState.entity}
            returnFocus={() => (dialogState.mode === 'create' ? createTriggerRef.current : true)}
            workspaceId={activeWorkspaceId}
            onClose={() => setDialogState(null)}
            onSubmit={async (values) => {
              const editedKey = displayedQueryKey;
              const submittedDialog = dialogState;
              const outcome = await handleSubmitEntity(values, dialogState.entity, () =>
                setDialogState((current) => (current === submittedDialog ? null : current)),
              );
              if (outcome === 'reload-reset') {
                reload(true);
              } else if (
                outcome === 'reload-current' &&
                isShowingQueryKey(editedKey) &&
                JSON.stringify(activeListQueryKeyRef.current) === JSON.stringify(editedKey)
              ) {
                reload(false);
              }
            }}
          />
        </OptionalLazyBoundary>
      ) : null}

      {confirmState ? (
        <ConfirmEntityDialog
          action={confirmState.action}
          section={config.section}
          entity={confirmState.entity}
          busy={busyAction === `${confirmState.action}:${confirmState.entity.id}`}
          onCancel={() => setConfirmState(null)}
          onConfirm={() => void handleConfirm()}
        />
      ) : null}
    </section>
  );
}

export function ManagedEntityRow({
  config,
  entity,
  workspaceId,
  agentNames,
  busyAction,
  selected,
  onCopy,
  onToggleSelect,
  onEdit,
  onArchive,
  onDelete,
  onRunDeployment,
  onPauseDeployment,
  onUnpauseDeployment,
}: {
  config: ResourceConfig & { section: ManagedEntitySection };
  entity: ManagedEntityApiResponse;
  workspaceId: string;
  agentNames?: ReadonlyMap<string, string>;
  busyAction: string | null;
  selected: boolean;
  onCopy: () => void;
  onToggleSelect: () => void;
  onEdit: () => void;
  onArchive: () => void;
  onDelete: () => void;
  onRunDeployment: () => void;
  onPauseDeployment: () => void;
  onUnpauseDeployment: () => void;
}) {
  const { msg } = useI18n();
  const cells = useManagedEntityCells(config.section, entity);
  const archived = Boolean(entity.archived_at);
  const busy = Boolean(busyAction?.endsWith(`:${entity.id}`));
  const deployment = config.section === 'deployments' ? (entity as DeploymentApiResponse) : null;
  const paused = deployment?.status === 'paused';
  const detailHref = managedEntityDetailHref(workspaceId, config.section, entity.id);
  const agentId = entityAgentId(entity);
  const agentHref = agentId ? agentDetailHref(workspaceId, agentId) : '';
  const agentLabel = agentId ? agentNames?.get(agentId) || entityAgentLabel(entity) : '';

  return (
    <DataTableRow selected={selected}>
      {config.columns.map((column, index) => {
        const content =
          column === 'ID' ? (
            <CopyIdCell
              value={entity.id}
              ariaLabel={msg('managedAgents.common.copyIdValue', 'Copy {id}', { id: entity.id })}
              stopPropagation
            />
          ) : column === 'Name' ? (
            <DataTableResourceLink
              href={detailHref}
              title={entityDisplayName(config.section, entity)}
              className="block max-w-[360px] truncate font-medium text-foreground"
              onClick={(event) => handleInternalLinkClick(event, detailHref)}
            >
              {cells[column]}
            </DataTableResourceLink>
          ) : column === 'Agent' && agentId ? (
            <a
              href={agentHref}
              title={agentLabel}
              onClick={(event) => handleInternalLinkClick(event, agentHref)}
              className="inline-flex min-w-0 max-w-[260px] items-center gap-1.5 text-muted-foreground hover:text-foreground hover:underline"
            >
              <Bot className="size-3.5 shrink-0" aria-hidden />
              <span className="truncate">{agentLabel}</span>
            </a>
          ) : column === 'Created' ? (
            <RelativeTimeText value={entity.created_at} />
          ) : column === 'Updated at' ? (
            <RelativeTimeText value={entity.updated_at} />
          ) : column ? (
            cells[column]
          ) : (
            <AgentSelectionCheckbox
              checked={selected}
              label={msg('managedAgents.common.selectRow', 'Select {name}', {
                name: entityDisplayName(config.section, entity),
              })}
              onClick={onToggleSelect}
            />
          );
        return (
          <DataTableCell
            key={column || 'select'}
            edge={index === 0 ? 'start' : undefined}
            className={columnWidth(config.section, column)}
          >
            {content}
          </DataTableCell>
        );
      })}
      <DataTableCell edge="end" className={dataTableActionsColumnClassName}>
        <div className="flex justify-end">
          <DropdownMenu>
            <DropdownMenuTrigger
              render={
                <MoreActionsButton
                  label={msg('managedAgents.common.moreActions', 'More actions')}
                  disabled={busy}
                  className="disabled:cursor-wait"
                />
              }
            />
            <DropdownMenuContent align="end" className="w-[188px]">
              <DropdownMenuItem onClick={onCopy}>
                <Copy className="size-4" aria-hidden />
                {msg('common.copyId', 'Copy ID')}
              </DropdownMenuItem>
              <DropdownMenuItem disabled={archived} onClick={onEdit}>
                <Pencil className="size-4" aria-hidden />
                {entityActionLabel('edit', config.section, msg)}
              </DropdownMenuItem>
              {config.section === 'deployments' ? (
                <>
                  <DropdownMenuItem disabled={archived || paused} onClick={onRunDeployment}>
                    <Play className="size-4" aria-hidden />
                    {msg('managedAgents.deployments.runDeployment', 'Run deployment')}
                  </DropdownMenuItem>
                  <DropdownMenuItem disabled={archived} onClick={paused ? onUnpauseDeployment : onPauseDeployment}>
                    {paused ? <Play className="size-4" aria-hidden /> : <Archive className="size-4" aria-hidden />}
                    {paused
                      ? msg('managedAgents.deployments.unpauseDeployment', 'Unpause deployment')
                      : msg('managedAgents.deployments.pauseDeployment', 'Pause deployment')}
                  </DropdownMenuItem>
                </>
              ) : null}
              <DropdownMenuItem disabled={archived} onClick={onArchive}>
                <Archive className="size-4" aria-hidden />
                {entityActionLabel('archive', config.section, msg)}
              </DropdownMenuItem>
              {config.section !== 'deployments' ? (
                <DropdownMenuItem variant="destructive" onClick={onDelete}>
                  <X className="size-4" aria-hidden />
                  {entityActionLabel('delete', config.section, msg)}
                </DropdownMenuItem>
              ) : null}
            </DropdownMenuContent>
          </DropdownMenu>
        </div>
      </DataTableCell>
    </DataTableRow>
  );
}

function shouldHideEntityPagination(
  searchHandled: boolean,
  section: string,
  sessionCount: number,
  historyLength: number,
  hasNext: boolean,
) {
  if (searchHandled) {
    return true;
  }
  return section === 'sessions' && sessionCount === 0 && historyLength === 0 && !hasNext;
}
