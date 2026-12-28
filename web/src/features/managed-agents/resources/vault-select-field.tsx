import { useQueries } from '@tanstack/react-query';
import { Check, ChevronsUpDown, CircleAlert, Plus, X } from 'lucide-react';
import { useCallback, useMemo, useState } from 'react';

import { anthropicBetaApi } from '../../../shared/api/anthropic';
import {
  consolePickerScopeKey,
  resolveConsoleOrganizationUuid,
  searchConsoleResourcePage,
} from '../../../shared/api/console-selector-search';
import {
  type AsyncResourcePage,
  RESOURCE_ID_PATTERNS,
  useAsyncResourcePicker,
} from '../../../shared/hooks/use-async-resource-picker';
import { useFormatters, useI18n } from '../../../shared/i18n';
import { cn } from '../../../shared/lib/utils';
import { AsyncResourceSelect } from '../../../shared/ui/async-resource-select';
import { Button } from '../../../shared/ui/button';
import { Checkbox } from '../../../shared/ui/checkbox';
import { Label } from '../../../shared/ui/label';
import { Popover, PopoverContent, PopoverTrigger } from '../../../shared/ui/popover';
import { Tooltip, TooltipContent, TooltipProvider, TooltipTrigger } from '../../../shared/ui/tooltip';
import { useWorkspace } from '../../../shared/workspaces/context';
import { DeploymentFieldHeader } from '../components/common';
import type { EntityOption, PageResponse, VaultApiResponse } from '../types';
import { vaultCreatedAbsoluteLabel, vaultCreatedLabel, vaultSelectionEquals } from './model';
import { useVaultCredentialSummaries } from './use-vault-credential-summaries';

const VAULT_PICKER_PAGE_LIMIT = 20;

const getVaultId = (vault: VaultApiResponse) => vault.id;
const getVaultLabel = (vault: VaultApiResponse) => vault.display_name || vault.id;
const isVaultArchived = (vault: VaultApiResponse) => Boolean(vault.archived_at);

function vaultSelectFieldId(label: string) {
  return `managed-vault-select-${label.toLowerCase().replace(/[^a-z0-9]+/g, '-')}`;
}

function listVaultPickerPage(workspaceId: string, page: string | null) {
  return anthropicBetaApi.vaults.list<VaultApiResponse>(
    {
      limit: VAULT_PICKER_PAGE_LIMIT,
      include_archived: false,
      ...(page ? { page } : {}),
    },
    workspaceId,
  ) as Promise<PageResponse<VaultApiResponse>>;
}

function optionToVault(option: EntityOption): VaultApiResponse {
  return {
    id: option.id,
    type: 'vault',
    display_name: option.label,
    created_at: option.createdAt ?? '',
    updated_at: option.createdAt ?? '',
    archived_at: null,
  };
}

export function ManagedVaultSelectField({
  readOnly = false,
  label,
  optional = false,
  workspaceId,
  selectedIds,
  options,
  searchPage,
  ...props
}: {
  label: string;
  optional?: boolean;
  workspaceId: string;
  selectedIds: string[];
  options?: EntityOption[];
  manageHref?: string;
  manageLabel?: string;
  acknowledged?: boolean;
  onAcknowledgedChange?: (value: boolean) => void;
  onChange: (value: string[]) => void;
  presentation?: 'select' | 'add';
  readOnly?: boolean;
  placeholder?: string;
  searchPage?: (search: string, page: string | null) => Promise<AsyncResourcePage<VaultApiResponse>>;
}) {
  if (readOnly) {
    return (
      <VaultSelectionReadOnly
        id={vaultSelectFieldId(label)}
        label={label}
        optional={optional}
        workspaceId={workspaceId}
        selectedIds={selectedIds}
        fallbackOptions={options}
      />
    );
  }
  return (
    <InteractiveVaultSelectField
      label={label}
      optional={optional}
      workspaceId={workspaceId}
      selectedIds={selectedIds}
      fallbackOptions={options}
      searchPage={searchPage}
      {...props}
    />
  );
}

