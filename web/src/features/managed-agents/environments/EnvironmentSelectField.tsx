import { Check, ChevronsUpDown } from 'lucide-react';
import { useId, useState } from 'react';
import { useI18n } from '../../../shared/i18n';
import { Button } from '../../../shared/ui/button';
import { Command, CommandEmpty, CommandInput, CommandItem, CommandList } from '../../../shared/ui/command';
import { Popover, PopoverContent, PopoverTrigger } from '../../../shared/ui/popover';
import { DeploymentFieldHeader } from '../components/common';
import type { EntityOption } from '../types';

function matchesEnvironmentOption(option: EntityOption, search: string) {
  const query = search.trim();
  if (!query) return true;
  return option.id === query || option.label.toLowerCase().includes(query.toLowerCase());
}

export function EnvironmentSelectField({
  label,
  value,
  placeholder,
  options,
  onChange,
  manageHref,
  manageLabel,
}: {
  label: string;
  value: string;
  placeholder: string;
  options: EntityOption[];
  onChange: (value: string) => void;
  manageHref?: string;
  manageLabel?: string;
}) {
  const { msg } = useI18n();
  const id = `environment-select-${useId()}`;
  const [open, setOpen] = useState(false);
  const [search, setSearch] = useState('');
  const searchLabel = msg('managedAgents.environments.searchPlaceholder', 'Search by name or exact ID');
  const selected = options.find((option) => option.id === value);
  const filteredOptions = options.filter((option) => matchesEnvironmentOption(option, search));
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
          <span
            className={`flex min-w-0 flex-1 items-center gap-2 text-left ${
              value ? 'text-foreground' : 'text-muted-foreground'
            }`}
          >
            {selected?.icon}
            <span className="truncate">{selected?.label ?? placeholder}</span>
          </span>
          <ChevronsUpDown className="size-4 shrink-0 text-muted-foreground" aria-hidden />
        </PopoverTrigger>
        <PopoverContent
          align="start"
          className="w-(--anchor-width) min-w-48 max-h-(--available-height) gap-0 overflow-hidden p-0"
        >
          <Command label={searchLabel} defaultValue={value || undefined} shouldFilter={false} className="min-h-0">
            <CommandInput autoFocus placeholder={searchLabel} value={search} onValueChange={setSearch} />
            <CommandList className="min-h-0 max-h-72 p-1">
              <CommandEmpty>{msg('select.empty', 'No matching options.')}</CommandEmpty>
              {filteredOptions.map((option) => (
                <CommandItem
                  key={option.id}
                  value={option.id}
                  keywords={[option.label]}
                  onSelect={() => {
                    onChange(option.id);
                    changeOpen(false);
                  }}
                >
                  <span className="flex min-w-0 flex-1 items-center gap-2">
                    {option.icon}
                    <span className="truncate">{option.label}</span>
                  </span>
                  {option.id === value ? <Check className="size-4 shrink-0" aria-hidden /> : null}
                </CommandItem>
              ))}
            </CommandList>
          </Command>
        </PopoverContent>
      </Popover>
    </div>
  );
}
