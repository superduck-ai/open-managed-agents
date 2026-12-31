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

const envRow = (id: string, name: string, extra: Record<string, unknown> = {}) => ({
  id,
  type: 'environment',
  name,
  archived_at: null,
  config: { type: 'cloud' },
  ...extra,
});

function withFetch(
  handler: (url: URL, init?: RequestInit, base?: typeof fetch) => Response | Promise<Response> | null,
) {
  resetTestDom('https://oma.duck.ai/workspaces/default/agent-quickstart?mode=api');
  mockAgentsApi([]);
  const baseFetch = globalThis.fetch;
  globalThis.fetch = (async (input, init) => {
    const response = await handler(new URL(String(input), 'https://oma.duck.ai'), init, baseFetch);
    return response ?? baseFetch(input, init);
  }) as typeof fetch;
}

test('loadQuickstartResources requests only one bounded active environment page and forwards AbortSignal', async () => {
  const envUrls: URL[] = [];
  let capturedSignal: AbortSignal | undefined;
  withFetch((url, init) => {
    if (url.pathname !== '/v1/environments') return null;
    envUrls.push(url);
    capturedSignal = init?.signal ?? undefined;
    return jsonResponse({ data: [envRow('env_1', 'Active')], next_page: 'cursor_2' });
  });
  const loaded = await loadQuickstartResources('default', new AbortController().signal);
  expect(envUrls).toHaveLength(1);
  expect(envUrls[0]?.searchParams.get('include_archived')).toBe('false');
  expect(envUrls[0]?.searchParams.get('limit')).toBe('50');
  expect(capturedSignal).toBeDefined();
  expect(loaded.environments.map((item) => item.id)).toEqual(['env_1']);
  expect(loaded.environmentsNextPage).toBe('cursor_2');
});

test('retrieveQuickstartEnvironment returns active environment and null for archived or 404', async () => {
  withFetch((url) => {
    if (url.pathname.endsWith('/env_active')) return jsonResponse(envRow('env_active', 'Active'));
    if (url.pathname.endsWith('/env_archived'))
      return jsonResponse(envRow('env_archived', 'Archived', { archived_at: '2026-10-01T00:00:00Z' }));
    return jsonResponse({ error: { type: 'not_found_error', message: 'Not found' } }, 404);
  });
  expect((await retrieveQuickstartEnvironment('env_active', 'default'))?.id).toBe('env_active');
  expect(await retrieveQuickstartEnvironment('env_archived', 'default')).toBeNull();
  expect(await retrieveQuickstartEnvironment('env_missing', 'default')).toBeNull();
});

test('findQuickstartEnvironmentByName matches exact trimmed name including archived and respects abort', async () => {
  const urls: URL[] = [];
  withFetch((url) => {
    urls.push(url);
    return jsonResponse(
      url.searchParams.get('page')
        ? { data: [envRow('env_exact', 'Staging', { archived_at: '2026-10-01T00:00:00Z' })], next_page: null }
        : { data: [envRow('env_sub', 'Staging 2')], next_page: 'next_search_page' },
    );
  });
  expect((await findQuickstartEnvironmentByName(' Staging ', 'default'))?.id).toBe('env_exact');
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
    const rows = Array.from({ length: position }, (_, i) =>
      i === position - 1
        ? envRow(`env_pos_${position}`, 'Taken name', { archived_at: archivedAt })
        : envRow(`env_prefix_${i}`, `Taken name ${i}`),
    );
    const seenPages: Array<string | null> = [];
    withFetch((url) => {
      const cursor = url.searchParams.get('page');
      seenPages.push(cursor);
      const offset = cursor ? Number(cursor) : 0;
      return jsonResponse({
        data: rows.slice(offset, offset + 50),
        next_page: offset + 50 < rows.length ? String(offset + 50) : null,
      });
    });
    const match = await findQuickstartEnvironmentByName(' Taken name ', 'default');
    expect(match?.id).toBe(`env_pos_${position}`);
    expect(match?.archived_at).toBe(archivedAt);
    expect(seenPages).toHaveLength(Math.ceil(position / 50));
  },
);

test('findQuickstartEnvironment filters per page without refetching page one and detects cross-page duplicates', async () => {
  const cursors: Array<string | null> = [];
  withFetch((url) => {
    const page = url.searchParams.get('page');
    cursors.push(page);
    return jsonResponse(
      page === 'p2'
        ? {
            data: [
              envRow('env_other_2', 'Unrelated 2'),
              envRow('env_match_2', 'Recovered 2', { metadata: { quickstart_operation_id: 'op_1' } }),
            ],
            next_page: 'p3',
          }
        : { data: [envRow('env_other_3', 'Unrelated 3')], next_page: null },
    );
  });
  const matches = await findQuickstartEnvironment('op_1', 'default', {
    environments: [
      envRow('env_other_1', 'Unrelated 1'),
      envRow('env_match_1', 'Recovered 1', { metadata: { quickstart_operation_id: 'op_1' } }),
    ] as never,
    nextPage: 'p2',
  });
  expect(cursors).toEqual(['p2', 'p3']);
  expect(matches.map((item) => item.id)).toEqual(['env_match_1', 'env_match_2']);
});

test('Session recovery filters by Agent across every page and matches the exact operation', async () => {
  const urls: URL[] = [];
  withFetch((url) => {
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
  });
  const result = await findQuickstartSession('operation', 'default', 'agent_selected');
  expect(result.map((item) => item.id)).toEqual(['sesn_match']);
  expect(urls).toHaveLength(2);
  for (const url of urls) expect(url.searchParams.get('agent_id')).toBe('agent_selected');
  expect(urls[1]?.searchParams.get('page')).toBe('next');
});
