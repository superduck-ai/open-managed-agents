import { anthropicBetaApi } from '../../../shared/api/anthropic';
import { listAgents, listManagedEntities } from '../api';
import type { AgentApiResponse, EnvironmentApiResponse, PageResponse, SessionApiResponse } from '../types';
import { environmentFormBody, environmentFormValues } from '../environments/model';

const quickstartEnvironmentPageLimit = 50;

export const nextEnvironmentPageParam = (
  { nextPage }: { nextPage: string | null | undefined },
  _pages: unknown,
  _cursor: unknown,
  cursors: Array<string | null | undefined>,
) => (nextPage && !cursors.includes(nextPage) ? nextPage : undefined);

async function scanPages<T>(
  load: (page?: string) => Promise<{ data: T[]; next_page?: string | null }>,
  options: { startCursor?: string; signal?: AbortSignal; find?: (item: T) => boolean } = {},
): Promise<{ items: T[]; match: T | null }> {
  const items: T[] = [];
  const cursors = new Set<string>(options.startCursor ? [options.startCursor] : []);
  let cursor = options.startCursor;
  do {
    options.signal?.throwIfAborted();
    const page = await load(cursor);
    options.signal?.throwIfAborted();
    if (options.find) {
      const match = page.data.find(options.find);
      if (match) return { items, match };
    } else {
      items.push(...page.data);
    }
    cursor = page.next_page ?? undefined;
    if (cursor && cursors.has(cursor)) throw new Error('Resource pagination returned a repeated cursor.');
    if (cursor) cursors.add(cursor);
  } while (cursor);
  return { items, match: null };
}

export async function allPages<T>(load: (page?: string) => Promise<PageResponse<T>>, signal?: AbortSignal) {
  return (await scanPages(load, { signal })).items;
}

export function loadQuickstartAgents(workspaceID: string, signal?: AbortSignal) {
  return allPages<AgentApiResponse>(
    (page) => listAgents(workspaceID, page, { created: 'all', status: 'active' }, 100, signal),
    signal,
  );
}

export async function loadQuickstartEnvironmentsPage(workspaceID: string, page?: string | null, signal?: AbortSignal) {
  signal?.throwIfAborted();
  const result = await listManagedEntities(
    'environments',
    workspaceID,
    page ?? undefined,
    { includeArchived: false },
    quickstartEnvironmentPageLimit,
    signal,
  );
  return {
    environments: result.data.filter((item): item is EnvironmentApiResponse => item.type === 'environment'),
    nextPage: result.next_page,
  };
}

export async function retrieveQuickstartEnvironment(
  environmentID: string,
  workspaceID: string,
  signal?: AbortSignal,
): Promise<EnvironmentApiResponse | null> {
  signal?.throwIfAborted();
  try {
    const environment = await anthropicBetaApi.environments.retrieve<EnvironmentApiResponse>(
      environmentID,
      workspaceID,
      signal,
    );
    signal?.throwIfAborted();
    return environment.archived_at ? null : environment;
  } catch (cause) {
    if (signal?.aborted || (cause as Error)?.name === 'AbortError') throw cause;
    if (typeof cause === 'object' && cause && 'status' in cause && Number(cause.status) === 404) return null;
    throw cause;
  }
}

export async function loadQuickstartResources(workspaceID: string, signal?: AbortSignal) {
  const [agents, environmentsPage] = await Promise.all([
    loadQuickstartAgents(workspaceID, signal),
    loadQuickstartEnvironmentsPage(workspaceID, undefined, signal),
  ]);
  return { agents, environments: environmentsPage.environments, environmentsNextPage: environmentsPage.nextPage };
}

export async function findQuickstartEnvironmentByName(
  name: string,
  workspaceID: string,
  signal?: AbortSignal,
): Promise<EnvironmentApiResponse | null> {
  const trimmed = name.trim();
  if (!trimmed) return null;
  return (
    await scanPages<EnvironmentApiResponse>(
      (cursor) =>
        anthropicBetaApi.environments.list<EnvironmentApiResponse>(
          {
            limit: quickstartEnvironmentPageLimit,
            include_archived: true,
            search: trimmed,
            ...(cursor ? { page: cursor } : {}),
          },
          workspaceID,
          signal,
        ),
      { signal, find: (item) => item.type === 'environment' && item.name.trim() === trimmed },
    )
  ).match;
}

export async function findQuickstartEnvironment(
  operationID: string,
  workspaceID: string,
  initialPage: { environments: EnvironmentApiResponse[]; nextPage: string | null },
  signal?: AbortSignal,
) {
  const matchesOperation = (item: EnvironmentApiResponse) => item.metadata?.quickstart_operation_id === operationID;
  const matches = initialPage.environments.filter(matchesOperation);
  if (!initialPage.nextPage) return matches;
  const extra = await scanPages<EnvironmentApiResponse>(
    async (cursor) => {
      const page = await loadQuickstartEnvironmentsPage(workspaceID, cursor, signal);
      return { data: page.environments.filter(matchesOperation), next_page: page.nextPage };
    },
    { startCursor: initialPage.nextPage, signal },
  );
  return [...matches, ...extra.items];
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

export async function findQuickstartSession(
  operationID: string,
  workspaceID: string,
  agentID: string,
  signal?: AbortSignal,
) {
  const sessions = await allPages<SessionApiResponse>(async (page) => {
    const result = await listManagedEntities('sessions', workspaceID, page, { agentId: agentID }, undefined, signal);
    return { ...result, data: result.data.filter((item): item is SessionApiResponse => item.type === 'session') };
  }, signal);
  return sessions.filter((session) => session.metadata?.quickstart_operation_id === operationID);
}
