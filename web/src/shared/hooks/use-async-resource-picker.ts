import { useInfiniteQuery, useQueries, useQuery, useQueryClient } from '@tanstack/react-query';
import { useCallback, useEffect, useMemo, useRef, useState } from 'react';

export type AsyncResourcePage<TItem> = {
  data: TItem[];
  next_page?: string | null;
};

export type AsyncResourceEmptyState = 'rows' | 'loading' | 'error' | 'none-exist' | 'no-match' | 'refused';

export const RESOURCE_ID_PATTERNS = {
  agent: /^agent_(?:staging_|local_)?[0-9a-zA-Z]{20,}$/i,
  environment: /^env_(?:staging_|local_)?[0-9a-zA-Z]{20,}$/i,
  vault: /^vlt_(?:staging_|local_)?[0-9a-zA-Z]{20,}$/i,
  memoryStore: /^(?:memstore|mstr)_(?:staging_|local_)?[0-9a-zA-Z]{20,}$/i,
  deployment: /^(?:depl|dep)_(?:staging_|local_)?[0-9a-zA-Z]{20,}$/i,
  session: /^sesn_(?:staging_|local_)?[0-9a-zA-Z]{20,}$/i,
} as const;

const SECRET_KEY_PATTERN = /^(?:Bearer\s+)?sk-(?:ant-[0-9a-zA-Z_-]{20,}|[0-9a-zA-Z_-]{24,})$/i;
const MAX_LOCAL_SEARCH_AUTO_PAGES = 5;
const MAX_SELECTED_HYDRATION_CONCURRENCY = 4;

function createConcurrencyQueue(limit: number) {
  let active = 0;
  const pending: Array<() => void> = [];
  return async function run<T>(task: () => Promise<T>, signal?: AbortSignal): Promise<T> {
    if (signal?.aborted) throw new DOMException('Aborted', 'AbortError');
    if (active >= limit) {
      await new Promise<void>((resolve, reject) => {
        const onAbort = () => {
          const index = pending.indexOf(wake);
          if (index >= 0) pending.splice(index, 1);
          reject(new DOMException('Aborted', 'AbortError'));
        };
        const wake = () => {
          signal?.removeEventListener('abort', onAbort);
          resolve();
        };
        signal?.addEventListener('abort', onAbort, { once: true });
        pending.push(wake);
      });
    }
    active += 1;
    try {
      return await task();
    } finally {
      active -= 1;
      pending.shift()?.();
    }
  };
}

export function looksLikeSecretKey(query: string): boolean {
  return SECRET_KEY_PATTERN.test(query.trim());
}

function dedupeById<TItem>(items: TItem[], getId: (item: TItem) => string): TItem[] {
  const seen = new Set<string>();
  const result: TItem[] = [];
  for (const item of items) {
    const id = getId(item);
    if (!id || seen.has(id)) continue;
    seen.add(id);
    result.push(item);
  }
  return result;
}

function flattenPages<TItem>(
  pages: Array<AsyncResourcePage<TItem>> | undefined,
  getId: (item: TItem) => string,
): TItem[] {
  if (!pages) return [];
  return dedupeById(
    pages.flatMap((page) => page.data ?? []),
    getId,
  );
}

function isNotFoundError(error: unknown): boolean {
  return (error as { status?: number } | null | undefined)?.status === 404;
}

function nextCursorParam<TItem>(
  page: AsyncResourcePage<TItem>,
  cursors: readonly (string | null)[],
): string | undefined {
  const next = page.next_page ?? null;
  return next && !cursors.includes(next) ? next : undefined;
}

function filterItemsLocally<TItem>(
  items: TItem[],
  trimmedSearch: string,
  getId: (item: TItem) => string,
  getLabel: (item: TItem) => string,
  localMatch?: (item: TItem, queryLower: string) => boolean,
): TItem[] {
  const queryLower = trimmedSearch.toLowerCase();
  if (!queryLower) return items;
  return items.filter((item) =>
    localMatch
      ? localMatch(item, queryLower)
      : getLabel(item).toLowerCase().includes(queryLower) || getId(item).toLowerCase() === queryLower,
  );
}

export function resolvePickerEmptyState(args: {
  refused: boolean;
  itemCount: number;
  isLoading: boolean;
  isError: boolean;
  trimmedSearch: string;
}): AsyncResourceEmptyState {
  if (args.refused) return 'refused';
  if (args.itemCount > 0) return 'rows';
  if (args.isLoading) return 'loading';
  if (args.isError) return 'error';
  return args.trimmedSearch ? 'no-match' : 'none-exist';
}

