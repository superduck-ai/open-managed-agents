import { useInfiniteQuery, useQuery } from '@tanstack/react-query';
import { Check, ChevronsUpDown } from 'lucide-react';
import { useEffect, useId, useState } from 'react';
import { useI18n } from '../../../shared/i18n';
import { Button } from '../../../shared/ui/button';
import { Command, CommandEmpty, CommandInput, CommandItem, CommandList } from '../../../shared/ui/command';
import { Popover, PopoverContent, PopoverTrigger } from '../../../shared/ui/popover';
import { DeploymentFieldHeader } from '../components/common';
import type { EnvironmentApiResponse, PageCursor } from '../types';
import {
  dedupeEnvironmentOptions,
  listEnvironmentPickerPage,
  retrieveEnvironmentOption,
} from './environment-picker-api';

function useEnvironmentPicker(
  workspaceId: string,
  value: string,
  onChange: (id: string) => void,
  open: boolean,
  defaultFirst: boolean,
) {
  const [search, setSearch] = useState('');
  const [debouncedSearch, setDebouncedSearch] = useState('');
  useEffect(() => {
    const timer = window.setTimeout(() => setDebouncedSearch(search.trim()), 300);
    return () => window.clearTimeout(timer);
  }, [search]);
  const query = useInfiniteQuery({
    queryKey: ['environment-picker', workspaceId, debouncedSearch],
    queryFn: ({ pageParam }) => listEnvironmentPickerPage(workspaceId, debouncedSearch, pageParam),
    initialPageParam: null as PageCursor,
    getNextPageParam: (page, _pages, _last, cursors) => {
      const next = page.next_page;
      return next && !cursors.includes(next) ? next : undefined;
    },
    enabled: open || defaultFirst,
    retry: false,
    staleTime: 0,
    refetchOnWindowFocus: true,
  });
  const environments = dedupeEnvironmentOptions(query.data?.pages.flatMap((page) => page.data ?? []) ?? []);
  const selected = environments.find((environment) => environment.id === value);
  const [selectedFallback, setSelectedFallback] = useState<EnvironmentApiResponse | null>(null);
  const selectedQuery = useQuery({
    queryKey: ['environment-picker-selected', workspaceId, value],
    queryFn: () => retrieveEnvironmentOption(workspaceId, value),
    enabled: Boolean(value) && !selected,
    retry: false,
  });
  const firstId = environments[0]?.id;
  useEffect(() => {
    if (defaultFirst && !value && !debouncedSearch && firstId) onChange(firstId);
  }, [defaultFirst, value, debouncedSearch, firstId, onChange]);
  useEffect(() => {
    if (selected) setSelectedFallback(selected);
  }, [selected]);
  const searching = search.trim() !== debouncedSearch;
  const loadMore = () => {
    if (!searching && query.hasNextPage && !query.isFetching) void query.fetchNextPage({ cancelRefetch: false });
  };
  const fallback = selectedFallback?.id === value ? selectedFallback : null;
  const selectedName =
    selected?.name ||
    selected?.id ||
    fallback?.name ||
    fallback?.id ||
    selectedQuery.data?.name ||
    selectedQuery.data?.id ||
    value;
  return { environments, selectedName, query, search, debouncedSearch, setSearch, searching, loadMore };
}

