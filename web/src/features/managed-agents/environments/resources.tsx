import { useId, useState } from 'react';
import { Check, ChevronDown, X } from 'lucide-react';
import { useI18n } from '../../../shared/i18n';
import { cn } from '../../../shared/lib/utils';
import { Button } from '../../../shared/ui/button';
import { FieldError } from '../../../shared/ui/field';
import { Input } from '../../../shared/ui/input';
import { Popover, PopoverContent, PopoverTrigger } from '../../../shared/ui/popover';
import type { EnvironmentResourceValues, I18nMsg } from '../types';
import { useEnvironmentOptions, type EnvironmentResourceOptions } from './data';
import { EnvironmentSection, type EnvironmentFieldsProps } from './fields';

type ResourceKey = keyof EnvironmentResourceValues;

const resourceOrder: ResourceKey[] = ['cpu', 'memory', 'disk'];

const resourcePresetCandidates: Record<ResourceKey, number[]> = {
  cpu: [1000, 2000, 4000, 6000, 8000, 16000],
  memory: [1024, 2048, 4096, 8192, 16384, 32768],
  disk: [10, 20, 40, 60, 80, 100],
};

const decimalPattern = /^[0-9]+(\.[0-9]{1,2})?$/;
const incompleteDecimalPattern = /^[0-9]+\.$/;
const positiveIntPattern = /^[1-9][0-9]*$/;

function trimDecimal(value: number) {
  return Number(value.toFixed(2)).toString();
}

export function formatResourceAmount(id: ResourceKey, raw: number | string, msg: I18nMsg) {
  const num = typeof raw === 'number' ? raw : Number(raw.trim());
  if (!Number.isFinite(num) || num <= 0) return String(raw);
  if (id === 'cpu') {
    return msg('environmentTemplate.resources.cpuCores', '{value} vCPU', { value: trimDecimal(num / 1000) });
  }
  if (id === 'memory') {
    if (num >= 1024 && num % 256 === 0) {
      return `${trimDecimal(num / 1024)} ${msg('environmentTemplate.resources.diskUnit', 'GiB')}`;
    }
    return `${num} ${msg('environmentTemplate.resources.memoryUnit', 'MiB')}`;
  }
  return `${num} ${msg('environmentTemplate.resources.diskUnit', 'GiB')}`;
}

function resourceTitle(id: ResourceKey, msg: I18nMsg) {
  if (id === 'cpu') return msg('environmentTemplate.resources.cpu', 'CPU');
  if (id === 'memory') return msg('environmentTemplate.resources.memory', 'Memory');
  return msg('environmentTemplate.resources.disk', 'Disk');
}

function resourceInputUnit(id: ResourceKey, msg: I18nMsg) {
  if (id === 'cpu') return msg('environmentTemplate.resources.cpuCoreUnit', 'vCPU');
  return msg('environmentTemplate.resources.diskUnit', 'GiB');
}

function rawToInputDisplay(id: ResourceKey, raw: string) {
  const num = Number(raw.trim());
  if (!Number.isFinite(num) || num <= 0) return '';
  if (id === 'cpu') return trimDecimal(num / 1000);
  if (id === 'memory') return trimDecimal(num / 1024);
  return String(Math.round(num));
}

function parseInputToRaw(id: ResourceKey, text: string): number | null {
  const trimmed = text.trim();
  if (!trimmed) return null;
  if (id === 'disk') {
    return positiveIntPattern.test(trimmed) ? Number(trimmed) : null;
  }
  if (!decimalPattern.test(trimmed)) return null;
  const value = Number(trimmed);
  if (!Number.isFinite(value) || value <= 0) return null;
  const converted = id === 'cpu' ? Math.round(value * 1000) : Math.round(value * 1024);
  const minimum = id === 'cpu' ? 100 : 256;
  return converted >= minimum ? converted : null;
}

function buildResourcePresets(id: ResourceKey, limit: number | undefined): number[] {
  const candidates = resourcePresetCandidates[id];
  if (limit === undefined) return candidates.slice(0, 4);
  if (limit <= 0) return [];
  const filtered = candidates.filter((value) => value <= limit);
  if (!filtered.includes(limit) && filtered.length < 4) filtered.push(limit);
  return filtered.slice(0, 4);
}

function defaultSummaryText(resources: EnvironmentResourceOptions | undefined, msg: I18nMsg) {
  const defaults = resources?.defaults;
  if (!defaults) return '';
  const parts = resourceOrder
    .filter((id) => (defaults[id] ?? 0) > 0)
    .map((id) => formatResourceAmount(id, defaults[id]!, msg));
  return parts.length
    ? msg('environmentTemplate.resources.defaultSummary', 'Default: {spec}.', { spec: parts.join(' / ') })
    : '';
}

