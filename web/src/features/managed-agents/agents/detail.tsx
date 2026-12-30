import { useFormatters, useI18n } from '../../../shared/i18n';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { Alert, AlertDescription, AlertTitle } from '../../../shared/ui/alert';
import { Badge } from '../../../shared/ui/badge';
import { Button, ButtonLink } from '../../../shared/ui/button';
import { Card } from '../../../shared/ui/card';
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from '../../../shared/ui/collapsible';
import {
  Dialog,
  DialogClose,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from '../../../shared/ui/dialog';
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from '../../../shared/ui/dropdown-menu';
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '../../../shared/ui/select';
import { toast } from '../../../shared/ui/sonner';
import { Tabs, TabsContent, TabsList, TabsTrigger } from '../../../shared/ui/tabs';
import { useWorkspace } from '../../../shared/workspaces/context';
import clsx from 'clsx';
import {
  AlertCircle,
  Archive,
  ArrowUpRight,
  CalendarClock,
  ChevronDown,
  ChevronLeft,
  ChevronRight,
  Copy,
  MoreVertical,
  Pencil,
  Play,
  Plus,
  Sparkles,
  X,
} from 'lucide-react';
import { type ReactNode, useCallback, useEffect, useMemo, useState } from 'react';
import { agentEditConfig, agentEditSaveErrorMessage, buildAgentUpdateInput } from '../agentConfig';
import {
  archiveAgent,
  createAgentDetailDeployment,
  listAgentDetailDeployments,
  listAgentDetailSessions,
  listAgentVersions,
  retrieveAgent,
  retrieveAgentSkill,
  runDeployment,
  updateAgentDetail,
  type AgentSkillApiResponse,
} from '../api';
import { ManagedDetailBreadcrumb } from '../components/breadcrumbs';
import { ResourceNotFound, useResourceMissingCopy } from '../components/resource-not-found';
import { CopyButton } from '../../../shared/ui/copy-button';
import {
  ConfirmAgentsArchiveDialog,
  ManagedRetryErrorAlert,
  StatusPill,
  useScopedLastSuccessfulPage,
} from '../components/common';
import { managedColumnLabel } from '../labels';
import { DeploymentRunsPanel } from '../resources/detail';
import { ManagedEntityDialog } from '../resources/dialogs';
import { deploymentAgentVersion, localizedDeploymentTrigger, localizedEntityStatusLabel } from '../resources/model';
import {
  type AgentApiResponse,
  type AgentDetailCreatedFilter,
  type AgentDetailStatusFilter,
  type AgentDetailTab,
  type AgentDetailVersionFilter,
  type DeploymentApiResponse,
  type PageCursor,
  type SessionApiResponse,
} from '../types';
import { agentDetailHref, compactEntityId, copyText, errorMessage, navigateToInternalHref } from '../utils';
import {
  agentDetailDeploymentFromSearch,
  agentDetailSessionCreatedFromSearch,
  agentDetailSessionDeploymentFromSearch,
  agentDetailSessionStatusFromSearch,
  agentDetailSessionVersionFromSearch,
  agentDetailTabFromSearch,
  agentDetailVersionFromSearch,
  agentSkillId,
  agentSkillLabel,
  agentSkillRequestedVersion,
  agentSkillSnapshotSource,
  agentSkillSnapshotTitle,
  ensureArray,
  formatAgentSkillSource,
  formatDetailDate,
  formatInteger,
  latestAgentVersion,
  relativeTime,
  sessionTokenUsage,
  sessionVersionLabel,
  sortAgentVersions,
  uniqueVersionNumbers,
  writeAgentSessionFiltersToUrl,
} from './model';
import { ObservabilityPage } from '../../observability/ObservabilityPage';
import { AgentToolsSection } from './tools/AgentToolsSection';
import { hasConfiguredAgentTools } from './tools/model';
import { listCreateAgentModels } from './create-dialog-api';
import { CreateDialogConfigEditor } from './create-dialog-config-editor';
import { AgentConfigRenderedEditor } from './create-dialog-rendered';
import { AgentModelSummary } from './model-summary';
import { useAgentEditDraft } from './use-agent-edit-draft';
import { AgentStartSessionDialog } from './AgentStartSessionDialog';
import {
  agentDetailScopePrefix,
  invalidateAgentsCaches,
  invalidateManagedEntitiesCache,
  keepScopedPreviousData,
  MANAGED_LIST_STALE_TIME_MS,
  syncArchivedAgentDetailCache,
} from '../query-keys';

type AgentDetailSnapshot = {
  agent: AgentApiResponse;
  configAgent: AgentApiResponse | null;
  configLoadError: string | null;
  versions: AgentApiResponse[];
};

const emptyAgentDetailVersions: AgentApiResponse[] = [];
const emptyAgentDetailSessions: SessionApiResponse[] = [];
const emptyAgentDetailDeployments: DeploymentApiResponse[] = [];

async function fetchAgentDetailSnapshot(
  agentId: string,
  workspaceId: string,
  selectedVersion: number | null,
): Promise<AgentDetailSnapshot> {
  const latestAgentPromise = retrieveAgent(agentId, workspaceId, null);
  const selectedAgentPromise = selectedVersion
    ? retrieveAgent(agentId, workspaceId, selectedVersion)
        .then((value) => ({ value }))
        .catch((error: unknown) => ({ error }))
    : latestAgentPromise.then((value) => ({ value }));
  const [loadedAgent, selectedAgentResult, versionPage] = await Promise.all([
    latestAgentPromise,
    selectedAgentPromise,
    listAgentVersions(agentId, workspaceId),
  ]);
  return {
    agent: loadedAgent,
    configAgent: 'error' in selectedAgentResult ? null : selectedAgentResult.value,
    configLoadError: 'error' in selectedAgentResult ? errorMessage(selectedAgentResult.error) : null,
    versions: sortAgentVersions(versionPage.data ?? [], loadedAgent),
  };
}

async function fetchAgentSkillDetails(workspaceId: string, skillIds: string[]) {
  const results = await Promise.all(
    skillIds.map(async (skillId) => {
      try {
        return { skillId, detail: await retrieveAgentSkill(skillId, workspaceId), ok: true as const };
      } catch {
        return { skillId, ok: false as const };
      }
    }),
  );
  const detailsById: Record<string, AgentSkillApiResponse> = {};
  const errorsById: Record<string, true> = {};
  results.forEach((result) => {
    if (result.ok) {
      detailsById[result.skillId] = result.detail;
    } else {
      errorsById[result.skillId] = true;
    }
  });
  return { detailsById, errorsById };
}

function selectAgentDetailState(detailQuery: {
  data?: AgentDetailSnapshot;
  isPending: boolean;
  isError: boolean;
  error: unknown;
}) {
  return {
    agent: detailQuery.data?.agent ?? null,
    configAgent: detailQuery.data?.configAgent ?? null,
    configLoadError: detailQuery.data?.configLoadError ?? null,
    versions: detailQuery.data?.versions ?? emptyAgentDetailVersions,
    loading: detailQuery.isPending,
    loadError: detailQuery.isError && !detailQuery.data ? errorMessage(detailQuery.error) : null,
  };
}

export function AgentDetailPage({ agentId, routeWorkspaceId }: { agentId: string; routeWorkspaceId?: string }) {
  const { msg, locale } = useI18n();
  const queryClient = useQueryClient();
  const { activeWorkspaceId, orgUuid } = useWorkspace();
  const workspaceId = routeWorkspaceId || activeWorkspaceId;
  const orgKey = orgUuid ?? '';
  const [selectedVersion, setSelectedVersion] = useState<number | null>(() => agentDetailVersionFromSearch());
  const [detailTab, setDetailTab] = useState<AgentDetailTab>(() => agentDetailTabFromSearch());
  const [editOpen, setEditOpen] = useState(false);
  const [startSessionOpen, setStartSessionOpen] = useState(false);
  const [deploymentCreateRequest, setDeploymentCreateRequest] = useState(0);
  const [confirmArchiveOpen, setConfirmArchiveOpen] = useState(false);
  const [archiving, setArchiving] = useState(false);

  const detailScopeKey = useMemo(
    () => agentDetailScopePrefix(orgKey, workspaceId, agentId),
    [orgKey, workspaceId, agentId],
  );
  const detailQueryKey = useMemo(
    () => [...detailScopeKey, selectedVersion] as const,
    [detailScopeKey, selectedVersion],
  );
  const detailQuery = useQuery({
    queryKey: detailQueryKey,
    queryFn: () => fetchAgentDetailSnapshot(agentId, workspaceId, selectedVersion),
    staleTime: MANAGED_LIST_STALE_TIME_MS,
    retry: false,
  });
  const { agent, configAgent, configLoadError, versions, loading, loadError } = selectAgentDetailState(detailQuery);

  const listHref = `/workspaces/${encodeURIComponent(workspaceId || 'default')}/agents`;
  const latestVersion = latestAgentVersion(versions, agent);
  const activeVersion = selectedVersion ?? configAgent?.version ?? agent?.version ?? latestVersion;
  const canEdit = Boolean(agent && !agent.archived_at);

  const writeDetailUrl = (
    tab: AgentDetailTab,
    version: number | null,
    options: { createDeployment?: boolean } = {},
  ) => {
    if (typeof window === 'undefined') {
      return;
    }
    const url = new URL(window.location.href);
    url.searchParams.set('tab', tab);
    if (version) {
      url.searchParams.set('version_id', String(version));
    } else {
      url.searchParams.delete('version_id');
    }
    if (options.createDeployment) {
      url.searchParams.set('create_deployment', '1');
    } else {
      url.searchParams.delete('create_deployment');
    }
    window.history.replaceState(null, '', `${url.pathname}${url.search}${url.hash}`);
  };

  const selectTab = (tab: AgentDetailTab, options: { createDeployment?: boolean } = {}) => {
    setDetailTab(tab);
    writeDetailUrl(tab, selectedVersion, options);
  };

  const handleSaved = (updated: AgentApiResponse) => {
    queryClient.setQueryData<AgentDetailSnapshot>([...detailScopeKey, null], (current) => ({
      agent: updated,
      configAgent: updated,
      configLoadError: null,
      versions: sortAgentVersions(current?.versions ?? [], updated),
    }));
    setSelectedVersion(null);
    writeDetailUrl(detailTab, null);
    setEditOpen(false);
    toast.success(msg('managedAgents.agents.toastUpdated', 'Agent updated'));
    void queryClient.invalidateQueries({ queryKey: detailScopeKey, refetchType: 'none' });
    void invalidateAgentsCaches(queryClient, workspaceId);
  };

  const handleSelectVersion = (version: number) => {
    const nextVersion = version === latestVersion ? null : version;
    setSelectedVersion(nextVersion);
    writeDetailUrl(detailTab, nextVersion);
  };

  const handleCreateDeploymentAction = () => {
    setDeploymentCreateRequest((value) => value + 1);
    selectTab('deployments', { createDeployment: true });
  };

  const handleArchiveAgent = async () => {
    if (!agent || archiving) {
      return;
    }
    setArchiving(true);
    try {
      const archived = await archiveAgent(agent.id, workspaceId);
      await syncArchivedAgentDetailCache(
        queryClient,
        orgKey,
        workspaceId,
        agent.id,
        archived.archived_at ?? new Date().toISOString(),
        archived,
      );
      void invalidateAgentsCaches(queryClient, workspaceId);
      toast.success(msg('managedAgents.agents.toastArchived', 'Agent archived'));
      setConfirmArchiveOpen(false);
    } catch (error) {
      toast.error(errorMessage(error));
    } finally {
      setArchiving(false);
    }
  };

  if (loading) {
    return (
      <section className="min-h-[calc(100vh-48px)] text-foreground">
        <ManagedDetailBreadcrumb listHref={listHref} listLabel={msg('managedAgents.agents.title', 'Agents')} />
        <div className="mt-14 text-sm text-muted-foreground">
          {msg('managedAgents.agents.loadingSingle', 'Loading agent...')}
        </div>
      </section>
    );
  }

  if (!agent || loadError) {
    return <AgentNotFound agentId={agentId} listHref={listHref} loadError={loadError} />;
  }

  return (
    <section className="min-h-[calc(100vh-48px)] text-foreground">
      <ManagedDetailBreadcrumb
        listHref={listHref}
        listLabel={msg('managedAgents.agents.title', 'Agents')}
        currentLabel={agent.name || agent.id}
        className="mb-5"
      />

      <header className="mb-7 flex flex-wrap items-start justify-between gap-4">
        <div className="min-w-0 flex-1 basis-full sm:basis-0">
          <div className="flex flex-wrap items-center gap-3">
            <h1 className="min-w-0 break-words text-2xl font-semibold leading-tight text-foreground">
              {agent.name || msg('managedAgents.agents.untitled', 'Untitled agent')}
            </h1>
            <StatusPill>
              {agent.archived_at ? msg('common.archived', 'Archived') : msg('common.active', 'Active')}
            </StatusPill>
          </div>
          <div className="mt-3 flex flex-wrap items-center gap-3 text-sm text-muted-foreground">
            <Button
              type="button"
              aria-label={msg('common.copyId', 'Copy ID')}
              variant="outline"
              size="xs"
              className="max-w-full font-sans text-xs sm:max-w-[360px] text-foreground"
              onClick={() => void copyText(agent.id)}
            >
              <Copy className="size-3.5 shrink-0 text-muted-foreground" aria-hidden />
              <span className="truncate">{agent.id}</span>
            </Button>
            <span>
              {msg('managedAgents.common.lastUpdatedAt', 'Last updated {date}', {
                date: formatDetailDate(agent.updated_at, locale),
              })}
            </span>
          </div>
          {agent.description ? (
            <p className="mt-3 max-w-[920px] break-words text-sm leading-5 text-muted-foreground">
              {agent.description}
            </p>
          ) : null}
        </div>
        <div className="flex shrink-0 items-center gap-2">
          <Button type="button" disabled={!canEdit} size="lg" onClick={() => setEditOpen(true)}>
            <Pencil className="size-4" aria-hidden />
            {msg('common.edit', 'Edit')}
          </Button>
          <DropdownMenu>
            <DropdownMenuTrigger
              render={
                <Button
                  type="button"
                  variant="outline"
                  size="icon-lg"
                  aria-label={msg('managedAgents.common.moreActions', 'More actions')}
                  className="text-foreground"
                />
              }
            >
              <MoreVertical className="size-4" aria-hidden />
            </DropdownMenuTrigger>
            <DropdownMenuContent align="end" className="w-52 bg-popover">
              <DropdownMenuItem
                disabled={Boolean(agent.archived_at)}
                onClick={() => {
                  setStartSessionOpen(true);
                }}
              >
                <Play className="size-4" aria-hidden />
                {msg('managedAgents.sessions.startSession', 'Start session')}
              </DropdownMenuItem>
              <DropdownMenuItem
                disabled={Boolean(agent.archived_at)}
                onClick={() => {
                  navigateToInternalHref(`${agentDetailHref(workspaceId, agent.id)}/guided-edit`);
                }}
              >
                <Sparkles className="size-4" aria-hidden />
                {msg('managedAgents.agents.guidedEdit', 'Guided edit')}
              </DropdownMenuItem>
              <DropdownMenuItem disabled={Boolean(agent.archived_at)} onClick={handleCreateDeploymentAction}>
                <CalendarClock className="size-4" aria-hidden />
                {msg('managedAgents.deployments.createDeployment', 'Create deployment')}
              </DropdownMenuItem>
              <DropdownMenuSeparator />
              <DropdownMenuItem
                variant="destructive"
                disabled={Boolean(agent.archived_at)}
                onClick={() => {
                  setConfirmArchiveOpen(true);
                }}
              >
                <Archive className="size-4" aria-hidden />
                {msg('common.archive', 'Archive')}
              </DropdownMenuItem>
            </DropdownMenuContent>
          </DropdownMenu>
        </div>
      </header>

      <Tabs value={detailTab} onValueChange={(nextValue) => selectTab(nextValue as AgentDetailTab)} className="gap-0">
        <TabsList
          variant="line"
          aria-label={msg('managedAgents.agents.detail.sections', 'Agent detail sections')}
          className="mb-6 group-data-[orientation=horizontal]/tabs:h-11 w-full justify-start gap-6 rounded-none border-b-[0.5px] border-border p-0"
        >
          <TabsTrigger
            value="config"
            className="h-full flex-none rounded-none border-0 px-0 text-sm font-semibold text-muted-foreground hover:bg-transparent hover:text-foreground data-active:bg-transparent data-active:text-foreground data-active:shadow-none group-data-[orientation=horizontal]/tabs:after:bottom-0 group-data-[orientation=horizontal]/tabs:after:h-[0.5px]"
          >
            {msg('managedAgents.common.agent', 'Agent')}
          </TabsTrigger>
          <TabsTrigger
            value="sessions"
            className="h-full flex-none rounded-none border-0 px-0 text-sm font-semibold text-muted-foreground hover:bg-transparent hover:text-foreground data-active:bg-transparent data-active:text-foreground data-active:shadow-none group-data-[orientation=horizontal]/tabs:after:bottom-0 group-data-[orientation=horizontal]/tabs:after:h-[0.5px]"
          >
            {msg('managedAgents.sessions.title', 'Sessions')}
          </TabsTrigger>
          <TabsTrigger
            value="deployments"
            className="h-full flex-none rounded-none border-0 px-0 text-sm font-semibold text-muted-foreground hover:bg-transparent hover:text-foreground data-active:bg-transparent data-active:text-foreground data-active:shadow-none group-data-[orientation=horizontal]/tabs:after:bottom-0 group-data-[orientation=horizontal]/tabs:after:h-[0.5px]"
          >
            {msg('managedAgents.deployments.title', 'Deployments')}
          </TabsTrigger>
          <TabsTrigger
            value="observability"
            className="h-full flex-none rounded-none border-0 px-0 text-sm font-semibold text-muted-foreground hover:bg-transparent hover:text-foreground data-active:bg-transparent data-active:text-foreground data-active:shadow-none group-data-[orientation=horizontal]/tabs:after:bottom-0 group-data-[orientation=horizontal]/tabs:after:h-[0.5px]"
          >
            {msg('managedAgents.observability.title', 'Observability')}
          </TabsTrigger>
        </TabsList>

        <TabsContent value="config" className="mt-0">
          {detailTab === 'config' ? (
            configLoadError ? (
              <AgentDetailErrorAlert
                title={msg('managedAgents.agents.detail.versionNotFound', 'Agent version not found')}
                className="max-w-xl"
              >
                {configLoadError ||
                  msg('managedAgents.agents.detail.versionLoadFailed', 'Failed to load agent version')}
              </AgentDetailErrorAlert>
            ) : (
              <AgentConfigTab
                agent={configAgent ?? agent}
                orgUuid={orgUuid ?? ''}
                workspaceId={workspaceId}
                versions={versions}
                activeVersion={activeVersion}
                latestVersion={latestVersion}
                onSelectVersion={handleSelectVersion}
              />
            )
          ) : null}
        </TabsContent>

        <TabsContent value="sessions" className="mt-0">
          {detailTab === 'sessions' ? (
            <AgentSessionsTab agentId={agent.id} workspaceId={workspaceId} versions={versions} />
          ) : null}
        </TabsContent>

        <TabsContent value="deployments" className="mt-0">
          {detailTab === 'deployments' ? (
            <AgentDeploymentsTab
              agent={agent}
              workspaceId={workspaceId}
              createRequest={deploymentCreateRequest}
              onCreateRequestHandled={() => {
                setDeploymentCreateRequest(0);
                writeDetailUrl('deployments', selectedVersion);
              }}
            />
          ) : null}
        </TabsContent>

        <TabsContent value="observability" className="mt-0">
          {detailTab === 'observability' ? (
            <ObservabilityPage key={workspaceId} scope={{ kind: 'agent', agentId: agent.id }} />
          ) : null}
        </TabsContent>
      </Tabs>

      {editOpen ? (
        <AgentEditDialog
          agent={agentEditSource(configAgent, agent)}
          baselineVersion={agent.version}
          orgUuid={orgUuid}
          workspaceId={workspaceId}
          onClose={() => setEditOpen(false)}
          onSaved={handleSaved}
        />
      ) : null}
      {startSessionOpen ? (
        <AgentStartSessionDialog agent={agent} workspaceId={workspaceId} onClose={() => setStartSessionOpen(false)} />
      ) : null}
      {confirmArchiveOpen ? (
        <ConfirmAgentsArchiveDialog
          count={1}
          busy={archiving}
          onCancel={() => setConfirmArchiveOpen(false)}
          onConfirm={() => void handleArchiveAgent()}
        />
      ) : null}
    </section>
  );
}

function agentEditSource(configAgent: AgentApiResponse | null, latestAgent: AgentApiResponse) {
  return configAgent ?? latestAgent;
}

export function AgentConfigTab({
  agent,
  orgUuid,
  workspaceId,
  versions,
  activeVersion,
  latestVersion,
  onSelectVersion,
}: {
  agent: AgentApiResponse;
  orgUuid: string;
  workspaceId: string;
  versions: AgentApiResponse[];
  activeVersion: number;
  latestVersion: number;
  onSelectVersion: (version: number) => void;
}) {
  const { msg } = useI18n();
  const skills = ensureArray(agent.skills);
  const skillRefs = useMemo(
    () =>
      skills.map((skill, index) => ({
        key: `${agentSkillLabel(skill)}-${index}`,
        id: agentSkillId(skill),
        fallbackLabel: agentSkillLabel(skill),
        requestedVersion: agentSkillRequestedVersion(skill),
        snapshotSource: agentSkillSnapshotSource(skill),
        snapshotTitle: agentSkillSnapshotTitle(skill),
      })),
    [skills],
  );
  const skillIdsKey = useMemo(
    () => Array.from(new Set(skillRefs.map((skill) => skill.id).filter(Boolean))).join('\u0000'),
    [skillRefs],
  );
  const skillIds = useMemo(() => (skillIdsKey ? skillIdsKey.split('\u0000') : []), [skillIdsKey]);
  const skillDetailsQuery = useQuery({
    queryKey: ['managed-agents', 'agent-skill-details', workspaceId, skillIdsKey],
    queryFn: () => fetchAgentSkillDetails(workspaceId, skillIds),
    enabled: skillIds.length > 0,
    staleTime: MANAGED_LIST_STALE_TIME_MS,
    retry: false,
  });
  const skillDetailsById = skillDetailsQuery.data?.detailsById ?? {};
  const skillDetailErrorsById = skillDetailsQuery.data?.errorsById ?? {};
  const skillDetailsLoading = skillIds.length > 0 && skillDetailsQuery.isPending;

  return (
    <div className="space-y-6">
      <div>
        <AgentVersionDropdown
          label={msg('managedAgents.agents.detail.versionLabel', 'Version: v{version}', { version: activeVersion })}
          versions={versions}
          activeVersion={activeVersion}
          latestVersion={latestVersion}
          onSelect={onSelectVersion}
        />
      </div>

      <AgentDetailSection title={msg('analytics.table.model', 'Model')}>
        <AgentModelSummary model={agent.model} />
      </AgentDetailSection>

      <AgentDetailSection title={msg('managedAgents.agents.detail.systemPrompt', 'System prompt')}>
        <pre className="subtle-scrollbar max-h-[360px] overflow-auto rounded-lg border-[0.5px] border-border bg-muted px-4 py-3 font-sans text-sm leading-5 text-foreground whitespace-pre-wrap break-words">
          <code className="font-sans">
            {agent.system || msg('managedAgents.agents.detail.noSystemPrompt', 'No system prompt configured.')}
          </code>
        </pre>
      </AgentDetailSection>

      <AgentDetailSection
        title={msg('managedAgents.agents.detail.mcpsAndTools', 'MCPs and tools')}
        description={
          hasConfiguredAgentTools(agent)
            ? undefined
            : msg('managedAgents.agents.detail.noMcpsOrTools', 'No MCPs or tools configured.')
        }
      >
        {hasConfiguredAgentTools(agent) ? (
          <AgentToolsSection agent={agent} orgUuid={orgUuid} workspaceId={workspaceId} />
        ) : null}
      </AgentDetailSection>

      <AgentDetailSection
        title={msg('managedAgents.skills.title', 'Skills')}
        description={
          skillRefs.length ? undefined : msg('managedAgents.agents.detail.noSkills', 'No skills configured.')
        }
      >
        {skillRefs.length ? (
          <AgentSkillsList
            skills={skillRefs}
            detailsById={skillDetailsById}
            errorsById={skillDetailErrorsById}
            loading={skillDetailsLoading}
          />
        ) : null}
      </AgentDetailSection>
    </div>
  );
}

type AgentSkillRef = {
  key: string;
  id: string;
  fallbackLabel: string;
  requestedVersion: string;
  snapshotSource: string;
  snapshotTitle: string;
};

function SkillVersionBadges({ requestedVersion, msg }: { requestedVersion: string; msg: any }) {
  const isLatest = requestedVersion === 'latest' || !requestedVersion;

  return (
    <div className="mt-1 flex flex-wrap gap-1.5">
      <Badge
        variant="outline"
        className="h-auto rounded-md px-1.5 py-0.5 text-xs font-medium text-muted-foreground bg-muted/30"
      >
        {isLatest ? msg('skills.versions.latest', 'Latest') : `v${requestedVersion}`}
      </Badge>
    </div>
  );
}

function AgentSkillsList({
  skills,
  detailsById,
  errorsById,
  loading,
}: {
  skills: AgentSkillRef[];
  detailsById: Record<string, AgentSkillApiResponse>;
  errorsById: Record<string, true>;
  loading: boolean;
}) {
  const { msg, locale } = useI18n();
  const [expandedSkillKey, setExpandedSkillKey] = useState<string | null>(null);

  const skillRows = skills.map((skill) => {
    const detail = skill.id ? detailsById[skill.id] : undefined;
    const displayTitle = detail?.display_title?.trim() || skill.snapshotTitle || skill.id || skill.fallbackLabel;
    const source = detail?.source || skill.snapshotSource;
    const requestedVersion =
      skill.requestedVersion || msg('managedAgents.agents.detail.skillLatestRequested', 'latest');
    const latestVersion = detail?.latest_version?.trim() || '';

    return {
      key: skill.key,
      displayTitle,
      idLabel: skill.id || skill.fallbackLabel,
      source,
      metadataUnavailable: Boolean(skill.id && errorsById[skill.id]),
      requestedVersion,
      latestVersion,
      createdAt: detail?.created_at || '',
      updatedAt: detail?.updated_at || '',
      copyId: skill.id,
    };
  });

  return (
    <Card className="gap-0 overflow-hidden py-0">
      <div className="divide-y-[0.5px] divide-border">
        {skillRows.map((skill) => {
          const isExpanded = expandedSkillKey === skill.key;
          return (
            <Collapsible
              key={skill.key}
              open={isExpanded}
              onOpenChange={(open) => setExpandedSkillKey(open ? skill.key : null)}
              className="bg-card"
            >
              <div className="group/row flex items-center justify-between bg-card hover:bg-muted/50 transition-colors duration-150 ease-out motion-reduce:transition-none">
                <CollapsibleTrigger
                  type="button"
                  aria-label={msg('managedAgents.agents.detail.skillSummary', '{name} skill summary', {
                    name: skill.displayTitle,
                  })}
                  className="flex h-auto flex-1 items-center gap-4 px-4 py-3 text-left text-sm font-normal text-foreground focus-visible:ring-[0.5px] focus-visible:ring-ring focus-visible:ring-inset focus-visible:outline-none"
                >
                  <div className="flex min-w-0 flex-1 items-center gap-3">
                    <span className="grid size-10 place-items-center rounded-lg border-[0.5px] border-border bg-secondary text-foreground">
                      <Sparkles className="size-5 text-primary" aria-hidden />
                    </span>
                    <div className="min-w-0 flex-1">
                      <div className="flex items-center gap-2 flex-wrap">
                        <span className="truncate text-sm font-semibold text-foreground">{skill.displayTitle}</span>
                        {skill.displayTitle !== skill.idLabel ? (
                          <span className="hidden text-xs text-muted-foreground sm:inline">
                            (<code className="truncate font-mono">{skill.idLabel}</code>)
                          </span>
                        ) : null}
                        <Badge
                          variant="secondary"
                          className="h-auto rounded-md px-1.5 py-0.5 text-xs font-normal text-muted-foreground bg-secondary/80"
                        >
                          {formatAgentSkillSource(skill.source, msg)}
                        </Badge>
                        {skill.metadataUnavailable ? (
                          <Badge variant="destructive" className="h-auto rounded-md px-1.5 py-0.5 text-xs font-normal">
                            {msg('managedAgents.agents.detail.skillUnavailableBadge', 'Unavailable')}
                          </Badge>
                        ) : null}
                      </div>
                      <SkillVersionBadges requestedVersion={skill.requestedVersion} msg={msg} />
                    </div>
                  </div>
                </CollapsibleTrigger>
                <div className="flex shrink-0 items-center gap-2 pr-4">
                  {skill.copyId ? (
                    <div className="opacity-0 group-hover/row:opacity-100 focus-within:opacity-100 transition-opacity duration-150 ease-out motion-reduce:transition-none">
                      <CopyButton
                        value={skill.copyId}
                        label={msg('managedAgents.agents.detail.copySkillId', 'Copy skill ID')}
                      />
                    </div>
                  ) : null}
                  <CollapsibleTrigger
                    type="button"
                    className="grid size-8 place-items-center rounded-md hover:bg-accent text-muted-foreground/70"
                  >
                    <ChevronDown
                      className={clsx(
                        'size-4 transition-transform duration-220 ease-out motion-reduce:transition-none',
                        isExpanded && 'rotate-180',
                      )}
                      aria-hidden
                    />
                  </CollapsibleTrigger>
                </div>
              </div>
              <CollapsibleContent className="border-t-[0.5px] border-border bg-muted/30">
                <div className="px-5 py-4">
                  <dl className="grid grid-cols-1 gap-x-6 gap-y-3 sm:grid-cols-2 text-xs leading-5">
                    <div className="flex flex-col gap-1">
                      <dt className="font-medium text-muted-foreground">
                        {msg('managedAgents.agents.detail.skillIdLabel', 'ID')}
                      </dt>
                      <dd className="flex items-center gap-1.5 font-mono text-foreground break-all">
                        {skill.idLabel}
                        {skill.copyId ? (
                          <CopyButton
                            value={skill.copyId}
                            label={msg('managedAgents.agents.detail.copySkillId', 'Copy skill ID')}
                          />
                        ) : null}
                      </dd>
                    </div>

                    <div className="flex flex-col gap-1">
                      <dt className="font-medium text-muted-foreground">
                        {msg('managedAgents.agents.detail.skillSourceLabel', 'Source')}
                      </dt>
                      <dd className="text-foreground">
                        <Badge variant="secondary" className="h-auto rounded-md px-2 py-0.5 text-xs font-normal">
                          {formatAgentSkillSource(skill.source, msg)}
                        </Badge>
                      </dd>
                    </div>

                    <div className="flex flex-col gap-1">
                      <dt className="font-medium text-muted-foreground">
                        {msg('managedAgents.agents.detail.skillAgentVersionLabel', 'Agent version')}
                      </dt>
                      <dd className="text-foreground font-medium">{skill.requestedVersion}</dd>
                    </div>

                    {skill.latestVersion ? (
                      <div className="flex flex-col gap-1">
                        <dt className="font-medium text-muted-foreground">
                          {msg('managedAgents.agents.detail.skillLatestVersionLabel', 'Latest version')}
                        </dt>
                        <dd className="text-foreground font-medium">{skill.latestVersion}</dd>
                      </div>
                    ) : null}

                    {skill.updatedAt ? (
                      <div className="flex flex-col gap-1">
                        <dt className="font-medium text-muted-foreground">
                          {msg('managedAgents.agents.detail.skillUpdatedLabel', 'Updated')}
                        </dt>
                        <dd className="text-foreground">{formatDetailDate(skill.updatedAt, locale)}</dd>
                      </div>
                    ) : null}

                    {skill.createdAt ? (
                      <div className="flex flex-col gap-1">
                        <dt className="font-medium text-muted-foreground">
                          {msg('managedAgents.agents.detail.skillCreatedLabel', 'Created')}
                        </dt>
                        <dd className="text-foreground">{formatDetailDate(skill.createdAt, locale)}</dd>
                      </div>
                    ) : null}

                    <div className="flex flex-col gap-1">
                      <dt className="font-medium text-muted-foreground">
                        {msg('managedAgents.agents.detail.skillMetadataLabel', 'Metadata')}
                      </dt>
                      <dd className="text-foreground">
                        {skill.metadataUnavailable ? (
                          <span className="text-destructive font-medium">
                            {msg('managedAgents.agents.detail.skillMetadataUnavailable', 'Metadata unavailable')}
                          </span>
                        ) : (
                          <span className="text-success font-medium">
                            {msg('managedAgents.agents.detail.skillMetadataAvailable', 'Resolved')}
                          </span>
                        )}
                      </dd>
                    </div>
                  </dl>
                </div>
              </CollapsibleContent>
            </Collapsible>
          );
        })}
      </div>
      {loading ? (
        <div className="border-t-[0.5px] border-border px-4 py-2 text-xs text-muted-foreground">
          {msg('managedAgents.agents.detail.resolvingSkillMetadata', 'Resolving skill metadata...')}
        </div>
      ) : null}
    </Card>
  );
}

export function AgentDetailSection({
  title,
  description,
  action,
  children,
}: {
  title: string;
  description?: ReactNode;
  action?: ReactNode;
  children?: ReactNode;
}) {
  return (
    <section>
      <div className="mb-3 flex items-start justify-between gap-4">
        <h2 className="text-sm font-semibold leading-6 text-foreground">{title}</h2>
        {action}
      </div>
      {description ? <p className={clsx('text-sm text-muted-foreground', children && 'mb-3')}>{description}</p> : null}
      {children}
    </section>
  );
}

export function AgentSessionsTab({
  agentId,
  workspaceId,
  versions,
}: {
  agentId: string;
  workspaceId: string;
  versions: AgentApiResponse[];
}) {
  const { msg } = useI18n();
  const formatters = useFormatters();
  const [createdFilter, setCreatedFilter] = useState<AgentDetailCreatedFilter>(() =>
    agentDetailSessionCreatedFromSearch(),
  );
  const [versionFilter, setVersionFilter] = useState<AgentDetailVersionFilter>(() =>
    agentDetailSessionVersionFromSearch(),
  );
  const [deploymentFilter, setDeploymentFilter] = useState(() => agentDetailSessionDeploymentFromSearch());
  const [statusFilter, setStatusFilter] = useState<AgentDetailStatusFilter>(() => agentDetailSessionStatusFromSearch());
  const [pageState, setPageState] = useState<{ cursor: PageCursor; history: PageCursor[] }>({
    cursor: null,
    history: [],
  });
  const deploymentsQuery = useQuery({
    queryKey: ['managed-agents', 'agent-detail-deployments', workspaceId, agentId, null],
    queryFn: () => listAgentDetailDeployments(agentId, workspaceId, { cursor: null }),
    staleTime: MANAGED_LIST_STALE_TIME_MS,
    retry: false,
  });
  const sessionsScopeKey = useMemo(
    () => [
      'managed-agents',
      'agent-detail-sessions',
      workspaceId,
      agentId,
      createdFilter,
      versionFilter,
      deploymentFilter,
      statusFilter,
    ],
    [workspaceId, agentId, createdFilter, versionFilter, deploymentFilter, statusFilter],
  );
  const sessionsQuery = useQuery({
    queryKey: [...sessionsScopeKey, pageState.cursor],
    queryFn: () =>
      listAgentDetailSessions(agentId, workspaceId, {
        created: createdFilter,
        version: versionFilter,
        deploymentId: deploymentFilter,
        status: statusFilter,
        cursor: pageState.cursor,
      }),
    staleTime: MANAGED_LIST_STALE_TIME_MS,
    retry: false,
    placeholderData: keepScopedPreviousData(sessionsScopeKey),
  });
  const deployments = deploymentsQuery.data?.data ?? emptyAgentDetailDeployments;
  const deploymentsLoading = deploymentsQuery.isPending;
  const lastSessionsPage = useScopedLastSuccessfulPage(
    JSON.stringify(sessionsScopeKey),
    sessionsQuery.data,
    sessionsQuery.isPlaceholderData,
    { pageNumber: pageState.history.length + 1, cursor: pageState.cursor, history: pageState.history },
  );
  const effectiveSessionsData = sessionsQuery.data ?? lastSessionsPage?.data;
  const usingFallbackSessionsPage = !sessionsQuery.data && Boolean(lastSessionsPage);
  const showingPreviousSessionsPage =
    (!sessionsQuery.data || sessionsQuery.isPlaceholderData) && Boolean(lastSessionsPage);
  const displayedSessionsHistory =
    showingPreviousSessionsPage && lastSessionsPage ? lastSessionsPage.history : pageState.history;
  const sessions = effectiveSessionsData?.data ?? emptyAgentDetailSessions;
  const nextPage = effectiveSessionsData?.next_page ?? null;
  const loading = sessionsQuery.isPending && !lastSessionsPage;
  const pagingBusy = loading || sessionsQuery.isPlaceholderData;
  const loadError = sessionsQuery.isError ? errorMessage(sessionsQuery.error) : null;

  const resetPage = () => setPageState({ cursor: null, history: [] });
  const goNext = () => {
    if (pagingBusy || usingFallbackSessionsPage || !nextPage) {
      return;
    }
    setPageState((current) => ({
      cursor: nextPage,
      history: [...current.history, current.cursor],
    }));
  };
  const goPrevious = () => {
    if (pagingBusy || !displayedSessionsHistory.length) {
      return;
    }
    setPageState({
      cursor: displayedSessionsHistory[displayedSessionsHistory.length - 1],
      history: displayedSessionsHistory.slice(0, -1),
    });
  };

  return (
    <div>
      <div className="mb-7 flex flex-wrap items-center gap-2">
        <AgentDetailCreatedFilterDropdown
          value={createdFilter}
          onSelect={(created) => {
            setCreatedFilter(created);
            resetPage();
            writeAgentSessionFiltersToUrl({
              created,
              version: versionFilter,
              deploymentId: deploymentFilter,
              status: statusFilter,
            });
          }}
        />
        <AgentVersionFilterDropdown
          versions={versions}
          value={versionFilter}
          onSelect={(version) => {
            setVersionFilter(version);
            resetPage();
            writeAgentSessionFiltersToUrl({
              created: createdFilter,
              version,
              deploymentId: deploymentFilter,
              status: statusFilter,
            });
          }}
        />
        <AgentDeploymentFilterDropdown
          deployments={deployments}
          value={deploymentFilter}
          loading={deploymentsLoading}
          onSelect={(deploymentId) => {
            setDeploymentFilter(deploymentId);
            resetPage();
            writeAgentSessionFiltersToUrl({
              created: createdFilter,
              version: versionFilter,
              deploymentId,
              status: statusFilter,
            });
          }}
        />
        <AgentStatusFilterDropdown
          value={statusFilter}
          onSelect={(status) => {
            setStatusFilter(status);
            resetPage();
            writeAgentSessionFiltersToUrl({
              created: createdFilter,
              version: versionFilter,
              deploymentId: deploymentFilter,
              status,
            });
          }}
        />
      </div>

      <ManagedRetryErrorAlert
        error={loadError}
        retryLabel={msg('common.retry', 'Retry')}
        onRetry={() => void sessionsQuery.refetch()}
        className="mb-4 max-w-xl"
      />

      <Card className="gap-0 overflow-x-auto py-0">
        <table className="w-full min-w-[900px] table-fixed text-left text-sm">
          <thead>
            <tr className="border-b-[0.5px] border-border text-muted-foreground">
              <th className="h-10 w-[176px] px-3 font-medium">{managedColumnLabel('ID', msg)}</th>
              <th className="h-10 px-3 font-medium">{managedColumnLabel('Name', msg)}</th>
              <th className="h-10 w-[112px] px-3 font-medium">{managedColumnLabel('Status', msg)}</th>
              <th className="h-10 w-[80px] px-3 font-medium">
                {msg('managedAgents.agents.detail.version', 'Version')}
              </th>
              <th className="h-10 w-[144px] px-3 font-medium">
                {msg('managedAgents.sessions.tokensInOut', 'Tokens in / out')}
              </th>
              <th className="h-10 w-[132px] px-3 font-medium">{managedColumnLabel('Created', msg)}</th>
              <th className="h-10 w-[64px] px-2 font-medium" aria-label={managedColumnLabel('Actions', msg)} />
            </tr>
          </thead>
          <tbody>
            {loading ? (
              <tr>
                <td colSpan={7} className="h-32 px-4 text-center text-muted-foreground">
                  {msg('managedAgents.sessions.loading', 'Loading sessions...')}
                </td>
              </tr>
            ) : sessions.length ? (
              sessions.map((session) => {
                const usage = sessionTokenUsage(session);
                return (
                  <tr key={session.id} className="border-b-[0.5px] border-border text-foreground last:border-b-0">
                    <td className="h-11 truncate px-3 align-middle font-sans text-xs text-foreground">
                      {compactEntityId(session.id)}
                    </td>
                    <td className="h-11 truncate px-3 align-middle">{session.title || '-'}</td>
                    <td className="h-11 px-3 align-middle">
                      <StatusPill>{localizedEntityStatusLabel('sessions', session, msg)}</StatusPill>
                    </td>
                    <td className="h-11 px-3 align-middle">{sessionVersionLabel(session)}</td>
                    <td className="h-11 px-3 align-middle text-muted-foreground">
                      {formatInteger(usage.input)} / {formatInteger(usage.output)}
                    </td>
                    <td className="h-11 px-3 align-middle text-muted-foreground">
                      {relativeTime(session.created_at, formatters.relativeTime)}
                    </td>
                    <td className="h-11 px-2 text-right align-middle">
                      <ButtonLink
                        href={`/workspaces/${encodeURIComponent(workspaceId)}/sessions/${encodeURIComponent(session.id)}`}
                        variant="ghost"
                        size="icon"
                        aria-label={msg('managedAgents.quickstart.viewSession', 'View session')}
                        className="text-foreground"
                      >
                        <ArrowUpRight className="size-4" aria-hidden />
                      </ButtonLink>
                    </td>
                  </tr>
                );
              })
            ) : (
              <tr>
                <td colSpan={7} className="h-36 px-4 text-center text-muted-foreground">
                  <strong className="block text-foreground">
                    {msg('managedAgents.sessions.noSessionsForAgent', 'No sessions yet')}
                  </strong>
                  <span className="mt-1 block">
                    {msg('managedAgents.sessions.noSessionsForAgentBody', 'Run this agent to create a session.')}
                  </span>
                </td>
              </tr>
            )}
          </tbody>
        </table>
      </Card>

      <div className="mt-7 flex items-center gap-2">
        <Button
          type="button"
          disabled={!displayedSessionsHistory.length || pagingBusy}
          variant="outline"
          size="icon-lg"
          aria-label={msg('pagination.previousPage', 'Previous page')}
          onClick={goPrevious}
        >
          <ChevronLeft className="size-4" aria-hidden />
        </Button>
        <Button
          type="button"
          disabled={!nextPage || pagingBusy || usingFallbackSessionsPage}
          variant="outline"
          size="icon-lg"
          aria-label={msg('pagination.nextPage', 'Next page')}
          onClick={goNext}
        >
          <ChevronRight className="size-4" aria-hidden />
        </Button>
      </div>
    </div>
  );
}

export function AgentDeploymentsTab({
  agent,
  workspaceId,
  createRequest,
  onCreateRequestHandled,
}: {
  agent: AgentApiResponse;
  workspaceId: string;
  createRequest: number;
  onCreateRequestHandled: () => void;
}) {
  const { msg } = useI18n();
  const formatters = useFormatters();
  const queryClient = useQueryClient();
  const [dialogOpen, setDialogOpen] = useState(false);
  const [expandedDeploymentId, setExpandedDeploymentId] = useState<string | null>(() =>
    agentDetailDeploymentFromSearch(),
  );
  const [refreshKey, setRefreshKey] = useState(0);
  const [pageState, setPageState] = useState<{ cursor: PageCursor; history: PageCursor[] }>({
    cursor: null,
    history: [],
  });

  useEffect(() => {
    if (createRequest <= 0) {
      return;
    }
    setDialogOpen(true);
    onCreateRequestHandled();
  }, [createRequest, onCreateRequestHandled]);

  useEffect(() => {
    if (typeof window === 'undefined') {
      return;
    }
    const params = new URLSearchParams(window.location.search);
    if (params.get('create_deployment') !== '1') {
      return;
    }
    setDialogOpen(true);
    params.delete('create_deployment');
    const query = params.toString();
    window.history.replaceState(
      null,
      '',
      `${window.location.pathname}${query ? `?${query}` : ''}${window.location.hash}`,
    );
  }, []);

  const deploymentsScopeKey = useMemo(
    () => ['managed-agents', 'agent-detail-deployments', workspaceId, agent.id] as const,
    [workspaceId, agent.id],
  );
  const deploymentsQuery = useQuery({
    queryKey: [...deploymentsScopeKey, pageState.cursor],
    queryFn: () => listAgentDetailDeployments(agent.id, workspaceId, { cursor: pageState.cursor }),
    staleTime: MANAGED_LIST_STALE_TIME_MS,
    retry: false,
    placeholderData: keepScopedPreviousData(deploymentsScopeKey),
  });
  const lastDeploymentsPage = useScopedLastSuccessfulPage(
    JSON.stringify(deploymentsScopeKey),
    deploymentsQuery.data,
    deploymentsQuery.isPlaceholderData,
    { pageNumber: pageState.history.length + 1, cursor: pageState.cursor, history: pageState.history },
  );
  const effectiveDeploymentsData = deploymentsQuery.data ?? lastDeploymentsPage?.data;
  const usingFallbackDeploymentsPage = !deploymentsQuery.data && Boolean(lastDeploymentsPage);
  const showingPreviousDeploymentsPage =
    (!deploymentsQuery.data || deploymentsQuery.isPlaceholderData) && Boolean(lastDeploymentsPage);
  const displayedDeploymentsHistory =
    showingPreviousDeploymentsPage && lastDeploymentsPage ? lastDeploymentsPage.history : pageState.history;
  const deployments = effectiveDeploymentsData?.data ?? emptyAgentDetailDeployments;
  const nextPage = effectiveDeploymentsData?.next_page ?? null;
  const loading = deploymentsQuery.isPending && !lastDeploymentsPage;
  const pagingBusy = loading || deploymentsQuery.isPlaceholderData;
  const loadError = deploymentsQuery.isError ? errorMessage(deploymentsQuery.error) : null;

  const resetPage = () => setPageState({ cursor: null, history: [] });
  const openDialog = () => setDialogOpen(true);
  const goNext = () => {
    if (pagingBusy || usingFallbackDeploymentsPage || !nextPage) {
      return;
    }
    setPageState((current) => ({
      cursor: nextPage,
      history: [...current.history, current.cursor],
    }));
  };
  const goPrevious = () => {
    if (pagingBusy || !displayedDeploymentsHistory.length) {
      return;
    }
    setPageState({
      cursor: displayedDeploymentsHistory[displayedDeploymentsHistory.length - 1],
      history: displayedDeploymentsHistory.slice(0, -1),
    });
  };

  const selectDeployment = (deploymentId: string | null) => {
    setExpandedDeploymentId(deploymentId);
    if (typeof window === 'undefined') {
      return;
    }
    const url = new URL(window.location.href);
    if (deploymentId) {
      url.searchParams.set('deployment', deploymentId);
    } else {
      url.searchParams.delete('deployment');
    }
    window.history.replaceState(null, '', `${url.pathname}${url.search}${url.hash}`);
  };

  return (
    <div>
      {loading || loadError || deployments.length ? (
        <div className="mb-5 flex items-center justify-between gap-4">
          <div>
            <h2 className="text-sm font-semibold leading-6 text-foreground">
              {msg('managedAgents.deployments.title', 'Deployments')}
            </h2>
            <p className="mt-1 text-sm leading-5 text-muted-foreground">
              {msg(
                'managedAgents.deployments.agentDetailDescription',
                'Run this agent on a schedule, via webhook, or manually.',
              )}
            </p>
          </div>
          <Button type="button" disabled={Boolean(agent.archived_at)} size="lg" onClick={openDialog}>
            <Plus className="size-4" aria-hidden />
            {msg('managedAgents.deployments.createDeployment', 'Create deployment')}
          </Button>
        </div>
      ) : null}

      <ManagedRetryErrorAlert
        error={loadError}
        retryLabel={msg('common.retry', 'Retry')}
        onRetry={() => void deploymentsQuery.refetch()}
        className="mb-4 max-w-xl"
      />

      <Card className="gap-0 py-0">
        {loading ? (
          <div className="h-44 px-4 py-12 text-center text-sm text-muted-foreground">
            {msg('managedAgents.deployments.loading', 'Loading deployments...')}
          </div>
        ) : deployments.length ? (
          <div className="divide-y-[0.5px] divide-border">
            {deployments.map((deployment) => (
              <Collapsible
                key={deployment.id}
                open={expandedDeploymentId === deployment.id}
                onOpenChange={(open) => selectDeployment(open ? deployment.id : null)}
                className="bg-card"
              >
                <CollapsibleTrigger
                  type="button"
                  aria-controls={`agent-deployment-panel-${deployment.id}`}
                  className="grid h-auto w-full grid-cols-[minmax(0,1fr)_auto] sm:grid-cols-[minmax(0,1.3fr)_120px_150px_150px_32px] items-center gap-4 px-4 py-3 text-left text-sm font-normal text-foreground transition-colors duration-150 ease-out motion-reduce:transition-none hover:bg-muted focus-visible:ring-[0.5px] focus-visible:ring-ring focus-visible:ring-inset focus-visible:outline-none"
                >
                  <span className="min-w-0">
                    <span className="block truncate font-medium">{deployment.name || deployment.id}</span>
                    <span className="block truncate font-sans text-xs text-muted-foreground">{deployment.id}</span>
                  </span>
                  <StatusPill>{localizedEntityStatusLabel('deployments', deployment, msg)}</StatusPill>
                  <span className="text-muted-foreground">{localizedDeploymentTrigger(deployment, msg)}</span>
                  <span className="text-muted-foreground">
                    {relativeTime(deployment.updated_at || deployment.created_at, formatters.relativeTime)}
                  </span>
                  <ChevronDown
                    className={clsx(
                      'size-4 justify-self-end text-muted-foreground/70 transition-transform duration-220 ease-out motion-reduce:transition-none',
                      expandedDeploymentId === deployment.id && 'rotate-180',
                    )}
                    aria-hidden
                  />
                </CollapsibleTrigger>
                <CollapsibleContent
                  id={`agent-deployment-panel-${deployment.id}`}
                  className="border-t-[0.5px] border-border"
                >
                  <div className="px-4 py-4">
                    <AgentDeploymentDetailPanel
                      deployment={deployment}
                      workspaceId={workspaceId}
                      refreshKey={refreshKey}
                      onRefresh={() => {
                        setRefreshKey((value) => value + 1);
                        void queryClient.invalidateQueries({ queryKey: deploymentsScopeKey });
                      }}
                    />
                  </div>
                </CollapsibleContent>
              </Collapsible>
            ))}
          </div>
        ) : (
          <div className="flex min-h-[280px] flex-col items-center justify-center px-4 py-12 text-center">
            <span className="grid size-11 place-items-center rounded-full border-[0.5px] border-border bg-secondary text-muted-foreground">
              <CalendarClock className="size-5" aria-hidden />
            </span>
            <h3 className="mt-4 text-sm font-semibold text-foreground">
              {msg('managedAgents.deployments.noDeployments', 'No deployments')}
            </h3>
            <p className="mt-1 max-w-[420px] text-sm leading-5 text-muted-foreground">
              {msg(
                'managedAgents.deployments.noDeploymentsBody',
                'Deploy this agent to run it on a schedule, via webhook, or manually.',
              )}
            </p>
            <Button type="button" disabled={Boolean(agent.archived_at)} size="lg" className="mt-5" onClick={openDialog}>
              <Plus className="size-4" aria-hidden />
              {msg('managedAgents.deployments.createDeployment', 'Create deployment')}
            </Button>
          </div>
        )}
      </Card>

      {deployments.length || pageState.history.length || nextPage ? (
        <div className="mt-7 flex items-center gap-2">
          <Button
            type="button"
            disabled={!displayedDeploymentsHistory.length || pagingBusy}
            variant="outline"
            size="icon-lg"
            aria-label={msg('pagination.previousPage', 'Previous page')}
            onClick={goPrevious}
          >
            <ChevronLeft className="size-4" aria-hidden />
          </Button>
          <Button
            type="button"
            disabled={!nextPage || pagingBusy || usingFallbackDeploymentsPage}
            variant="outline"
            size="icon-lg"
            aria-label={msg('pagination.nextPage', 'Next page')}
            onClick={goNext}
          >
            <ChevronRight className="size-4" aria-hidden />
          </Button>
        </div>
      ) : null}

      {dialogOpen ? (
        <ManagedEntityDialog
          section="deployments"
          title={msg('managedAgents.deployments.createDeployment', 'Create deployment')}
          lockedAgent={agent}
          workspaceId={workspaceId}
          onClose={() => setDialogOpen(false)}
          onSubmit={async (values) => {
            const deployment = await createAgentDetailDeployment(agent, values, workspaceId);
            setDialogOpen(false);
            resetPage();
            setRefreshKey((value) => value + 1);
            void queryClient.invalidateQueries({ queryKey: deploymentsScopeKey });
            void invalidateManagedEntitiesCache(queryClient, workspaceId, 'deployments');
            selectDeployment(deployment.id);
          }}
        />
      ) : null}
    </div>
  );
}

export function AgentDeploymentDetailPanel({
  deployment,
  workspaceId,
  refreshKey,
  onRefresh,
}: {
  deployment: DeploymentApiResponse;
  workspaceId: string;
  refreshKey: number;
  onRefresh: () => void;
}) {
  const { msg } = useI18n();
  const [runningNow, setRunningNow] = useState(false);
  const [runError, setRunError] = useState<string | null>(null);

  const startRun = async () => {
    if (runningNow || deployment.archived_at) {
      return;
    }
    setRunningNow(true);
    setRunError(null);
    try {
      await runDeployment(deployment.id, workspaceId);
      onRefresh();
    } catch (error) {
      setRunError(errorMessage(error));
    } finally {
      setRunningNow(false);
    }
  };

  return (
    <div>
      <div className="mb-4 flex flex-wrap items-center justify-between gap-3">
        <div className="text-sm text-muted-foreground">
          <span className="font-sans text-foreground">{deployment.id}</span>
          {typeof deploymentAgentVersion(deployment) === 'number' ? (
            <Badge
              variant="secondary"
              className="ml-2 h-auto rounded-md px-2 py-0.5 text-xs font-normal text-muted-foreground"
            >
              v{deploymentAgentVersion(deployment)}
            </Badge>
          ) : null}
        </div>
        <div className="flex items-center gap-2">
          <ButtonLink
            href={`/workspaces/${encodeURIComponent(workspaceId)}/sessions?deployment_id=${encodeURIComponent(deployment.id)}`}
            variant="secondary"
          >
            {msg('managedAgents.deployments.viewSessions', 'View sessions')}
          </ButtonLink>
          <Button
            type="button"
            disabled={runningNow || Boolean(deployment.archived_at)}
            onClick={() => void startRun()}
          >
            <Play className="size-3.5" aria-hidden />
            {runningNow
              ? msg('managedAgents.deployments.runningNow', 'Running...')
              : msg('managedAgents.deployments.runNow', 'Run now')}
          </Button>
        </div>
      </div>
      {runError ? <AgentDetailErrorAlert className="mb-4 max-w-xl">{runError}</AgentDetailErrorAlert> : null}
      <DeploymentRunsPanel deployment={deployment} workspaceId={workspaceId} refreshKey={refreshKey} />
    </div>
  );
}

function AgentNotFound({
  agentId,
  listHref,
  loadError,
}: {
  agentId: string;
  listHref: string;
  loadError: string | null;
}) {
  const { msg } = useI18n();
  const copy = useResourceMissingCopy(loadError, 'agent', agentId);
  return (
    <ResourceNotFound
      title={copy.title}
      sentence={copy.sentence}
      backHref={listHref}
      backLabel={msg('managedAgents.agents.backToList', 'Back to agents')}
    />
  );
}

function AgentDetailErrorAlert({
  title,
  className,
  children,
}: {
  title?: string;
  className?: string;
  children: ReactNode;
}) {
  return (
    <Alert variant="destructive" className={className}>
      <AlertCircle className="mt-0.5 size-4 shrink-0" aria-hidden />
      {title ? <AlertTitle>{title}</AlertTitle> : null}
      <AlertDescription>{children}</AlertDescription>
    </Alert>
  );
}

export function AgentEditDialog({
  agent,
  baselineVersion,
  orgUuid,
  workspaceId,
  onClose,
  onSaved,
}: {
  agent: AgentApiResponse;
  baselineVersion: number;
  orgUuid?: string;
  workspaceId: string;
  onClose: () => void;
  onSaved: (agent: AgentApiResponse) => void;
}) {
  const { msg } = useI18n();
  const initialConfig = useMemo(() => agentEditConfig(agent), [agent]);
  const editDraft = useAgentEditDraft(initialConfig);
  const [saveError, setSaveError] = useState<string | null>(null);
  const [submitting, setSubmitting] = useState(false);
  const [mcpTunnelChannelPending, setMcpTunnelChannelPending] = useState(false);
  const modelsQuery = useQuery({
    queryKey: ['agent-config', 'models', workspaceId],
    queryFn: () => listCreateAgentModels(workspaceId),
    retry: false,
  });
  const initialUpdate = useMemo(
    () => buildAgentUpdateInput(baselineVersion, initialConfig),
    [baselineVersion, initialConfig],
  );
  const currentUpdate = useMemo(
    () => buildAgentUpdateInput(baselineVersion, editDraft.draft),
    [baselineVersion, editDraft.draft],
  );
  const isDirty = JSON.stringify(currentUpdate) !== JSON.stringify(initialUpdate);
  const renderedValidationError = editDraft.view === 'rendered' ? editDraft.renderedDraftError : null;

  const submit = useCallback(async () => {
    if (submitting || editDraft.rawError || renderedValidationError || mcpTunnelChannelPending || !isDirty) {
      return;
    }

    setSubmitting(true);
    setSaveError(null);
    try {
      const updated = await updateAgentDetail(agent.id, currentUpdate, workspaceId);
      onSaved(updated);
    } catch (submitError) {
      setSaveError(agentEditSaveErrorMessage(submitError));
      setSubmitting(false);
    }
  }, [
    agent.id,
    currentUpdate,
    editDraft.rawError,
    isDirty,
    mcpTunnelChannelPending,
    onSaved,
    renderedValidationError,
    submitting,
    workspaceId,
  ]);

  useEffect(() => {
    const handleKeyDown = (event: KeyboardEvent) => {
      if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === 's') {
        event.preventDefault();
        void submit();
      }
    };
    document.addEventListener('keydown', handleKeyDown);
    return () => document.removeEventListener('keydown', handleKeyDown);
  }, [submit]);

  const pendingTunnelError = mcpTunnelChannelPending
    ? msg(
        'managedAgents.agents.createDialog.mcpTunnelChannelPending',
        'Finish choosing a Tunnel channel before continuing.',
      )
    : null;
  const displayedError = saveError ?? renderedValidationError ?? pendingTunnelError;
  const saveDisabled =
    submitting ||
    Boolean(editDraft.rawError) ||
    Boolean(renderedValidationError) ||
    mcpTunnelChannelPending ||
    !isDirty;

  return (
    <Dialog open onOpenChange={(open) => !open && onClose()}>
      <DialogContent
        aria-modal="true"
        aria-label={msg('managedAgents.agents.editDialog.title', 'Edit agent')}
        className="h-[calc(100dvh-2rem)] max-w-[880px] overflow-hidden rounded-[22px] bg-popover p-0 shadow-xl sm:max-w-[calc(100vw-2rem)] xl:max-w-[880px]"
        showCloseButton={false}
      >
        <div className="flex h-full min-h-0 flex-col text-foreground">
          <DialogClose
            render={
              <Button
                type="button"
                variant="ghost"
                size="icon"
                className="absolute right-[18px] top-[18px] text-foreground hover:bg-accent"
              />
            }
          >
            <X className="size-[22px]" aria-hidden />
            <span className="sr-only">{msg('common.close', 'Close')}</span>
          </DialogClose>

          <DialogHeader className="px-[23px] pt-[19px] pr-14">
            <DialogTitle className="text-2xl font-semibold leading-8 text-foreground">
              {msg('managedAgents.agents.editDialog.title', 'Edit agent')}
            </DialogTitle>
            <DialogDescription className="mt-1 text-sm leading-5 text-muted-foreground">
              {msg(
                'managedAgents.agents.editDialog.description',
                'Update the agent configuration and save a new version.',
              )}
            </DialogDescription>
          </DialogHeader>

          <div className="subtle-scrollbar min-h-0 flex-1 overflow-y-auto px-[23px]">
            <div className="mt-6 flex items-center justify-between border-b-[0.5px] border-border pb-4">
              <h2 className="text-sm font-semibold">
                {msg('managedAgents.agents.createDialog.agentConfig', 'Agent config')}
              </h2>
              <Tabs
                value={editDraft.view}
                onValueChange={(value) => value && editDraft.selectView(value as 'rendered' | 'raw')}
              >
                <TabsList aria-label={msg('managedAgents.agents.createDialog.editorMode', 'Editor mode')}>
                  <TabsTrigger value="rendered" disabled={Boolean(editDraft.renderedError)}>
                    {msg('managedAgents.agents.createDialog.rendered', 'Rendered')}
                  </TabsTrigger>
                  <TabsTrigger value="raw" disabled={mcpTunnelChannelPending}>
                    {msg('managedAgents.agents.createDialog.raw', 'Raw')}
                  </TabsTrigger>
                </TabsList>
              </Tabs>
            </div>

            {editDraft.view === 'rendered' && editDraft.renderedDraft ? (
              <>
                {modelsQuery.isError ? (
                  <AgentDetailErrorAlert className="mt-5">
                    <span className="flex flex-wrap items-center gap-2">
                      {msg('managedAgents.agents.editDialog.modelsError', 'Could not load available models.')}
                      <Button type="button" size="sm" variant="outline" onClick={() => void modelsQuery.refetch()}>
                        {msg('common.retry', 'Retry')}
                      </Button>
                    </span>
                  </AgentDetailErrorAlert>
                ) : null}
                <AgentConfigRenderedEditor
                  orgUuid={orgUuid}
                  workspaceId={workspaceId}
                  draft={editDraft.renderedDraft}
                  modelOptions={modelsQuery.data ?? []}
                  onPendingTunnelChange={setMcpTunnelChannelPending}
                  onChange={(next) => {
                    setSaveError(null);
                    editDraft.setRenderedDraft(next);
                  }}
                />
              </>
            ) : (
              <div className="min-h-[520px] pb-8">
                {editDraft.renderedError ? (
                  <Alert className="mt-5">
                    <AlertCircle className="mt-0.5 size-4 shrink-0" aria-hidden />
                    <AlertDescription>
                      {msg('managedAgents.agents.editDialog.renderedUnavailable', editDraft.renderedError)}
                    </AlertDescription>
                  </Alert>
                ) : null}
                <CreateDialogConfigEditor
                  format={editDraft.format}
                  configText={editDraft.rawText}
                  configError={editDraft.rawError}
                  onFormatChange={(nextFormat) => {
                    setSaveError(null);
                    editDraft.selectFormat(nextFormat);
                  }}
                  onEditorChange={(value) => {
                    setSaveError(null);
                    editDraft.updateRawText(value);
                  }}
                  validateEditorText={editDraft.validateRawText}
                />
              </div>
            )}
          </div>

          <div className="flex min-h-16 items-center justify-between gap-4 border-t-[0.5px] border-border px-[23px] py-3">
            {displayedError ? <p className="line-clamp-2 text-sm text-destructive">{displayedError}</p> : <span />}
            <Button
              type="button"
              disabled={saveDisabled}
              size="sm"
              className={clsx(
                'px-3 text-[14px] font-semibold leading-5',
                saveDisabled
                  ? 'cursor-not-allowed bg-accent text-muted-foreground/70'
                  : 'bg-foreground text-background hover:bg-foreground/90',
              )}
              onClick={() => void submit()}
            >
              {submitting ? msg('common.saving', 'Saving...') : msg('common.save', 'Save')}
            </Button>
          </div>
        </div>
      </DialogContent>
    </Dialog>
  );
}