function useDebouncedSearch(scopeKey: string, debounceMs: number) {
  const [state, setState] = useState(() => ({ scopeKey, search: '', debouncedSearch: '' }));
  const search = state.scopeKey === scopeKey ? state.search : '';
  const debouncedSearch = state.scopeKey === scopeKey ? state.debouncedSearch : '';

  useEffect(() => {
    const trimmed = search.trim();
    if (!trimmed) {
      setState((current) =>
        current.scopeKey === scopeKey && current.debouncedSearch === ''
          ? current
          : { scopeKey, search: current.scopeKey === scopeKey ? current.search : '', debouncedSearch: '' },
      );
      return;
    }
    const timer = window.setTimeout(() => {
      setState((current) =>
        current.scopeKey === scopeKey && current.search === search
          ? { scopeKey, search, debouncedSearch: trimmed }
          : current,
      );
    }, debounceMs);
    return () => window.clearTimeout(timer);
  }, [scopeKey, search, debounceMs]);

  const setSearch = useCallback(
    (value: string) => {
      setState((current) => ({
        scopeKey,
        search: value,
        debouncedSearch: value.trim() ? (current.scopeKey === scopeKey ? current.debouncedSearch : '') : '',
      }));
    },
    [scopeKey],
  );

  const reset = useCallback(() => {
    setState({ scopeKey, search: '', debouncedSearch: '' });
  }, [scopeKey]);

  return { search, debouncedSearch, setSearch, reset };
}

function useSelectedResourceMap<TItem>({
  scopeKey,
  queryKeyPrefix,
  selectedIds,
  knownMap,
  retrieveById,
  hydrateSelected,
  getId,
}: {
  scopeKey: string;
  queryKeyPrefix: readonly unknown[];
  selectedIds: readonly string[];
  knownMap: ReadonlyMap<string, TItem>;
  retrieveById?: (id: string) => Promise<TItem>;
  hydrateSelected: boolean;
  getId: (item: TItem) => string;
}): { resolvedSelectedMap: ReadonlyMap<string, TItem>; unavailableSelectedIds: ReadonlySet<string> } {
  const queueRef = useRef<ReturnType<typeof createConcurrencyQueue> | null>(null);
  queueRef.current ??= createConcurrencyQueue(MAX_SELECTED_HYDRATION_CONCURRENCY);

  const missingSelectedIds = useMemo(() => {
    if (!scopeKey || !retrieveById) return [] as string[];
    const seen = new Set<string>();
    const missing: string[] = [];
    for (const id of selectedIds) {
      if (!id || seen.has(id) || knownMap.has(id)) continue;
      seen.add(id);
      missing.push(id);
    }
    return missing;
  }, [scopeKey, retrieveById, selectedIds, knownMap]);

  const selectedQueries = useQueries({
    queries: missingSelectedIds.map((id) => ({
      queryKey: [...queryKeyPrefix, 'selected', scopeKey, id],
      queryFn: ({ signal }) => queueRef.current!(() => retrieveById!(id), signal),
      enabled: hydrateSelected && Boolean(scopeKey && id && retrieveById),
      staleTime: 60_000,
      retry: false,
    })),
  });

  return useMemo(() => {
    const resolvedSelectedMap = new Map<string, TItem>(knownMap);
    const unavailableSelectedIds = new Set<string>();
    for (let index = 0; index < missingSelectedIds.length; index += 1) {
      const query = selectedQueries[index];
      if (query?.isError && isNotFoundError(query.error)) {
        unavailableSelectedIds.add(missingSelectedIds[index]!);
        continue;
      }
      const data = query?.data;
      if (data) {
        resolvedSelectedMap.set(getId(data), data);
      }
    }
    return { resolvedSelectedMap, unavailableSelectedIds };
  }, [knownMap, missingSelectedIds, selectedQueries, getId]);
}

