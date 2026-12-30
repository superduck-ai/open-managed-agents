import { afterEach, expect, test } from 'bun:test';
import { QueryClient } from '@tanstack/react-query';
import { loadCachedModule } from '../../../app/lazy-route';
import { managedSectionLoaders } from '../../../app/route-preload';
import { blankAgentTemplate, createDialogAgentConfig } from '../agentConfig';
import { listCreateAgentSkills } from '../agents/create-dialog-api';
import { BuilderOperationNotFoundError, recoverBuilderOperation } from './builder/api';
import { builderStorageKey, newBuilderState } from './builder/model';
import {
  fireEvent,
  jsonResponse,
  mockAgentsApi,
  renderManagedAgentsPage,
  resetManagedAgentsTestState,
  resetTestDom,
  screen,
  waitFor,
} from '../ManagedAgentsPage.test-utils';

afterEach(() => {
  resetManagedAgentsTestState();
  window.sessionStorage.clear();
});

test('Quickstart renders prompt and starter templates synchronously on frame 0 with 0 catalog APIs on mount and 0 total APIs on revisit', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/agent-quickstart');
  mockAgentsApi([]);
  const baseFetch = globalThis.fetch;
  let modelsRequests = 0;
  let catalogApiRequests = 0;
  let releaseModels!: () => void;
  const modelsPending = new Promise<void>((resolve) => {
    releaseModels = resolve;
  });

  globalThis.fetch = (async (input, init) => {
    const url = String(input);
    const method = (init?.method ?? 'GET').toUpperCase();
    if (url.includes('/v1/models') && method === 'GET') {
      modelsRequests += 1;
      await modelsPending;
      return jsonResponse({ data: [{ id: 'claude-sonnet-4-6', display_name: 'Claude Sonnet 4.6' }], has_more: false });
    }
    if (
      method === 'GET' &&
      (url.startsWith('/v1/environments?') ||
        url.startsWith('/v1/agents?') ||
        url.startsWith('/v1/skills?') ||
        url.includes('/llm_providers') ||
        url.includes('/mcp_tool_catalogs'))
    ) {
      catalogApiRequests += 1;
    }
    return baseFetch(input, init);
  }) as typeof fetch;

  await loadCachedModule(managedSectionLoaders.quickstart);
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const first = renderManagedAgentsPage('quickstart', 'en', { queryClient });

  expect(await screen.findByRole('heading', { name: 'What would you like to build?' })).toBeTruthy();
  expect(screen.getByRole('textbox', { name: 'Builder message' })).toBeTruthy();
  expect(screen.queryByText(/Loading workspace resources/)).toBeNull();
  expect(screen.queryByText(/正在加载工作区资源/)).toBeNull();

  releaseModels();
  await new Promise((resolve) => setTimeout(resolve, 40));

  expect(modelsRequests).toBe(1);
  expect(catalogApiRequests).toBe(0);
  first.unmount();

  const second = renderManagedAgentsPage('quickstart', 'en', { queryClient });
  expect(await screen.findByRole('heading', { name: 'What would you like to build?' })).toBeTruthy();
  expect(screen.getByRole('textbox', { name: 'Builder message' })).toBeTruthy();
  await new Promise((resolve) => setTimeout(resolve, 40));

  expect(modelsRequests).toBe(1);
  expect(catalogApiRequests).toBe(0);
  second.unmount();
});

