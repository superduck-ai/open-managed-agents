import { Check, ChevronsUpDown, Loader2, X } from 'lucide-react';
import { type ReactNode, useState } from 'react';

import type { UseAsyncResourcePickerResult } from '@/shared/hooks/use-async-resource-picker';
import { useI18n } from '@/shared/i18n';
import { cn } from '@/shared/lib/utils';
import { Button } from './button';
import { Command, CommandInput, CommandItem, CommandList } from './command';
import { Popover, PopoverContent, PopoverTrigger } from './popover';

export type AsyncResourceSelectMessages = {
  searchPlaceholder?: string;
  loading?: string;
  error?: string;
  retry?: string;
  loadMore?: string;
  noneExist?: string;
  noMatch?: string;
  refused?: string;
  clearLabel?: string;
};

type ResolvedMessages = Required<AsyncResourceSelectMessages>;

export type AsyncResourceSelectProps<TItem> = {
  id?: string;
  ariaLabel?: string;
  mode?: 'single' | 'multiple';
  picker: UseAsyncResourcePickerResult<TItem>;
  getId: (item: TItem) => string;
  getLabel: (item: TItem) => string;
  selectedIds: readonly string[];
  onSelect: (id: string) => void;
  onClear?: () => void;
  clearable?: boolean;
  disabled?: boolean;
  required?: boolean;
  placeholder: string;
  open?: boolean;
  onOpenChange?: (open: boolean) => void;
  triggerClassName?: string;
  contentClassName?: string;
  allOption?: { value: string; label: string };
  renderTrigger?: (args: { open: boolean; placeholder: string; selectedItems: TItem[] }) => ReactNode;
  renderOption?: (item: TItem, selected: boolean) => ReactNode;
  isOptionDisabled?: (item: TItem) => boolean;
  messages?: AsyncResourceSelectMessages;
  footer?: ReactNode;
};

function defaultTriggerLabel<TItem>(
  selectedIds: readonly string[],
  resolvedMap: ReadonlyMap<string, TItem>,
  getLabel: (item: TItem) => string,
  placeholder: string,
): string {
  if (!selectedIds.length) return placeholder;
  return selectedIds
    .map((id) => {
      const item = resolvedMap.get(id);
      return item ? getLabel(item) : id;
    })
    .join(', ');
}

function resolveMessages(
  messages: AsyncResourceSelectMessages | undefined,
  msg: (id: string, fallback: string) => string,
): ResolvedMessages {
  return {
    searchPlaceholder: messages?.searchPlaceholder ?? msg('select.search', 'Search options...'),
    loading: messages?.loading ?? msg('select.loading', 'Loading options...'),
    error: messages?.error ?? msg('select.loadError', 'Could not load options.'),
    retry: messages?.retry ?? msg('common.retry', 'Retry'),
    loadMore: messages?.loadMore ?? msg('select.loadMore', 'Load more'),
    noneExist: messages?.noneExist ?? msg('select.noneExist', 'No options yet.'),
    noMatch: messages?.noMatch ?? msg('select.empty', 'No matching options.'),
    refused: messages?.refused ?? msg('select.secretRefused', 'API keys cannot be searched here.'),
    clearLabel: messages?.clearLabel ?? msg('select.clear', 'Clear selection'),
  };
}

function PickerStatusBody<TItem>({
  picker,
  messages,
}: {
  picker: UseAsyncResourcePickerResult<TItem>;
  messages: ResolvedMessages;
}) {
  return (
    <>
      {picker.emptyState === 'refused' ? (
        <p role="alert" className="px-3 py-6 text-center text-sm text-destructive">
          {messages.refused}
        </p>
      ) : null}
      {picker.emptyState === 'none-exist' ? (
        <p className="px-3 py-6 text-center text-sm text-muted-foreground">{messages.noneExist}</p>
      ) : null}
      {picker.emptyState === 'no-match' ? (
        <p role="status" className="px-3 py-6 text-center text-sm text-muted-foreground">
          {messages.noMatch}
        </p>
      ) : null}
      {(picker.isFetching || picker.searching) && !picker.refused ? (
        <p role="status" className="flex items-center justify-center gap-2 p-3 text-sm text-muted-foreground">
          <Loader2 className="size-3.5 animate-spin" aria-hidden />
          {messages.loading}
        </p>
      ) : null}
      {!picker.searching && picker.isError ? (
        <div role="alert" className="space-y-2 p-3 text-center text-sm text-muted-foreground">
          <p>{messages.error}</p>
          <Button
            type="button"
            variant="ghost"
            size="sm"
            onKeyDown={(event) => {
              if (event.key === 'Enter') event.stopPropagation();
            }}
            onClick={picker.retry}
          >
            {messages.retry}
          </Button>
        </div>
      ) : null}
      {!picker.isError && !picker.searching && picker.hasNextPage && !picker.isFetching ? (
        <Button
          type="button"
          variant="ghost"
          size="sm"
          className="w-full"
          onKeyDown={(event) => {
            if (event.key === 'Enter') event.stopPropagation();
          }}
          onClick={picker.loadMore}
        >
          {messages.loadMore}
        </Button>
      ) : null}
    </>
  );
}