function AgentDetailSelect<Value extends string>({
  label,
  valueLabel,
  options,
  value,
  searchable,
  onSelect,
}: {
  label: string;
  valueLabel?: string;
  options: Array<{ value: Value; label: string }>;
  value: Value;
  searchable?: boolean;
  onSelect: (value: Value) => void;
}) {
  return (
    <Select<Value>
      value={value}
      items={options}
      searchable={searchable}
      onValueChange={(nextValue) => nextValue !== null && onSelect(nextValue)}
    >
      <SelectTrigger aria-label={valueLabel ? `${label} ${valueLabel}` : label} className="h-9 max-w-full gap-2 px-3">
        {valueLabel ? <span className="text-muted-foreground">{label}</span> : null}
        <SelectValue className="max-w-[180px] font-medium text-foreground">{valueLabel ?? label}</SelectValue>
      </SelectTrigger>
      <SelectContent>
        {options.map((option) => (
          <SelectItem key={option.value} value={option.value} label={option.label}>
            {option.label}
          </SelectItem>
        ))}
      </SelectContent>
    </Select>
  );
}

export function AgentVersionDropdown({
  label,
  versions,
  activeVersion,
  latestVersion,
  onSelect,
}: {
  label: string;
  versions: AgentApiResponse[];
  activeVersion: number;
  latestVersion: number;
  onSelect: (version: number) => void;
}) {
  return (
    <AgentDetailSelect
      label={label}
      value={String(activeVersion)}
      options={uniqueVersionNumbers(versions, latestVersion).map((version) => ({
        value: String(version),
        label: `v${version}`,
      }))}
      onSelect={(version) => onSelect(Number(version))}
    />
  );
}