test('starting a Quickstart build loads bounded 1-page workspace resources lazily and aborts all in-flight requests including mcp_tool_catalogs on unmount', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/agent-quickstart');
  mockAgentsApi([]);
  const baseFetch = globalThis.fetch;
  let environmentPagesRequested = 0;
  let agentPagesRequested = 0;
  const trackedSignals: Array<{ url: string; signal: AbortSignal | null | undefined }> = [];

  globalThis.fetch = (async (input, init) => {
    const url = String(input);
    const method = (init?.method ?? 'GET').toUpperCase();
    const signal = init?.signal ?? (input instanceof Request ? input.signal : undefined);

    if (url.startsWith('/v1/environments?') && method === 'GET') {
      environmentPagesRequested += 1;
      trackedSignals.push({ url, signal });
      return jsonResponse({
        data: [
          {
            id: `env_page_${environmentPagesRequested}`,
            type: 'environment',
            name: `Environment ${environmentPagesRequested}`,
            archived_at: null,
            config: { type: 'cloud' },
          },
        ],
        next_page: environmentPagesRequested < 20 ? `env_cursor_${environmentPagesRequested + 1}` : null,
      });
    }
    if (url.startsWith('/v1/agents?') && method === 'GET') {
      agentPagesRequested += 1;
      trackedSignals.push({ url, signal });
      return jsonResponse({
        data: [
          {
            id: 'agent_with_mcp',
            type: 'agent',
            name: 'MCP Agent',
            version: 1,
            archived_at: null,
            mcp_servers: [{ type: 'url', name: 'docs', url: 'https://mcp.example.com' }],
            tools: [],
            skills: [],
            metadata: {},
          },
        ],
        next_page: agentPagesRequested < 10 ? `agent_cursor_${agentPagesRequested + 1}` : null,
      });
    }
    if (url.startsWith('/v1/skills?') && method === 'GET') {
      trackedSignals.push({ url, signal });
      return jsonResponse({ data: [], next_page: null });
    }
    if (/^\/api\/console\/organizations\/[^/]+\/llm_providers$/.test(url)) {
      trackedSignals.push({ url, signal });
      return jsonResponse([
        {
          id: 'provider',
          slug: 'provider',
          api_backend: 'messages',
          models: [{ id: 'claude-sonnet-4-6' }],
        },
      ]);
    }
    if (url.includes('/mcp_tool_catalogs') && method === 'GET') {
      trackedSignals.push({ url, signal });
      return await new Promise<Response>((_resolve, reject) => {
        if (signal?.aborted) {
          reject(new DOMException('Aborted', 'AbortError'));
          return;
        }
        signal?.addEventListener('abort', () => reject(new DOMException('Aborted', 'AbortError')), { once: true });
      });
    }
    return baseFetch(input, init);
  }) as typeof fetch;

  await loadCachedModule(managedSectionLoaders.quickstart);
  const view = renderManagedAgentsPage('quickstart');
  const textbox = await screen.findByRole('textbox', { name: 'Builder message' });
  expect(environmentPagesRequested).toBe(0);
  expect(agentPagesRequested).toBe(0);

  fireEvent.change(textbox, { target: { value: 'Build a daily digest agent' } });
  fireEvent.click(screen.getByRole('button', { name: 'Send', exact: true }));

  await waitFor(() => expect(trackedSignals.some((entry) => entry.url.includes('/mcp_tool_catalogs'))).toBe(true));

  const countBeforeUnmount = trackedSignals.length;
  view.unmount();
  await new Promise((resolve) => setTimeout(resolve, 25));

  expect(environmentPagesRequested).toBe(1);
  expect(agentPagesRequested).toBe(1);
  expect(trackedSignals.length).toBe(countBeforeUnmount);
  const mcpCatalogSignal = trackedSignals.find((entry) => entry.url.includes('/mcp_tool_catalogs'))?.signal;
  expect(mcpCatalogSignal?.aborted).toBe(true);
});

test('listCreateAgentSkills caps runaway pagination and aborts cleanly via AbortSignal', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/agents/new');
  mockAgentsApi([]);
  let pagesFetched = 0;
  globalThis.fetch = (async () => {
    pagesFetched += 1;
    return jsonResponse({
      data: [{ id: `skill_${pagesFetched}`, display_title: `Skill ${pagesFetched}`, source: 'custom' }],
      next_page: `cursor_${pagesFetched + 1}`,
    });
  }) as typeof fetch;

  const skills = await listCreateAgentSkills('default');
  expect(pagesFetched).toBe(10);
  expect(skills).toHaveLength(10);

  const controller = new AbortController();
  controller.abort();
  await expect(listCreateAgentSkills('default', controller.signal)).rejects.toThrow();
});

