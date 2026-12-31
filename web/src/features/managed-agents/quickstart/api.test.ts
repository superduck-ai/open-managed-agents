import { afterEach, expect, test } from 'bun:test';
import {
  mockAgentsApi,
  resetManagedAgentsTestState,
  resetTestDom,
  jsonResponse,
} from '../ManagedAgentsPage.test-utils';
import {
  findQuickstartEnvironment,
  findQuickstartEnvironmentByName,
  findQuickstartSession,
  loadQuickstartResources,
  retrieveQuickstartEnvironment,
} from './api';

afterEach(resetManagedAgentsTestState);

test('loadQuickstartResources requests only one bounded active environment page and forwards AbortSignal', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/agent-quickstart?mode=api');
  mockAgentsApi([]);
  const envUrls: URL[] = [];
  let capturedSignal: AbortSignal | undefined;
  const baseFetch = globalThis.fetch;
  globalThis.fetch = (async (input, init) => {
    const url = String(input);
    if (url.startsWith('/v1/environments?')) {
      envUrls.push(new URL(url, 'https://oma.duck.ai'));
      capturedSignal = init?.signal ?? undefined;
      return jsonResponse({
        data: [{ id: 'env_1', type: 'environment', name: 'Active', archived_at: null, config: { type: 'cloud' } }],
        next_page: 'cursor_2',
      });
    }
    return baseFetch(input, init);
  }) as typeof fetch;
  const controller = new AbortController();
  const loaded = await loadQuickstartResources('default', controller.signal);
  expect(envUrls).toHaveLength(1);
  expect(envUrls[0]?.searchParams.get('include_archived')).toBe('false');
  expect(envUrls[0]?.searchParams.get('limit')).toBe('50');
  expect(capturedSignal).toBeDefined();
  expect(loaded.environments.map((item) => item.id)).toEqual(['env_1']);
  expect(loaded.environmentsNextPage).toBe('cursor_2');
});

test('retrieveQuickstartEnvironment returns active environment and null for archived or 404', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/agent-quickstart?mode=api');
  mockAgentsApi([]);
  globalThis.fetch = (async (input) => {
    const url = String(input);
    if (url.includes('/v1/environments/env_active')) {
      return jsonResponse({ id: 'env_active', type: 'environment', name: 'Active', archived_at: null });
    }
    if (url.includes('/v1/environments/env_archived')) {
      return jsonResponse({
        id: 'env_archived',
        type: 'environment',
        name: 'Archived',
        archived_at: '2026-10-01T00:00:00Z',
      });
    }
    return jsonResponse({ error: { type: 'not_found_error', message: 'Not found' } }, 404);
  }) as typeof fetch;
  expect((await retrieveQuickstartEnvironment('env_active', 'default'))?.id).toBe('env_active');
  expect(await retrieveQuickstartEnvironment('env_archived', 'default')).toBeNull();
  expect(await retrieveQuickstartEnvironment('env_missing', 'default')).toBeNull();
});

test('findQuickstartEnvironmentByName matches exact trimmed name including archived and respects abort', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/agent-quickstart?mode=api');
  mockAgentsApi([]);
  const urls: URL[] = [];
  globalThis.fetch = (async (input) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    urls.push(url);
    return jsonResponse(
      url.searchParams.get('page')
        ? {
            data: [{ id: 'env_exact', type: 'environment', name: 'Staging', archived_at: '2026-10-01T00:00:00Z' }],
            next_page: null,
          }
        : {
            data: [{ id: 'env_sub', type: 'environment', name: 'Staging 2', archived_at: null }],
            next_page: 'next_search_page',
          },
    );
  }) as typeof fetch;
  const match = await findQuickstartEnvironmentByName(' Staging ', 'default');
  expect(match?.id).toBe('env_exact');
  expect(urls).toHaveLength(2);
  expect(urls[0]?.searchParams.get('include_archived')).toBe('true');
  expect(urls[0]?.searchParams.get('search')).toBe('Staging');
  const aborted = new AbortController();
  aborted.abort();
  await expect(findQuickstartEnvironmentByName('Staging', 'default', aborted.signal)).rejects.toMatchObject({
    name: 'AbortError',
  });
});

test.each([
  { position: 500, archivedAt: null },
  { position: 500, archivedAt: '2026-10-01T00:00:00Z' },
  { position: 501, archivedAt: null },
  { position: 501, archivedAt: '2026-10-01T00:00:00Z' },
])(
  'findQuickstartEnvironmentByName finds exact match at position $position (archived=$archivedAt)',
  async ({ position, archivedAt }) => {
    resetTestDom('https://oma.duck.ai/workspaces/default/agent-quickstart?mode=api');
    mockAgentsApi([]);
    const total = position;
    const rows = Array.from({ length: total }, (_, index) =>
      index === position - 1
        ? { id: `env_pos_${position}`, type: 'environment', name: 'Taken name', archived_at: archivedAt }
        : { id: `env_prefix_${index}`, type: 'environment', name: `Taken name ${index}`, archived_at: null },
    );
    const seenPages: Array<string | null> = [];
    globalThis.fetch = (async (input) => {
      const url = new URL(String(input), 'https://oma.duck.ai');
      const cursor = url.searchParams.get('page');
      seenPages.push(cursor);
      const offset = cursor ? Number(cursor) : 0;
      const slice = rows.slice(offset, offset + 50);
      const next = offset + 50 < rows.length ? String(offset + 50) : null;
      return jsonResponse({ data: slice, next_page: next });
    }) as typeof fetch;
    const match = await findQuickstartEnvironmentByName(' Taken name ', 'default');
    expect(match?.id).toBe(`env_pos_${position}`);
    expect(match?.archived_at).toBe(archivedAt);
    expect(seenPages).toHaveLength(Math.ceil(position / 50));
  },
);

test('findQuickstartEnvironment continues from initialPage without refetching page one', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/agent-quickstart?mode=api');
  mockAgentsApi([]);
  const cursors: Array<string | null> = [];
  globalThis.fetch = (async (input) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    cursors.push(url.searchParams.get('page'));
    return jsonResponse({
      data: [
        { id: 'env_match', type: 'environment', name: 'Recovered', metadata: { quickstart_operation_id: 'op_1' } },
      ],
      next_page: null,
    });
  }) as typeof fetch;
  const matches = await findQuickstartEnvironment('op_1', 'default', {
    environments: [],
    nextPage: 'p2',
  });
  expect(cursors).toEqual(['p2']);
  expect(matches.map((item) => item.id)).toEqual(['env_match']);
});

test('Session recovery filters by Agent across every page and matches the exact operation', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/agent-quickstart');
  mockAgentsApi([]);
  const urls: URL[] = [];
  globalThis.fetch = (async (input) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    urls.push(url);
    return jsonResponse(
      url.searchParams.has('page')
        ? {
            data: [{ type: 'session', id: 'sesn_match', metadata: { quickstart_operation_id: 'operation' } }],
            next_page: null,
          }
        : {
            data: [{ type: 'session', id: 'sesn_other', metadata: { quickstart_operation_id: 'other' } }],
            next_page: 'next',
          },
    );
  }) as typeof fetch;
  const result = await findQuickstartSession('operation', 'default', 'agent_selected');
  expect(result.map((item) => item.id)).toEqual(['sesn_match']);
  expect(urls).toHaveLength(2);
  for (const url of urls) expect(url.searchParams.get('agent_id')).toBe('agent_selected');
  expect(urls[1]?.searchParams.get('page')).toBe('next');
});