function usePickerStreams<TItem>({
  scopeKey,
  queryKeyPrefix,
  enabled,
  debouncedSearch,
  isExactMode,
  useRemoteSearch,
  listPage,
  searchPage,
  retrieveById,
  isArchived,
  refetchOnWindowFocus,
  staleTime,
}: {
  scopeKey: string;
  queryKeyPrefix: readonly unknown[];
  enabled: boolean;
  debouncedSearch: string;
  isExactMode: boolean;
  useRemoteSearch: boolean;
  listPage: (page: string | null) => Promise<AsyncResourcePage<TItem>>;
  searchPage?: (search: string, page: string | null) => Promise<AsyncResourcePage<TItem>>;
  retrieveById?: (id: string) => Promise<TItem>;
  isArchived?: (item: TItem) => boolean;
  refetchOnWindowFocus: boolean;
  staleTime?: number;
}) {
  const queryEnabled = Boolean(scopeKey) && enabled;

  const listQuery = useInfiniteQuery({
    queryKey: [...queryKeyPrefix, 'list', scopeKey],
    queryFn: ({ pageParam }) => listPage(pageParam),
    initialPageParam: null as string | null,
    getNextPageParam: (page, _pages, _last, cursors) => nextCursorParam(page, cursors),
    enabled: queryEnabled,
    retry: false,
    staleTime,
    refetchOnWindowFocus,
  });

  const exactIdQuery = useQuery({
    queryKey: [...queryKeyPrefix, 'exact', scopeKey, debouncedSearch],
    queryFn: async () => {
      try {
        const item = await retrieveById!(debouncedSearch);
        return isArchived?.(item) ? [] : [item];
      } catch (error) {
        if (isNotFoundError(error)) return [] as TItem[];
        throw error;
      }
    },
    enabled: queryEnabled && isExactMode,
    retry: false,
    staleTime,
  });

  const searchQuery = useInfiniteQuery({
    queryKey: [...queryKeyPrefix, 'search', scopeKey, debouncedSearch],
    queryFn: ({ pageParam }) => searchPage!(debouncedSearch, pageParam),
    initialPageParam: null as string | null,
    getNextPageParam: (page, _pages, _last, cursors) => nextCursorParam(page, cursors),
    enabled: queryEnabled && useRemoteSearch,
    retry: false,
    staleTime,
    refetchOnWindowFocus,
  });

  return { listQuery, exactIdQuery, searchQuery };
}

function useLocalSearchAutoLoad({
  enabled,
  querySignature,
  shouldLoadMore,
  fetchNextPage,
}: {
  enabled: boolean;
  querySignature: string;
  shouldLoadMore: boolean;
  fetchNextPage: () => void;
}) {
  const counterRef = useRef({ signature: '', count: 0 });
  if (counterRef.current.signature !== querySignature) {
    counterRef.current = { signature: querySignature, count: 0 };
  }
  const canAutoLoad = enabled && shouldLoadMore && counterRef.current.count < MAX_LOCAL_SEARCH_AUTO_PAGES;

  useEffect(() => {
    if (!canAutoLoad) return;
    counterRef.current.count += 1;
    fetchNextPage();
  }, [canAutoLoad, querySignature, fetchNextPage]);

  return canAutoLoad;
}

function selectVisibleItems<TItem>(args: {
  refused: boolean;
  trimmedSearch: string;
  searching: boolean;
  isExactMode: boolean;
  useRemoteSearch: boolean;
  fallbackToLocal: boolean;
  listItems: TItem[];
  exactItems: TItem[];
  remoteSearchItems: TItem[];
  localFilteredItems: TItem[];
}): TItem[] {
  if (args.refused || args.searching) return [];
  if (!args.trimmedSearch) return args.listItems;
  if (args.isExactMode) return args.exactItems;
  if (args.useRemoteSearch && !args.fallbackToLocal) return args.remoteSearchItems;
  return args.localFilteredItems;
}

type StreamFlags = {
  isError: boolean;
  isFetching: boolean;
  isPending: boolean;
};

function resolveActiveFlags(args: {
  refused: boolean;
  isExactMode: boolean;
  exact: StreamFlags;
  infinite: StreamFlags;
}): StreamFlags {
  if (args.refused) return { isError: false, isFetching: false, isPending: false };
  if (args.isExactMode) return args.exact;
  return args.infinite;
}

function buildKnownMap<TItem>(groups: TItem[][], getId: (item: TItem) => string): ReadonlyMap<string, TItem> {
  const map = new Map<string, TItem>();
  for (const group of groups) {
    for (const item of group) map.set(getId(item), item);
  }
  return map;
}