test('EnvironmentsPage serves cached rows instantaneously on revisit and aborts in-flight fetch on unmount', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/environments');
  mockAgentsApi([]);
  const baseFetch = globalThis.fetch;
  let envFetches = 0;
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });

  globalThis.fetch = (async (input, init) => {
    const url = String(input);
    const method = (init?.method ?? 'GET').toUpperCase();
    if (url.startsWith('/v1/environments?') && method === 'GET') {
      envFetches += 1;
      return jsonResponse({
        data: [
          {
            id: 'env_cached_1',
            type: 'environment',
            name: 'Cached Cloud Env',
            archived_at: null,
            updated_at: '2026-12-30T00:00:00Z',
            config: { type: 'cloud' },
          },
        ],
        has_more: false,
        next_page: null,
      });
    }
    return baseFetch(input, init);
  }) as typeof fetch;

  const first = renderManagedAgentsPage('environments', 'en', { queryClient });
  expect(await screen.findByText('Cached Cloud Env')).toBeTruthy();
  expect(envFetches).toBe(1);
  first.unmount();

  const second = renderManagedAgentsPage('environments', 'en', { queryClient });
  expect(await screen.findByText('Cached Cloud Env')).toBeTruthy();
  await new Promise((resolve) => setTimeout(resolve, 20));
  expect(envFetches).toBe(1);
  second.unmount();

  let capturedSignal: AbortSignal | null | undefined;
  globalThis.fetch = (async (input, init) => {
    const url = String(input);
    if (url.startsWith('/v1/environments?')) {
      capturedSignal = init?.signal ?? (input instanceof Request ? input.signal : undefined);
      return await new Promise<Response>((_resolve, reject) => {
        capturedSignal?.addEventListener('abort', () => reject(new DOMException('Aborted', 'AbortError')), {
          once: true,
        });
      });
    }
    return baseFetch(input, init);
  }) as typeof fetch;

  const third = renderManagedAgentsPage('environments');
  await waitFor(() => expect(Boolean(capturedSignal)).toBe(true));
  third.unmount();
  expect(capturedSignal?.aborted).toBe(true);
});

test('clicking Stop while provider catalog is pending aborts and sends zero model stream requests after provider resolves', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/agent-quickstart');
  let streamRequests = 0;
  mockAgentsApi([], {
    quickstartStream: () => {
      streamRequests += 1;
      return `data: ${JSON.stringify({ type: 'message_stop' })}\n\n`;
    },
  });
  const baseFetch = globalThis.fetch;
  let releaseProviders!: () => void;
  const providersPending = new Promise<void>((resolve) => {
    releaseProviders = resolve;
  });

  globalThis.fetch = (async (input, init) => {
    const url = String(input);
    if (/^\/api\/console\/organizations\/[^/]+\/llm_providers$/.test(url)) {
      await providersPending;
      return jsonResponse([
        {
          id: 'provider',
          slug: 'provider',
          api_backend: 'messages',
          models: [{ id: 'claude-sonnet-4-6' }],
        },
      ]);
    }
    return baseFetch(input, init);
  }) as typeof fetch;

  await loadCachedModule(managedSectionLoaders.quickstart);
  renderManagedAgentsPage('quickstart');
  const textbox = await screen.findByRole('textbox', { name: 'Builder message' });
  fireEvent.change(textbox, { target: { value: 'Summarize daily tickets' } });
  fireEvent.click(screen.getByRole('button', { name: 'Send', exact: true }));

  const stopButton = await screen.findByRole('button', { name: 'Stop' });
  fireEvent.click(stopButton);

  releaseProviders();
  await new Promise((resolve) => setTimeout(resolve, 40));

  expect(streamRequests).toBe(0);
});

