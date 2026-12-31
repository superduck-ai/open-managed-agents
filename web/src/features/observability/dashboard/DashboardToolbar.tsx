import { useQuery } from '@tanstack/react-query';
import { Check, ChevronDown, X } from 'lucide-react';
import { useCallback, useMemo, useState, type ReactNode } from 'react';
import { RESOURCE_ID_PATTERNS, useAsyncResourcePicker } from '../../../shared/hooks/use-async-resource-picker';
import { useI18n } from '../../../shared/i18n';
import { AsyncResourceSelect } from '../../../shared/ui/async-resource-select';
import { Button } from '../../../shared/ui/button';
import { ButtonGroup } from '../../../shared/ui/button-group';
import {
  DropdownMenu,
  DropdownMenuCheckboxItem,
  DropdownMenuContent,
  DropdownMenuTrigger,
} from '../../../shared/ui/dropdown-menu';
import { listAgents, listAgentVersions, retrieveAgent, searchAgentsByNamePage } from '../../managed-agents/api';
import type { AgentApiResponse } from '../../managed-agents/types';
import { ScopeCombobox, type ScopeOption } from './ScopeCombobox';

const OBSERVABILITY_AGENT_PAGE_LIMIT = 20;

const getAgentId = (agent: AgentApiResponse) => agent.id;
const getAgentLabel = (agent: AgentApiResponse) => agent.name || agent.id;
const isAgentArchived = (agent: AgentApiResponse) => Boolean(agent.archived_at);

