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

test('narrows secret key and resource ID heuristics without misclassifying normal names', async () => {
  expect(looksLikeSecretKey('sk-ant-qa')).toBe(false);
  expect(looksLikeSecretKey('sk-ant-api03-1234567890abcdefghij')).toBe(true);
  expect(looksLikeSecretKey('Bearer sk-1234567890abcdefghij1234')).toBe(true);
  expect(looksLikeSecretKey('production environment')).toBe(false);

  expect(RESOURCE_ID_PATTERNS.environment.test('env_production1')).toBe(false);
  expect(RESOURCE_ID_PATTERNS.environment.test('env_01mock0000000000000020')).toBe(true);
  expect(RESOURCE_ID_PATTERNS.vault.test('vlt_prod')).toBe(false);
  expect(RESOURCE_ID_PATTERNS.vault.test('vlt_01mock0000000000000020')).toBe(true);

  const searchCalls: string[] = [];
  const retrieveCalls: string[] = [];
  const wrapper = makeWrapper();
  const { result } = renderHook(
    () =>
      useAsyncResourcePicker<MockItem>({
        scopeKey: 'ws_1',
        queryKeyPrefix: ['test-heuristics'],
        enabled: true,
        listPage: async () => ({
          data: [{ id: 'env_01mock0000000000000001', name: 'env_production1' }],
          next_page: null,
        }),
        searchPage: async (query) => {
          searchCalls.push(query);
          return { data: [{ id: 'env_01mock0000000000000001', name: query }], next_page: null };
        },
        retrieveById: async (id) => {
          retrieveCalls.push(id);
          return { id, name: 'Retrieved' };
        },
        exactIdPattern: RESOURCE_ID_PATTERNS.environment,
        getId: (item) => item.id,
        getLabel: (item) => item.name,
        debounceMs: 10,
      }),
    { wrapper },
  );

  await waitFor(() => expect(result.current.items).toHaveLength(1));

  act(() => result.current.setSearch('env_production1'));
  await waitFor(() => expect(searchCalls).toContain('env_production1'));
  expect(retrieveCalls).toEqual([]);

  act(() => result.current.setSearch('sk-ant-qa'));
  await waitFor(() => expect(searchCalls).toContain('sk-ant-qa'));
  expect(result.current.refused).toBe(false);

  const countBeforeSecret = searchCalls.length;
  act(() => result.current.setSearch('sk-ant-api03-1234567890abcdefghij'));
  expect(result.current.refused).toBe(true);
  expect(result.current.emptyState).toBe('refused');
  expect(result.current.items).toEqual([]);
  await new Promise((resolve) => setTimeout(resolve, 40));
  expect(searchCalls.length).toBe(countBeforeSecret);
});

