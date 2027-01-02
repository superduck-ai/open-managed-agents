import { anthropicBetaApi } from '../../shared/api/anthropic';
import {
  consoleApi,
  consoleRequestHeaders,
  getScopeSignal,
  getConsoleRequestContext,
  reportApiAuthFailure,
} from '../../shared/api/client';
import { consumeSseBuffer, postJsonSseStream } from '../../shared/api/streaming';
import { consoleResourceListLimit } from '../../shared/console-list';
import { type QueryClient, replaceEqualDeep } from '@tanstack/react-query';
import { agentDetailCreatedRange, agentDetailStatusValues } from './agents/AgentsResourcePage';
import { credentialAuthBody, credentialDisplayName, normalizeMemoryFolderPath } from './resources/ManagedResources';
import { sessionFileResourcePayload } from './sessions/file-resource-form';
import { managedResourcesBody } from './resources/git-resource';
import { budgetCreateBody, budgetUpdateBody } from './resources/budget';
import { sessionEditBody } from './sessions/sessionEdit';
import {
  type AgentApiResponse,
  type AgentCreatedFilter,
  type AgentDetailDeploymentFilters,
  type AgentDetailSessionFilters,
  type AgentListFilters,
  type AgentPageResponse,
  type AgentSearchResponse,
  type AgentUpdateInput,
  type CreateAgentInput,
  type CredentialFormValues,
  type DeploymentApiResponse,
  type DeploymentRunApiResponse,
  type EnvOAuthProviderApiResponse,
  type EnvironmentApiResponse,
  type EnvironmentWorkApiResponse,
  type FileMetadataApiResponse,
  type FileMetadataPageResponse,
  type ManagedEntityApiResponse,
  type ManagedEntityFormValues,
  type ManagedEntityListFilters,
  type ManagedEntitySection,
  type MemoryApiResponse,
  type MemoryFormValues,
  type MemoryStoreApiResponse,
  type PageCursor,
  type PageResponse,
  type QuickstartSessionEvent,
  type SessionMessageContentBlock,
  type QuickstartStreamEvent,
  type SessionApiResponse,
  type SessionDetailDeltaFrame,
  type SessionDetailDeltaFrames,
  type SessionDetailEventCache,
  type SessionEventCachePatch,
  type SessionFileResourceFormValue,
  type SessionResourceApiResponse,
  type SessionThreadApiResponse,
  type SessionToolConfirmationInput,
  type VaultApiResponse,
  type VaultCredentialApiResponse,
} from './types';
import { isContentSha256, toRecord } from './utils';

function sessionEventType(event: QuickstartSessionEvent) {
  return typeof event.type === 'string' && event.type ? event.type : 'event';
}

export function workspaceHeaders(workspaceId: string) {
  return workspaceId ? { 'x-workspace-id': workspaceId } : undefined;
}

export function sdkBody(value: object): Record<string, unknown> {
  return value as Record<string, unknown>;
}

export const defaultAgentFilters: AgentListFilters = { created: 'all', status: 'active' };

export const agentsListLimit = 20;

export const managedEntityListLimit = consoleResourceListLimit;

export const agentSearchLimit = 100;

export const agentSearchMaxPages = 3;

export const exactAgentIdPattern = /^agent_(?:staging_|local_)?[0-9a-zA-Z]{20,}$/i;

export function createdFilterStartISOString(filter: AgentCreatedFilter) {
  const now = Date.now();
  if (filter === 'last7') {
    return new Date(now - 7 * 24 * 60 * 60 * 1000).toISOString();
  }
  if (filter === 'last30') {
    return new Date(now - 30 * 24 * 60 * 60 * 1000).toISOString();
  }
  return null;
}

export function listAgents(
  workspaceId: string,
  page?: PageCursor,
  filters: AgentListFilters = defaultAgentFilters,
  limit = agentsListLimit,
  signal?: AbortSignal,
) {
  const params: Record<string, string | number | boolean> = {
    limit,
    include_archived: filters.status === 'all',
  };
  const createdAtGTE = createdFilterStartISOString(filters.created);
  if (createdAtGTE) {
    params['created_at[gte]'] = createdAtGTE;
  }
  if (page) {
    params.page = page;
  }
  return anthropicBetaApi.agents.list<AgentApiResponse>(params, workspaceId, signal) as Promise<AgentPageResponse>;
}

export function searchAgentsByNamePage(
  workspaceId: string,
  name: string,
  limit: number,
  page?: PageCursor,
  filters: AgentListFilters = defaultAgentFilters,
) {
  return consoleApi<AgentPageResponse>('/v1/agents:search?beta=true', {
    method: 'POST',
    headers: workspaceHeaders(workspaceId),
    body: JSON.stringify({
      name,
      limit,
      include_archived: filters.status === 'all',
      ...(page ? { page } : {}),
    }),
  });
}

export function dedupeAgentsById(agents: AgentApiResponse[]) {
  const seen = new Set<string>();
  return agents.filter((agent) => {
    if (seen.has(agent.id)) {
      return false;
    }
    seen.add(agent.id);
    return true;
  });
}

export async function searchAgentsByName(
  workspaceId: string,
  name: string,
  filters: AgentListFilters = defaultAgentFilters,
): Promise<AgentSearchResponse> {
  const rows: AgentApiResponse[] = [];
  let cursor: PageCursor = null;
  let nextPage: PageCursor = null;
  let truncated = false;

  for (let pageCount = 0; pageCount < agentSearchMaxPages && rows.length < agentSearchLimit; pageCount += 1) {
    const limit = Math.max(1, agentSearchLimit - rows.length);
    const page = await searchAgentsByNamePage(workspaceId, name, limit, cursor, filters);
    rows.push(...(page.data ?? []));
    nextPage = page.next_page ?? null;
    if (!nextPage) {
      break;
    }
    if (rows.length >= agentSearchLimit || pageCount + 1 >= agentSearchMaxPages) {
      truncated = true;
      break;
    }
    cursor = nextPage;
  }

  return {
    data: dedupeAgentsById(rows).slice(0, agentSearchLimit),
    next_page: nextPage,
    truncated,
  };
}

export function createAgent(input: CreateAgentInput, workspaceId: string) {
  return anthropicBetaApi.agents.create<AgentApiResponse>(sdkBody(input), workspaceId);
}

export function archiveAgent(agentId: string, workspaceId: string) {
  return anthropicBetaApi.agents.archive<AgentApiResponse>(agentId, workspaceId);
}

export function retrieveAgent(agentId: string, workspaceId: string, version?: number | null, signal?: AbortSignal) {
  const params: Record<string, number> = {};
  if (version) {
    params.version = version;
  }
  return anthropicBetaApi.agents.retrieve<AgentApiResponse>(agentId, params, workspaceId, signal);
}

export function listAgentVersions(agentId: string, workspaceId: string) {
  return anthropicBetaApi.agents.versions.list<AgentApiResponse>(
    agentId,
    { limit: 100 },
    workspaceId,
  ) as Promise<AgentPageResponse>;
}

export type AgentSkillApiResponse = {
  id: string;
  type: 'skill';
  display_title: string;
  latest_version: string;
  source: string;
  created_at: string;
  updated_at: string;
};

export function retrieveAgentSkill(skillId: string, workspaceId: string) {
  return anthropicBetaApi.skills.retrieve<AgentSkillApiResponse>(skillId, workspaceId);
}

export function updateAgentDetail(agentId: string, input: AgentUpdateInput, workspaceId: string) {
  return anthropicBetaApi.agents.update<AgentApiResponse>(agentId, sdkBody(input), workspaceId);
}

export function listAgentDetailSessions(agentId: string, workspaceId: string, filters: AgentDetailSessionFilters) {
  const statuses = agentDetailStatusValues(filters.status);
  const params: Record<string, unknown> = {
    limit: 8,
    agent_id: agentId,
  };
  const createdRange = agentDetailCreatedRange(filters.created);
  if (createdRange.gte) {
    params['created_at[gte]'] = createdRange.gte;
  }
  if (createdRange.lte) {
    params['created_at[lte]'] = createdRange.lte;
  }
  if (filters.version) {
    params.agent_version = filters.version;
  }
  if (filters.deploymentId) {
    params.deployment_id = filters.deploymentId;
  }
  if (statuses.length) {
    params.statuses = statuses;
  }
  if (statuses.includes('terminated')) {
    params.include_archived = true;
  }
  if (filters.cursor) {
    params.page = filters.cursor;
  }
  return anthropicBetaApi.sessions.list<SessionApiResponse>(params, workspaceId) as Promise<
    PageResponse<SessionApiResponse>
  >;
}