test('unmounting during template save starts zero post-unmount catalog reads when save completes', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/agent-quickstart');
  mockAgentsApi([]);
  const baseFetch = globalThis.fetch;
  let releaseSave!: () => void;
  const savePending = new Promise<void>((resolve) => {
    releaseSave = resolve;
  });
  let postUnmountCatalogReads = 0;
  let unmounted = false;

  globalThis.fetch = (async (input, init) => {
    const url = String(input);
    const method = (init?.method ?? 'GET').toUpperCase();
    if (method === 'POST' && /\/v1\/agents\?/.test(url)) {
      await savePending;
      return jsonResponse({
        id: 'agent_saved_after_unmount',
        type: 'agent',
        name: 'Saved Template Agent',
        version: 1,
        description: 'desc',
        model: 'claude-sonnet-4-6',
        system: 'Be helpful.',
        mcp_servers: [],
        tools: [],
        skills: [],
        metadata: {},
        created_at: '2026-12-30T00:00:00Z',
        updated_at: '2026-12-30T00:00:00Z',
        archived_at: null,
      });
    }
    if (
      unmounted &&
      method === 'GET' &&
      (url.startsWith('/v1/environments?') ||
        url.startsWith('/v1/agents?') ||
        url.startsWith('/v1/skills?') ||
        url.includes('/llm_providers'))
    ) {
      postUnmountCatalogReads += 1;
    }
    return baseFetch(input, init);
  }) as typeof fetch;

  await loadCachedModule(managedSectionLoaders.quickstart);
  const view = renderManagedAgentsPage('quickstart');
  const templatesContainer = await screen.findByLabelText('Quickstart templates');
  const templateButton = templatesContainer.querySelector('button')!;
  fireEvent.click(templateButton);
  await new Promise((resolve) => setTimeout(resolve, 20));

  unmounted = true;
  view.unmount();
  releaseSave();
  await new Promise((resolve) => setTimeout(resolve, 40));

  expect(postUnmountCatalogReads).toBe(0);
});

test('recoverBuilderOperation finds a page-11 saved agent and manual quickstart resolves a page-11 saved agent by ID', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/agent-quickstart?mode=api');
  mockAgentsApi([]);
  const baseFetch = globalThis.fetch;
  const targetAgent = {
    id: 'agent_page_11',
    type: 'agent',
    name: 'Page 11 Agent',
    version: 1,
    description: 'Deep page agent',
    model: 'claude-sonnet-4-6',
    system: 'Be helpful.',
    mcp_servers: [],
    tools: [],
    skills: [],
    metadata: { quickstart_operation_id: 'op_page_11' },
    created_at: '2026-12-30T00:00:00Z',
    updated_at: '2026-12-30T00:00:00Z',
    archived_at: null,
  };

  let directAgentLookups = 0;
  globalThis.fetch = (async (input, init) => {
    const url = String(input);
    const method = (init?.method ?? 'GET').toUpperCase();
    if (method === 'GET' && url.startsWith('/v1/agents/agent_page_11')) {
      directAgentLookups += 1;
      return jsonResponse(targetAgent);
    }
    if (method === 'GET' && url.startsWith('/v1/agents?')) {
      const parsed = new URL(url, 'https://oma.duck.ai');
      const pageNum = Number(parsed.searchParams.get('page') ?? '1');
      if (pageNum < 11) {
        return jsonResponse({
          data: [
            {
              ...targetAgent,
              id: `agent_page_${pageNum}`,
              name: `Agent ${pageNum}`,
              metadata: {},
            },
          ],
          next_page: String(pageNum + 1),
        });
      }
      return jsonResponse({ data: [targetAgent], next_page: null });
    }
    return baseFetch(input, init);
  }) as typeof fetch;

  const baseState = newBuilderState(createDialogAgentConfig(blankAgentTemplate, 'en', undefined, 'claude-sonnet-4-6'));
  const recovered = await recoverBuilderOperation(
    { ...baseState, operation: { id: 'op_page_11', kind: 'agent', toolId: 'tool_1' } },
    'default',
  );
  expect(recovered.agent?.id).toBe('agent_page_11');
  expect(recovered.operation).toBeNull();

  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const storageKey = 'oma-quickstart-v1:acct_managed_agents_test:default';
  queryClient.setQueryData([storageKey], {
    version: 1,
    step: 2,
    scenarioID: 'hello',
    agentID: 'agent_page_11',
    environmentID: '',
    environmentName: 'Default',
    sessionID: '',
    sessionBinding: '',
    unconfirmedMessage: '',
    pending: null,
    drafts: {
      hello: {
        name: 'Page 11 Agent',
        description: 'Deep page agent',
        modelID: 'claude-sonnet-4-6',
        system: 'Be helpful.',
      },
    },
  });

  await loadCachedModule(managedSectionLoaders.quickstart);
  renderManagedAgentsPage('quickstart', 'en', { queryClient });
  await waitFor(() => expect(directAgentLookups).toBeGreaterThanOrEqual(1));
  expect(screen.queryByText(/could not be restored/i)).toBeNull();
});