function AgentVariable({
  workspaceId,
  agentId,
  onChange,
}: {
  workspaceId: string;
  agentId: string;
  onChange: (agentId: string) => void;
}) {
  const { msg } = useI18n();
  const [open, setOpen] = useState(false);
  const selectedIds = useMemo(() => (agentId ? [agentId] : []), [agentId]);

  const listPage = useCallback((page: string | null) => listAgents(workspaceId, page), [workspaceId]);
  const searchPage = useCallback(
    (search: string, page: string | null) =>
      searchAgentsByNamePage(workspaceId, search, OBSERVABILITY_AGENT_PAGE_LIMIT, page),
    [workspaceId],
  );
  const retrieveById = useCallback((id: string) => retrieveAgent(id, workspaceId), [workspaceId]);

  const picker = useAsyncResourcePicker({
    scopeKey: workspaceId,
    queryKeyPrefix: ['observability-agents'],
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

  const label = msg('observability.agent', 'Agent');
  const allLabel = msg('observability.allAgents', 'All agents');

  return (
    <ButtonGroup>
      <AsyncResourceSelect
        ariaLabel={label}
        picker={picker}
        getId={getAgentId}
        getLabel={getAgentLabel}
        selectedIds={selectedIds}
        open={open}
        onOpenChange={setOpen}
        onSelect={(nextId) => onChange(nextId === '__all__' ? '' : nextId)}
        placeholder={allLabel}
        allOption={{ value: '__all__', label: allLabel }}
        triggerClassName="h-9 w-52 justify-between font-normal"
        contentClassName="w-80"
        renderOption={(agent, selected) => (
          <>
            <Check className={selected ? 'size-3.5 opacity-100' : 'size-3.5 opacity-0'} aria-hidden />
            <span className="min-w-0 flex-1 truncate">{agent.name || agent.id}</span>
            <span className="max-w-32 shrink-0 truncate font-mono text-xs text-muted-foreground">{agent.id}</span>
          </>
        )}
        messages={{
          searchPlaceholder: msg('observability.searchAgents', 'Search agents'),
          noneExist: msg('observability.noAgents', 'No agents found'),
          noMatch: msg('observability.noAgents', 'No agents found'),
          loadMore: msg('managedAgents.agentPicker.more', 'Load more'),
        }}
      />
      {agentId ? (
        <Button
          type="button"
          variant="outline"
          size="icon"
          aria-label={msg('observability.clearFilter', 'Clear {label}', { label })}
          onClick={() => onChange('')}
        >
          <X aria-hidden />
        </Button>
      ) : null}
    </ButtonGroup>
  );
}

export function FilterVariable({
  kind,
  value,
  options,
  onChange,
}: {
  kind: 'models' | 'tools';
  value: string;
  options: string[];
  onChange: (value: string) => void;
}) {
  const { msg } = useI18n();
  const models = kind === 'models';
  return (
    <ScopeCombobox
      label={models ? msg('observability.model', 'Model') : msg('observability.tool', 'Tool')}
      value={value}
      allLabel={models ? msg('observability.allModels', 'All models') : msg('observability.allTools', 'All tools')}
      searchPlaceholder={
        models ? msg('observability.searchModels', 'Search models') : msg('observability.searchTools', 'Search tools')
      }
      emptyLabel={msg('observability.noOptions', 'No matches')}
      options={options.map((option) => ({ value: option, label: option }))}
      onChange={onChange}
    />
  );
}

export function SessionVariable({
  sessionId,
  options,
  loading,
  onChange,
}: {
  sessionId: string;
  options: ScopeOption[];
  loading: boolean;
  onChange: (sessionId: string) => void;
}) {
  const { msg } = useI18n();
  return (
    <ScopeCombobox
      label={msg('observability.session', 'Session')}
      value={sessionId}
      allLabel={msg('observability.allSessions', 'All sessions')}
      searchPlaceholder={msg('observability.searchSessions', 'Search or paste a session ID (sesn_…)')}
      emptyLabel={msg('observability.noSessions', 'No sessions in this time range')}
      options={options}
      loading={loading}
      customPrefix="sesn_"
      onChange={onChange}
    />
  );
}

function VersionSelect({
  workspaceId,
  agentId,
  versions,
  onChange,
}: {
  workspaceId: string;
  agentId: string;
  versions: number[];
  onChange: (versions: number[]) => void;
}) {
  const { msg } = useI18n();
  const history = useQuery({
    queryKey: ['observability-agent-versions', workspaceId, agentId],
    queryFn: () => listAgentVersions(agentId, workspaceId),
    enabled: !!workspaceId && !!agentId,
  });
  const options = [...new Set((history.data?.data ?? []).map((agent) => agent.version))].sort((a, b) => b - a);
  const label = versions.length
    ? versions.map((version) => `v${version}`).join(', ')
    : msg('observability.allVersions', 'All versions');
  return (
    <DropdownMenu>
      <DropdownMenuTrigger
        render={<Button variant="outline" className="w-40 justify-between font-normal" />}
        aria-label={msg('observability.version', 'Version')}
      >
        <span className="truncate">{label}</span>
        <ChevronDown className="size-4 opacity-60" aria-hidden />
      </DropdownMenuTrigger>
      <DropdownMenuContent>
        {options.map((version) => (
          <DropdownMenuCheckboxItem
            key={version}
            checked={versions.includes(version)}
            onCheckedChange={(checked) =>
              onChange(
                checked
                  ? [...versions, version].sort((a, b) => a - b)
                  : versions.filter((current) => current !== version),
              )
            }
          >
            v{version}
          </DropdownMenuCheckboxItem>
        ))}
      </DropdownMenuContent>
    </DropdownMenu>
  );
}

export function DashboardToolbar({
  workspaceId,
  agentId,
  fixedAgent,
  versions,
  session,
  filter,
  timeControls,
  onAgentChange,
  onVersionsChange,
}: {
  workspaceId: string;
  agentId: string;
  fixedAgent: boolean;
  versions: number[];
  session: ReactNode;
  filter?: ReactNode;
  timeControls: ReactNode;
  onAgentChange: (agentId: string) => void;
  onVersionsChange: (versions: number[]) => void;
}) {
  return (
    <div className="flex flex-wrap items-center justify-between gap-x-4 gap-y-2">
      <div className="flex min-w-0 flex-wrap items-center gap-2">
        {!fixedAgent && <AgentVariable workspaceId={workspaceId} agentId={agentId} onChange={onAgentChange} />}
        {session}
        {agentId && (
          <VersionSelect workspaceId={workspaceId} agentId={agentId} versions={versions} onChange={onVersionsChange} />
        )}
        {filter}
      </div>
      <div className="flex min-w-0 flex-wrap items-center gap-2">{timeControls}</div>
    </div>
  );
}