function derivePickerMode(args: {
  search: string;
  debouncedSearch: string;
  hasSearchPage: boolean;
  hasExactLookup: boolean;
  exactIdPattern?: RegExp;
}) {
  const trimmedSearch = args.search.trim();
  const refused = looksLikeSecretKey(trimmedSearch);
  const debouncedAllowed = Boolean(args.debouncedSearch) && !looksLikeSecretKey(args.debouncedSearch);
  const isExactMode =
    debouncedAllowed && args.hasExactLookup && Boolean(args.exactIdPattern?.test(args.debouncedSearch));
  const useRemoteSearch = debouncedAllowed && !isExactMode && args.hasSearchPage;
  const hasRemoteCapability = args.hasSearchPage || (Boolean(args.exactIdPattern) && args.hasExactLookup);
  const searching = !refused && hasRemoteCapability && trimmedSearch !== args.debouncedSearch;
  return { trimmedSearch, refused, isExactMode, useRemoteSearch, searching };
}

function buildListKey(scopeKey: string, debouncedSearch: string, remoteActive: boolean): string {
  return `${scopeKey}:${remoteActive ? debouncedSearch : ''}`;
}

export type UseAsyncResourcePickerConfig<TItem> = {
  scopeKey: string;
  queryKeyPrefix: readonly unknown[];
  enabled: boolean;
  selectedIds?: readonly string[];
  listPage: (page: string | null) => Promise<AsyncResourcePage<TItem>>;
  searchPage?: (search: string, page: string | null) => Promise<AsyncResourcePage<TItem>>;
  retrieveById?: (id: string) => Promise<TItem>;
  hydrateSelected?: boolean;
  exactIdPattern?: RegExp;
  getId: (item: TItem) => string;
  getLabel: (item: TItem) => string;
  isArchived?: (item: TItem) => boolean;
  localMatch?: (item: TItem, queryLower: string) => boolean;
  debounceMs?: number;
  refetchOnWindowFocus?: boolean;
  staleTime?: number;
};

export type UseAsyncResourcePickerResult<TItem> = {
  items: TItem[];
  listItems: TItem[];
  resolvedSelectedMap: ReadonlyMap<string, TItem>;
  unavailableSelectedIds: ReadonlySet<string>;
  seedSelected?: (id: string) => void;
  search: string;
  debouncedSearch: string;
  setSearch: (value: string) => void;
  reset: () => void;
  searching: boolean;
  refused: boolean;
  emptyState: AsyncResourceEmptyState;
  isLoading: boolean;
  isFetching: boolean;
  isLoadingMore: boolean;
  isError: boolean;
  hasNextPage: boolean;
  loadMore: () => void;
  retry: () => void;
  listKey: string;
};

function deriveStreamDecision(args: {
  mode: ReturnType<typeof derivePickerMode>;
  hasSearchPage: boolean;
  searchIsError: boolean;
  hasSearchData: boolean;
  localMatchCount: number;
}) {
  const fallbackToLocal =
    args.mode.useRemoteSearch && args.searchIsError && !args.hasSearchData && args.localMatchCount > 0;
  const remoteSearchActive = args.mode.useRemoteSearch && !fallbackToLocal;
  const localSearchActive =
    !args.hasSearchPage && Boolean(args.mode.trimmedSearch) && !args.mode.refused && !args.mode.isExactMode;
  const canPaginate =
    !args.mode.refused &&
    !args.mode.searching &&
    !args.mode.isExactMode &&
    (remoteSearchActive || !args.mode.trimmedSearch || localSearchActive);
  return { fallbackToLocal, remoteSearchActive, localSearchActive, canPaginate };
}

