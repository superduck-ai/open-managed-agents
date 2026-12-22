import { Check, ChevronsUpDown, ExternalLink, Loader2, Plus } from 'lucide-react';
import { type ReactNode, useEffect, useMemo, useRef, useState } from 'react';
import { useI18n } from '../../../shared/i18n';
import { cn } from '../../../shared/lib/utils';
import { Button } from '../../../shared/ui/button';
import {
  Command,
  CommandEmpty,
  CommandGroup,
  CommandInput,
  CommandItem,
  CommandList,
} from '../../../shared/ui/command';
import { Popover, PopoverContent, PopoverTrigger } from '../../../shared/ui/popover';

export type CreateDialogPickerOption = {
  id: string;
  label: string;
  description?: string;
  disabled?: boolean;
  icon?: ReactNode;
  group?: string;
};

export type CreateDialogPickerListProps = {
  searchPlaceholder: string;
  emptyLabel: string;
  options: CreateDialogPickerOption[];
  selectedIds: string[];
  loading?: boolean;
  error?: boolean;
  onRetry?: () => void;
  onToggle: (id: string) => void;
  searchValue?: string;
  onSearchChange?: (value: string) => void;
};

export function CreateDialogPicker({
  label,
  placeholder,
  searchPlaceholder,
  emptyLabel,
  options,
  selectedIds,
  loading,
  error,
  onRetry,
  onToggle,
  searchValue,
  onSearchChange,
  createLabel,
  onCreate,
  closeOnSelect = false,
}: {
  label: string;
  placeholder: string;
  searchPlaceholder: string;
  emptyLabel: string;
  options: CreateDialogPickerOption[];
  selectedIds: string[];
  loading?: boolean;
  error?: boolean;
  onRetry?: () => void;
  onToggle: (id: string) => void;
  searchValue?: string;
  onSearchChange?: (value: string) => void;
  createLabel?: string;
  onCreate?: () => void;
  closeOnSelect?: boolean;
}) {
  const [open, setOpen] = useState(false);
  const changeOpen = (next: boolean) => {
    setOpen(next);
    if (!next) onSearchChange?.('');
  };
  return (
    <Popover open={open} onOpenChange={changeOpen}>
      <PopoverTrigger
        render={
          <Button
            type="button"
            variant="ghost"
            role="combobox"
            aria-expanded={open}
            aria-label={label}
            className="h-9 justify-start gap-2 px-2 text-sm font-normal text-foreground"
          />
        }
      >
        <Plus className="size-4" aria-hidden />
        {placeholder}
        <ChevronsUpDown className="ml-auto size-3.5 text-muted-foreground" aria-hidden />
      </PopoverTrigger>
      <PopoverContent align="start" className="w-[min(420px,calc(100vw-2rem))] gap-0 p-0">
        <CreateDialogPickerList
          searchPlaceholder={searchPlaceholder}
          emptyLabel={emptyLabel}
          options={options}
          selectedIds={selectedIds}
          loading={loading}
          error={error}
          onRetry={onRetry}
          onToggle={(id) => {
            onToggle(id);
            if (closeOnSelect) changeOpen(false);
          }}
          searchValue={searchValue}
          onSearchChange={onSearchChange}
        />
        {createLabel && onCreate ? (
          <div className="border-t-[0.5px] border-border p-1.5">
            <Button
              type="button"
              variant="ghost"
              size="sm"
              className="w-full justify-start"
              onClick={() => {
                onCreate();
                changeOpen(false);
              }}
            >
              <ExternalLink className="size-4" aria-hidden />
              {createLabel}
            </Button>
          </div>
        ) : null}
      </PopoverContent>
    </Popover>
  );
}