export function listAgentDetailDeployments(
  agentId: string,
  workspaceId: string,
  filters: AgentDetailDeploymentFilters,
) {
  const params: Record<string, string | number | boolean> = {
    limit: 20,
    agent_id: agentId,
    include_archived: true,
  };
  if (filters.cursor) {
    params.page = filters.cursor;
  }
  return anthropicBetaApi.deployments.list<DeploymentApiResponse>(params, workspaceId) as Promise<
    PageResponse<DeploymentApiResponse>
  >;
}

export function createAgentDetailSession(
  agent: AgentApiResponse,
  values: ManagedEntityFormValues,
  workspaceId: string,
) {
  return anthropicBetaApi.sessions.create<SessionApiResponse>(
    {
      title: values.name.trim() || undefined,
      agent: { type: 'agent', id: agent.id },
      environment_id: values.environmentId,
      vault_ids: values.vaultIds.length ? values.vaultIds : undefined,
      resources: managedResourcesBody(values, true),
    },
    workspaceId,
  );
}

export function createAgentDetailDeployment(
  agent: AgentApiResponse,
  values: ManagedEntityFormValues,
  workspaceId: string,
) {
  return anthropicBetaApi.deployments.create<DeploymentApiResponse>(
    {
      name: values.name.trim(),
      description: values.description.trim() || null,
      agent: { type: 'agent', id: agent.id, version: agent.version },
      environment_id: values.environmentId,
      vault_ids: values.vaultIds,
      metadata: {},
      resources: managedResourcesBody(values, true),
      initial_events: deploymentInitialEvents(values.initialMessage),
      schedule: deploymentSchedule(values),
    },
    workspaceId,
  );
}

export function listConsoleSessions(
  orgUuid: string,
  workspaceId: string,
  page?: PageCursor,
  filters?: ManagedEntityListFilters,
) {
  const context = getConsoleRequestContext();
  const resolvedOrgUuid = orgUuid || context.organizationUuid || '';
  const params = new URLSearchParams({
    limit: String(managedEntityListLimit),
    include_archived: String(filters?.includeArchived ?? false),
    sort_by: filters?.sortBy ?? 'updated_at',
  });
  if (page) params.set('page', page);
  if (filters?.created) {
    const createdRange = agentDetailCreatedRange(filters.created);
    if (createdRange.gte) params.set('created_at[gte]', createdRange.gte);
    if (createdRange.lte) params.set('created_at[lte]', createdRange.lte);
  }
  if (filters?.agentId) params.set('agent_id', filters.agentId);
  if (filters?.deploymentId) params.set('deployment_id', filters.deploymentId);
  for (const status of filters?.statuses ?? []) {
    params.append('statuses[]', status);
  }
  const path = `/api/console/organizations/${encodeURIComponent(resolvedOrgUuid)}/workspaces/${encodeURIComponent(workspaceId)}/sessions?${params.toString()}`;
  return consoleApi<PageResponse<SessionApiResponse>>(path, {
    context: {
      ...context,
      organizationUuid: resolvedOrgUuid || undefined,
      workspaceId: workspaceId || undefined,
    },
  });
}

function managedEntityListParams(
  section: ManagedEntitySection,
  page?: PageCursor,
  filters?: ManagedEntityListFilters,
  limit = managedEntityListLimit,
) {
  const params: Record<string, unknown> = {
    limit,
    include_archived: filters?.includeArchived ?? false,
  };
  if (page) {
    params.page = page;
  }
  if (filters?.created) {
    const createdRange = agentDetailCreatedRange(filters.created);
    if (createdRange.gte) {
      params['created_at[gte]'] = createdRange.gte;
    }
    if (createdRange.lte) {
      params['created_at[lte]'] = createdRange.lte;
    }
  }
  if (section === 'sessions') {
    if (filters?.agentId) {
      params.agent_id = filters.agentId;
    }
    if (filters?.deploymentId) {
      params.deployment_id = filters.deploymentId;
    }
    if (filters?.statuses?.length) {
      params.statuses = filters.statuses;
    }
  }
  if (section === 'deployments') {
    if (filters?.agentId) {
      params.agent_id = filters.agentId;
    }
    if (filters?.status === 'all') {
      params.include_archived = true;
    } else if (filters?.status) {
      delete params.include_archived;
      params.status = filters.status;
    }
  }
  return params;
}

export function listManagedEntities(
  section: ManagedEntitySection,
  workspaceId: string,
  page?: PageCursor,
  filters?: ManagedEntityListFilters,
  limit = managedEntityListLimit,
  signal?: AbortSignal,
) {
  const params = managedEntityListParams(section, page, filters, limit);
  switch (section) {
    case 'sessions':
      return anthropicBetaApi.sessions.list<SessionApiResponse>(params, workspaceId, signal) as Promise<
        PageResponse<ManagedEntityApiResponse>
      >;
    case 'deployments':
      return anthropicBetaApi.deployments.list<DeploymentApiResponse>(params, workspaceId, signal) as Promise<
        PageResponse<ManagedEntityApiResponse>
      >;
    case 'environments':
      return anthropicBetaApi.environments.list<EnvironmentApiResponse>(params, workspaceId, signal) as Promise<
        PageResponse<ManagedEntityApiResponse>
      >;
    case 'credential-vaults':
      return anthropicBetaApi.vaults.list<VaultApiResponse>(params, workspaceId, signal) as Promise<
        PageResponse<ManagedEntityApiResponse>
      >;
    case 'memory-stores':
      return anthropicBetaApi.memoryStores.list<MemoryStoreApiResponse>(params, workspaceId, signal) as Promise<
        PageResponse<ManagedEntityApiResponse>
      >;
  }
}

export function retrieveManagedEntity(section: ManagedEntitySection, entityId: string, workspaceId: string) {
  switch (section) {
    case 'sessions':
      return anthropicBetaApi.sessions.retrieve<SessionApiResponse>(
        entityId,
        workspaceId,
      ) as Promise<ManagedEntityApiResponse>;
    case 'deployments':
      return anthropicBetaApi.deployments.retrieve<DeploymentApiResponse>(
        entityId,
        workspaceId,
      ) as Promise<ManagedEntityApiResponse>;
    case 'environments':
      return anthropicBetaApi.environments.retrieve<EnvironmentApiResponse>(
        entityId,
        workspaceId,
      ) as Promise<ManagedEntityApiResponse>;
    case 'credential-vaults':
      return anthropicBetaApi.vaults.retrieve<VaultApiResponse>(
        entityId,
        workspaceId,
      ) as Promise<ManagedEntityApiResponse>;
    case 'memory-stores':
      return anthropicBetaApi.memoryStores.retrieve<MemoryStoreApiResponse>(
        entityId,
        workspaceId,
      ) as Promise<ManagedEntityApiResponse>;
  }
}

export function createManagedEntity(
  section: ManagedEntitySection,
  values: ManagedEntityFormValues,
  workspaceId: string,
) {
  const body = createManagedEntityBody(section, values);
  switch (section) {
    case 'sessions':
      return anthropicBetaApi.sessions.create<SessionApiResponse>(
        body,
        workspaceId,
      ) as Promise<ManagedEntityApiResponse>;
    case 'deployments':
      return anthropicBetaApi.deployments.create<DeploymentApiResponse>(
        body,
        workspaceId,
      ) as Promise<ManagedEntityApiResponse>;
    case 'environments':
      return anthropicBetaApi.environments.create<EnvironmentApiResponse>(
        body,
        workspaceId,
      ) as Promise<ManagedEntityApiResponse>;
    case 'credential-vaults':
      return anthropicBetaApi.vaults.create<VaultApiResponse>(body, workspaceId) as Promise<ManagedEntityApiResponse>;
    case 'memory-stores':
      return anthropicBetaApi.memoryStores.create<MemoryStoreApiResponse>(
        body,
        workspaceId,
      ) as Promise<ManagedEntityApiResponse>;
  }
}

export function updateSessionBudget(
  sessionId: string,
  budget: { type: 'limit'; max_list_cost: { amount: string; currency: string } } | null,
  workspaceId: string,
) {
  return anthropicBetaApi.sessions.update<SessionApiResponse>(
    sessionId,
    { budget },
    workspaceId,
  ) as Promise<SessionApiResponse>;
}