test('builder environment picker keeps initial load to 1 page of 50 and loads page 2 environments on demand', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/agent-quickstart');
  mockAgentsApi([]);
  const baseFetch = globalThis.fetch;
  let envPagesFetched = 0;

  globalThis.fetch = (async (input, init) => {
    const url = String(input);
    const method = (init?.method ?? 'GET').toUpperCase();
    if (method === 'GET' && url.startsWith('/v1/environments?')) {
      envPagesFetched += 1;
      const parsed = new URL(url, 'https://oma.duck.ai');
      const page = parsed.searchParams.get('page');
      if (!page) {
        return jsonResponse({
          data: [
            {
              id: 'env_1',
              type: 'environment',
              name: 'Env Page 1',
              archived_at: null,
              config: { type: 'cloud' },
            },
          ],
          next_page: 'env_page_2',
        });
      }
      return jsonResponse({
        data: [
          {
            id: 'env_51',
            type: 'environment',
            name: 'Env Page 2 Item 51',
            archived_at: null,
            config: { type: 'cloud' },
          },
        ],
        next_page: null,
      });
    }
    if (/^\/api\/console\/organizations\/[^/]+\/llm_providers$/.test(url)) {
      return jsonResponse([
        {
          id: 'provider',
          slug: 'provider',
          api_backend: 'messages',
          models: [{ id: 'claude-sonnet-4-6' }],
        },
      ]);
    }
    return baseFetch(input, init);
  }) as typeof fetch;

  const storageKey = builderStorageKey('acct_managed_agents_test', 'default');
  const gateTool = { id: 'tool_pick_env', name: 'pick_environment', input: {} };
  const initialState = newBuilderState(
    createDialogAgentConfig(blankAgentTemplate, 'en', undefined, 'claude-sonnet-4-6'),
  );
  window.sessionStorage.setItem(
    storageKey,
    JSON.stringify({
      ...initialState,
      initialized: true,
      agent: { id: 'agent_1', name: 'Saved Agent', version: 1 },
      savedConfig: initialState.config,
      gate: gateTool,
      queue: [gateTool],
      messages: [{ role: 'assistant', content: [{ type: 'tool_use', ...gateTool }] }],
    }),
  );

  await loadCachedModule(managedSectionLoaders.quickstart);
  renderManagedAgentsPage('quickstart');
  fireEvent.click(await screen.findByRole('button', { name: 'Continue previous build' }));

  expect(await screen.findByRole('button', { name: /Env Page 1/ })).toBeTruthy();
  expect(envPagesFetched).toBe(1);
  const loadMoreButton = await screen.findByRole('button', { name: 'Load more environments' });
  fireEvent.click(loadMoreButton);

  expect(await screen.findByRole('button', { name: /Env Page 2 Item 51/ })).toBeTruthy();
  expect(envPagesFetched).toBe(2);
  expect(screen.queryByRole('button', { name: 'Load more environments' })).toBeNull();
});