function PickerOptionsList<TItem>({
  picker,
  getId,
  getLabel,
  selectedIds,
  allOption,
  renderOption,
  isOptionDisabled,
  messages,
  onChoose,
}: {
  picker: UseAsyncResourcePickerResult<TItem>;
  getId: (item: TItem) => string;
  getLabel: (item: TItem) => string;
  selectedIds: readonly string[];
  allOption?: { value: string; label: string };
  renderOption?: (item: TItem, selected: boolean) => ReactNode;
  isOptionDisabled?: (item: TItem) => boolean;
  messages: ResolvedMessages;
  onChoose: (id: string) => void;
}) {
  const showAllOption = Boolean(allOption) && !picker.refused && !picker.search.trim();
  return (
    <CommandList
      key={picker.listKey}
      className="min-h-0 max-h-72 p-1"
      onScroll={(event) => {
        const list = event.currentTarget;
        if (list.scrollHeight - list.scrollTop - list.clientHeight < 48) picker.loadMore();
      }}
    >
      {showAllOption && allOption ? (
        <CommandItem value={allOption.value} aria-label={allOption.label} onSelect={() => onChoose(allOption.value)}>
          <span className="min-w-0 flex-1 truncate">{allOption.label}</span>
          {selectedIds.length === 0 ? <Check className="size-4 shrink-0" aria-hidden /> : null}
        </CommandItem>
      ) : null}
      {picker.items.map((item) => {
        const itemId = getId(item);
        const itemLabel = getLabel(item);
        const selected = selectedIds.includes(itemId);
        return (
          <CommandItem
            key={itemId}
            value={itemId}
            aria-label={itemLabel}
            disabled={isOptionDisabled?.(item)}
            onSelect={() => onChoose(itemId)}
          >
            {renderOption ? (
              renderOption(item, selected)
            ) : (
              <>
                <span className="min-w-0 flex-1 truncate">{itemLabel}</span>
                {selected ? <Check className="size-4 shrink-0" aria-hidden /> : null}
              </>
            )}
          </CommandItem>
        );
      })}
      <PickerStatusBody picker={picker} messages={messages} />
    </CommandList>
  );
}

export function AsyncResourceSelect<TItem>({
  id,
  ariaLabel,
  mode = 'single',
  picker,
  getId,
  getLabel,
  selectedIds,
  onSelect,
  onClear,
  clearable = false,
  disabled = false,
  required = false,
  placeholder,
  open,
  onOpenChange,
  triggerClassName,
  contentClassName,
  allOption,
  renderTrigger,
  renderOption,
  isOptionDisabled,
  messages,
  footer,
}: AsyncResourceSelectProps<TItem>) {
  const { msg } = useI18n();
  const [internalOpen, setInternalOpen] = useState(false);
  const isOpen = open ?? internalOpen;
  const changeOpen = (next: boolean) => {
    setInternalOpen(next);
    if (!next) picker.reset();
    onOpenChange?.(next);
  };

  const resolvedMessages = resolveMessages(messages, msg);
  const selectedItems = selectedIds
    .map((selectedId) => picker.resolvedSelectedMap.get(selectedId))
    .filter((item): item is TItem => item !== undefined);
  const hasSelection = selectedIds.length > 0;
  const showClear = clearable && hasSelection && Boolean(onClear) && !disabled;
  const triggerText = defaultTriggerLabel(selectedIds, picker.resolvedSelectedMap, getLabel, placeholder);

  const handleChoose = (itemId: string) => {
    onSelect(itemId);
    if (mode === 'single') changeOpen(false);
  };

  return (
    <div className="relative min-w-0">
      <Popover open={isOpen} onOpenChange={changeOpen}>
        <PopoverTrigger
          id={id}
          render={
            <Button
              type="button"
              variant="outline"
              role="combobox"
              aria-expanded={isOpen}
              aria-label={ariaLabel}
              aria-required={required || undefined}
              disabled={disabled}
              onKeyDown={(event) => {
                if (event.key === 'ArrowDown' && !isOpen && !disabled) {
                  event.preventDefault();
                  changeOpen(true);
                }
              }}
              className={cn(
                'h-10 w-full justify-between gap-2 font-normal',
                showClear && 'pr-9',
                !hasSelection && 'text-muted-foreground',
                triggerClassName,
              )}
            />
          }
        >
          {renderTrigger ? (
            renderTrigger({ open: isOpen, placeholder, selectedItems })
          ) : (
            <>
              <span className="min-w-0 flex-1 truncate text-left">{triggerText}</span>
              {showClear ? null : <ChevronsUpDown className="size-4 shrink-0 text-muted-foreground" aria-hidden />}
            </>
          )}
        </PopoverTrigger>
        <PopoverContent
          role="presentation"
          finalFocus={(closeType) => closeType === 'keyboard'}
          align="start"
          className={cn(
            'w-(--anchor-width) min-w-48 max-h-(--available-height) gap-0 overflow-hidden p-0',
            contentClassName,
          )}
        >
          <Command
            label={resolvedMessages.searchPlaceholder}
            defaultValue={selectedIds[0] ?? allOption?.value}
            shouldFilter={false}
            className="min-h-0"
          >
            <CommandInput
              autoFocus
              placeholder={resolvedMessages.searchPlaceholder}
              value={picker.search}
              onValueChange={picker.setSearch}
            />
            <PickerOptionsList
              picker={picker}
              getId={getId}
              getLabel={getLabel}
              selectedIds={selectedIds}
              allOption={allOption}
              renderOption={renderOption}
              isOptionDisabled={isOptionDisabled}
              messages={resolvedMessages}
              onChoose={handleChoose}
            />
          </Command>
          {footer}
        </PopoverContent>
      </Popover>
      {showClear ? (
        <Button
          type="button"
          variant="ghost"
          size="icon-xs"
          aria-label={resolvedMessages.clearLabel}
          className="absolute top-1/2 right-2 size-6 -translate-y-1/2 text-muted-foreground hover:bg-transparent hover:text-foreground"
          onClick={onClear}
        >
          <X className="size-3.5" aria-hidden />
        </Button>
      ) : null}
    </div>
  );
}