export function updateManagedEntity(
  section: ManagedEntitySection,
  entityId: string,
  values: ManagedEntityFormValues,
  workspaceId: string,
) {
  const body = updateManagedEntityBody(section, values);
  switch (section) {
    case 'sessions':
      return anthropicBetaApi.sessions.update<SessionApiResponse>(
        entityId,
        body,
        workspaceId,
      ) as Promise<ManagedEntityApiResponse>;
    case 'deployments':
      return anthropicBetaApi.deployments.update<DeploymentApiResponse>(
        entityId,
        body,
        workspaceId,
      ) as Promise<ManagedEntityApiResponse>;
    case 'environments':
      return anthropicBetaApi.environments.update<EnvironmentApiResponse>(
        entityId,
        body,
        workspaceId,
      ) as Promise<ManagedEntityApiResponse>;
    case 'credential-vaults':
      return anthropicBetaApi.vaults.update<VaultApiResponse>(
        entityId,
        body,
        workspaceId,
      ) as Promise<ManagedEntityApiResponse>;
    case 'memory-stores':
      return anthropicBetaApi.memoryStores.update<MemoryStoreApiResponse>(
        entityId,
        body,
        workspaceId,
      ) as Promise<ManagedEntityApiResponse>;
  }
}

export function archiveManagedEntity(section: ManagedEntitySection, entityId: string, workspaceId: string) {
  switch (section) {
    case 'sessions':
      return anthropicBetaApi.sessions.archive<SessionApiResponse>(
        entityId,
        workspaceId,
      ) as Promise<ManagedEntityApiResponse>;
    case 'deployments':
      return anthropicBetaApi.deployments.archive<DeploymentApiResponse>(
        entityId,
        workspaceId,
      ) as Promise<ManagedEntityApiResponse>;
    case 'environments':
      return anthropicBetaApi.environments.archive<EnvironmentApiResponse>(
        entityId,
        workspaceId,
      ) as Promise<ManagedEntityApiResponse>;
    case 'credential-vaults':
      return anthropicBetaApi.vaults.archive<VaultApiResponse>(
        entityId,
        workspaceId,
      ) as Promise<ManagedEntityApiResponse>;
    case 'memory-stores':
      return anthropicBetaApi.memoryStores.archive<MemoryStoreApiResponse>(
        entityId,
        workspaceId,
      ) as Promise<ManagedEntityApiResponse>;
  }
}

export function deleteManagedEntity(section: ManagedEntitySection, entityId: string, workspaceId: string) {
  switch (section) {
    case 'sessions':
      return anthropicBetaApi.sessions.delete<{ id: string; type: string }>(entityId, workspaceId);
    case 'environments':
      return anthropicBetaApi.environments.delete<{ id: string; type: string }>(entityId, workspaceId);
    case 'credential-vaults':
      return anthropicBetaApi.vaults.delete<{ id: string; type: string }>(entityId, workspaceId);
    case 'memory-stores':
      return anthropicBetaApi.memoryStores.delete<{ id: string; type: string }>(entityId, workspaceId);
    case 'deployments':
      return anthropicBetaApi.deployments.archive<{ id: string; type: string }>(entityId, workspaceId);
  }
}

export function runDeployment(deploymentId: string, workspaceId: string) {
  return anthropicBetaApi.deployments.run<unknown>(deploymentId, workspaceId);
}

export function pauseDeployment(deploymentId: string, workspaceId: string) {
  return anthropicBetaApi.deployments.pause<DeploymentApiResponse>(deploymentId, workspaceId);
}

export function unpauseDeployment(deploymentId: string, workspaceId: string) {
  return anthropicBetaApi.deployments.unpause<DeploymentApiResponse>(deploymentId, workspaceId);
}

export function listDeploymentRuns(deploymentId: string, workspaceId: string) {
  return anthropicBetaApi.deploymentRuns.list<DeploymentRunApiResponse>(
    { limit: 60, deployment_id: deploymentId },
    workspaceId,
  ) as Promise<PageResponse<DeploymentRunApiResponse>>;
}

export function listEnvironmentWork(environmentId: string, workspaceId: string) {
  return anthropicBetaApi.environments.work.list<EnvironmentWorkApiResponse>(
    environmentId,
    { limit: 50 },
    workspaceId,
  ) as Promise<PageResponse<EnvironmentWorkApiResponse>>;
}

export function listSessionResources(sessionId: string, workspaceId: string) {
  return anthropicBetaApi.sessions.resources.list<SessionResourceApiResponse>(sessionId, {}, workspaceId) as Promise<
    PageResponse<SessionResourceApiResponse>
  >;
}

export function addSessionFileResource(sessionId: string, resource: SessionFileResourceFormValue, workspaceId: string) {
  return anthropicBetaApi.sessions.resources.add<SessionResourceApiResponse>(
    sessionId,
    sessionFileResourcePayload(resource),
    workspaceId,
  );
}

export function updateSessionGitResourceToken(
  sessionId: string,
  resourceId: string,
  token: string,
  workspaceId: string,
) {
  return anthropicBetaApi.sessions.resources.update<SessionResourceApiResponse>(
    sessionId,
    resourceId,
    token.trim(),
    workspaceId,
  );
}

export function retrieveFileMetadata(fileId: string, workspaceId: string) {
  return anthropicBetaApi.files.retrieveMetadata<FileMetadataApiResponse>(fileId, workspaceId);
}

export function listSessionFileOptions(workspaceId: string) {
  return listFileMetadataPages(workspaceId);
}

export function listSessionFiles(sessionId: string, workspaceId: string, signal?: AbortSignal) {
  return listFileMetadataPages(workspaceId, { scope_id: sessionId, betas: ['managed-agents-2026-04-01'] }, signal);
}

async function listFileMetadataPages(
  workspaceId: string,
  params: Record<string, unknown> = {},
  signal?: AbortSignal,
): Promise<FileMetadataPageResponse> {
  const data: FileMetadataApiResponse[] = [];
  let afterId: string | undefined;
  let firstId: string | null | undefined;
  let lastId: string | null | undefined;
  const cursors = new Set<string>();

  for (;;) {
    const page = (await anthropicBetaApi.files.list<FileMetadataApiResponse>(
      { ...params, limit: 1000, ...(afterId ? { after_id: afterId } : {}) },
      workspaceId,
      signal,
    )) as FileMetadataPageResponse;
    data.push(...page.data);
    firstId ??= page.first_id;
    lastId = page.last_id;

    if (!page.has_more) {
      return { data, first_id: firstId, has_more: false, last_id: lastId };
    }
    if (!lastId || cursors.has(lastId)) {
      throw new Error('Files API pagination did not return a new cursor');
    }
    cursors.add(lastId);
    afterId = lastId;
  }
}

export const SESSION_DETAIL_EVENT_PAGE_LIMIT = 500;

export const SESSION_DETAIL_STREAM_IDLE_TIMEOUT_MS = 90_000;

export const SESSION_DETAIL_CHILD_REFETCH_INTERVAL_MS = 5000;

export const sessionDetailRequestInFlight = new Map<string, Promise<unknown>>();

export function sessionDetailSingleFlight<T>(key: string, load: () => Promise<T>): Promise<T> {
  const current = sessionDetailRequestInFlight.get(key) as Promise<T> | undefined;
  if (current) {
    return current;
  }
  const request = load().finally(() => {
    if (sessionDetailRequestInFlight.get(key) === request) {
      sessionDetailRequestInFlight.delete(key);
    }
  });
  sessionDetailRequestInFlight.set(key, request);
  return request;
}

export function retrieveSessionDetailSession(sessionId: string, workspaceId: string) {
  return sessionDetailSingleFlight(
    `session:${workspaceId}:${sessionId}`,
    () => retrieveManagedEntity('sessions', sessionId, workspaceId) as Promise<SessionApiResponse>,
  );
}

export function listSessionThreads(sessionId: string, workspaceId: string, page?: PageCursor, limit = 50) {
  return anthropicBetaApi.sessions.threads.list<SessionThreadApiResponse>(
    sessionId,
    page ? { limit, page } : { limit },
    workspaceId,
  ) as Promise<PageResponse<SessionThreadApiResponse>>;
}

export async function listAllSessionThreads(sessionId: string, workspaceId: string) {
  return sessionDetailSingleFlight(`threads:${workspaceId}:${sessionId}`, async () => {
    const data: SessionThreadApiResponse[] = [];
    let page: PageCursor = null;
    do {
      const response = await listSessionThreads(sessionId, workspaceId, page, SESSION_DETAIL_EVENT_PAGE_LIMIT);
      data.push(...(response.data ?? []));
      page = response.next_page ?? null;
    } while (page);
    return { data, next_page: null } satisfies PageResponse<SessionThreadApiResponse>;
  });
}

export function listSessionEvents(
  sessionId: string,
  workspaceId: string,
  order: 'asc' | 'desc' = 'desc',
  limit = 50,
  page?: PageCursor,
  signal?: AbortSignal,
) {
  return fetchSessionEventsPage({ sessionId, workspaceId, order, limit, page, signal });
}