function InteractiveVaultSelectField({
  label,
  optional = false,
  workspaceId,
  selectedIds,
  fallbackOptions,
  manageHref,
  manageLabel,
  acknowledged = false,
  onAcknowledgedChange,
  onChange,
  presentation = 'select',
  placeholder,
  searchPage,
}: {
  label: string;
  optional?: boolean;
  workspaceId: string;
  selectedIds: string[];
  fallbackOptions?: EntityOption[];
  manageHref?: string;
  manageLabel?: string;
  acknowledged?: boolean;
  onAcknowledgedChange?: (value: boolean) => void;
  onChange: (value: string[]) => void;
  presentation?: 'select' | 'add';
  placeholder?: string;
  searchPage?: (search: string, page: string | null) => Promise<AsyncResourcePage<VaultApiResponse>>;
}) {
  const { msg } = useI18n();
  const formatters = useFormatters();
  const { orgUuid: workspaceOrgUuid } = useWorkspace();
  const orgUuid = resolveConsoleOrganizationUuid(undefined, workspaceOrgUuid);
  const [open, setOpen] = useState(false);
  const id = vaultSelectFieldId(label);
  const ackId = `${id}-ack`;

  const listPage = useCallback(
    async (page: string | null) => {
      if (fallbackOptions) {
        return { data: fallbackOptions.map(optionToVault), next_page: null };
      }
      return listVaultPickerPage(workspaceId, page);
    },
    [fallbackOptions, workspaceId],
  );
  const defaultSearchPage = useMemo(() => {
    if (fallbackOptions || !orgUuid) return undefined;
    return (search: string, page: string | null) =>
      searchConsoleResourcePage<VaultApiResponse>(orgUuid, workspaceId, 'vaults', {
        search,
        page,
        limit: VAULT_PICKER_PAGE_LIMIT,
        includeArchived: false,
      });
  }, [fallbackOptions, orgUuid, workspaceId]);
  const retrieveById = useCallback(
    (vaultId: string) => anthropicBetaApi.vaults.retrieve<VaultApiResponse>(vaultId, workspaceId),
    [workspaceId],
  );

  const picker = useAsyncResourcePicker({
    scopeKey: fallbackOptions ? `static:${workspaceId}` : consolePickerScopeKey(orgUuid, workspaceId),
    queryKeyPrefix: ['vault-picker'],
    enabled: open,
    selectedIds,
    listPage,
    searchPage: searchPage ?? defaultSearchPage,
    retrieveById: fallbackOptions ? undefined : retrieveById,
    exactIdPattern: RESOURCE_ID_PATTERNS.vault,
    getId: getVaultId,
    getLabel: getVaultLabel,
    isArchived: isVaultArchived,
  });

  const visibleVaultIds = useMemo(
    () => Array.from(new Set([...selectedIds, ...picker.items.map((vault) => vault.id)])),
    [selectedIds, picker.items],
  );
  const { presentationFor } = useVaultCredentialSummaries({
    workspaceId,
    vaultIds: visibleVaultIds,
    enabled: open,
    msg,
  });

  const resolvedChips = useMemo(
    () =>
      selectedIds.map((selectedId) => {
        const vault = picker.resolvedSelectedMap.get(selectedId);
        return { id: selectedId, label: vault ? getVaultLabel(vault) : selectedId };
      }),
    [selectedIds, picker.resolvedSelectedMap],
  );

  const emptyPlaceholder =
    placeholder ?? msg('managedAgents.credentialVaults.selectOneOrMore', 'Select one or more vaults');
  const triggerLabel = resolvedChips.length ? resolvedChips.map((chip) => chip.label).join(', ') : emptyPlaceholder;
  const searchPlaceholder = msg(
    'managedAgents.credentialVaults.searchVaultsPlaceholder',
    'Search vaults by name or exact ID',
  );
  const clearLabel = msg('managedAgents.credentialVaults.clearSelection', 'Clear selected vaults');
  const loadingSummary = msg('common.loading', 'Loading...');

  const updateSelection = (nextIds: string[]) => {
    const selectionChanged = !vaultSelectionEquals(selectedIds, nextIds);
    onChange(nextIds);
    if (selectionChanged && acknowledged) {
      onAcknowledgedChange?.(false);
    }
  };

  const toggleVault = (vaultId: string) => {
    const nextIds = selectedIds.includes(vaultId)
      ? selectedIds.filter((currentId) => currentId !== vaultId)
      : [...selectedIds, vaultId];
    updateSelection(nextIds);
  };

  return (
    <div>
      {manageHref && manageLabel ? (
        <DeploymentFieldHeader
          id={id}
          label={label}
          optional={optional}
          manageHref={manageHref}
          manageLabel={manageLabel}
        />
      ) : (
        <Label htmlFor={id} className="mb-2 block text-sm font-medium text-foreground">
          {label}
        </Label>
      )}
      <TooltipProvider>
        <AsyncResourceSelect
          id={id}
          ariaLabel={label}
          mode="multiple"
          picker={picker}
          getId={getVaultId}
          getLabel={getVaultLabel}
          selectedIds={selectedIds}
          open={open}
          onOpenChange={setOpen}
          onSelect={toggleVault}
          onClear={() => updateSelection([])}
          clearable={presentation === 'select'}
          placeholder={emptyPlaceholder}
          triggerClassName={cn(
            'mt-0 gap-2 text-sm font-normal disabled:cursor-not-allowed',
            presentation === 'add'
              ? 'h-9 w-fit justify-start border-transparent bg-transparent px-2 shadow-none hover:bg-accent'
              : 'managed-resource-field h-10 w-full justify-between border-border bg-secondary px-3 hover:bg-secondary focus-visible:border-ring focus-visible:ring-0',
          )}
          contentClassName={
            presentation === 'add'
              ? 'w-[380px] max-w-[calc(100vw-3rem)]'
              : 'w-[var(--anchor-width)] min-w-[var(--anchor-width)]'
          }
          renderTrigger={() => (
            <VaultSelectTriggerContent
              presentation={presentation}
              selected={Boolean(resolvedChips.length)}
              label={triggerLabel}
            />
          )}
          renderOption={(vault, selected) => (
            <VaultOptionRow
              vault={vault}
              selected={selected}
              formatters={formatters}
              summary={presentationFor(vault.id, loadingSummary)}
            />
          )}
          messages={{
            searchPlaceholder,
            noMatch: msg('managedAgents.credentialVaults.searchEmpty', 'No vaults match your search.'),
            noneExist: msg('evaluations.emptyVaults', 'No credential vaults yet'),
            clearLabel,
          }}
        />
      </TooltipProvider>
      {presentation === 'add' && resolvedChips.length ? (
        <SelectedVaultChips
          chips={resolvedChips}
          onRemove={(vaultId) => updateSelection(selectedIds.filter((item) => item !== vaultId))}
        />
      ) : null}
      {resolvedChips.length && onAcknowledgedChange ? (
        <VaultAcknowledgementRow
          ackId={ackId}
          acknowledged={acknowledged}
          onAcknowledgedChange={onAcknowledgedChange}
        />
      ) : null}
    </div>
  );
}

