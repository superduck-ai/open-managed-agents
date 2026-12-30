import { afterEach, expect, test } from 'bun:test';
import { QueryClient } from '@tanstack/react-query';
import { loadCachedModule } from '../../../app/lazy-route';
import { managedSectionLoaders } from '../../../app/route-preload';
import { listCreateAgentSkills } from '../agents/create-dialog-api';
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