export async function fetchSessionEventsPage({
  sessionId,
  threadId,
  workspaceId,
  order = 'asc',
  limit = SESSION_DETAIL_EVENT_PAGE_LIMIT,
  page,
  signal,
}: {
  sessionId: string;
  threadId?: string;
  workspaceId: string;
  order?: 'asc' | 'desc';
  limit?: number;
  page?: PageCursor;
  signal?: AbortSignal;
}): Promise<PageResponse<QuickstartSessionEvent>> {
  const params = new URLSearchParams({
    beta: 'true',
    limit: String(limit),
    order,
  });
  if (page) {
    params.set('page', page);
  }
  const headers = new Headers();
  if (workspaceId) {
    headers.set('X-Workspace-ID', workspaceId);
  }
  const path = threadId
    ? `/v1/sessions/${encodeURIComponent(sessionId)}/threads/${encodeURIComponent(threadId)}/events?${params.toString()}`
    : `/v1/sessions/${encodeURIComponent(sessionId)}/events?${params.toString()}`;
  signal = AbortSignal.any([getScopeSignal(), ...(signal ? [signal] : [])]);
  const context = getConsoleRequestContext();
  const response = await fetch(path, {
    credentials: 'include',
    headers: consoleRequestHeaders(headers, context),
    signal,
  });
  signal.throwIfAborted();
  if (!response.ok) {
    reportApiAuthFailure(response.status, context);
    throw new Error(`Could not list session events (${response.status})`);
  }
  const payload = (await response.json()) as Partial<PageResponse<QuickstartSessionEvent>>;
  signal.throwIfAborted();
  return {
    data: Array.isArray(payload.data)
      ? payload.data.map((event) => sessionEventWithResponseThread(event, threadId))
      : [],
    next_page: typeof payload.next_page === 'string' ? payload.next_page : null,
  };
}

export function sessionEventWithResponseThread(event: QuickstartSessionEvent, threadId?: string) {
  if (!threadId) {
    return event;
  }
  const hasOwner =
    (typeof event.session_thread_id === 'string' && event.session_thread_id.trim()) ||
    (typeof event.thread_id === 'string' && event.thread_id.trim());
  return hasOwner ? event : { ...event, session_thread_id: threadId };
}

export function sessionThreadShouldFetchEvents(thread: SessionThreadApiResponse, includeArchived = false) {
  return sessionThreadIsChild(thread) && (includeArchived || !sessionThreadIsArchived(thread));
}

export function sessionThreadIsChild(thread: SessionThreadApiResponse) {
  return typeof thread.parent_thread_id === 'string' && thread.parent_thread_id.trim().length > 0;
}

export function sessionThreadIsArchived(thread: SessionThreadApiResponse) {
  return typeof thread.archived_at === 'string' && thread.archived_at.trim().length > 0;
}

export function sessionThreadListSignature(threads: SessionThreadApiResponse[]) {
  return threads
    .map(
      (thread) =>
        `${thread.id}:${thread.type}:${thread.status ?? ''}:${thread.archived_at ?? ''}:${thread.parent_thread_id ?? ''}:${thread.updated_at ?? ''}`,
    )
    .join('|');
}

export function postQuickstartSessionMessage(
  sessionId: string,
  message: string | SessionMessageContentBlock[],
  workspaceId: string,
) {
  return anthropicBetaApi.sessions.events.send<{ data?: QuickstartSessionEvent[] }>(
    sessionId,
    {
      events: [
        { type: 'user.message', content: typeof message === 'string' ? [{ type: 'text', text: message }] : message },
      ],
    },
    workspaceId,
  );
}

export function postSessionToolConfirmation(
  sessionId: string,
  input: SessionToolConfirmationInput,
  workspaceId: string,
) {
  const denyMessage = input.denyMessage?.trim();
  const event: Record<string, unknown> = input.customTool
    ? {
        type: 'user.custom_tool_result',
        custom_tool_use_id: input.toolUseId,
        is_error: input.result === 'deny',
        ...(input.result === 'allow' ? { content: [{ type: 'text', text: JSON.stringify(input.answers ?? {}) }] } : {}),
      }
    : {
        type: 'user.tool_confirmation',
        tool_use_id: input.toolUseId,
        result: input.result,
        ...(denyMessage ? { deny_message: denyMessage } : {}),
      };
  const sessionThreadId = input.sessionThreadId?.trim();
  if (sessionThreadId) {
    event.session_thread_id = sessionThreadId;
  }
  return anthropicBetaApi.sessions.events.send<{ data?: QuickstartSessionEvent[] }>(
    sessionId,
    { events: [event] },
    workspaceId,
  );
}

export function interruptQuickstartSession(sessionId: string, workspaceId: string) {
  return anthropicBetaApi.sessions.events.send<unknown>(
    sessionId,
    {
      events: [{ type: 'user.interrupt' }],
    },
    workspaceId,
  );
}

export async function streamSessionEvents({
  sessionId,
  threadId,
  workspaceId,
  signal,
  onOpen,
  onEvent,
}: {
  sessionId: string;
  threadId?: string;
  workspaceId: string;
  signal: AbortSignal;
  onOpen?: () => void;
  onEvent: (event: QuickstartSessionEvent) => void;
}) {
  const headers = new Headers({ Accept: 'text/event-stream' });
  if (workspaceId) {
    headers.set('X-Workspace-ID', workspaceId);
  }
  const params = new URLSearchParams({ beta: 'true' });
  params.append('event_deltas[]', 'agent.message');
  params.append('event_deltas[]', 'agent.thinking');
  const path = threadId
    ? `/v1/sessions/${encodeURIComponent(sessionId)}/threads/${encodeURIComponent(threadId)}/stream?${params.toString()}`
    : `/v1/sessions/${encodeURIComponent(sessionId)}/events/stream?${params.toString()}`;
  signal = AbortSignal.any([getScopeSignal(), signal]);
  const context = getConsoleRequestContext();
  const streamSignal = sessionLinkedAbortSignal(signal, SESSION_DETAIL_STREAM_IDLE_TIMEOUT_MS);
  try {
    const response = await fetch(path, {
      credentials: 'include',
      headers: consoleRequestHeaders(headers, context),
      signal: streamSignal.signal,
    });
    signal.throwIfAborted();
    if (!response.ok || !response.body) {
      reportApiAuthFailure(response.status, context);
      throw new SessionStreamError(response.status);
    }
    onOpen?.();
    const reader = response.body.getReader();
    const decoder = new TextDecoder();
    let buffer = '';
    streamSignal.touch();
    for (;;) {
      const { value, done } = await reader.read();
      signal.throwIfAborted();
      if (done) {
        break;
      }
      streamSignal.touch();
      buffer += decoder.decode(value, { stream: true });
      const parsed = consumeSseBuffer<QuickstartSessionEvent>(buffer);
      buffer = parsed.remaining;
      parsed.events.forEach((event) => onEvent(sessionEventWithResponseThread(event.data, threadId)));
    }
    buffer += decoder.decode();
    consumeSseBuffer<QuickstartSessionEvent>(`${buffer}\n\n`).events.forEach((event) =>
      onEvent(sessionEventWithResponseThread(event.data, threadId)),
    );
  } finally {
    streamSignal.dispose();
  }
}

export class SessionStreamError extends Error {
  status: number;

  constructor(status: number) {
    super(`Session event stream failed (${status})`);
    this.status = status;
  }
}

export function sessionLinkedAbortSignal(parent: AbortSignal, idleTimeoutMs: number) {
  const controller = new AbortController();
  let timeout: number | null = null;
  const abort = () => controller.abort(parent.reason);
  const clear = () => {
    if (timeout !== null) {
      window.clearTimeout(timeout);
      timeout = null;
    }
  };
  const touch = () => {
    clear();
    timeout = window.setTimeout(() => controller.abort(new Error('Session event stream timed out')), idleTimeoutMs);
  };
  if (parent.aborted) {
    abort();
  } else {
    parent.addEventListener('abort', abort, { once: true });
    touch();
  }
  return {
    signal: controller.signal,
    touch,
    dispose: () => {
      clear();
      parent.removeEventListener('abort', abort);
    },
  };
}

export function emptySessionDetailEventCache(): SessionDetailEventCache {
  return {
    events: [],
    syncedThrough: null,
    historyComplete: false,
  };
}

export function sessionDetailEventCacheKey(workspaceId: string, sessionId: string, threadId = '') {
  return ['managed-agents', 'session-detail-events', workspaceId, sessionId, threadId] as const;
}

export function sessionDetailDeltaFramesKey(workspaceId: string, sessionId: string, threadId = '') {
  return ['managed-agents', 'session-detail-delta-frames', workspaceId, sessionId, threadId] as const;
}