function resourceDisplayText(id: ResourceKey, trimmed: string, defaultAmount: number | undefined, msg: I18nMsg) {
  if (trimmed) return formatResourceAmount(id, trimmed, msg);
  return defaultAmount
    ? formatResourceAmount(id, defaultAmount, msg)
    : msg('environmentTemplate.resources.default', 'Default size');
}

export function EnvironmentResources({
  values,
  onChange,
  errors,
  readOnly,
  workspaceId,
}: EnvironmentFieldsProps & { workspaceId: string }) {
  const { msg } = useI18n();
  const idPrefix = useId();
  const options = useEnvironmentOptions(workspaceId).data;
  const resourceOptions = options?.resources;
  const prebuildsDisabled = options ? !options.prebuilds_enabled : false;
  const customizedCount = resourceOrder.filter((id) => Boolean(values.resources[id].trim())).length;
  if (prebuildsDisabled && customizedCount === 0) return null;
  const description =
    defaultSummaryText(resourceOptions, msg) ||
    msg('environmentTemplate.resources.description', 'Optional. Leave empty to use the default size.');
  const setResource = (id: ResourceKey, next: string) =>
    onChange({ ...values, resources: { ...values.resources, [id]: next } });
  const resetAll = () => onChange({ ...values, resources: { cpu: '', memory: '', disk: '' } });
  const limitEntries = resourceOptions?.limits
    ? resourceOrder.filter((id) => (resourceOptions.limits?.[id] ?? 0) > 0)
    : [];
  const resourceErrors = resourceOrder
    .map((id) => ({ id, message: errors.resources?.[id] }))
    .filter((item): item is { id: ResourceKey; message: string } => Boolean(item.message));
  return (
    <EnvironmentSection title={msg('environmentTemplate.resources.title', 'Resources')} description={description}>
      <div className="space-y-2.5">
        <div className="flex flex-wrap items-center gap-1.5">
          {resourceOrder.map((id) => (
            <ResourcePill
              key={id}
              id={id}
              inputId={`${idPrefix}-${id}`}
              value={values.resources[id]}
              invalid={Boolean(errors.resources?.[id])}
              defaultAmount={resourceOptions?.defaults?.[id]}
              limit={resourceOptions?.limits ? (resourceOptions.limits[id] ?? 0) : undefined}
              disabledByPolicy={prebuildsDisabled}
              readOnly={readOnly}
              onChange={(next) => setResource(id, next)}
            />
          ))}
          {customizedCount > 0 && !readOnly ? (
            <Button
              type="button"
              variant="ghost"
              size="xs"
              className="h-7 px-2 font-normal text-muted-foreground hover:text-foreground"
              onClick={resetAll}
            >
              {msg('environmentRuntimes.resetAll', 'Reset all')}
            </Button>
          ) : null}
        </div>
        {limitEntries.length ? (
          <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-xs text-muted-foreground">
            <span>{msg('environmentTemplate.resources.limitsLabel', 'Max limits')}</span>
            {limitEntries.map((id) => (
              <span key={id} className="inline-flex items-center gap-1">
                <span>{resourceTitle(id, msg)}</span>
                <span className="font-mono tabular-nums">
                  {formatResourceAmount(id, resourceOptions!.limits![id]!, msg)}
                </span>
              </span>
            ))}
          </div>
        ) : null}
        {resourceErrors.length ? (
          <div className="space-y-1">
            {resourceErrors.map(({ id, message }) => (
              <FieldError key={id}>
                {resourceTitle(id, msg)}: {message}
              </FieldError>
            ))}
          </div>
        ) : null}
      </div>
    </EnvironmentSection>
  );
}

