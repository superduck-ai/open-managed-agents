import { Check } from 'lucide-react';
import { useCallback, useEffect, useId, useMemo, useState } from 'react';

import { anthropicBetaApi } from '../../../shared/api/anthropic';
import {
  consolePickerScopeKey,
  resolveConsoleOrganizationUuid,
  searchConsoleResourcePage,
} from '../../../shared/api/console-selector-search';
import {
  type AsyncResourcePage,
  RESOURCE_ID_PATTERNS,
  resolvePickerEmptyState,
  useAsyncResourcePicker,
} from '../../../shared/hooks/use-async-resource-picker';
import { useI18n } from '../../../shared/i18n';
import { AsyncResourceSelect } from '../../../shared/ui/async-resource-select';
import { Label } from '../../../shared/ui/label';
import { useWorkspace } from '../../../shared/workspaces/context';
import { listAgents, retrieveAgent, searchAgentsByNamePage } from '../api';
import { DeploymentFieldHeader } from '../components/common';
import type { AgentApiResponse, EnvironmentApiResponse, MemoryStoreApiResponse, PageResponse } from '../types';

const PICKER_PAGE_LIMIT = 20;

const getEnvironmentId = (item: EnvironmentApiResponse) => item.id;
const getEnvironmentLabel = (item: EnvironmentApiResponse) => item.name || item.id;
const isEnvironmentArchived = (item: EnvironmentApiResponse) => Boolean(item.archived_at);

const getMemoryStoreId = (item: MemoryStoreApiResponse) => item.id;
const getMemoryStoreLabel = (item: MemoryStoreApiResponse) => item.name || item.id;
const isMemoryStoreArchived = (item: MemoryStoreApiResponse) => Boolean(item.archived_at);

const getAgentId = (item: AgentApiResponse) => item.id;
const getAgentLabel = (item: AgentApiResponse) => item.name || item.id;
const isAgentArchived = (item: AgentApiResponse) => Boolean(item.archived_at);

function listEnvironmentsPickerPage(workspaceId: string, page: string | null, search?: string) {
  return anthropicBetaApi.environments.list<EnvironmentApiResponse>(
    {
      limit: PICKER_PAGE_LIMIT,
      include_archived: false,
      ...(search ? { search } : {}),
      ...(page ? { page } : {}),
    },
    workspaceId,
  ) as Promise<PageResponse<EnvironmentApiResponse>>;
}

function listMemoryStoresPickerPage(workspaceId: string, page: string | null) {
  return anthropicBetaApi.memoryStores.list<MemoryStoreApiResponse>(
    {
      limit: PICKER_PAGE_LIMIT,
      include_archived: false,
      ...(page ? { page } : {}),
    },
    workspaceId,
  ) as Promise<PageResponse<MemoryStoreApiResponse>>;
}

export function EnvironmentSelectField({
  workspaceId,
  value,
  onChange,
  label,
  ariaLabel,
  placeholder,
  manageHref,
  manageLabel,
  defaultFirst = false,
  optional = false,
  required = false,
  disabled = false,
  clearable = false,
  emptyMessage,
}: {
  workspaceId: string;
  value: string;
  onChange: (environmentId: string) => void;
  label?: string;
  ariaLabel?: string;
  placeholder?: string;
  manageHref?: string;
  manageLabel?: string;
  defaultFirst?: boolean;
  optional?: boolean;
  required?: boolean;
  disabled?: boolean;
  clearable?: boolean;
  emptyMessage?: string;
}) {
  const { msg } = useI18n();
  const id = useId();
  const [open, setOpen] = useState(false);
  const selectedIds = useMemo(() => (value ? [value] : []), [value]);

  const listPage = useCallback((page: string | null) => listEnvironmentsPickerPage(workspaceId, page), [workspaceId]);
  const searchPage = useCallback(
    (search: string, page: string | null) => listEnvironmentsPickerPage(workspaceId, page, search),
    [workspaceId],
  );
  const retrieveById = useCallback(
    (environmentId: string) =>
      anthropicBetaApi.environments.retrieve<EnvironmentApiResponse>(environmentId, workspaceId),
    [workspaceId],
  );

  const picker = useAsyncResourcePicker({
    scopeKey: workspaceId,
    queryKeyPrefix: ['environment-picker'],
    enabled: open || defaultFirst,
    selectedIds,
    listPage,
    searchPage,
    retrieveById,
    exactIdPattern: RESOURCE_ID_PATTERNS.environment,
    getId: getEnvironmentId,
    getLabel: getEnvironmentLabel,
    isArchived: isEnvironmentArchived,
    staleTime: 0,
    refetchOnWindowFocus: true,
  });

  const firstId = picker.listItems[0]?.id;
  useEffect(() => {
    if (defaultFirst && !value && !picker.debouncedSearch && firstId) onChange(firstId);
  }, [defaultFirst, value, picker.debouncedSearch, firstId, onChange]);

  const resolvedPlaceholder =
    placeholder ??
    (picker.isLoading
      ? msg('managedAgents.environments.loading', 'Loading environments...')
      : msg('managedAgents.quickstart.selectEnvironment', 'Select an environment'));

  return (
    <div className="min-w-0 space-y-2">
      {label ? (
        manageHref && manageLabel ? (
          <DeploymentFieldHeader
            id={id}
            label={label}
            optional={optional}
            manageHref={manageHref}
            manageLabel={manageLabel}
          />
        ) : (
          <Label htmlFor={id} className="text-sm font-medium text-foreground">
            {required ? <span className="text-destructive">*</span> : null}
            {required ? ' ' : null}
            {label}
          </Label>
        )
      ) : null}
      <AsyncResourceSelect
        id={id}
        ariaLabel={ariaLabel ?? label}
        picker={picker}
        getId={getEnvironmentId}
        getLabel={getEnvironmentLabel}
        selectedIds={selectedIds}
        open={open}
        onOpenChange={setOpen}
        onSelect={onChange}
        onClear={() => onChange('')}
        clearable={clearable}
        disabled={disabled}
        placeholder={resolvedPlaceholder}
        messages={{
          noneExist: emptyMessage ?? msg('evaluations.emptyEnvironments', 'No environments yet'),
        }}
      />
    </div>
  );
}