const sessionEventArrayIndexCache = new WeakMap<QuickstartSessionEvent[], Map<string, number>>();
const sessionCacheIncompleteIdsCache = new WeakMap<SessionDetailEventCache, Set<string>>();
const sessionCacheEndedEventIdsCache = new WeakMap<SessionDetailEventCache, Set<string>>();
const sessionDeltaFrameMetaCache = new WeakMap<
  QuickstartSessionEvent[],
  { completed: boolean; deltaCount: number; length: number }
>();

function sessionEventIndexMap(events: QuickstartSessionEvent[]) {
  let indexById = sessionEventArrayIndexCache.get(events);
  if (!indexById) {
    indexById = new Map<string, number>();
    for (let index = 0; index < events.length; index += 1) {
      const id = sessionStableEventId(events[index]);
      if (id) {
        indexById.set(id, index);
      }
    }
    sessionEventArrayIndexCache.set(events, indexById);
  }
  return indexById;
}

function sessionCacheEndedEventIds(cache: SessionDetailEventCache) {
  let endedIds = sessionCacheEndedEventIdsCache.get(cache);
  if (!endedIds) {
    endedIds = new Set<string>();
    for (const event of cache.events) {
      if (sessionEventType(event) === 'span.model_request_end' && Array.isArray(event.event_ids)) {
        for (const id of event.event_ids) {
          if (typeof id === 'string') endedIds.add(id);
        }
      }
    }
    sessionCacheEndedEventIdsCache.set(cache, endedIds);
  }
  return endedIds;
}

function sessionDeltaFrameMeta(frame: SessionDetailDeltaFrame) {
  let meta = sessionDeltaFrameMetaCache.get(frame.frames);
  if (!meta || meta.length !== frame.frames.length) {
    let completed = false;
    let deltaCount = 0;
    for (const item of frame.frames) {
      if (sessionFinalAgentEventId(item) !== null) completed = true;
      if (sessionEventType(item) === 'event_delta') deltaCount += 1;
    }
    meta = { completed, deltaCount, length: frame.frames.length };
    sessionDeltaFrameMetaCache.set(frame.frames, meta);
  }
  return meta;
}

export function sessionDeltaFrameDeltaCount(frame: SessionDetailDeltaFrame) {
  return sessionDeltaFrameMeta(frame).deltaCount;
}

export type SessionStreamFrameMergeResult =
  { kind: 'delta'; eventId: string } | { kind: 'history'; eventId?: string } | { kind: 'none' };

export function mergeSessionEventCache(
  cache: SessionDetailEventCache | undefined,
  incoming: QuickstartSessionEvent[],
  patch: SessionEventCachePatch = {},
): SessionDetailEventCache {
  const current = cache ?? emptySessionDetailEventCache();
  const baseIndexById = sessionEventIndexMap(current.events);
  let indexById = baseIndexById;
  let nextEvents: QuickstartSessionEvent[] | null = null;
  let copiedIndex = false;
  const ensureMutable = () => {
    if (!nextEvents) {
      nextEvents = [...current.events];
    }
    if (!copiedIndex) {
      indexById = new Map(baseIndexById);
      copiedIndex = true;
    }
  };

  for (const event of incoming) {
    const id = sessionStableEventId(event);
    if (!id) {
      continue;
    }
    const existingIndex = indexById.get(id);
    if (existingIndex === undefined) {
      ensureMutable();
      indexById.set(id, nextEvents!.length);
      nextEvents!.push(event);
      continue;
    }
    const events = nextEvents ?? current.events;
    const existing = events[existingIndex];
    if (sessionIncomingEventShouldReplace(existing, event)) {
      ensureMutable();
      nextEvents![existingIndex] = event;
    }
  }

  const syncedThrough = patch.syncedThrough !== undefined ? patch.syncedThrough : current.syncedThrough;
  const historyComplete = patch.historyComplete !== undefined ? patch.historyComplete : current.historyComplete;
  if (nextEvents === null && syncedThrough === current.syncedThrough && historyComplete === current.historyComplete) {
    return current;
  }
  const finalEvents = nextEvents ?? current.events;
  if (nextEvents !== null) {
    sessionEventArrayIndexCache.set(finalEvents, indexById);
  }
  return {
    events: finalEvents,
    syncedThrough,
    historyComplete,
  };
}

export function sessionStableEventId(event: QuickstartSessionEvent) {
  return typeof event.id === 'string' && event.id ? event.id : null;
}

export function sessionIncomingEventShouldReplace(existing: QuickstartSessionEvent, incoming: QuickstartSessionEvent) {
  const existingProcessedAt = sessionNullableProcessedAt(existing);
  const incomingProcessedAt = sessionNullableProcessedAt(incoming);
  if (existingProcessedAt !== null && (incomingProcessedAt === null || incoming.is_streaming === true)) {
    return false;
  }
  return replaceEqualDeep(existing, incoming) !== existing;
}

export function sessionNullableProcessedAt(event: QuickstartSessionEvent) {
  return typeof event.processed_at === 'string' && event.processed_at ? event.processed_at : null;
}

export async function syncSessionEventHistory({
  queryClient,
  sessionId,
  workspaceId,
  threadId = '',
  signal,
  mode,
}: {
  queryClient: QueryClient;
  sessionId: string;
  workspaceId: string;
  threadId?: string;
  signal?: AbortSignal;
  mode: 'resume' | 'reset' | 'refresh' | 'poll';
}) {
  const cacheKey = sessionDetailEventCacheKey(workspaceId, sessionId, threadId);
  const requestKey = `events:${workspaceId}:${sessionId}:${threadId}`;
  const previous = sessionDetailRequestInFlight.get(requestKey);
  const scan = async () => {
    if (previous) await previous.catch(() => undefined);
    signal?.throwIfAborted();
    const current = queryClient.getQueryData<SessionDetailEventCache>(cacheKey);
    if (mode === 'resume' && current?.historyComplete) {
      return current;
    }
    const initialPage = mode === 'resume' || mode === 'poll' ? (current?.syncedThrough ?? null) : null;
    if (mode === 'reset') {
      queryClient.setQueryData(cacheKey, emptySessionDetailEventCache());
      queryClient.setQueryData(sessionDetailDeltaFramesKey(workspaceId, sessionId, threadId), {});
    } else if (mode === 'refresh') {
      queryClient.setQueryData<SessionDetailEventCache>(cacheKey, (cache) => ({
        ...(cache ?? emptySessionDetailEventCache()),
        syncedThrough: null,
        historyComplete: false,
      }));
    }
    const historyOrder: string[] = [];
    const historyIds = new Set<string>();
    let page = initialPage;
    try {
      do {
        signal?.throwIfAborted();
        const response = await fetchSessionEventsPage({
          sessionId,
          threadId: threadId || undefined,
          workspaceId,
          order: 'asc',
          limit: SESSION_DETAIL_EVENT_PAGE_LIMIT,
          page,
          signal,
        });
        signal?.throwIfAborted();
        const nextPage = response.next_page ?? null;
        if (initialPage === null) {
          for (const event of response.data) {
            const id = sessionStableEventId(event);
            if (id && !historyIds.has(id)) {
              historyIds.add(id);
              historyOrder.push(id);
            }
          }
        }
        queryClient.setQueryData<SessionDetailEventCache>(cacheKey, (cache) => {
          const merged = mergeSessionEventCache(cache, response.data, {
            historyComplete: !nextPage,
            syncedThrough: nextPage ?? page,
          });
          if (initialPage !== null) return merged;
          if (historyOrder.length === merged.events.length) {
            let alreadyOrdered = true;
            for (let index = 0; index < historyOrder.length; index += 1) {
              if (sessionStableEventId(merged.events[index]) !== historyOrder[index]) {
                alreadyOrdered = false;
                break;
              }
            }
            if (alreadyOrdered) return merged;
          }
          const indexById = sessionEventIndexMap(merged.events);
          const ordered: QuickstartSessionEvent[] = [];
          for (const id of historyOrder) {
            const eventIndex = indexById.get(id);
            if (eventIndex !== undefined) {
              ordered.push(merged.events[eventIndex]);
            }
          }
          for (const event of merged.events) {
            if (!historyIds.has(sessionStableEventId(event) ?? '')) {
              ordered.push(event);
            }
          }
          return {
            ...merged,
            events: ordered,
          };
        });
        response.data.forEach((event) => {
          const finalId = sessionFinalAgentEventId(event);
          if (finalId) reconcileSessionDeltaFrame(queryClient, workspaceId, sessionId, threadId, finalId);
        });
        page = nextPage;
      } while (page);
      signal?.throwIfAborted();
    } catch (error) {
      queryClient.setQueryData<SessionDetailEventCache>(cacheKey, (cache) => ({
        ...(cache ?? emptySessionDetailEventCache()),
        syncedThrough: null,
        historyComplete: false,
      }));
      throw error;
    }
    return queryClient.getQueryData<SessionDetailEventCache>(cacheKey) ?? emptySessionDetailEventCache();
  };
  const request = scan();
  sessionDetailRequestInFlight.set(requestKey, request);
  const cleanup = () => {
    if (sessionDetailRequestInFlight.get(requestKey) === request) sessionDetailRequestInFlight.delete(requestKey);
  };
  void request.then(cleanup, cleanup);
  return request;
}