test('clicking Stop exits loading state immediately even while a shared provider request remains hung', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/agent-quickstart');
  mockAgentsApi([]);
  const baseFetch = globalThis.fetch;

  globalThis.fetch = (async (input, init) => {
    const url = String(input);
    if (/^\/api\/console\/organizations\/[^/]+\/llm_providers$/.test(url)) {
      return await new Promise<Response>(() => {});
    }
    return baseFetch(input, init);
  }) as typeof fetch;

  await loadCachedModule(managedSectionLoaders.quickstart);
  renderManagedAgentsPage('quickstart');
  const textbox = await screen.findByRole('textbox', { name: 'Builder message' });
  fireEvent.change(textbox, { target: { value: 'Build a monitor agent' } });
  fireEvent.click(screen.getByRole('button', { name: 'Send', exact: true }));

  const stopButton = await screen.findByRole('button', { name: 'Stop' });
  fireEvent.click(stopButton);

  await waitFor(() => expect(screen.queryByRole('button', { name: 'Stop' })).toBeNull());
  expect(screen.getByRole('button', { name: 'Send', exact: true })).toBeTruthy();
});

test('unmounting aborts an in-flight Load more environments request', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/agent-quickstart');
  mockAgentsApi([]);
  const baseFetch = globalThis.fetch;
  let pageTwoSignal: AbortSignal | null | undefined;

  globalThis.fetch = (async (input, init) => {
    const url = String(input);
    const method = (init?.method ?? 'GET').toUpperCase();
    if (method === 'GET' && url.startsWith('/v1/environments?')) {
      const parsed = new URL(url, 'https://oma.duck.ai');
      if (!parsed.searchParams.get('page')) {
        return jsonResponse({
          data: [
            {
              id: 'env_1',
              type: 'environment',
              name: 'Env Page 1',
              archived_at: null,
              config: { type: 'cloud' },
            },
          ],
          next_page: 'env_page_2',
        });
      }
      pageTwoSignal = init?.signal ?? (input instanceof Request ? input.signal : undefined);
      return await new Promise<Response>((_resolve, reject) => {
        pageTwoSignal?.addEventListener('abort', () => reject(new DOMException('Aborted', 'AbortError')), {
          once: true,
        });
      });
    }
    if (/^\/api\/console\/organizations\/[^/]+\/llm_providers$/.test(url)) {
      return jsonResponse([
        {
          id: 'provider',
          slug: 'provider',
          api_backend: 'messages',
          models: [{ id: 'claude-sonnet-4-6' }],
        },
      ]);
    }
    return baseFetch(input, init);
  }) as typeof fetch;

  const storageKey = builderStorageKey('acct_managed_agents_test', 'default');
  const gateTool = { id: 'tool_pick_env_abort', name: 'pick_environment', input: {} };
  const initialState = newBuilderState(
    createDialogAgentConfig(blankAgentTemplate, 'en', undefined, 'claude-sonnet-4-6'),
  );
  window.sessionStorage.setItem(
    storageKey,
    JSON.stringify({
      ...initialState,
      initialized: true,
      agent: { id: 'agent_1', name: 'Saved Agent', version: 1 },
      savedConfig: initialState.config,
      gate: gateTool,
      queue: [gateTool],
      messages: [{ role: 'assistant', content: [{ type: 'tool_use', ...gateTool }] }],
    }),
  );

  await loadCachedModule(managedSectionLoaders.quickstart);
  const view = renderManagedAgentsPage('quickstart');
  fireEvent.click(await screen.findByRole('button', { name: 'Continue previous build' }));
  const loadMoreButton = await screen.findByRole('button', { name: 'Load more environments' });
  fireEvent.click(loadMoreButton);

  await waitFor(() => expect(Boolean(pageTwoSignal)).toBe(true));
  view.unmount();
  expect(pageTwoSignal?.aborted).toBe(true);
});

