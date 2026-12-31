import { afterEach, expect, test } from 'bun:test';
import {
  mockAgentsApi,
  resetManagedAgentsTestState,
  resetTestDom,
  jsonResponse,
} from '../ManagedAgentsPage.test-utils';
import { findQuickstartSession, loadQuickstartResources, retrieveQuickstartEnvironment } from './api';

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