export function CreateDialogPickerList({
  searchPlaceholder,
  emptyLabel,
  options,
  selectedIds,
  loading,
  error,
  onRetry,
  onToggle,
  searchValue,
  onSearchChange,
}: CreateDialogPickerListProps) {
  const { msg } = useI18n();
  const [localSearch, setLocalSearch] = useState('');
  const listRef = useRef<HTMLDivElement>(null);
  const external = Boolean(onSearchChange);
  const query = searchValue ?? localSearch;
  useEffect(() => {
    if (listRef.current) listRef.current.scrollTop = 0;
  }, [query]);
  const visibleOptions = useMemo(
    () => (external ? options : filterPickerOptions(options, query)),
    [external, options, query],
  );
  const changeSearch = (next: string) => {
    if (onSearchChange) onSearchChange(next);
    else if (searchValue === undefined) setLocalSearch(next);
  };
  const selected = options.find((option) => selectedIds.includes(option.id) && !option.disabled);
  return (
    <Command
      defaultValue={selected ? `${selected.label} ${selected.id}` : undefined}
      label={searchPlaceholder}
      shouldFilter={false}
    >
      <CommandInput placeholder={searchPlaceholder} value={query} onValueChange={changeSearch} />
      <CommandList ref={listRef} className="max-h-72">
        {loading ? (
          <div className="flex items-center justify-center gap-2 py-8 text-sm text-muted-foreground">
            <Loader2 className="size-4 animate-spin" aria-hidden />
            {msg('common.loading', 'Loading...')}
          </div>
        ) : error ? (
          <div className="space-y-3 px-4 py-6 text-center text-sm text-muted-foreground">
            <p>{msg('managedAgents.agents.createDialog.optionsLoadFailed', 'Could not load options.')}</p>
            {onRetry ? (
              <Button type="button" variant="outline" size="sm" onClick={onRetry}>
                {msg('common.retry', 'Retry')}
              </Button>
            ) : null}
          </div>
        ) : (
          <>
            <CommandEmpty>{emptyLabel}</CommandEmpty>
            {groupPickerOptions(visibleOptions).map((group) => (
              <CommandGroup key={group.label || 'default'} heading={group.label || undefined}>
                {group.options.map((option) => {
                  const selected = selectedIds.includes(option.id);
                  return (
                    <CommandItem
                      key={option.id}
                      value={`${option.label} ${option.id}`}
                      disabled={option.disabled}
                      onSelect={() => onToggle(option.id)}
                    >
                      {option.icon ?? (
                        <span
                          className={cn(
                            'flex size-4 items-center justify-center rounded border-[0.5px] border-border',
                            selected && 'border-primary bg-primary text-primary-foreground',
                          )}
                        >
                          {selected ? <Check className="size-3" aria-hidden /> : null}
                        </span>
                      )}
                      <span className="min-w-0 flex-1">
                        <span className="block truncate">{option.label}</span>
                        {option.description ? (
                          <span className="block truncate text-xs text-muted-foreground">{option.description}</span>
                        ) : null}
                      </span>
                    </CommandItem>
                  );
                })}
              </CommandGroup>
            ))}
          </>
        )}
      </CommandList>
    </Command>
  );
}

function filterPickerOptions(options: CreateDialogPickerOption[], query: string) {
  const normalizedQuery = query.trim().toLowerCase();
  const tokens = normalizedQuery.split(/\s+/).filter(Boolean);
  if (!tokens.length) return options;
  return options
    .map((option, index) => ({ option, index, rank: pickerOptionRank(option, normalizedQuery, tokens) }))
    .filter((entry) => entry.rank < 4)
    .sort((first, second) => first.rank - second.rank || first.index - second.index)
    .map((entry) => entry.option);
}

function pickerOptionRank(option: CreateDialogPickerOption, normalizedQuery: string, tokens: string[]) {
  const label = option.label.toLowerCase();
  const id = option.id.toLowerCase();
  const haystack = `${label} ${id}`;
  if (!tokens.every((token) => haystack.includes(token))) return 4;
  if (label === normalizedQuery || id === normalizedQuery) return 0;
  if (label.startsWith(normalizedQuery) || id.startsWith(normalizedQuery)) return 1;
  if (label.includes(normalizedQuery) || id.includes(normalizedQuery)) return 2;
  return 3;
}

function groupPickerOptions(options: CreateDialogPickerOption[]) {
  const groups = new Map<string, CreateDialogPickerOption[]>();
  for (const option of options) {
    const group = option.group ?? '';
    const grouped = groups.get(group);
    if (grouped) grouped.push(option);
    else groups.set(group, [option]);
  }
  return [...groups.entries()].map(([label, groupedOptions]) => ({ label, options: groupedOptions }));
}