test('recoverBuilderOperation recovers a page-11 session and refuses abandonment on an incomplete session scan', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/agent-quickstart');
  mockAgentsApi([]);
  const baseFetch = globalThis.fetch;

  globalThis.fetch = (async (input, init) => {
    const url = String(input);
    const method = (init?.method ?? 'GET').toUpperCase();
    if (method === 'GET' && url.startsWith('/v1/sessions?')) {
      const parsed = new URL(url, 'https://oma.duck.ai');
      const pageNum = Number(parsed.searchParams.get('page') ?? '1');
      if (pageNum < 11) {
        return jsonResponse({
          data: [{ id: `sess_p_${pageNum}`, type: 'session', metadata: {} }],
          next_page: String(pageNum + 1),
        });
      }
      return jsonResponse({
        data: [{ id: 'sess_page_11', type: 'session', metadata: { quickstart_operation_id: 'op_sess_11' } }],
        next_page: null,
      });
    }
    return baseFetch(input, init);
  }) as typeof fetch;

  const baseState = newBuilderState(createDialogAgentConfig(blankAgentTemplate, 'en', undefined, 'claude-sonnet-4-6'));
  const recovered = await recoverBuilderOperation(
    {
      ...baseState,
      agent: { id: 'agent_1', name: 'Agent 1', version: 1 },
      operation: { id: 'op_sess_11', kind: 'session', toolId: 'tool_sess' },
    },
    'default',
  );
  expect(recovered.sessionID).toBe('sess_page_11');
  expect(recovered.operation).toBeNull();

  globalThis.fetch = (async (input, init) => {
    const url = String(input);
    const method = (init?.method ?? 'GET').toUpperCase();
    if (method === 'GET' && url.startsWith('/v1/sessions?')) {
      const parsed = new URL(url, 'https://oma.duck.ai');
      const pageNum = Number(parsed.searchParams.get('page') ?? '1');
      return jsonResponse({
        data: [{ id: `sess_cap_${pageNum}`, type: 'session', metadata: {} }],
        next_page: String(pageNum + 1),
      });
    }
    return baseFetch(input, init);
  }) as typeof fetch;

  let caughtError: unknown;
  try {
    await recoverBuilderOperation(
      {
        ...baseState,
        agent: { id: 'agent_1', name: 'Agent 1', version: 1 },
        operation: { id: 'op_missing_sess', kind: 'session', toolId: 'tool_sess' },
      },
      'default',
    );
  } catch (error) {
    caughtError = error;
  }
  expect(caughtError).toBeInstanceOf(Error);
  expect(caughtError instanceof BuilderOperationNotFoundError).toBe(false);
});