export function MemoryStoreSelectField({
  id: providedId,
  workspaceId,
  value,
  onChange,
  label,
  ariaLabel,
  placeholder,
  disabled = false,
  clearable = false,
  allOption,
  excludeIds,
  searchPage,
}: {
  id?: string;
  workspaceId: string;
  value: string;
  onChange: (memoryStoreId: string) => void;
  label?: string;
  ariaLabel?: string;
  placeholder?: string;
  disabled?: boolean;
  clearable?: boolean;
  allOption?: { value: string; label: string };
  excludeIds?: readonly string[];
  searchPage?: (search: string, page: string | null) => Promise<AsyncResourcePage<MemoryStoreApiResponse>>;
}) {
  const { msg } = useI18n();
  const { orgUuid: workspaceOrgUuid } = useWorkspace();
  const orgUuid = resolveConsoleOrganizationUuid(undefined, workspaceOrgUuid);
  const generatedId = useId();
  const id = providedId ?? generatedId;
  const [open, setOpen] = useState(false);
  const selectedIds = useMemo(() => (value ? [value] : []), [value]);

  const listPage = useCallback((page: string | null) => listMemoryStoresPickerPage(workspaceId, page), [workspaceId]);
  const defaultSearchPage = useMemo(() => {
    if (!orgUuid) return undefined;
    return (search: string, page: string | null) =>
      searchConsoleResourcePage<MemoryStoreApiResponse>(orgUuid, workspaceId, 'memory_stores', {
        search,
        page,
        limit: PICKER_PAGE_LIMIT,
        includeArchived: false,
      });
  }, [orgUuid, workspaceId]);
  const retrieveById = useCallback(
    (memoryStoreId: string) =>
      anthropicBetaApi.memoryStores.retrieve<MemoryStoreApiResponse>(memoryStoreId, workspaceId),
    [workspaceId],
  );

  const rawPicker = useAsyncResourcePicker({
    scopeKey: consolePickerScopeKey(orgUuid, workspaceId),
    queryKeyPrefix: ['memory-store-picker'],
    enabled: open,
    selectedIds,
    listPage,
    searchPage: searchPage ?? defaultSearchPage,
    retrieveById,
    exactIdPattern: RESOURCE_ID_PATTERNS.memoryStore,
    getId: getMemoryStoreId,
    getLabel: getMemoryStoreLabel,
    isArchived: isMemoryStoreArchived,
  });

  const excludedSet = useMemo(() => new Set(excludeIds ?? []), [excludeIds]);
  const picker = useMemo(() => {
    if (!excludedSet.size) return rawPicker;
    const filteredItems = rawPicker.items.filter((item) => item.id === value || !excludedSet.has(item.id));
    const emptyState =
      filteredItems.length > 0 || rawPicker.hasNextPage
        ? rawPicker.emptyState
        : resolvePickerEmptyState({
            refused: rawPicker.refused,
            itemCount: filteredItems.length,
            isLoading: rawPicker.isLoading || rawPicker.isFetching,
            isError: rawPicker.isError,
            trimmedSearch: rawPicker.search.trim(),
          });
    return { ...rawPicker, items: filteredItems, emptyState };
  }, [rawPicker, excludedSet, value]);

  return (
    <div className="min-w-0 space-y-2">
      {label ? (
        <Label htmlFor={id} className="text-sm font-medium text-foreground">
          {label}
        </Label>
      ) : null}
      <AsyncResourceSelect
        id={id}
        ariaLabel={ariaLabel ?? label}
        picker={picker}
        getId={getMemoryStoreId}
        getLabel={getMemoryStoreLabel}
        selectedIds={selectedIds}
        open={open}
        onOpenChange={setOpen}
        onSelect={(nextId) => onChange(allOption && nextId === allOption.value ? '' : nextId)}
        onClear={() => onChange('')}
        clearable={clearable}
        disabled={disabled}
        allOption={allOption}
        placeholder={placeholder ?? msg('managedAgents.memoryStores.attach.selectStore', 'Select a memory store')}
        messages={{
          noneExist: msg('managedAgents.memoryStores.attach.noStores', 'No memory stores found'),
          noMatch: msg('managedAgents.memoryStores.attach.noStores', 'No memory stores found'),
        }}
      />
    </div>
  );
}

