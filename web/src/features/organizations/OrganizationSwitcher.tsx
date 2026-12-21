import type { I18nContextValue } from '../../shared/i18n/context';
import { useI18n } from '../../shared/i18n';
import { useEffect, useRef, useState } from 'react';
import { Building2, Check } from 'lucide-react';
import { Button } from '../../shared/ui/button';
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from '../../shared/ui/dialog';
import { Command, CommandEmpty, CommandInput, CommandItem, CommandList } from '../../shared/ui/command';
import { organizationAccessLabel, platformSearchErrorMessage } from './api';
import {
  duplicateOrganizationNames,
  filterOrganizations,
  mergeOrganizationPickerItems,
  normalizeOrganizationSearchQuery,
  organizationNameParts,
  organizationPickerRemainder,
  type OrganizationPickerItem,
} from './organizationPicker';
import { usePlatformOrganizationSearch, type PlatformOrganizationSearchResult } from './usePlatformOrganizationSearch';

type OrganizationSwitcherProps = {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  items: OrganizationPickerItem[];
  currentOrg?: OrganizationPickerItem;
  currentOrgUuid?: string;
  accountUuid?: string;
  canSearchAll?: boolean;
  switching: boolean;
  onSelect: (item: OrganizationPickerItem) => void;
};

function switcherViewState(
  items: OrganizationPickerItem[],
  query: string,
  currentOrg: OrganizationPickerItem | undefined,
  currentOrgUuid: string | undefined,
  canSearchAll: boolean,
  platformSearch: PlatformOrganizationSearchResult,
  msg: I18nContextValue['msg'],
) {
  if (!canSearchAll) {
    const localResult = filterOrganizations(items, query, currentOrgUuid);
    return {
      matches: localResult.matches,
      duplicateNames: undefined,
      remainder: organizationPickerRemainder(localResult, msg),
      searchError: null,
      showLoading: false,
      showEmpty: localResult.searching && localResult.matches.length === 0,
    };
  }
  const normalizedQuery = normalizeOrganizationSearchQuery(query);
  const matches = mergeOrganizationPickerItems(items, platformSearch.items, currentOrg, normalizedQuery);
  const searchError = platformSearch.error ? platformSearchErrorMessage(platformSearch.error, msg) : null;
  return {
    matches,
    duplicateNames: duplicateOrganizationNames(matches),
    remainder: '',
    searchError,
    showLoading: platformSearch.loading,
    showEmpty: !platformSearch.loading && !searchError && matches.length === 0,
  };
}

export function OrganizationSwitcher({
  open,
  onOpenChange,
  items,
  currentOrg,
  currentOrgUuid,
  accountUuid,
  canSearchAll = false,
  switching,
  onSelect,
}: OrganizationSwitcherProps) {
  const { msg } = useI18n();
  const [query, setQuery] = useState('');
  const searchRef = useRef<HTMLInputElement>(null);
  useEffect(() => {
    if (!open) setQuery('');
  }, [open]);

  const platformSearch = usePlatformOrganizationSearch({
    open,
    enabled: canSearchAll,
    accountUuid,
    query,
  });

  const view = switcherViewState(items, query, currentOrg, currentOrgUuid, canSearchAll, platformSearch, msg);

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent initialFocus={searchRef} className="gap-0 overflow-hidden p-0 sm:max-w-md">
        <DialogHeader className="px-4 pt-4 pb-2">
          <DialogTitle>{msg('organizations.switch', 'Switch organization')}</DialogTitle>
          <DialogDescription>
            {canSearchAll
              ? msg(
                  'organizations.searchAllDescription',
                  'Choose an organization, or search by organization name, path, or UUID.',
                )
              : msg(
                  'organizations.searchDescription',
                  'Choose an organization, or search by department name or full path.',
                )}
          </DialogDescription>
        </DialogHeader>
        {view.searchError ? <PlatformSearchAlert error={view.searchError} onRetry={platformSearch.retry} /> : null}
        <Command
          defaultValue={currentOrgUuid}
          label={msg('organizations.search', 'Search organizations')}
          shouldFilter={false}
        >
          <CommandInput
            ref={searchRef}
            aria-label={msg('organizations.search', 'Search organizations')}
            placeholder={msg('organizations.search', 'Search organizations')}
            maxLength={canSearchAll ? 200 : undefined}
            value={query}
            onValueChange={setQuery}
          />
          <CommandList
            className={
              canSearchAll && view.showLoading
                ? 'min-h-40 max-h-80 [scrollbar-gutter:stable]'
                : 'max-h-80 [scrollbar-gutter:stable]'
            }
          >
            {view.showLoading ? (
              <p role="status" className="px-4 py-2 text-xs text-muted-foreground">
                {msg('organizations.searching', 'Searching organizations...')}
              </p>
            ) : null}
            {view.showEmpty ? (
              <CommandEmpty>{msg('organizations.noMatches', 'No matching organizations.')}</CommandEmpty>
            ) : null}
            {view.matches.map((item) => {
              const current = item.uuid === currentOrgUuid;
              return (
                <OrganizationSwitcherOption
                  key={item.uuid}
                  item={item}
                  current={current}
                  showUuid={Boolean(
                    canSearchAll && (item.access === 'platform_admin' || view.duplicateNames?.has(item.name)),
                  )}
                  disabled={switching || (!current && view.showLoading)}
                  onClose={() => onOpenChange(false)}
                  onSelect={onSelect}
                />
              );
            })}
          </CommandList>
        </Command>
        <OrganizationSwitcherFooter
          canSearchAll={canSearchAll}
          remainder={view.remainder}
          hasNextPage={platformSearch.hasNextPage}
          loadingMore={platformSearch.loadingMore}
          onLoadMore={platformSearch.fetchNextPage}
        />
      </DialogContent>
    </Dialog>
  );
}