export function mergeSessionStreamFrame(
  queryClient: QueryClient,
  workspaceId: string,
  sessionId: string,
  threadId: string,
  event: QuickstartSessionEvent,
): SessionStreamFrameMergeResult {
  const eventType = sessionEventType(event);
  if (eventType === 'event_start' || eventType === 'event_delta') {
    return mergeSessionDeltaFrame(queryClient, workspaceId, sessionId, threadId, event);
  }
  const cacheKey = sessionDetailEventCacheKey(workspaceId, sessionId, threadId);
  queryClient.setQueryData<SessionDetailEventCache>(cacheKey, (cache) => mergeSessionEventCache(cache, [event]));
  const finalId = sessionFinalAgentEventId(event);
  if (finalId) {
    reconcileSessionDeltaFrame(queryClient, workspaceId, sessionId, threadId, finalId);
  }
  if (eventType === 'span.model_request_end' && Array.isArray(event.event_ids)) {
    cleanupIncompleteSessionStreamEvents(
      queryClient,
      workspaceId,
      sessionId,
      threadId,
      new Set(event.event_ids.filter((id): id is string => typeof id === 'string')),
    );
  }
  if (eventType.endsWith('status_terminated')) {
    cleanupIncompleteSessionStreamEvents(queryClient, workspaceId, sessionId, threadId);
  }
  return { kind: 'history', eventId: finalId ?? sessionStableEventId(event) ?? undefined };
}

function sessionFinalAgentEventId(event: QuickstartSessionEvent) {
  const type = sessionEventType(event);
  return (type === 'agent.message' || type === 'agent.thinking') && sessionNullableProcessedAt(event) !== null
    ? sessionStableEventId(event)
    : null;
}

function reconcileSessionDeltaFrame(
  queryClient: QueryClient,
  workspaceId: string,
  sessionId: string,
  threadId: string,
  eventId: string,
) {
  const deltaKey = sessionDetailDeltaFramesKey(workspaceId, sessionId, threadId);
  queryClient.setQueryData<SessionDetailDeltaFrames>(deltaKey, (cache) => {
    const existingFrame = cache?.[eventId];
    if (!existingFrame) {
      return cache;
    }
    const eventCache = queryClient.getQueryData<SessionDetailEventCache>(
      sessionDetailEventCacheKey(workspaceId, sessionId, threadId),
    );
    const completedIndex = eventCache ? sessionEventIndexMap(eventCache.events).get(eventId) : undefined;
    const candidate = completedIndex !== undefined ? eventCache?.events[completedIndex] : undefined;
    const completed = candidate && sessionFinalAgentEventId(candidate) !== null ? candidate : undefined;
    if (completed) {
      const meta = sessionDeltaFrameMeta(existingFrame);
      const nextFrames = meta.completed
        ? [
            ...existingFrame.frames.filter((frame) => ['event_start', 'event_delta'].includes(sessionEventType(frame))),
            completed,
          ]
        : [...existingFrame.frames, completed];
      const nextFrame: SessionDetailDeltaFrame = {
        message: completed,
        frames: nextFrames,
      };
      sessionDeltaFrameMetaCache.set(nextFrames, {
        completed: true,
        deltaCount: meta.deltaCount,
        length: nextFrames.length,
      });
      return {
        ...cache,
        [eventId]: nextFrame,
      };
    }
    const next = { ...cache };
    delete next[eventId];
    return next;
  });
}

export function mergeSessionDeltaFrame(
  queryClient: QueryClient,
  workspaceId: string,
  sessionId: string,
  threadId: string,
  event: QuickstartSessionEvent,
): SessionStreamFrameMergeResult {
  const deltaKey = sessionDetailDeltaFramesKey(workspaceId, sessionId, threadId);
  if (sessionEventType(event) === 'event_start') {
    const started = sessionStreamingMessageFromStart(event, threadId);
    const id = sessionStableEventId(started);
    if (!id) {
      return { kind: 'none' };
    }
    const cacheKey = sessionDetailEventCacheKey(workspaceId, sessionId, threadId);
    const eventCache = queryClient.getQueryData<SessionDetailEventCache>(cacheKey);
    if (eventCache) {
      const existingIndex = sessionEventIndexMap(eventCache.events).get(id);
      const existing = existingIndex !== undefined ? eventCache.events[existingIndex] : undefined;
      const completed =
        (existing !== undefined && sessionFinalAgentEventId(existing) !== null) ||
        sessionCacheEndedEventIds(eventCache).has(id);
      if (completed) {
        return { kind: 'none' };
      }
    }
    const nextFrame: SessionDetailDeltaFrame = { message: started, frames: [event] };
    sessionDeltaFrameMetaCache.set(nextFrame.frames, { completed: false, deltaCount: 0, length: 1 });
    queryClient.setQueryData<SessionDetailDeltaFrames>(deltaKey, (cache) => ({
      ...(cache ?? {}),
      [id]: nextFrame,
    }));
    queryClient.setQueryData<SessionDetailEventCache>(cacheKey, (cache) =>
      mergeSessionEventCache(cache, [{ ...started, processed_at: null, is_streaming: true }]),
    );
    return { kind: 'history', eventId: id };
  }

  const eventId = typeof event.event_id === 'string' ? event.event_id : '';
  if (!eventId) {
    return { kind: 'none' };
  }
  const cache = queryClient.getQueryData<SessionDetailDeltaFrames>(deltaKey);
  const current = cache?.[eventId];
  if (!current) {
    return { kind: 'none' };
  }
  const meta = sessionDeltaFrameMeta(current);
  if (meta.completed) {
    return { kind: 'none' };
  }
  current.message = sessionStreamingMessageFromDelta(current.message, event);
  current.frames.push(event);
  meta.deltaCount += 1;
  meta.length = current.frames.length;
  return { kind: 'delta', eventId };
}

export function sessionStreamingMessageFromStart(
  event: QuickstartSessionEvent,
  threadId: string,
): QuickstartSessionEvent {
  const started = toRecord(event.event) ?? {};
  const type = sessionEventType(started);
  const content = Array.isArray(started.content) ? started.content : [];
  return sessionEventWithResponseThread(
    {
      ...started,
      type: type === 'agent.thinking' ? 'agent.thinking' : 'agent.message',
      content,
      processed_at: started.processed_at ?? event.processed_at,
    },
    threadId || undefined,
  );
}

export function sessionStreamingMessageFromDelta(
  message: QuickstartSessionEvent,
  event: QuickstartSessionEvent,
): QuickstartSessionEvent {
  const delta = toRecord(event.delta);
  const contentDelta = toRecord(delta?.content);
  if (!contentDelta) {
    return message;
  }
  const index = typeof delta?.index === 'number' ? delta.index : 0;
  const content = Array.isArray(message.content) ? [...message.content] : [];
  const currentBlock = toRecord(content[index]);
  if (!currentBlock) {
    content[index] = { ...contentDelta };
    return { ...message, content };
  }
  if (contentDelta.type === 'text' && currentBlock.type === 'text') {
    content[index] = { ...currentBlock, text: `${currentBlock.text ?? ''}${contentDelta.text ?? ''}` };
    return { ...message, content };
  }
  if (contentDelta.type === 'thinking' && currentBlock.type === 'thinking') {
    const nextThinking = `${currentBlock.thinking ?? currentBlock.text ?? ''}${contentDelta.thinking ?? contentDelta.text ?? ''}`;
    content[index] = { ...currentBlock, thinking: nextThinking };
    return { ...message, content };
  }
  return message;
}

export function cleanupIncompleteSessionStreamEvents(
  queryClient: QueryClient,
  workspaceId: string,
  sessionId: string,
  threadId = '',
  eventIds?: ReadonlySet<string>,
) {
  const cacheKey = sessionDetailEventCacheKey(workspaceId, sessionId, threadId);
  const removedEventIds = new Set<string>();
  queryClient.setQueryData<SessionDetailEventCache>(cacheKey, (cache) => {
    if (!cache) {
      return cache;
    }
    const events = cache.events.filter((event) => {
      if (!sessionEventIsIncompleteStreamPreview(event)) {
        return true;
      }
      const eventId = sessionStableEventId(event);
      if (eventIds && (!eventId || !eventIds.has(eventId))) {
        return true;
      }
      if (eventId) removedEventIds.add(eventId);
      return false;
    });
    return events.length === cache.events.length ? cache : { ...cache, events };
  });
  if (!removedEventIds.size) {
    return;
  }
  const deltaKey = sessionDetailDeltaFramesKey(workspaceId, sessionId, threadId);
  queryClient.setQueryData<SessionDetailDeltaFrames>(deltaKey, (cache) => {
    if (!cache) return cache;
    const frames = Object.fromEntries(Object.entries(cache).filter(([eventId]) => !removedEventIds.has(eventId)));
    return Object.keys(frames).length === Object.keys(cache).length ? cache : frames;
  });
}