export function AgentFilterSelect({
  workspaceId,
  label,
  allLabel,
  value,
  open,
  menuWidthClass,
  onOpenChange,
  onSelect,
}: {
  workspaceId: string;
  label: string;
  allLabel: string;
  value: string;
  open: boolean;
  menuWidthClass?: string;
  onOpenChange: (open: boolean) => void;
  onSelect: (value: string) => void;
}) {
  const { msg } = useI18n();
  const activeAgentId = value === 'all' ? '' : value;
  const selectedIds = useMemo(() => (activeAgentId ? [activeAgentId] : []), [activeAgentId]);

  const listPage = useCallback((page: string | null) => listAgents(workspaceId, page), [workspaceId]);
  const searchPage = useCallback(
    (search: string, page: string | null) => searchAgentsByNamePage(workspaceId, search, PICKER_PAGE_LIMIT, page),
    [workspaceId],
  );
  const retrieveById = useCallback((agentId: string) => retrieveAgent(agentId, workspaceId), [workspaceId]);

  const picker = useAsyncResourcePicker({
    scopeKey: workspaceId,
    queryKeyPrefix: ['agent-filter-picker'],
    enabled: open,
    selectedIds,
    listPage,
    searchPage,
    retrieveById,
    exactIdPattern: RESOURCE_ID_PATTERNS.agent,
    getId: getAgentId,
    getLabel: getAgentLabel,
    isArchived: isAgentArchived,
  });

  const resolvedLabel = activeAgentId ? picker.resolvedSelectedMap.get(activeAgentId)?.name || activeAgentId : allLabel;

  return (
    <AsyncResourceSelect
      ariaLabel={`${label} ${resolvedLabel}`}
      picker={picker}
      getId={getAgentId}
      getLabel={getAgentLabel}
      selectedIds={selectedIds}
      open={open}
      onOpenChange={onOpenChange}
      onSelect={(nextId) => onSelect(nextId === 'all' ? 'all' : nextId)}
      placeholder={allLabel}
      allOption={{ value: 'all', label: allLabel }}
      triggerClassName="h-9 w-fit gap-2 px-3 text-foreground"
      contentClassName={menuWidthClass}
      renderTrigger={() => (
        <>
          <span className="text-muted-foreground">{label}</span>
          <span className="max-w-[180px] truncate font-medium text-foreground">{resolvedLabel}</span>
        </>
      )}
      renderOption={(agent, selected) => (
        <>
          <span className="min-w-0 flex-1">
            <span className="block truncate">{agent.name || agent.id}</span>
            <span className="block truncate text-xs text-muted-foreground">{agent.id}</span>
          </span>
          {selected ? <Check className="size-4 shrink-0" aria-hidden /> : null}
        </>
      )}
      messages={{
        searchPlaceholder: msg('managedAgents.agentPicker.search', 'Search by name or agent ID...'),
        loading: msg('managedAgents.agents.loading', 'Loading agents...'),
        error: msg('managedAgents.agentPicker.failed', 'Could not load agents.'),
        loadMore: msg('managedAgents.agentPicker.more', 'Load more'),
        noneExist: msg('managedAgents.agentPicker.empty', 'No agents found.'),
        noMatch: msg('managedAgents.agentPicker.empty', 'No agents found.'),
      }}
    />
  );
}