function ResourcePill({
  id,
  inputId,
  value,
  invalid,
  defaultAmount,
  limit,
  disabledByPolicy,
  readOnly,
  onChange,
}: {
  id: ResourceKey;
  inputId: string;
  value: string;
  invalid: boolean;
  defaultAmount?: number;
  limit?: number;
  disabledByPolicy: boolean;
  readOnly?: boolean;
  onChange: (next: string) => void;
}) {
  const { msg } = useI18n();
  const [open, setOpen] = useState(false);
  const label = resourceTitle(id, msg);
  const trimmed = value.trim();
  const isOverridden = Boolean(trimmed);
  const customizable = !disabledByPolicy && (limit === undefined || limit > 0);
  const displayValue = resourceDisplayText(id, trimmed, defaultAmount, msg);
  if (readOnly || (!customizable && !isOverridden)) {
    return (
      <span
        className={cn(
          'inline-flex h-7 items-center gap-1.5 rounded-md border-[0.5px] px-2 text-xs',
          isOverridden
            ? 'border-foreground/25 bg-muted/40 text-foreground'
            : 'border-border/60 bg-muted/25 text-muted-foreground',
        )}
      >
        {isOverridden ? <span className="size-1.5 shrink-0 rounded-full bg-[var(--blue-9)]" aria-hidden /> : null}
        <span className={isOverridden ? 'font-medium' : undefined}>{label}</span>
        <span className={cn('font-mono tabular-nums', isOverridden ? 'font-medium' : '')}>{displayValue}</span>
      </span>
    );
  }
  const pick = (next: string) => {
    onChange(next);
    setOpen(false);
  };
  const popover = open ? (
    <ResourcePopoverContent
      id={id}
      label={label}
      value={trimmed}
      defaultAmount={defaultAmount}
      limit={limit}
      customizable={customizable}
      onPick={pick}
    />
  ) : null;
  if (isOverridden) {
    return (
      <div
        className={cn(
          'inline-flex h-7 items-center overflow-hidden rounded-md border-[0.5px] bg-muted/50 text-xs',
          invalid ? 'border-destructive' : 'border-foreground/30',
        )}
      >
        <Popover open={open} onOpenChange={setOpen}>
          <PopoverTrigger
            render={
              <button
                id={inputId}
                type="button"
                role="combobox"
                aria-expanded={open}
                aria-label={label}
                aria-invalid={invalid || undefined}
                className="inline-flex h-full items-center gap-1.5 px-2 text-left transition-colors hover:bg-muted focus-visible:outline-solid focus-visible:outline-[0.5px] focus-visible:outline-foreground"
              />
            }
          >
            <span className="size-1.5 shrink-0 rounded-full bg-[var(--blue-9)]" aria-hidden />
            <span className="font-medium text-foreground">{label}</span>
            <span className="font-mono font-medium tabular-nums text-foreground">{displayValue}</span>
          </PopoverTrigger>
          {popover}
        </Popover>
        <button
          type="button"
          aria-label={msg('environmentTemplate.resources.resetItem', 'Reset {name} to default', { name: label })}
          onClick={() => onChange('')}
          className="inline-flex h-full items-center border-l-[0.5px] border-border/70 px-1.5 text-muted-foreground transition-colors hover:bg-muted hover:text-foreground focus-visible:outline-solid focus-visible:outline-[0.5px] focus-visible:outline-foreground"
        >
          <X className="size-3" strokeWidth={1.5} />
        </button>
      </div>
    );
  }
  return (
    <Popover open={open} onOpenChange={setOpen}>
      <PopoverTrigger
        render={
          <button
            id={inputId}
            type="button"
            role="combobox"
            aria-expanded={open}
            aria-label={label}
            aria-invalid={invalid || undefined}
            className={cn(
              'inline-flex h-7 items-center gap-1.5 rounded-md border-[0.5px] bg-background px-2 text-xs transition-colors hover:bg-accent/60 focus-visible:outline-solid focus-visible:outline-[0.5px] focus-visible:outline-foreground',
              invalid ? 'border-destructive' : 'border-border',
            )}
          />
        }
      >
        <span className="text-foreground">{label}</span>
        <span className="font-mono tabular-nums text-muted-foreground">{displayValue}</span>
        <ChevronDown className="size-3 shrink-0 text-muted-foreground" strokeWidth={1.5} aria-hidden />
      </PopoverTrigger>
      {popover}
    </Popover>
  );
}