function VaultOptionRow({
  vault,
  selected,
  formatters,
  summary,
}: {
  vault: VaultApiResponse;
  selected: boolean;
  formatters: ReturnType<typeof useFormatters>;
  summary: { trailing: string; detail: string };
}) {
  const createdRelative = vault.created_at
    ? vaultCreatedLabel(vault.created_at, formatters.relativeTime, formatters.date)
    : '';
  const createdAbsolute = vault.created_at ? vaultCreatedAbsoluteLabel(vault.created_at, formatters.date) : '';
  return (
    <div className="flex w-full min-w-0 items-start gap-2 py-0.5">
      <span
        className={cn(
          'mt-0.5 flex size-4 shrink-0 items-center justify-center rounded border-[0.5px] border-border',
          selected && 'border-primary bg-primary text-primary-foreground',
        )}
        aria-hidden
      >
        {selected ? <Check className="size-3" /> : null}
      </span>
      <span className="min-w-0 flex-1">
        <span className="block truncate text-sm text-foreground">{getVaultLabel(vault)}</span>
        {createdRelative ? (
          <Tooltip>
            <TooltipTrigger
              render={<span className="block truncate text-xs text-muted-foreground">{createdRelative}</span>}
            />
            <TooltipContent>{createdAbsolute}</TooltipContent>
          </Tooltip>
        ) : null}
      </span>
      <Tooltip>
        <TooltipTrigger
          render={
            <span className="max-w-[40%] shrink-0 truncate text-right text-xs text-muted-foreground">
              {summary.trailing}
            </span>
          }
        />
        <TooltipContent className="max-w-xs whitespace-pre-line">{summary.detail}</TooltipContent>
      </Tooltip>
    </div>
  );
}

function SelectedVaultChips({
  chips,
  onRemove,
}: {
  chips: Array<{ id: string; label: string }>;
  onRemove: (id: string) => void;
}) {
  const { msg } = useI18n();
  return (
    <div className="mt-2 flex flex-wrap gap-2">
      {chips.map((chip) => (
        <span
          key={chip.id}
          className="inline-flex max-w-full items-center gap-2 rounded-md border-[0.5px] border-border bg-secondary py-1 pl-2 text-sm"
        >
          <span className="truncate">{chip.label}</span>
          <Button
            type="button"
            variant="ghost"
            size="icon-xs"
            aria-label={msg('managedAgents.credentialVaults.removeVault', 'Remove {name}', { name: chip.label })}
            onClick={() => onRemove(chip.id)}
          >
            <X aria-hidden />
          </Button>
        </span>
      ))}
    </div>
  );
}

