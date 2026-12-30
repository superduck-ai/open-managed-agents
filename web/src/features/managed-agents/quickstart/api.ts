import { anthropicBetaApi } from '../../../shared/api/anthropic';
import { listAgents, listManagedEntities } from '../api';
import type { AgentApiResponse, EnvironmentApiResponse, PageResponse, SessionApiResponse } from '../types';
import { environmentFormBody, environmentFormValues } from '../environments/model';

export const quickstartEnvironmentPageLimit = 50;

export async function allPages<T>(load: (page?: string) => Promise<PageResponse<T>>, signal?: AbortSignal) {
  const items: T[] = [];
  const cursors = new Set<string>();
  let cursor: string | undefined;
  do {
    signal?.throwIfAborted();
    const page = await load(cursor);
    signal?.throwIfAborted();
    items.push(...page.data);
    cursor = page.next_page ?? undefined;
    if (cursor && cursors.has(cursor)) throw new Error('Resource pagination returned a repeated cursor.');
    if (cursor) cursors.add(cursor);
  } while (cursor);
  return items;
}

export function loadQuickstartAgents(workspaceID: string, signal?: AbortSignal) {
  return allPages<AgentApiResponse>(
    (page) => listAgents(workspaceID, page, { created: 'all', status: 'active' }, 100, signal),
    signal,
  );
}

export async function loadQuickstartEnvironmentsPage(
  workspaceID: string,
  options?: {
    page?: string;
    limit?: number;
    includeArchived?: boolean;
    signal?: AbortSignal;
  },
) {
  options?.signal?.throwIfAborted();
  const result = await listManagedEntities(
    'environments',
    workspaceID,
    options?.page,
    { includeArchived: options?.includeArchived ?? false },
    options?.limit ?? quickstartEnvironmentPageLimit,
    options?.signal,
  );
  return {
    environments: result.data.filter((item): item is EnvironmentApiResponse => item.type === 'environment'),
    nextPage: result.next_page ?? null,
    hasMore: Boolean(result.next_page),
  };
}

export async function loadQuickstartResources(workspaceID: string, signal?: AbortSignal) {
  const [agents, environments] = await Promise.all([
    loadQuickstartAgents(workspaceID, signal),
    allPages<EnvironmentApiResponse>(async (page) => {
      const result = await listManagedEntities(
        'environments',
        workspaceID,
        page,
        { includeArchived: true },
        100,
        signal,
      );
      return {
        ...result,
        data: result.data.filter((item): item is EnvironmentApiResponse => item.type === 'environment'),
      };
    }, signal),
  ]);
  return { agents, environments };
}

export function quickstartEnvironmentBody(name: string) {
  return environmentFormBody({ ...environmentFormValues(), name });
}

export function saveQuickstartEnvironment(name: string, operationID: string, workspaceID: string) {
  return anthropicBetaApi.environments.create<EnvironmentApiResponse>(
    { ...quickstartEnvironmentBody(name), metadata: { quickstart_operation_id: operationID } },
    workspaceID,
  );
}

export function createQuickstartSession(
  agent: Pick<AgentApiResponse, 'id' | 'version'>,
  environmentId: string,
  vaultIds: string[],
  workspaceId: string,
  metadata: Record<string, string> = {},
) {
  return anthropicBetaApi.sessions.create<SessionApiResponse>(
    {
      agent: { type: 'agent', id: agent.id, version: agent.version },
      environment_id: environmentId,
      vault_ids: vaultIds,
      metadata,
      resources: [],
    },
    workspaceId,
  );
}

export function saveQuickstartSession(
  agent: AgentApiResponse,
  environmentID: string,
  operationID: string,
  workspaceID: string,
) {
  return createQuickstartSession(agent, environmentID, [], workspaceID, { quickstart_operation_id: operationID });
}

export async function findQuickstartSession(operationID: string, workspaceID: string, agentID: string) {
  const sessions = await allPages<SessionApiResponse>(async (page) => {
    const result = await listManagedEntities('sessions', workspaceID, page, { agentId: agentID });
    return { ...result, data: result.data.filter((item): item is SessionApiResponse => item.type === 'session') };
  });
  return sessions.filter((session) => session.metadata?.quickstart_operation_id === operationID);
}
