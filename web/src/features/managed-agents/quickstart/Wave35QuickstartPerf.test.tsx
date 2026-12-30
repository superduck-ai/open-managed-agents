import { afterEach, expect, test } from 'bun:test';
import { QueryClient } from '@tanstack/react-query';
import { listCreateAgentSkills } from '../agents/create-dialog-api';
import {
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

test('Quickstart renders prompt and starter templates immediately without blocking on environments and issues at most 1 page even across 20 environment pages', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/agent-quickstart');
  mockAgentsApi([]);
  const baseFetch = globalThis.fetch;
  let environmentPagesRequested = 0;
  let agentPagesRequested = 0;
  let releaseFirstEnvironmentPage!: () => void;
  const firstEnvironmentPending = new Promise<void>((resolve) => {
    releaseFirstEnvironmentPage = resolve;
  });

  globalThis.fetch = (async (input, init) => {
    const url = String(input);
    const method = (init?.method ?? 'GET').toUpperCase();
    if (url.startsWith('/v1/environments?') && method === 'GET') {
      environmentPagesRequested += 1;
      const pageNum = environmentPagesRequested;
      if (pageNum === 1) {
        await firstEnvironmentPending;
      }
      return jsonResponse({
        data: [
          {
            id: `env_page_${pageNum}`,
            type: 'environment',
            name: `Environment ${pageNum}`,
            archived_at: null,
            config: { type: 'cloud' },
          },
        ],
        next_page: pageNum < 20 ? `env_cursor_${pageNum + 1}` : null,
      });
    }
    if (url.startsWith('/v1/agents?') && method === 'GET') {
      agentPagesRequested += 1;
      const pageNum = agentPagesRequested;
      return jsonResponse({
        data: [],
        next_page: pageNum < 10 ? `agent_cursor_${pageNum + 1}` : null,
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

  renderManagedAgentsPage('quickstart');

  expect(await screen.findByRole('heading', { name: 'What would you like to build?' })).toBeTruthy();
  expect(screen.getByRole('textbox', { name: 'Builder message' })).toBeTruthy();
  expect(screen.queryByText(/Loading workspace resources/)).toBeNull();
  expect(screen.queryByText(/正在加载工作区资源/)).toBeNull();

  releaseFirstEnvironmentPage();
  await new Promise((resolve) => setTimeout(resolve, 40));

  expect(environmentPagesRequested).toBeLessThanOrEqual(1);
  expect(agentPagesRequested).toBeLessThanOrEqual(1);
});

test('leaving Quickstart aborts in-flight catalog requests and prevents leaked background pagination', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/agent-quickstart');
  mockAgentsApi([]);
  const baseFetch = globalThis.fetch;
  const trackedSignals: Array<{ url: string; signal: AbortSignal | null | undefined }> = [];

  globalThis.fetch = (async (input, init) => {
    const url = String(input);
    const method = (init?.method ?? 'GET').toUpperCase();
    if (
      method === 'GET' &&
      (url.startsWith('/v1/environments?') || url.startsWith('/v1/agents?') || url.startsWith('/v1/skills?'))
    ) {
      const signal = init?.signal ?? (input instanceof Request ? input.signal : undefined);
      trackedSignals.push({ url, signal });
      return await new Promise<Response>((_resolve, reject) => {
        if (signal?.aborted) {
          reject(new DOMException('Aborted', 'AbortError'));
          return;
        }
        signal?.addEventListener(
          'abort',
          () => {
            reject(new DOMException('Aborted', 'AbortError'));
          },
          { once: true },
        );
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

  const view = renderManagedAgentsPage('quickstart');
  await screen.findByRole('textbox', { name: 'Builder message' });
  await waitFor(() => expect(trackedSignals.some((entry) => entry.url.startsWith('/v1/environments?'))).toBe(true));

  const countBeforeUnmount = trackedSignals.length;
  view.unmount();
  await new Promise((resolve) => setTimeout(resolve, 20));

  expect(trackedSignals.length).toBe(countBeforeUnmount);
  for (const entry of trackedSignals) {
    expect(entry.signal?.aborted).toBe(true);
  }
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