export function AgentVersionFilterDropdown({
  versions,
  value,
  onSelect,
}: {
  versions: AgentApiResponse[];
  value: AgentDetailVersionFilter;
  onSelect: (value: AgentDetailVersionFilter) => void;
}) {
  const { msg } = useI18n();
  const all = msg('common.all', 'All');
  const options = uniqueVersionNumbers(versions, latestAgentVersion(versions, null));
  return (
    <AgentDetailSelect
      label={msg('managedAgents.agents.detail.version', 'Version')}
      valueLabel={value ? `v${value}` : all}
      value={value === null ? 'all' : String(value)}
      options={[
        { value: 'all', label: all },
        ...options.map((version) => ({ value: String(version), label: `v${version}` })),
      ]}
      onSelect={(nextValue) => onSelect(nextValue === 'all' ? null : Number(nextValue))}
    />
  );
}

export function AgentDetailCreatedFilterDropdown({
  value,
  onSelect,
}: {
  value: AgentDetailCreatedFilter;
  onSelect: (value: AgentDetailCreatedFilter) => void;
}) {
  const { msg } = useI18n();
  const options: Array<{ value: AgentDetailCreatedFilter; label: string }> = [
    { value: 'all_time', label: msg('managedAgents.filters.allTime', 'All time') },
    { value: 'today', label: msg('managedAgents.filters.today', 'Today') },
    { value: 'last_hour', label: msg('managedAgents.filters.lastHour', 'Last hour') },
    { value: 'last_day', label: msg('managedAgents.filters.lastDay', 'Last day') },
    { value: 'last_7_days', label: msg('managedAgents.filters.last7Days', 'Last 7 days') },
    { value: 'last_30_days', label: msg('managedAgents.filters.last30Days', 'Last 30 days') },
  ];
  return (
    <AgentDetailSelect
      label={msg('managedAgents.filters.created', 'Created')}
      valueLabel={
        options.find((option) => option.value === value)?.label ?? msg('managedAgents.filters.allTime', 'All time')
      }
      value={value}
      options={options}
      onSelect={onSelect}
    />
  );
}