test('supports exact ID lookup, loop cursor guard, cross-page selected resolution, and first-page search fallback', async () => {
  const pageCalls: Array<string | null> = [];
  const retrievedIds: string[] = [];
  let failSearch = false;

  const page2EnvId = 'env_01mock0000000000000020';
  const exactEnvId = 'env_01mock0000000000000077';
  const missingEnvId = 'env_01mock0000000000009999';

  const wrapper = makeWrapper();
  const { result } = renderHook(
    () =>
      useAsyncResourcePicker<MockItem>({
        scopeKey: 'ws_1',
        queryKeyPrefix: ['test-dual-stream'],
        enabled: true,
        selectedIds: [page2EnvId],
        listPage: async (page) => {
          pageCalls.push(page);
          if (!page) {
            return { data: [{ id: 'env_01mock0000000000000001', name: 'Alpha Env' }], next_page: 'cursor_1' };
          }
          return { data: [{ id: 'env_01mock0000000000000002', name: 'Beta Env' }], next_page: 'cursor_1' };
        },
        searchPage: async (search) => {
          if (failSearch) throw new Error('search failed');
          return { data: [{ id: 'env_01mock0000000000000099', name: `Remote ${search}` }], next_page: null };
        },
        retrieveById: async (id) => {
          retrievedIds.push(id);
          if (id === page2EnvId) return { id, name: 'Page2 Env 20' };
          if (id === exactEnvId) return { id, name: 'Exact Env 77' };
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
  await waitFor(() => expect(result.current.resolvedSelectedMap.get(page2EnvId)?.name).toBe('Page2 Env 20'));

  act(() => result.current.loadMore());
  await waitFor(() => expect(result.current.items).toHaveLength(2));
  expect(result.current.hasNextPage).toBe(false);
  expect(pageCalls).toEqual([null, 'cursor_1']);

  act(() => result.current.setSearch(exactEnvId));
  await waitFor(() => expect(result.current.items.map((item) => item.name)).toEqual(['Exact Env 77']));

  act(() => result.current.setSearch(missingEnvId));
  await waitFor(() => expect(result.current.emptyState).toBe('no-match'));

  failSearch = true;
  act(() => result.current.setSearch('Beta'));
  await waitFor(() => expect(result.current.items.map((item) => item.name)).toEqual(['Beta Env']));
  expect(retrievedIds).toContain(page2EnvId);
  expect(retrievedIds).toContain(exactEnvId);
});

test('local search keeps pagination active and auto-loads page 2 to find page-2 unique items', async () => {
  const allItems: MockItem[] = Array.from({ length: 30 }, (_, index) => ({
    id: `vlt_01mock00000000000000${String(index + 1).padStart(2, '0')}`,
    name: index === 24 ? 'Unique Page2 Secret Vault' : `Vault ${index + 1}`,
  }));
  const listCalls: Array<string | null> = [];

  const wrapper = makeWrapper();
  const { result } = renderHook(
    () =>
      useAsyncResourcePicker<MockItem>({
        scopeKey: 'ws_local',
        queryKeyPrefix: ['test-local-pagination'],
        enabled: true,
        listPage: async (page) => {
          listCalls.push(page);
          const offset = page ? Number(page) : 0;
          const slice = allItems.slice(offset, offset + 15);
          const next = offset + slice.length < allItems.length ? String(offset + slice.length) : null;
          return { data: slice, next_page: next };
        },
        getId: (item) => item.id,
        getLabel: (item) => item.name,
        debounceMs: 10,
      }),
    { wrapper },
  );

  await waitFor(() => expect(result.current.items).toHaveLength(15));
  expect(result.current.hasNextPage).toBe(true);

  act(() => result.current.setSearch('Unique Page2 Secret Vault'));
  await waitFor(() => expect(result.current.items.map((item) => item.name)).toEqual(['Unique Page2 Secret Vault']));
  expect(listCalls).toEqual([null, '15']);
});

test('remote search page-2 failure preserves page-1 search results and exposes retry', async () => {
  let page2Attempts = 0;

  const wrapper = makeWrapper();
  const { result } = renderHook(
    () =>
      useAsyncResourcePicker<MockItem>({
        scopeKey: 'ws_remote',
        queryKeyPrefix: ['test-remote-page2-error'],
        enabled: true,
        listPage: async () => ({
          data: [{ id: 'env_01mock0000000000000001', name: 'Unrelated List Env' }],
          next_page: null,
        }),
        searchPage: async (_query, page) => {
          if (!page) {
            return {
              data: [{ id: 'env_01mock0000000000000010', name: 'Matched Page1 Env' }],
              next_page: 'page_2',
            };
          }
          page2Attempts += 1;
          if (page2Attempts === 1) throw new Error('page 2 failed');
          return {
            data: [{ id: 'env_01mock0000000000000020', name: 'Matched Page2 Env' }],
            next_page: null,
          };
        },
        getId: (item) => item.id,
        getLabel: (item) => item.name,
        debounceMs: 10,
      }),
    { wrapper },
  );

  await waitFor(() => expect(result.current.items).toHaveLength(1));

  act(() => result.current.setSearch('Matched'));
  await waitFor(() => expect(result.current.items.map((item) => item.name)).toEqual(['Matched Page1 Env']));
  expect(result.current.hasNextPage).toBe(true);

  act(() => result.current.loadMore());
  await waitFor(() => expect(result.current.isError).toBe(true));
  expect(result.current.items.map((item) => item.name)).toEqual(['Matched Page1 Env']);

  act(() => result.current.retry());
  await waitFor(() =>
    expect(result.current.items.map((item) => item.name)).toEqual(['Matched Page1 Env', 'Matched Page2 Env']),
  );
  expect(result.current.isError).toBe(false);
  expect(page2Attempts).toBe(2);
});

test('synchronously isolates search across workspace switches so workspace B never queries workspace A search term', async () => {
  const searchRequests: Array<{ scope: string; query: string }> = [];
  const wrapper = makeWrapper();
  const { result, rerender } = renderHook(
    ({ scopeKey }: Pick<UseAsyncResourcePickerConfig<MockItem>, 'scopeKey'>) =>
      useAsyncResourcePicker<MockItem>({
        scopeKey,
        queryKeyPrefix: ['test-scope-sync'],
        enabled: true,
        listPage: async () => ({
          data: [{ id: `env_${scopeKey}_00000000000001`, name: `Env ${scopeKey}` }],
          next_page: null,
        }),
        searchPage: async (query) => {
          searchRequests.push({ scope: scopeKey, query });
          return { data: [], next_page: null };
        },
        getId: (item) => item.id,
        getLabel: (item) => item.name,
        debounceMs: 10,
      }),
    { initialProps: { scopeKey: 'ws_alpha' }, wrapper },
  );

  await waitFor(() => expect(result.current.items[0]?.name).toBe('Env ws_alpha'));
  act(() => result.current.setSearch('alpha-only-query'));
  await waitFor(() => expect(searchRequests).toContainEqual({ scope: 'ws_alpha', query: 'alpha-only-query' }));

  rerender({ scopeKey: 'ws_beta' });
  expect(result.current.search).toBe('');
  expect(result.current.debouncedSearch).toBe('');
  await waitFor(() => expect(result.current.items[0]?.name).toBe('Env ws_beta'));
  expect(searchRequests.filter((request) => request.scope === 'ws_beta')).toEqual([]);
});

test('keeps remote search error and retry after a previously cached empty remote search fails to refresh', async () => {
  let searchAttempts = 0;
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const wrapper = ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
  );

  try {
    const { result } = renderHook(
      () =>
        useAsyncResourcePicker<MockItem>({
          scopeKey: 'ws_empty_refresh',
          queryKeyPrefix: ['test-cached-empty-search'],
          enabled: true,
          listPage: async () => ({
            data: [{ id: 'env_01mock0000000000000001', name: 'Matched Local Env' }],
            next_page: null,
          }),
          searchPage: async () => {
            searchAttempts += 1;
            if (searchAttempts === 1) return { data: [], next_page: null };
            if (searchAttempts === 2) throw new Error('refresh failed');
            return { data: [{ id: 'env_01mock0000000000000099', name: 'Matched Remote Env' }], next_page: null };
          },
          getId: (item) => item.id,
          getLabel: (item) => item.name,
          debounceMs: 10,
        }),
      { wrapper },
    );

    await waitFor(() => expect(result.current.items).toHaveLength(1));

    act(() => result.current.setSearch('Matched'));
    await waitFor(() => expect(result.current.emptyState).toBe('no-match'));
    expect(result.current.items).toEqual([]);

    await act(async () => {
      await queryClient.invalidateQueries({ queryKey: ['test-cached-empty-search', 'search'] });
    });

    await waitFor(() => expect(result.current.isError).toBe(true));
    expect(result.current.emptyState).toBe('error');
    expect(result.current.items).toEqual([]);

    act(() => result.current.retry());
    await waitFor(() => expect(result.current.items.map((item) => item.name)).toEqual(['Matched Remote Env']));
    expect(result.current.isError).toBe(false);
  } finally {
    queryClient.clear();
  }
});

test('keeps search error visible and retries remote search when page 1 misses and search fails', async () => {
  let searchAttempts = 0;
  let listCalls = 0;
  const wrapper = makeWrapper();
  const { result } = renderHook(
    () =>
      useAsyncResourcePicker<MockItem>({
        scopeKey: 'ws_search_retry',
        queryKeyPrefix: ['test-search-failure-retry'],
        enabled: true,
        listPage: async () => {
          listCalls += 1;
          return {
            data: [{ id: 'file_01mock0000000000000001', name: 'a.txt' }],
            next_page: 'cursor_page_2',
          };
        },
        searchPage: async (query) => {
          searchAttempts += 1;
          if (searchAttempts === 1) throw new Error('console search 500');
          return {
            data: [{ id: 'file_01mock0000000000000002', name: query }],
            next_page: null,
          };
        },
        getId: (item) => item.id,
        getLabel: (item) => item.name,
        debounceMs: 10,
      }),
    { wrapper },
  );

  await waitFor(() => expect(result.current.items.map((item) => item.name)).toEqual(['a.txt']));
  expect(result.current.hasNextPage).toBe(true);
  const listCallsBeforeSearch = listCalls;

  act(() => result.current.setSearch('b.txt'));
  await waitFor(() => expect(result.current.isError).toBe(true));
  expect(result.current.emptyState).toBe('error');
  expect(result.current.items).toEqual([]);

  act(() => result.current.retry());
  await waitFor(() => expect(result.current.items.map((item) => item.name)).toEqual(['b.txt']));
  expect(result.current.isError).toBe(false);
  expect(searchAttempts).toBe(2);
  expect(listCalls).toBe(listCallsBeforeSearch);
});

test('bounds concurrent selected-ID detail hydration requests to 4 in flight', async () => {
  let active = 0;
  let peak = 0;
  const selectedIds = Array.from({ length: 12 }, (_, idx) => `item_${String(idx + 1).padStart(2, '0')}`);
  const wrapper = makeWrapper();

  const { result } = renderHook(
    () =>
      useAsyncResourcePicker<MockItem>({
        scopeKey: 'ws_bounded',
        queryKeyPrefix: ['test-bounded-hydration'],
        enabled: false,
        selectedIds,
        listPage: async () => ({ data: [], next_page: null }),
        retrieveById: async (id) => {
          active += 1;
          peak = Math.max(peak, active);
          await new Promise((resolve) => setTimeout(resolve, 15));
          active -= 1;
          return { id, name: `Resolved ${id}` };
        },
        getId: (item) => item.id,
        getLabel: (item) => item.name,
      }),
    { wrapper },
  );

  await waitFor(() => expect(result.current.resolvedSelectedMap.size).toBe(12));
  expect(peak).toBeGreaterThan(0);
  expect(peak).toBeLessThanOrEqual(4);
});

test('marks selected item unavailable when a stale cached item refetches with 404', async () => {
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const wrapper = ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
  );
  let deleted = false;
  const targetId = 'skill_01stale0000000000000001';

  try {
    const { result } = renderHook(
      () =>
        useAsyncResourcePicker<MockItem>({
          scopeKey: 'ws_stale_404',
          queryKeyPrefix: ['test-stale-404'],
          enabled: false,
          selectedIds: [targetId],
          listPage: async () => ({ data: [], next_page: null }),
          retrieveById: async (id) => {
            if (deleted) {
              throw Object.assign(new Error('not found'), { status: 404 });
            }
            return { id, name: 'Cached Skill Name' };
          },
          getId: (item) => item.id,
          getLabel: (item) => item.name,
        }),
      { wrapper },
    );

    await waitFor(() => expect(result.current.resolvedSelectedMap.get(targetId)?.name).toBe('Cached Skill Name'));
    expect(result.current.unavailableSelectedIds.has(targetId)).toBe(false);

    deleted = true;
    await act(async () => {
      await queryClient.invalidateQueries({ queryKey: ['test-stale-404', 'selected'] });
    });

    await waitFor(() => expect(result.current.unavailableSelectedIds.has(targetId)).toBe(true));
    expect(result.current.resolvedSelectedMap.has(targetId)).toBe(false);
  } finally {
    queryClient.clear();
  }
});