test('manual wizard direct ID lookup surfaces HTTP 500 error with Retry recovery, does not restart when env lookup resolves, and aborts on unmount', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/agent-quickstart?mode=api');
  mockAgentsApi([]);
  const baseFetch = globalThis.fetch;
  const savedAgent = {
    id: 'agent_deep_500',
    type: 'agent',
    name: 'Deep Agent',
    version: 1,
    description: 'Deep agent desc',
    model: 'claude-sonnet-4-6',
    system: 'Be helpful.',
    mcp_servers: [],
    tools: [],
    skills: [],
    metadata: {},
    created_at: '2026-12-30T00:00:00Z',
    updated_at: '2026-12-30T00:00:00Z',
    archived_at: null,
  };
  const savedEnv = {
    id: 'env_deep_11',
    type: 'environment',
    name: 'Deep Env',
    archived_at: null,
    config: { type: 'cloud' },
  };
  let agentLookupAttempts = 0;

  globalThis.fetch = (async (input, init) => {
    const url = String(input);
    const method = (init?.method ?? 'GET').toUpperCase();
    if (method === 'GET' && url.startsWith('/v1/agents/agent_deep_500')) {
      agentLookupAttempts += 1;
      if (agentLookupAttempts === 1) {
        return jsonResponse({ error: { message: 'Temporary lookup outage' } }, 500);
      }
      return jsonResponse(savedAgent);
    }
    if (method === 'GET' && url.startsWith('/v1/environments/env_deep_11')) {
      return jsonResponse(savedEnv);
    }
    if (method === 'GET' && url.startsWith('/v1/agents?')) {
      const pageNum = Number(new URL(url, 'https://oma.duck.ai').searchParams.get('page') ?? '1');
      return jsonResponse({
        data: [{ ...savedAgent, id: `agent_p_${pageNum}`, name: `Agent ${pageNum}` }],
        next_page: String(pageNum + 1),
      });
    }
    if (method === 'GET' && url.startsWith('/v1/environments?')) {
      const pageNum = Number(new URL(url, 'https://oma.duck.ai').searchParams.get('page') ?? '1');
      return jsonResponse({
        data: [{ ...savedEnv, id: `env_p_${pageNum}`, name: `Env ${pageNum}` }],
        next_page: String(pageNum + 1),
      });
    }
    return baseFetch(input, init);
  }) as typeof fetch;

  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const storageKey = 'oma-quickstart-v1:acct_managed_agents_test:default';
  const savedProgress = {
    version: 1,
    step: 2,
    scenarioID: 'hello',
    agentID: 'agent_deep_500',
    environmentID: 'env_deep_11',
    environmentName: 'Deep Env',
    sessionID: '',
    sessionBinding: '',
    unconfirmedMessage: '',
    pending: null,
    drafts: {
      hello: {
        name: 'Deep Agent',
        description: 'Deep agent desc',
        modelID: 'claude-sonnet-4-6',
        system: 'Be helpful.',
      },
    },
  };
  queryClient.setQueryData([storageKey], savedProgress);

  await loadCachedModule(managedSectionLoaders.quickstart);
  const firstView = renderManagedAgentsPage('quickstart', 'en', { queryClient });

  expect((await screen.findByRole('alert')).textContent).toContain('Temporary lookup outage');
  expect(agentLookupAttempts).toBe(1);
  fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
  await waitFor(() => expect(agentLookupAttempts).toBe(2));
  await waitFor(() => expect(screen.queryByRole('alert')).toBeNull());
  firstView.unmount();

  let abortTestLookups = 0;
  let capturedAgentSignal: AbortSignal | null | undefined;
  globalThis.fetch = (async (input, init) => {
    const url = String(input);
    const method = (init?.method ?? 'GET').toUpperCase();
    if (method === 'GET' && url.startsWith('/v1/agents/agent_deep_500')) {
      abortTestLookups += 1;
      capturedAgentSignal = init?.signal ?? (input instanceof Request ? input.signal : undefined);
      return await new Promise<Response>((_resolve, reject) => {
        capturedAgentSignal?.addEventListener('abort', () => reject(new DOMException('Aborted', 'AbortError')), {
          once: true,
        });
      });
    }
    if (method === 'GET' && url.startsWith('/v1/environments/env_deep_11')) {
      return jsonResponse(savedEnv);
    }
    if (method === 'GET' && url.startsWith('/v1/agents?')) {
      const pageNum = Number(new URL(url, 'https://oma.duck.ai').searchParams.get('page') ?? '1');
      return jsonResponse({
        data: [{ ...savedAgent, id: `agent_p_${pageNum}`, name: `Agent ${pageNum}` }],
        next_page: String(pageNum + 1),
      });
    }
    if (method === 'GET' && url.startsWith('/v1/environments?')) {
      const pageNum = Number(new URL(url, 'https://oma.duck.ai').searchParams.get('page') ?? '1');
      return jsonResponse({
        data: [{ ...savedEnv, id: `env_p_${pageNum}`, name: `Env ${pageNum}` }],
        next_page: String(pageNum + 1),
      });
    }
    return baseFetch(input, init);
  }) as typeof fetch;

  const secondClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  secondClient.setQueryData([storageKey], savedProgress);
  const secondView = renderManagedAgentsPage('quickstart', 'en', { queryClient: secondClient });
  await waitFor(() => expect(abortTestLookups).toBe(1));
  await new Promise((resolve) => setTimeout(resolve, 40));
  expect(abortTestLookups).toBe(1);
  secondView.unmount();
  expect(capturedAgentSignal?.aborted).toBe(true);
});
