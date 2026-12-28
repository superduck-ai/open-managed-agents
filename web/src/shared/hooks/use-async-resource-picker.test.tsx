import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, expect, test } from 'bun:test';
import { type ReactNode } from 'react';

import '../../test/setup';
import {
  looksLikeSecretKey,
  RESOURCE_ID_PATTERNS,
  useAsyncResourcePicker,
  type UseAsyncResourcePickerConfig,
} from './use-async-resource-picker';

const { act, cleanup, renderHook, waitFor } = await import('@testing-library/react');

type MockItem = { id: string; name: string; archived_at?: string | null };

afterEach(cleanup);

function makeWrapper() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={client}>{children}</QueryClientProvider>
  );
}

test('detects pasted API secret keys and blocks network requests with refused emptyState', async () => {
  expect(looksLikeSecretKey('sk-ant-api03-secretvalue123456')).toBe(true);
  expect(looksLikeSecretKey('Bearer sk-1234567890abcdef1234')).toBe(true);
  expect(looksLikeSecretKey('production environment')).toBe(false);

  let searchCalls = 0;
  const wrapper = makeWrapper();
  const { result } = renderHook(
    () =>
      useAsyncResourcePicker<MockItem>({
        scopeKey: 'ws_1',
        queryKeyPrefix: ['test-picker'],
        enabled: true,
        listPage: async () => ({ data: [{ id: 'env_01mock000001', name: 'Prod Env' }], next_page: null }),
        searchPage: async () => {
          searchCalls += 1;
          return { data: [], next_page: null };
        },
        getId: (item) => item.id,
        getLabel: (item) => item.name,
        debounceMs: 10,
      }),
    { wrapper },
  );

  await waitFor(() => expect(result.current.items).toHaveLength(1));
  act(() => result.current.setSearch('sk-ant-api03-supersecret'));
  expect(result.current.refused).toBe(true);
  expect(result.current.emptyState).toBe('refused');
  expect(result.current.items).toEqual([]);
  await new Promise((resolve) => setTimeout(resolve, 40));
  expect(searchCalls).toBe(0);
});

test('supports exact ID lookup, loop cursor guard, cross-page selected resolution, and search fallback', async () => {
  const pageCalls: Array<string | null> = [];
  const retrievedIds: string[] = [];
  let failSearch = false;

  const wrapper = makeWrapper();
  const { result } = renderHook(
    () =>
      useAsyncResourcePicker<MockItem>({
        scopeKey: 'ws_1',
        queryKeyPrefix: ['test-dual-stream'],
        enabled: true,
        selectedIds: ['env_01mock000020'],
        listPage: async (page) => {
          pageCalls.push(page);
          if (!page) {
            return { data: [{ id: 'env_01mock000001', name: 'Alpha Env' }], next_page: 'cursor_1' };
          }
          return { data: [{ id: 'env_01mock000002', name: 'Beta Env' }], next_page: 'cursor_1' };
        },
        searchPage: async (search) => {
          if (failSearch) throw new Error('search failed');
          return { data: [{ id: 'env_01mock000099', name: `Remote ${search}` }], next_page: null };
        },
        retrieveById: async (id) => {
          retrievedIds.push(id);
          if (id === 'env_01mock000020') return { id, name: 'Page2 Env 20' };
          if (id === 'env_01mock000077') return { id, name: 'Exact Env 77' };
          throw Object.assign(new Error('not found'), { status: 404 });
        },
        exactIdPattern: RESOURCE_ID_PATTERNS.environment,
        getId: (item) => item.id,
        getLabel: (item) => item.name,
        debounceMs: 10,
      }),
    { wrapper },
  );

  await waitFor(() => expect(result.current.items).toHaveLength(1));
  await waitFor(() => expect(result.current.resolvedSelectedMap.get('env_01mock000020')?.name).toBe('Page2 Env 20'));

  act(() => result.current.loadMore());
  await waitFor(() => expect(result.current.items).toHaveLength(2));
  expect(result.current.hasNextPage).toBe(false);
  expect(pageCalls).toEqual([null, 'cursor_1']);

  act(() => result.current.setSearch('env_01mock000077'));
  await waitFor(() => expect(result.current.items.map((item) => item.name)).toEqual(['Exact Env 77']));

  act(() => result.current.setSearch('env_01mock999999'));
  await waitFor(() => expect(result.current.emptyState).toBe('no-match'));

  failSearch = true;
  act(() => result.current.setSearch('Beta'));
  await waitFor(() => expect(result.current.items.map((item) => item.name)).toEqual(['Beta Env']));
  expect(retrievedIds).toContain('env_01mock000020');
  expect(retrievedIds).toContain('env_01mock000077');
});

test('isolates state across workspace scope changes and resets search cleanly', async () => {
  const wrapper = makeWrapper();
  const { result, rerender } = renderHook(
    ({ scopeKey }: Pick<UseAsyncResourcePickerConfig<MockItem>, 'scopeKey'>) =>
      useAsyncResourcePicker<MockItem>({
        scopeKey,
        queryKeyPrefix: ['test-scope'],
        enabled: true,
        listPage: async () => ({
          data: [{ id: `env_${scopeKey}_00001`, name: `Env ${scopeKey}` }],
          next_page: null,
        }),
        getId: (item) => item.id,
        getLabel: (item) => item.name,
        debounceMs: 10,
      }),
    { initialProps: { scopeKey: 'ws_alpha' }, wrapper },
  );

  await waitFor(() => expect(result.current.items[0]?.name).toBe('Env ws_alpha'));
  act(() => result.current.setSearch('alpha'));
  expect(result.current.search).toBe('alpha');

  rerender({ scopeKey: 'ws_beta' });
  await waitFor(() => expect(result.current.items[0]?.name).toBe('Env ws_beta'));
  expect(result.current.search).toBe('');
});