function VaultAcknowledgementRow({
  ackId,
  acknowledged,
  onAcknowledgedChange,
}: {
  ackId: string;
  acknowledged: boolean;
  onAcknowledgedChange: (value: boolean) => void;
}) {
  const { msg } = useI18n();
  const ackTitle = msg('managedAgents.credentialVaults.sessionAck.title', 'I own or am authorized to use this vault.');
  const ackDescription = msg(
    'managedAgents.credentialVaults.sessionAck.description',
    'I understand this means this agent can assume the identity granted by this vault.',
  );
  return (
    <div className="mt-3 flex items-start gap-2">
      <Checkbox
        id={ackId}
        checked={acknowledged}
        aria-label={`${ackTitle} ${ackDescription}`}
        className="mt-0.5"
        onCheckedChange={(checked) => onAcknowledgedChange(checked === true)}
      />
      <Label
        htmlFor={ackId}
        className="cursor-pointer flex-col items-start gap-0.5 text-sm font-normal leading-5 text-foreground"
      >
        <span>{ackTitle}</span>
        <span className="text-muted-foreground">{ackDescription}</span>
      </Label>
    </div>
  );
}

function VaultSelectionReadOnly({
  id,
  label,
  optional,
  workspaceId,
  selectedIds,
  fallbackOptions,
}: {
  id: string;
  label: string;
  optional: boolean;
  workspaceId: string;
  selectedIds: string[];
  fallbackOptions?: EntityOption[];
}) {
  const { msg } = useI18n();
  const fallbackMap = useMemo(
    () => new Map((fallbackOptions ?? []).map((option) => [option.id, option.label])),
    [fallbackOptions],
  );
  const queries = useQueries({
    queries: selectedIds.map((vaultId) => ({
      queryKey: ['vault-picker', 'selected', workspaceId, vaultId],
      queryFn: () => anthropicBetaApi.vaults.retrieve<VaultApiResponse>(vaultId, workspaceId),
      enabled: Boolean(workspaceId && vaultId && !fallbackMap.has(vaultId)),
      staleTime: 60_000,
      retry: false,
    })),
  });
  const options = selectedIds.map((vaultId, index) => ({
    id: vaultId,
    label: fallbackMap.get(vaultId) ?? queries[index]?.data?.display_name ?? vaultId,
  }));

  return (
    <div>
      <DeploymentFieldHeader id={id} label={label} optional={optional} accessory={<VaultLockedHint />} />
      {options.length ? (
        <div className="flex flex-wrap gap-2">
          {options.map((option) => (
            <span
              key={option.id}
              className="inline-flex max-w-full items-center rounded-md border-[0.5px] border-border bg-secondary px-2 py-1 text-sm"
            >
              <span className="truncate">{option.label}</span>
            </span>
          ))}
        </div>
      ) : (
        <p id={id} className="text-sm text-muted-foreground">
          {msg('managedAgents.credentialVaults.emptyTitle', 'No vaults yet')}
        </p>
      )}
    </div>
  );
}

function VaultLockedHint() {
  const { msg } = useI18n();
  const label = msg('managedAgents.credentialVaults.sessionLocked.label', "Why vaults can't be changed");
  return (
    <Popover>
      <PopoverTrigger
        render={
          <Button
            type="button"
            variant="ghost"
            size="icon-xs"
            className="size-4 text-muted-foreground hover:text-foreground"
            aria-label={label}
          />
        }
      >
        <CircleAlert className="size-3.5" aria-hidden />
      </PopoverTrigger>
      <PopoverContent align="start" className="w-64 text-sm leading-5">
        {msg(
          'managedAgents.credentialVaults.sessionLocked.description',
          "Vaults are attached when the session is created and can't be changed afterward. Create a new session to use a different vault.",
        )}
      </PopoverContent>
    </Popover>
  );
}

function VaultSelectTriggerContent({
  presentation,
  selected,
  label,
}: {
  presentation: 'select' | 'add';
  selected: boolean;
  label: string;
}) {
  const { msg } = useI18n();
  if (presentation === 'add') {
    return (
      <>
        <Plus className="size-4" aria-hidden />
        <span>{msg('managedAgents.credentialVaults.addVault', 'Add vault')}</span>
      </>
    );
  }
  return (
    <>
      <span className={cn('min-w-0 flex-1 truncate text-left', selected ? 'text-foreground' : 'text-muted-foreground')}>
        {label}
      </span>
      {selected ? null : <ChevronsUpDown className="size-4 shrink-0 opacity-50" aria-hidden />}
    </>
  );
}