function sessionEventIsIncompleteStreamPreview(event: QuickstartSessionEvent) {
  const type = sessionEventType(event);
  return (type === 'agent.message' || type === 'agent.thinking') && sessionNullableProcessedAt(event) === null;
}

export function sessionIncompleteStreamEventIds(
  queryClient: QueryClient,
  workspaceId: string,
  sessionId: string,
  threadId = '',
): ReadonlySet<string> {
  const cache = queryClient.getQueryData<SessionDetailEventCache>(
    sessionDetailEventCacheKey(workspaceId, sessionId, threadId),
  );
  if (!cache) {
    return new Set<string>();
  }
  let cached = sessionCacheIncompleteIdsCache.get(cache);
  if (!cached) {
    cached = new Set<string>();
    for (const event of cache.events) {
      if (sessionEventIsIncompleteStreamPreview(event)) {
        const id = sessionStableEventId(event);
        if (id) cached.add(id);
      }
    }
    sessionCacheIncompleteIdsCache.set(cache, cached);
  }
  return cached;
}

export function sessionDetailDeltaFrameById(
  queryClient: QueryClient,
  workspaceId: string,
  sessionId: string,
  threadIds: string[],
  eventId: string,
): SessionDetailDeltaFrame | undefined {
  for (let index = threadIds.length - 1; index >= 0; index -= 1) {
    const frames = queryClient.getQueryData<SessionDetailDeltaFrames>(
      sessionDetailDeltaFramesKey(workspaceId, sessionId, threadIds[index]),
    );
    const frame = frames?.[eventId];
    if (frame) return frame;
  }
  return undefined;
}

export async function reconcileIncompleteSessionStreamEvents(
  queryClient: QueryClient,
  workspaceId: string,
  sessionId: string,
  threadId = '',
  signal?: AbortSignal,
  eventIds?: ReadonlySet<string>,
) {
  await syncSessionEventHistory({ queryClient, workspaceId, sessionId, threadId, signal, mode: 'refresh' });
  if (!signal?.aborted) {
    cleanupIncompleteSessionStreamEvents(queryClient, workspaceId, sessionId, threadId, eventIds);
  }
}

export function sessionDetailScopeEvents(
  queryClient: QueryClient,
  workspaceId: string,
  sessionId: string,
  threadIds: string[],
) {
  const events = threadIds.flatMap((threadId) => {
    const cache = queryClient.getQueryData<SessionDetailEventCache>(
      sessionDetailEventCacheKey(workspaceId, sessionId, threadId),
    );
    return cache?.events ?? [];
  });
  return mergeSessionEventsById(events);
}

export function sessionDetailDeltaFrames(
  queryClient: QueryClient,
  workspaceId: string,
  sessionId: string,
  threadIds: string[],
) {
  const frames: SessionDetailDeltaFrames = {};
  threadIds.forEach((threadId) => {
    Object.assign(
      frames,
      queryClient.getQueryData<SessionDetailDeltaFrames>(
        sessionDetailDeltaFramesKey(workspaceId, sessionId, threadId),
      ) ?? {},
    );
  });
  return frames;
}

export function mergeSessionEventsById(events: QuickstartSessionEvent[]) {
  const cache = mergeSessionEventCache(undefined, events);
  return coalesceSessionCrossPostedToolEvents(cache.events);
}

export function coalesceSessionCrossPostedToolEvents(events: QuickstartSessionEvent[]) {
  const aliases = new Map<string, string>();
  events.forEach((event) => {
    if (!sessionCrossPostedToolEventKey(event)) return;
    const id = sessionEventStringField(event, 'id');
    const originalId = sessionEventStringField(event, 'original_event_id');
    const primaryId = sessionEventStringField(event, 'primary_event_id');
    if (originalId) aliases.set(id, originalId);
    if (primaryId) aliases.set(primaryId, originalId || id);
  });
  const output: QuickstartSessionEvent[] = [];
  const indexByKey = new Map<string, number>();
  events.forEach((rawEvent) => {
    const event = sessionEventWithToolIdentity(rawEvent, aliases);
    const canonicalKey = sessionCrossPostedToolEventKey(event);
    if (!canonicalKey) {
      output.push(event);
      return;
    }
    const existingIndex = indexByKey.get(canonicalKey);
    if (existingIndex === undefined) {
      indexByKey.set(canonicalKey, output.length);
      output.push(event);
    } else if (aliases.size && sessionEventStringField(rawEvent, 'id') === sessionEventToolUseId(event)) {
      output[existingIndex] = event;
    }
  });
  return output;
}

function sessionEventWithToolIdentity(event: QuickstartSessionEvent, aliases: Map<string, string>) {
  if (!aliases.size) return event;
  const normalized = { ...event };
  for (const field of ['id', 'tool_use_id', 'mcp_tool_use_id', 'custom_tool_use_id']) {
    const id = aliases.get(sessionEventStringField(event, field));
    if (id) normalized[field] = id;
  }
  const stopReason = toRecord(event.stop_reason);
  if (Array.isArray(stopReason?.event_ids)) {
    normalized.stop_reason = {
      ...stopReason,
      event_ids: stopReason.event_ids.map((id) => (typeof id === 'string' ? (aliases.get(id) ?? id) : id)),
    };
  }
  return normalized;
}

export function sessionCrossPostedToolEventKey(event: QuickstartSessionEvent) {
  const type = sessionEventType(event);
  if (type !== 'agent.tool_use' && type !== 'agent.mcp_tool_use' && type !== 'agent.custom_tool_use') {
    return '';
  }
  const threadId = sessionEventOwnerThreadId(event);
  const toolUseId = sessionEventToolUseId(event);
  if (!threadId || !toolUseId) {
    return '';
  }
  return `${type}:${threadId}:${toolUseId}`;
}

export function sessionEventOwnerThreadId(event: QuickstartSessionEvent) {
  return sessionEventStringField(event, 'session_thread_id') || sessionEventStringField(event, 'thread_id');
}

export function sessionEventToolUseId(event: QuickstartSessionEvent) {
  return (
    sessionEventStringField(event, 'tool_use_id') ||
    sessionEventStringField(event, 'mcp_tool_use_id') ||
    sessionEventStringField(event, 'custom_tool_use_id') ||
    sessionEventStringField(event, 'id')
  );
}

export function sessionEventStringField(event: QuickstartSessionEvent, field: string) {
  const value = event[field];
  return typeof value === 'string' ? value.trim() : '';
}

export function sessionStreamShouldStop(error: unknown) {
  return error instanceof SessionStreamError && (error.status === 401 || error.status === 403 || error.status === 404);
}

export function sessionStreamBackoff(error: unknown, currentBackoff: number) {
  if (error instanceof SessionStreamError && error.status === 429) {
    return Math.max(currentBackoff, 10_000);
  }
  return Math.min(Math.max(currentBackoff * 2 || 1000, 1000), 10_000);
}

export function sleepWithAbort(ms: number, signal: AbortSignal) {
  return new Promise<void>((resolve, reject) => {
    if (signal.aborted) {
      reject(signal.reason);
      return;
    }
    let timer: number;
    const abort = () => {
      window.clearTimeout(timer);
      reject(signal.reason);
    };
    timer = window.setTimeout(() => {
      signal.removeEventListener('abort', abort);
      resolve();
    }, ms);
    signal.addEventListener('abort', abort, { once: true });
  });
}

export async function postQuickstartProxyStream({
  orgUuid,
  workspaceId,
  body,
  signal,
  onEvent,
}: {
  orgUuid: string;
  workspaceId: string;
  body: unknown;
  signal: AbortSignal;
  onEvent: (event: QuickstartStreamEvent) => void;
}) {
  const headers = new Headers({
    Accept: 'text/event-stream',
    'Content-Type': 'application/json',
    'anthropic-version': '2023-06-01',
    'X-Organization-UUID': orgUuid,
  });
  if (workspaceId) {
    headers.set('X-Workspace-ID', workspaceId);
  }
  await postJsonSseStream<Record<string, unknown>>({
    url: `/api/organizations/${encodeURIComponent(orgUuid)}/proxy/v1/messages`,
    headers,
    body,
    signal,
    onEvent,
    errorFromResponse: quickstartStreamError,
  });
}