export function useAsyncResourcePicker<TItem>({
  scopeKey,
  queryKeyPrefix,
  enabled,
  selectedIds = [],
  listPage,
  searchPage,
  retrieveById,
  hydrateSelected = true,
  exactIdPattern,
  getId,
  getLabel,
  isArchived,
  localMatch,
  debounceMs = 300,
  refetchOnWindowFocus = false,
  staleTime,
}: UseAsyncResourcePickerConfig<TItem>): UseAsyncResourcePickerResult<TItem> {
  const queryClient = useQueryClient();
  const { search, debouncedSearch, setSearch, reset } = useDebouncedSearch(scopeKey, debounceMs);
  const mode = derivePickerMode({
    search,
    debouncedSearch,
    hasSearchPage: Boolean(searchPage),
    hasExactLookup: Boolean(retrieveById),
    exactIdPattern,
  });

  const { listQuery, exactIdQuery, searchQuery } = usePickerStreams({
    scopeKey,
    queryKeyPrefix,
    enabled,
    debouncedSearch,
    isExactMode: mode.isExactMode,
    useRemoteSearch: mode.useRemoteSearch,
    listPage,
    searchPage,
    retrieveById,
    isArchived,
    refetchOnWindowFocus,
    staleTime,
  });

  const listItems = useMemo(() => flattenPages(listQuery.data?.pages, getId), [listQuery.data, getId]);
  const remoteSearchItems = useMemo(() => flattenPages(searchQuery.data?.pages, getId), [searchQuery.data, getId]);
  const exactItems = exactIdQuery.data ?? [];
  const localFilteredItems = useMemo(
    () => filterItemsLocally(listItems, mode.trimmedSearch, getId, getLabel, localMatch),
    [listItems, mode.trimmedSearch, getId, getLabel, localMatch],
  );

  const decision = deriveStreamDecision({
    mode,
    hasSearchPage: Boolean(searchPage),
    searchIsError: searchQuery.isError,
    hasSearchData: searchQuery.data !== undefined,
    localMatchCount: localFilteredItems.length,
  });

  const items = selectVisibleItems({
    ...mode,
    fallbackToLocal: decision.fallbackToLocal,
    listItems,
    exactItems,
    remoteSearchItems,
    localFilteredItems,
  });

  const knownMap = useMemo(
    () => buildKnownMap([listItems, remoteSearchItems, exactItems], getId),
    [listItems, remoteSearchItems, exactItems, getId],
  );
  const { resolvedSelectedMap, unavailableSelectedIds } = useSelectedResourceMap({
    scopeKey,
    queryKeyPrefix,
    selectedIds,
    knownMap,
    retrieveById,
    hydrateSelected,
    getId,
  });

  const seedSelected = useCallback(
    (id: string) => {
      if (!scopeKey || !id) return;
      const item = knownMap.get(id);
      if (item) {
        queryClient.setQueryData([...queryKeyPrefix, 'selected', scopeKey, id], item);
      }
    },
    [queryClient, queryKeyPrefix, scopeKey, knownMap],
  );

  const activeInfinite = mode.useRemoteSearch ? searchQuery : listQuery;
  const flags = resolveActiveFlags({
    refused: mode.refused,
    isExactMode: mode.isExactMode,
    exact: exactIdQuery,
    infinite: activeInfinite,
  });

  const fetchNextListPage = useCallback(() => {
    void listQuery.fetchNextPage({ cancelRefetch: false });
  }, [listQuery]);
  const autoLoadingLocal = useLocalSearchAutoLoad({
    enabled: Boolean(scopeKey) && enabled && decision.localSearchActive && !mode.searching,
    querySignature: `${scopeKey}:${mode.trimmedSearch.toLowerCase()}`,
    shouldLoadMore: items.length === 0 && Boolean(listQuery.hasNextPage) && !listQuery.isFetching && !listQuery.isError,
    fetchNextPage: fetchNextListPage,
  });

  const isLoading = mode.searching || autoLoadingLocal || (flags.isFetching && items.length === 0);

  const loadMore = useCallback(() => {
    if (decision.canPaginate && activeInfinite.hasNextPage && !activeInfinite.isFetching) {
      void activeInfinite.fetchNextPage({ cancelRefetch: false });
    }
  }, [decision.canPaginate, activeInfinite]);

  const retry = useCallback(() => {
    if (mode.isExactMode) {
      void exactIdQuery.refetch();
      return;
    }
    const action = activeInfinite.isFetchNextPageError
      ? () => activeInfinite.fetchNextPage({ cancelRefetch: false })
      : () => activeInfinite.refetch();
    void action();
  }, [mode.isExactMode, exactIdQuery, activeInfinite]);

  return {
    items,
    listItems,
    resolvedSelectedMap,
    unavailableSelectedIds,
    seedSelected,
    search,
    debouncedSearch,
    setSearch,
    reset,
    searching: mode.searching,
    refused: mode.refused,
    emptyState: resolvePickerEmptyState({
      refused: mode.refused,
      itemCount: items.length,
      isLoading,
      isError: flags.isError,
      trimmedSearch: mode.trimmedSearch,
    }),
    isLoading,
    isFetching: flags.isFetching || autoLoadingLocal,
    isLoadingMore: decision.canPaginate && activeInfinite.isFetchingNextPage,
    isError: flags.isError,
    hasNextPage: decision.canPaginate && Boolean(activeInfinite.hasNextPage),
    loadMore,
    retry,
    listKey: buildListKey(scopeKey, debouncedSearch, mode.useRemoteSearch || mode.isExactMode),
  };
}