export function EnvironmentSelectField({
  workspaceId,
  label,
  value,
  placeholder,
  onChange,
  manageHref,
  manageLabel,
  defaultFirst = false,
}: {
  workspaceId: string;
  label: string;
  value: string;
  placeholder: string;
  onChange: (value: string) => void;
  manageHref?: string;
  manageLabel?: string;
  defaultFirst?: boolean;
}) {
  const { msg } = useI18n();
  const id = `environment-select-${useId()}`;
  const [open, setOpen] = useState(false);
  const { environments, selectedName, query, search, debouncedSearch, setSearch, searching, loadMore } =
    useEnvironmentPicker(workspaceId, value, onChange, open, defaultFirst);
  const searchLabel = msg('managedAgents.environments.searchPlaceholder', 'Search by name or exact ID');
  const changeOpen = (next: boolean) => {
    setOpen(next);
    if (!next) setSearch('');
  };
  return (
    <div>
      <DeploymentFieldHeader id={id} label={label} manageHref={manageHref} manageLabel={manageLabel} />
      <Popover open={open} onOpenChange={changeOpen}>
        <PopoverTrigger
          id={id}
          render={
            <Button
              variant="outline"
              role="combobox"
              aria-expanded={open}
              className="mt-2 h-10 w-full min-w-0 justify-between gap-1.5 font-normal"
            />
          }
        >
          <span className={`min-w-0 flex-1 truncate text-left ${value ? 'text-foreground' : 'text-muted-foreground'}`}>
            {value ? selectedName : placeholder}
          </span>
          <ChevronsUpDown className="size-4 shrink-0 text-muted-foreground" aria-hidden />
        </PopoverTrigger>
        <PopoverContent
          align="start"
          className="w-(--anchor-width) min-w-48 max-h-(--available-height) gap-0 overflow-hidden p-0"
        >
          <Command label={searchLabel} defaultValue={value || undefined} shouldFilter={false} className="min-h-0">
            <CommandInput autoFocus placeholder={searchLabel} value={search} onValueChange={setSearch} />
            <CommandList
              key={debouncedSearch}
              className="min-h-0 max-h-72 p-1"
              onScroll={(event) => {
                const list = event.currentTarget;
                if (list.scrollHeight - list.scrollTop - list.clientHeight < 48) loadMore();
              }}
            >
              <EnvironmentPickerListContent
                environments={environments}
                value={value}
                searching={searching}
                query={query}
                onSelect={(environmentId) => {
                  onChange(environmentId);
                  changeOpen(false);
                }}
                onLoadMore={loadMore}
              />
            </CommandList>
          </Command>
        </PopoverContent>
      </Popover>
    </div>
  );
}

function EnvironmentPickerListContent({
  environments,
  value,
  searching,
  query,
  onSelect,
  onLoadMore,
}: {
  environments: EnvironmentApiResponse[];
  value: string;
  searching: boolean;
  query: ReturnType<typeof useEnvironmentPicker>['query'];
  onSelect: (id: string) => void;
  onLoadMore: () => void;
}) {
  const { msg } = useI18n();
  return (
    <>
      {!query.isPending && !searching && !query.isError && (
        <CommandEmpty>{msg('select.empty', 'No matching options.')}</CommandEmpty>
      )}
      {!searching &&
        environments.map((environment) => (
          <CommandItem
            key={environment.id}
            value={environment.id}
            aria-label={environment.name || environment.id}
            onSelect={() => onSelect(environment.id)}
          >
            <span className="min-w-0 flex-1 truncate">{environment.name || environment.id}</span>
            {environment.id === value && <Check className="size-4 shrink-0" aria-hidden />}
          </CommandItem>
        ))}
      {(query.isFetching || searching) && (
        <p role="status" className="p-3 text-sm text-muted-foreground">
          {msg('managedAgents.environments.loading', 'Loading environments...')}
        </p>
      )}
      {!searching && query.isError && (
        <div role="alert" className="p-2 text-sm">
          <p>{msg('managedAgents.environments.errors.list', 'Could not load environments.')}</p>
          <Button
            type="button"
            variant="ghost"
            size="sm"
            onKeyDown={(event) => {
              if (event.key === 'Enter') event.stopPropagation();
            }}
            onClick={() => (query.isFetchNextPageError ? onLoadMore() : void query.refetch())}
          >
            {msg('common.retry', 'Retry')}
          </Button>
        </div>
      )}
      {!query.isError && !searching && query.hasNextPage && !query.isFetching && (
        <Button
          type="button"
          variant="ghost"
          className="w-full"
          onKeyDown={(event) => {
            if (event.key === 'Enter') event.stopPropagation();
          }}
          onClick={onLoadMore}
        >
          {msg('managedAgents.agentPicker.more', 'Load more')}
        </Button>
      )}
    </>
  );
}
