import { anthropicBetaApi } from '../../../shared/api/anthropic';
import { listAgents, listManagedEntities } from '../api';
import type { AgentApiResponse, EnvironmentApiResponse, PageResponse, SessionApiResponse } from '../types';
import { environmentFormBody, environmentFormValues } from '../environments/model';

const BUILDER_AGENTS_PAGE_LIMIT = 100;
const BUILDER_ENVIRONMENTS_PAGE_LIMIT = 50;
const QUICKSTART_MAX_SCAN_PAGES = 10;
const QUICKSTART_RECOVERY_MAX_PAGES = 100;
const QUICKSTART_SCAN_PAGE_LIMIT = 100;

export async function allPagesWithMeta<T>(
  load: (page?: string) => Promise<PageResponse<T>>,
  options?: { signal?: AbortSignal; maxPages?: number },
): Promise<{ items: T[]; hasMore: boolean; nextPage: string | null }> {
  const items: T[] = [];
  const cursors = new Set<string>();
  const maxPages = options?.maxPages ?? Number.POSITIVE_INFINITY;
  let cursor: string | undefined;
  let pageCount = 0;
  do {
    options?.signal?.throwIfAborted();
    const page = await load(cursor);
    items.push(...page.data);
    pageCount += 1;
    cursor = page.next_page ?? undefined;
    if (cursor && cursors.has(cursor)) throw new Error('Resource pagination returned a repeated cursor.');
    if (cursor) cursors.add(cursor);
  } while (cursor && pageCount < maxPages);
  return { items, hasMore: Boolean(cursor), nextPage: cursor ?? null };
}

export async function allPages<T>(
  load: (page?: string) => Promise<PageResponse<T>>,
  options?: { signal?: AbortSignal; maxPages?: number },
) {
  const result = await allPagesWithMeta(load, options);
  return result.items;
}

export async function loadBuilderAgentsPage(workspaceID: string, signal?: AbortSignal) {
  const page = await listAgents(
    workspaceID,
    undefined,
    { created: 'all', status: 'active' },
    BUILDER_AGENTS_PAGE_LIMIT,
    signal,
  );
  return page.data;
}

export async function loadBuilderEnvironmentsPage(workspaceID: string, page?: string, signal?: AbortSignal) {
  const environmentsPage = await listManagedEntities(
    'environments',
    workspaceID,
    page,
    { includeArchived: false, limit: BUILDER_ENVIRONMENTS_PAGE_LIMIT },
    signal,
  );
  const environments = environmentsPage.data.filter(
    (item): item is EnvironmentApiResponse => item.type === 'environment',
  );
  return {
    environments,
    nextPage: environmentsPage.next_page ?? null,
    hasMore: Boolean(environmentsPage.next_page),
  };
}

export async function loadBuilderWorkspaceResources(workspaceID: string, signal?: AbortSignal) {
  const [agents, environmentsPage] = await Promise.all([
    loadBuilderAgentsPage(workspaceID, signal),
    loadBuilderEnvironmentsPage(workspaceID, undefined, signal),
  ]);
  return {
    agents,
    environments: environmentsPage.environments,
    environmentsNextPage: environmentsPage.nextPage,
    hasMoreEnvironments: environmentsPage.hasMore,
  };
}

export async function loadQuickstartResources(workspaceID: string, signal?: AbortSignal) {
  const [agentsResult, environmentsResult] = await Promise.all([
    allPagesWithMeta<AgentApiResponse>(
      (page) => listAgents(workspaceID, page, { created: 'all', status: 'active' }, QUICKSTART_SCAN_PAGE_LIMIT, signal),
      { signal, maxPages: QUICKSTART_MAX_SCAN_PAGES },
    ),
    allPagesWithMeta<EnvironmentApiResponse>(
      async (page) => {
        const result = await listManagedEntities(
          'environments',
          workspaceID,
          page,
          { includeArchived: true, limit: QUICKSTART_SCAN_PAGE_LIMIT },
          signal,
        );
        return {
          ...result,
          data: result.data.filter((item): item is EnvironmentApiResponse => item.type === 'environment'),
        };
      },
      { signal, maxPages: QUICKSTART_MAX_SCAN_PAGES },
    ),
  ]);
  return {
    agents: agentsResult.items,
    environments: environmentsResult.items,
    agentsTruncated: agentsResult.hasMore,
    environmentsTruncated: environmentsResult.hasMore,
  };
}

export async function findQuickstartOperationResources(
  kind: 'agent' | 'environment',
  operationID: string,
  workspaceID: string,
  signal?: AbortSignal,
): Promise<{ matches: Array<AgentApiResponse | EnvironmentApiResponse>; truncated: boolean }> {
  if (kind === 'agent') {
    const result = await allPagesWithMeta<AgentApiResponse>(
      (page) => listAgents(workspaceID, page, { created: 'all', status: 'active' }, QUICKSTART_SCAN_PAGE_LIMIT, signal),
      { signal, maxPages: QUICKSTART_RECOVERY_MAX_PAGES },
    );
    return {
      matches: result.items.filter((item) => item.metadata?.quickstart_operation_id === operationID),
      truncated: result.hasMore,
    };
  }
  const result = await allPagesWithMeta<EnvironmentApiResponse>(
    async (page) => {
      const response = await listManagedEntities(
        'environments',
        workspaceID,
        page,
        { includeArchived: true, limit: QUICKSTART_SCAN_PAGE_LIMIT },
        signal,
      );
      return {
        ...response,
        data: response.data.filter((item): item is EnvironmentApiResponse => item.type === 'environment'),
      };
    },
    { signal, maxPages: QUICKSTART_RECOVERY_MAX_PAGES },
  );
  return {
    matches: result.items.filter((item) => item.metadata?.quickstart_operation_id === operationID),
    truncated: result.hasMore,
  };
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
): Promise<{ matches: SessionApiResponse[]; incomplete: boolean }> {
  const scan = await allPagesWithMeta<SessionApiResponse>(
    async (page) => {
      const result = await listManagedEntities(
        'sessions',
        workspaceID,
        page,
        { agentId: agentID, limit: QUICKSTART_SCAN_PAGE_LIMIT },
        signal,
      );
      return { ...result, data: result.data.filter((item): item is SessionApiResponse => item.type === 'session') };
    },
    { signal, maxPages: QUICKSTART_RECOVERY_MAX_PAGES },
  );
  return {
    matches: scan.items.filter((session) => session.metadata?.quickstart_operation_id === operationID),
    incomplete: scan.hasMore,
  };
}