function OrganizationSwitcherOption({
  item,
  current,
  showUuid,
  disabled,
  onClose,
  onSelect,
}: {
  item: OrganizationPickerItem;
  current: boolean;
  showUuid: boolean;
  disabled: boolean;
  onClose: () => void;
  onSelect: (item: OrganizationPickerItem) => void;
}) {
  const { msg } = useI18n();
  const parts = organizationNameParts(item.name);
  return (
    <CommandItem
      value={item.uuid}
      disabled={disabled}
      onSelect={() => {
        if (disabled) return;
        if (current) {
          onClose();
          return;
        }
        onSelect(item);
      }}
    >
      <Building2 />
      <span className="min-w-0 flex-1">
        <span className="flex items-baseline gap-2">
          <span className="truncate">{parts.title}</span>
          <span className="shrink-0 text-xs text-muted-foreground">{organizationAccessLabel(item, msg)}</span>
        </span>
        {parts.detail ? <span className="block truncate text-xs text-muted-foreground">{parts.detail}</span> : null}
        {showUuid ? (
          <span title={item.uuid} className="block truncate font-mono text-[11px] text-muted-foreground">
            {item.uuid}
          </span>
        ) : null}
      </span>
      {current ? <Check className="text-foreground" /> : null}
    </CommandItem>
  );
}

function PlatformSearchAlert({
  error,
  onRetry,
}: {
  error: { message: string; retryable: boolean };
  onRetry: () => void;
}) {
  const { msg } = useI18n();
  return (
    <div
      role="alert"
      className="flex items-center justify-between gap-2 border-b-[0.5px] border-border bg-muted/40 px-4 py-2 text-xs text-destructive"
    >
      <span className="min-w-0 flex-1">{error.message}</span>
      {error.retryable ? (
        <Button type="button" size="sm" variant="outline" className="h-7 shrink-0 px-2 text-xs" onClick={onRetry}>
          {msg('organizations.retrySearch', 'Retry')}
        </Button>
      ) : null}
    </div>
  );
}

function OrganizationSwitcherFooter({
  canSearchAll,
  remainder,
  hasNextPage,
  loadingMore,
  onLoadMore,
}: {
  canSearchAll: boolean;
  remainder: string;
  hasNextPage: boolean;
  loadingMore: boolean;
  onLoadMore: () => void;
}) {
  const { msg } = useI18n();
  if (canSearchAll) {
    if (!hasNextPage) return null;
    return (
      <div className="flex items-center justify-between gap-2 border-t-[0.5px] border-border px-4 py-2 text-xs text-muted-foreground">
        <span>{msg('organizations.moreAvailable', 'More organizations available.')}</span>
        <Button
          type="button"
          size="sm"
          variant="outline"
          className="h-7 px-2 text-xs"
          disabled={loadingMore}
          onClick={onLoadMore}
        >
          {loadingMore ? msg('organizations.loadingMore', 'Loading...') : msg('organizations.loadMore', 'Load more')}
        </Button>
      </div>
    );
  }
  if (!remainder) return null;
  return <p className="border-t-[0.5px] border-border px-4 py-2 text-xs text-muted-foreground">{remainder}</p>;
}