export function AgentDeploymentFilterDropdown({
  deployments,
  value,
  loading,
  onSelect,
}: {
  deployments: DeploymentApiResponse[];
  value: string;
  loading: boolean;
  onSelect: (value: string) => void;
}) {
  const { msg } = useI18n();
  const all = msg('common.all', 'All');
  const selected = deployments.find((deployment) => deployment.id === value);
  const valueLabel = value ? selected?.name || compactEntityId(value) : all;
  return (
    <AgentDetailSelect
      label={msg('managedAgents.deployments.kind', 'Deployment')}
      valueLabel={loading ? msg('common.loading', 'Loading...') : valueLabel}
      value={value || 'all'}
      options={[
        { value: 'all', label: all },
        ...deployments.map((deployment) => ({ value: deployment.id, label: deployment.name || deployment.id })),
      ]}
      onSelect={(nextValue) => onSelect(nextValue === 'all' ? '' : nextValue)}
    />
  );
}

export function AgentStatusFilterDropdown({
  value,
  onSelect,
}: {
  value: AgentDetailStatusFilter;
  onSelect: (value: AgentDetailStatusFilter) => void;
}) {
  const { msg } = useI18n();
  const options: Array<{ value: AgentDetailStatusFilter; label: string }> = [
    { value: 'all', label: msg('common.all', 'All') },
    { value: 'active', label: msg('managedAgents.sessions.statusActive', 'Active') },
    { value: 'running', label: msg('managedAgents.sessions.statusRunning', 'Running') },
    { value: 'idle', label: msg('managedAgents.sessions.statusIdle', 'Idle') },
    { value: 'rescheduling', label: msg('managedAgents.sessions.statusRescheduling', 'Rescheduling') },
    { value: 'terminated', label: msg('managedAgents.sessions.statusTerminated', 'Terminated') },
  ];
  return (
    <AgentDetailSelect
      label={managedColumnLabel('Status', msg)}
      valueLabel={options.find((option) => option.value === value)?.label ?? msg('common.all', 'All')}
      value={value}
      options={options}
      onSelect={onSelect}
    />
  );
}
