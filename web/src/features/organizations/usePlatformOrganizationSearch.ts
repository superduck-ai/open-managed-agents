import { useCallback, useEffect, useMemo, useState } from 'react';
import { useInfiniteQuery, useQueryClient } from '@tanstack/react-query';
import { PlatformAdminClient } from '../../shared/api/platform-admin';
import { isPlatformSearchDeniedError } from './api';
import {
  normalizeOrganizationSearchQuery,
  organizationPickerResultLimit,
  type RemoteOrganizationSummary,
} from './organizationPicker';

const platformOrganizationSearchQueryKey = ['organizations', 'platform-search'] as const;
const defaultDebounceMs = 250;

type PlatformOrganizationRecord = {
  uuid: string;
  name: string;
};

type PlatformOrganizationPage = {
  data: PlatformOrganizationRecord[];
  next_cursor: string;
};

export type PlatformOrganizationSearchParams = {
  open: boolean;
  enabled: boolean;
  accountUuid?: string;
  query: string;
};

export type PlatformOrganizationSearchResult = {
  items: RemoteOrganizationSummary[];
  loading: boolean;
  loadingMore: boolean;
  hasNextPage: boolean;
  error: unknown;
  fetchNextPage: () => void;
  retry: () => void;
};

export function usePlatformOrganizationSearch({
  open,
  enabled,
  accountUuid,
  query,
}: PlatformOrganizationSearchParams): PlatformOrganizationSearchResult {
  const queryClient = useQueryClient();
  const client = useMemo(() => new PlatformAdminClient(() => {}), []);
  const normalizedQuery = normalizeOrganizationSearchQuery(query);
  const [debouncedQuery, setDebouncedQuery] = useState('');
  const [deniedError, setDeniedError] = useState<unknown>(null);
  const active = open && enabled;

  useEffect(() => {
    return () => {
      client.invalidate();
    };
  }, [client]);

  useEffect(() => {
    if (!active) {
      client.invalidate();
      setDebouncedQuery('');
      setDeniedError(null);
      queryClient.removeQueries({ queryKey: platformOrganizationSearchQueryKey });
    }
  }, [active, client, queryClient]);

  useEffect(() => {
    if (!active || deniedError) return;
    if (normalizedQuery === debouncedQuery) return;
    const timer = window.setTimeout(() => {
      setDebouncedQuery(normalizedQuery);
    }, defaultDebounceMs);
    return () => {
      window.clearTimeout(timer);
    };
  }, [active, debouncedQuery, deniedError, normalizedQuery]);

  const searchQuery = useInfiniteQuery({
    queryKey: [...platformOrganizationSearchQueryKey, accountUuid ?? '', debouncedQuery],
    initialPageParam: '',
    queryFn: async ({ pageParam, signal }) => {
      const params = new URLSearchParams({
        query: debouncedQuery,
        cursor: pageParam,
        limit: String(organizationPickerResultLimit),
      });
      try {
        return await client.request<PlatformOrganizationPage>(`/organizations?${params.toString()}`, { signal });
      } catch (cause) {
        if (isPlatformSearchDeniedError(cause)) {
          setDeniedError(cause);
          queryClient.removeQueries({ queryKey: platformOrganizationSearchQueryKey });
        }
        throw cause;
      }
    },
    getNextPageParam: (lastPage) => lastPage.next_cursor || undefined,
    enabled: active && !deniedError,
    retry: false,
    gcTime: 0,
    staleTime: 0,
  });

  const isStaleQuery = normalizedQuery !== debouncedQuery;
  const ready = active && !deniedError && !isStaleQuery && !searchQuery.isPending;
  const items = useMemo<RemoteOrganizationSummary[]>(
    () =>
      ready
        ? (searchQuery.data?.pages.flatMap((page) =>
            page.data.map((organization) => ({ uuid: organization.uuid, name: organization.name })),
          ) ?? [])
        : [],
    [ready, searchQuery.data],
  );

  const fetchNextPage = useCallback(() => {
    if (!ready || !searchQuery.hasNextPage || searchQuery.isFetchingNextPage) return;
    void searchQuery.fetchNextPage();
  }, [ready, searchQuery]);

  const retry = useCallback(() => {
    if (!active || deniedError) return;
    if (searchQuery.isFetchNextPageError) {
      void searchQuery.fetchNextPage();
      return;
    }
    void searchQuery.refetch();
  }, [active, deniedError, searchQuery]);

  const loading = Boolean(
    active && !deniedError && (isStaleQuery || searchQuery.isPending || (!searchQuery.data && searchQuery.isFetching)),
  );
  const error = deniedError ?? (isStaleQuery ? null : searchQuery.error);

  return {
    items,
    loading,
    loadingMore: Boolean(ready && searchQuery.isFetchingNextPage),
    hasNextPage: Boolean(ready && searchQuery.hasNextPage),
    error,
    fetchNextPage,
    retry,
  };
}
