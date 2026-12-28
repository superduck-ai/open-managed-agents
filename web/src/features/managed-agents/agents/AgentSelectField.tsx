import { Check } from 'lucide-react';
import { useCallback, useEffect, useId, useMemo, useState } from 'react';

import { RESOURCE_ID_PATTERNS, useAsyncResourcePicker } from '../../../shared/hooks/use-async-resource-picker';
import { useI18n } from '../../../shared/i18n';
import { AsyncResourceSelect } from '../../../shared/ui/async-resource-select';
import { Label } from '../../../shared/ui/label';
import { listAgents, retrieveAgent, searchAgentsByNamePage } from '../api';
import type { AgentApiResponse } from '../types';
import { handleInternalLinkClick } from '../utils';

const AGENT_PICKER_PAGE_LIMIT = 20;

const getAgentId = (agent: AgentApiResponse) => agent.id;
const getAgentLabel = (agent: AgentApiResponse) => agent.name || agent.id;
const isAgentArchived = (agent: AgentApiResponse) => Boolean(agent.archived_at);

function AgentFieldHeader({
  id,
  workspaceId,
  label,
  manage,
  required,
}: {
  id: string;
  workspaceId: string;
  label: string;
  manage: boolean;
  required: boolean;
}) {
  const { msg } = useI18n();
  return (
    <div className="flex items-center justify-between gap-2">
      <Label htmlFor={id}>
        {required ? <span className="text-destructive">*</span> : null}
        {required ? ' ' : null}
        {label}
      </Label>
      {manage ? (
        <a
          aria-label={msg('managedAgents.common.opensInNewTab', '{label} (opens in new tab)', {
            label: msg('managedAgents.agents.manage', 'Manage agents'),
          })}
          className="text-xs"
          href={`/workspaces/${workspaceId}/agents`}
          target="_blank"
          rel="noreferrer"
        >
          {msg('managedAgents.agents.manage', 'Manage agents')}
        </a>
      ) : null}
    </div>
  );
}

export function AgentSelectField({
  workspaceId,
  value,
  onChange,
  defaultFirst = false,
  manage = false,
  showEmptyHint = false,
  label,
  ariaLabel,
  placeholder,
  disabled = false,
  clearable = false,
  required = false,
  hideLabel = false,
  onSelectAgent,
}: {
  workspaceId: string;
  value: string;
  onChange: (id: string) => void;
  defaultFirst?: boolean;
  manage?: boolean;
  showEmptyHint?: boolean;
  label?: string;
  ariaLabel?: string;
  placeholder?: string;
  disabled?: boolean;
  clearable?: boolean;
  required?: boolean;
  hideLabel?: boolean;
  onSelectAgent?: (agent: AgentApiResponse | null) => void;
}) {
  const { msg } = useI18n();
  const id = useId();
  const [open, setOpen] = useState(false);
  const selectedIds = useMemo(() => (value ? [value] : []), [value]);

  const listPage = useCallback((page: string | null) => listAgents(workspaceId, page), [workspaceId]);
  const searchPage = useCallback(
    (search: string, page: string | null) => searchAgentsByNamePage(workspaceId, search, AGENT_PICKER_PAGE_LIMIT, page),
    [workspaceId],
  );
  const retrieveById = useCallback((agentId: string) => retrieveAgent(agentId, workspaceId), [workspaceId]);

  const picker = useAsyncResourcePicker({
    scopeKey: workspaceId,
    queryKeyPrefix: ['agent-picker'],
    enabled: open || defaultFirst || showEmptyHint,
    selectedIds,
    listPage,
    searchPage,
    retrieveById,
    exactIdPattern: RESOURCE_ID_PATTERNS.agent,
    getId: getAgentId,
    getLabel: getAgentLabel,
    isArchived: isAgentArchived,
    staleTime: 0,
    refetchOnWindowFocus: true,
  });

  const firstAgent = picker.listItems[0];
  useEffect(() => {
    if (defaultFirst && !value && !picker.debouncedSearch && firstAgent?.id) {
      onChange(firstAgent.id);
      onSelectAgent?.(firstAgent);
    }
  }, [defaultFirst, value, picker.debouncedSearch, firstAgent, onChange, onSelectAgent]);

  const showEmptyWorkspaceHint =
    showEmptyHint &&
    !picker.isLoading &&
    !picker.isFetching &&
    !picker.isError &&
    !picker.debouncedSearch &&
    picker.listItems.length === 0;
  const resolvedLabel = label ?? msg('managedAgents.common.agent', 'Agent');
  const resolvedPlaceholder = placeholder ?? msg('managedAgents.deployments.selectAgent', 'Select an agent');

  return (
    <div className="min-w-0 space-y-1.5">
      {hideLabel ? null : (
        <AgentFieldHeader id={id} workspaceId={workspaceId} label={resolvedLabel} manage={manage} required={required} />
      )}
      <AsyncResourceSelect
        id={id}
        ariaLabel={ariaLabel}
        picker={picker}
        getId={getAgentId}
        getLabel={getAgentLabel}
        selectedIds={selectedIds}
        open={open}
        onOpenChange={setOpen}
        disabled={disabled}
        clearable={clearable}
        placeholder={resolvedPlaceholder}
        onSelect={(nextId) => {
          onChange(nextId);
          onSelectAgent?.(picker.resolvedSelectedMap.get(nextId) ?? null);
        }}
        onClear={() => {
          onChange('');
          onSelectAgent?.(null);
        }}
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
      <EmptyAgentWorkspaceHint visible={showEmptyWorkspaceHint} workspaceId={workspaceId} />
    </div>
  );
}

function EmptyAgentWorkspaceHint({ visible, workspaceId }: { visible: boolean; workspaceId: string }) {
  const { msg } = useI18n();
  if (!visible) return null;
  const createAgentHref = `/workspaces/${encodeURIComponent(workspaceId || 'default')}/agents/new`;
  return (
    <p className="text-xs text-muted-foreground">
      {msg('managedAgents.agentPicker.emptyWorkspaceHint', 'No agents in this workspace yet. ')}
      <a
        href={createAgentHref}
        className="font-medium text-primary underline-offset-4 hover:underline"
        onClick={(event) => handleInternalLinkClick(event, createAgentHref)}
      >
        {msg('managedAgents.agentPicker.createFirstAgent', 'Create your first agent')} →
      </a>
    </p>
  );
}