export async function quickstartStreamError(response: Response) {
  try {
    const payload = (await response.json()) as Record<string, unknown>;
    const error = payload.error;
    if (error && typeof error === 'object' && typeof (error as Record<string, unknown>).message === 'string') {
      return new Error(String((error as Record<string, unknown>).message));
    }
    if (typeof payload.message === 'string') {
      return new Error(payload.message);
    }
  } catch {
    // Fall through to status text.
  }
  return new Error(response.statusText || `Request failed with status ${response.status}`);
}

export function listVaultCredentials(vaultId: string, workspaceId: string, page?: string, signal?: AbortSignal) {
  return anthropicBetaApi.vaults.credentials.list<VaultCredentialApiResponse>(
    vaultId,
    { limit: 50, include_archived: false, ...(page ? { page } : {}) },
    workspaceId,
    signal,
  ) as Promise<PageResponse<VaultCredentialApiResponse>>;
}

export function createVaultCredential(vaultId: string, values: CredentialFormValues, workspaceId: string) {
  return anthropicBetaApi.vaults.credentials.create<VaultCredentialApiResponse>(
    vaultId,
    {
      display_name: credentialDisplayName(values),
      auth: credentialAuthBody(values, 'create'),
      metadata: {},
    },
    workspaceId,
  );
}

export type StartMCPVaultAuthInput = {
  mcp_server_url: string;
  vault_id: string;
  workspace_id: string;
  redirect_url: string;
  display_name?: string;
  source?: string;
  client_id?: string;
  client_secret?: string;
};

export function startMCPVaultAuth(orgUuid: string, input: StartMCPVaultAuthInput, csrfToken?: string) {
  return consoleApi<{ oauth_flow_id: string; redirect_url: string }>(
    `/api/organizations/${encodeURIComponent(orgUuid)}/mcp/vault-auth/start`,
    { method: 'POST', body: JSON.stringify(input), csrfToken },
  );
}

export type StartEnvOAuthVaultAuthInput = {
  custom_provider?: import('./types').CustomOAuthProvider;
  credential_id?: string;
  provider_id: string;
  vault_id: string;
  workspace_id: string;
  secret_name: string;
  display_name?: string;
  networking: { type: 'limited'; allowed_hosts: string[] } | { type: 'unrestricted' };
  redirect_url: string;
};

export function listEnvOAuthProviders(orgUuid: string, workspaceId = 'default') {
  return consoleApi<EnvOAuthProviderApiResponse[]>(
    `/api/organizations/${encodeURIComponent(orgUuid)}/env-oauth/providers?workspace_id=${encodeURIComponent(workspaceId)}`,
  );
}

export function startEnvOAuthVaultAuth(orgUuid: string, input: StartEnvOAuthVaultAuthInput, csrfToken?: string) {
  return consoleApi<{ oauth_flow_id: string; authorize_url: string }>(
    `/api/organizations/${encodeURIComponent(orgUuid)}/env-oauth/vault-auth/start`,
    { method: 'POST', body: JSON.stringify(input), csrfToken },
  );
}

export function updateVaultCredential(
  vaultId: string,
  credentialId: string,
  values: CredentialFormValues,
  workspaceId: string,
) {
  return anthropicBetaApi.vaults.credentials.update<VaultCredentialApiResponse>(
    vaultId,
    credentialId,
    { display_name: credentialDisplayName(values), auth: credentialAuthBody(values, 'update'), metadata: {} },
    workspaceId,
  );
}

export function archiveVaultCredential(vaultId: string, credentialId: string, workspaceId: string) {
  return anthropicBetaApi.vaults.credentials.archive<VaultCredentialApiResponse>(vaultId, credentialId, workspaceId);
}

export function deleteVaultCredential(vaultId: string, credentialId: string, workspaceId: string) {
  return anthropicBetaApi.vaults.credentials.delete<unknown>(vaultId, credentialId, workspaceId);
}

export function listMemories(memoryStoreId: string, workspaceId: string, pathPrefix = '/') {
  const query = {
    path_prefix: normalizeMemoryFolderPath(pathPrefix),
    depth: '1',
    limit: 100,
    order_by: 'path',
  };
  return anthropicBetaApi.memoryStores.memories.list<MemoryApiResponse>(memoryStoreId, query, workspaceId) as Promise<
    PageResponse<MemoryApiResponse>
  >;
}

export function retrieveMemory(memoryStoreId: string, memoryId: string, workspaceId: string) {
  return anthropicBetaApi.memoryStores.memories.retrieve<MemoryApiResponse>(
    memoryStoreId,
    memoryId,
    { view: 'full' },
    workspaceId,
  );
}

export function createMemory(memoryStoreId: string, values: MemoryFormValues, workspaceId: string) {
  return anthropicBetaApi.memoryStores.memories.create<MemoryApiResponse>(
    memoryStoreId,
    { path: values.path.trim(), content: values.content, view: 'full' },
    workspaceId,
  );
}

export function updateMemory(
  memoryStoreId: string,
  memoryId: string,
  values: MemoryFormValues,
  workspaceId: string,
  expectedContentSha256?: string | null,
) {
  const body: Record<string, unknown> = { path: values.path.trim(), content: values.content };
  if (isContentSha256(expectedContentSha256)) {
    body.precondition = { type: 'content_sha256', content_sha256: expectedContentSha256 };
  }
  return anthropicBetaApi.memoryStores.memories.update<MemoryApiResponse>(
    memoryStoreId,
    memoryId,
    { ...body, view: 'full' },
    workspaceId,
  );
}

export function deleteMemory(memoryStoreId: string, memoryId: string, workspaceId: string) {
  return anthropicBetaApi.memoryStores.memories.delete<unknown>(memoryStoreId, memoryId, workspaceId);
}

export function createManagedEntityBody(section: ManagedEntitySection, values: ManagedEntityFormValues) {
  const name = values.name.trim();
  const description = values.description.trim();
  switch (section) {
    case 'sessions':
      return {
        title: name || null,
        agent: values.agentId,
        environment_id: values.environmentId,
        vault_ids: values.vaultIds,
        metadata: {},
        resources: managedResourcesBody(values, true),
        ...(budgetCreateBody(values) ? { budget: budgetCreateBody(values) } : {}),
      };
    case 'deployments':
      return {
        name,
        description: description || null,
        agent: values.agentId,
        environment_id: values.environmentId,
        vault_ids: values.vaultIds,
        metadata: {},
        resources: managedResourcesBody(values, true),
        initial_events: deploymentInitialEvents(values.initialMessage),
        schedule: deploymentSchedule(values),
        ...(budgetCreateBody(values) ? { budget: budgetCreateBody(values) } : {}),
      };
    case 'environments':
      return {
        name,
        description,
        scope: 'organization',
        metadata: {},
        config: {
          type: 'cloud',
          packages: { type: 'packages', apt: [], cargo: [], gem: [], go: [], npm: [], pip: [] },
          networking: { type: 'unrestricted' },
        },
      };
    case 'credential-vaults':
      return {
        display_name: name,
        metadata: {},
      };
    case 'memory-stores':
      return {
        name,
        description,
        metadata: {},
      };
  }
}

export function updateManagedEntityBody(section: ManagedEntitySection, values: ManagedEntityFormValues) {
  const name = values.name.trim();
  const description = values.description.trim();
  switch (section) {
    case 'sessions':
      return sessionEditBody(values);
    case 'deployments':
      return {
        name,
        description: description || null,
        agent: values.agentId || undefined,
        environment_id: values.environmentId || undefined,
        vault_ids: values.vaultIds,
        ...(values.resourcesChanged ? { resources: managedResourcesBody(values, true) } : {}),
        initial_events: deploymentInitialEvents(values.initialMessage),
        schedule: deploymentSchedule(values),
        ...(budgetUpdateBody(values) !== undefined ? { budget: budgetUpdateBody(values) } : {}),
      };
    case 'environments':
      return { name, description };
    case 'credential-vaults':
      return { display_name: name };
    case 'memory-stores':
      return { name, description };
  }
}

export function deploymentInitialEvents(initialMessage: string) {
  return [
    {
      type: 'user.message',
      content: [{ type: 'text', text: initialMessage.trim() }],
    },
  ];
}

export function deploymentSchedule(values: ManagedEntityFormValues) {
  if (values.triggerType !== 'schedule') {
    return null;
  }
  return {
    type: 'cron',
    expression: values.cronExpression.trim(),
    timezone: values.timezone.trim() || localTimezone(),
  };
}

export function localTimezone() {
  try {
    return Intl.DateTimeFormat().resolvedOptions().timeZone || 'UTC';
  } catch {
    return 'UTC';
  }
}