function ResourcePopoverContent({
  id,
  label,
  value,
  defaultAmount,
  limit,
  customizable,
  onPick,
}: {
  id: ResourceKey;
  label: string;
  value: string;
  defaultAmount?: number;
  limit?: number;
  customizable: boolean;
  onPick: (next: string) => void;
}) {
  const { msg } = useI18n();
  const presets = customizable ? buildResourcePresets(id, limit) : [];
  const selectedNum = value ? Number(value) : 0;
  const customInitial = value && !presets.includes(selectedNum) ? rawToInputDisplay(id, value) : '';
  return (
    <PopoverContent className="w-64 gap-0 p-2" align="start">
      <div role="listbox" aria-label={label} className="space-y-2">
        <button
          type="button"
          role="option"
          aria-selected={!value}
          onClick={() => onPick('')}
          className={cn(
            'flex w-full items-center justify-between gap-2 rounded-md px-2 py-1.5 text-sm transition-colors hover:bg-accent focus-visible:outline-solid focus-visible:outline-[0.5px] focus-visible:outline-foreground',
            !value ? 'bg-accent/70 font-medium text-foreground' : 'text-foreground',
          )}
        >
          <span className="flex min-w-0 items-center gap-2">
            <span>{msg('environmentTemplate.resources.defaultOption', 'Default')}</span>
            {defaultAmount ? (
              <span className="truncate font-mono text-xs text-muted-foreground">
                {formatResourceAmount(id, defaultAmount, msg)}
              </span>
            ) : null}
          </span>
          {!value ? <Check className="size-3.5 shrink-0" strokeWidth={1.75} aria-hidden /> : null}
        </button>
        {presets.length ? (
          <div className="space-y-1.5 border-t-[0.5px] border-border pt-2">
            <div className="flex items-center justify-between px-1 text-xs text-muted-foreground">
              <span>{msg('environmentTemplate.resources.presets', 'Presets')}</span>
              {limit && limit > 0 ? (
                <span className="font-mono">
                  {msg('environmentTemplate.resources.limitHint', 'Up to {value}', {
                    value: formatResourceAmount(id, limit, msg),
                  })}
                </span>
              ) : null}
            </div>
            <div className={cn('grid gap-1.5', presets.length === 3 ? 'grid-cols-3' : 'grid-cols-2')}>
              {presets.map((amount) => {
                const active = selectedNum === amount;
                return (
                  <button
                    key={amount}
                    type="button"
                    role="option"
                    aria-selected={active}
                    onClick={() => onPick(String(amount))}
                    className={cn(
                      'inline-flex h-7 items-center justify-center rounded-md border-[0.5px] px-2 font-mono text-xs tabular-nums transition-colors focus-visible:outline-solid focus-visible:outline-[0.5px] focus-visible:outline-foreground',
                      active
                        ? 'border-foreground/40 bg-accent font-medium text-foreground'
                        : 'border-border bg-background text-foreground hover:bg-accent/60',
                    )}
                  >
                    {formatResourceAmount(id, amount, msg)}
                  </button>
                );
              })}
            </div>
          </div>
        ) : null}
      </div>
      {customizable ? (
        <ResourceCustomInput id={id} label={label} limit={limit} initialValue={customInitial} onApply={onPick} />
      ) : null}
    </PopoverContent>
  );
}

function ResourceCustomInput({
  id,
  label,
  limit,
  initialValue,
  onApply,
}: {
  id: ResourceKey;
  label: string;
  limit?: number;
  initialValue: string;
  onApply: (next: string) => void;
}) {
  const { msg } = useI18n();
  const [draft, setDraft] = useState(initialValue);
  const [submitted, setSubmitted] = useState(false);
  const unit = resourceInputUnit(id, msg);
  const parsed = parseInputToRaw(id, draft);
  const overLimit = Boolean(parsed !== null && limit && limit > 0 && parsed > limit);
  const valid = parsed !== null && !overLimit;
  const hasInput = Boolean(draft.trim());
  const typingDecimal = id !== 'disk' && incompleteDecimalPattern.test(draft.trim());
  const showError = hasInput && !valid && (submitted || overLimit || !typingDecimal);
  const apply = () => {
    setSubmitted(true);
    if (valid && parsed !== null) onApply(String(parsed));
  };
  return (
    <div className="mt-2 space-y-1.5 border-t-[0.5px] border-border pt-2">
      <div className="px-1 text-xs text-muted-foreground">
        {msg('environmentTemplate.resources.customInputTitle', 'Custom ({unit})', { unit })}
      </div>
      <div className="flex items-center gap-1.5">
        <Input
          value={draft}
          inputMode={id === 'disk' ? 'numeric' : 'decimal'}
          onChange={(event) => {
            setDraft(event.target.value);
            setSubmitted(false);
          }}
          onKeyDown={(event) => {
            if (event.key === 'Enter' && !event.nativeEvent.isComposing) {
              event.preventDefault();
              apply();
            }
          }}
          aria-label={msg('environmentTemplate.resources.customInputLabel', 'Custom {name} ({unit})', {
            name: label,
            unit,
          })}
          aria-invalid={showError || undefined}
          placeholder={id === 'disk' ? '20' : '4'}
          autoComplete="off"
          autoCorrect="off"
          autoCapitalize="none"
          spellCheck={false}
          className="h-8 flex-1 font-mono text-xs"
        />
        <Button
          type="button"
          size="sm"
          variant="outline"
          className="h-8 shrink-0 px-2.5"
          disabled={!valid}
          onClick={apply}
        >
          {msg('environmentRuntimes.applyVersion', 'Apply')}
        </Button>
      </div>
      {showError ? (
        <p role="alert" className="px-1 text-xs text-destructive">
          {overLimit && limit
            ? msg('environmentTemplate.resources.exceedsLimit', 'Must not exceed {limit}.', {
                limit: formatResourceAmount(id, limit, msg),
              })
            : id === 'disk'
              ? msg('environmentTemplate.validation.resource', 'Enter a positive whole number.')
              : msg('environmentTemplate.resources.invalidAmount', 'Enter a valid positive number.')}
        </p>
      ) : null}
    </div>
  );
}
