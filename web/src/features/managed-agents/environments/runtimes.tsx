import { useId, useState } from 'react';
import { Check, ChevronDown, X } from 'lucide-react';
import { useI18n } from '../../../shared/i18n';
import { cn } from '../../../shared/lib/utils';
import { Button } from '../../../shared/ui/button';
import { Input } from '../../../shared/ui/input';
import { Popover, PopoverContent, PopoverTrigger } from '../../../shared/ui/popover';
import { useEnvironmentOptions, type EnvironmentRuntimeLanguage } from './data';
import { EnvironmentSection, type EnvironmentFieldsProps } from './fields';

const CUSTOM_RUNTIME_VERSION_PATTERN = /^[0-9]+(\.[0-9]+){0,2}$/;
const INCOMPLETE_VERSION_PATTERN = /^[0-9]+(\.[0-9]+)?\.$/;
const MAX_RUNTIME_VERSION_LENGTH = 24;

const runtimeFallbackLabels: Record<string, string> = {
  java: 'Java',
  python: 'Python',
  node: 'Node.js',
  go: 'Go',
  rust: 'Rust',
  bun: 'Bun',
  ruby: 'Ruby',
  php: 'PHP',
  gcc: 'GCC',
  maven: 'Maven',
  gradle: 'Gradle',
  pnpm: 'pnpm',
};

const runtimeCustomExamples: Record<string, string> = {
  python: '3.11.9',
  node: '20.18.1',
  go: '1.23.4',
  rust: '1.85.0',
  bun: '1.2.4',
  maven: '3.8.6',
  gradle: '8.10.2',
  pnpm: '9.15.0',
};

export function runtimeDisplayName(language: Pick<EnvironmentRuntimeLanguage, 'name' | 'label'>) {
  return language.label || runtimeFallbackLabels[language.name] || language.name;
}

function normalizeCustomVersion(raw: string) {
  return raw.trim().replace(/^v/i, '');
}

function isValidCustomVersion(version: string) {
  return version.length <= MAX_RUNTIME_VERSION_LENGTH && CUSTOM_RUNTIME_VERSION_PATTERN.test(version);
}

function withRuntime(runtimes: Record<string, string>, language: string, version: string | null) {
  const next = { ...runtimes };
  if (!version) delete next[language];
  else next[language] = version;
  return next;
}

function runtimePresetList(
  language: EnvironmentRuntimeLanguage,
  enabled: boolean,
  kept: Array<string | undefined>,
): string[] {
  const presets = enabled
    ? language.versions.map((version) => version.name)
    : language.versions.map((version) => version.name).filter((name) => kept.includes(name));
  if (!enabled) {
    for (const entry of kept) {
      if (entry && !presets.includes(entry)) presets.push(entry);
    }
  }
  return presets;
}

export function EnvironmentRuntimes({
  values,
  onChange,
  readOnly,
  workspaceId,
  saved,
}: EnvironmentFieldsProps & { workspaceId: string; saved: Record<string, string> }) {
  const { msg } = useI18n();
  const idPrefix = useId();
  const options = useEnvironmentOptions(workspaceId).data;
  const catalog = options?.runtimes ?? [];
  const enabled = options?.prebuilds_enabled === true;
  const configured = Object.keys(saved).length > 0 || Object.keys(values.runtimes).length > 0;
  if (!catalog.length || (!enabled && !configured)) return null;
  const switchable = catalog.filter(
    (item) => item.versions.length > 0 || Boolean(values.runtimes[item.name]) || Boolean(saved[item.name]),
  );
  const fixed = catalog.filter((item) => !switchable.includes(item));
  const overrideCount = Object.keys(values.runtimes).length;
  const setVersion = (name: string, version: string | null) =>
    onChange({ ...values, runtimes: withRuntime(values.runtimes, name, version) });
  return (
    <EnvironmentSection
      title={msg('environmentRuntimes.title', 'Runtimes')}
      description={msg('environmentRuntimes.description', 'Override language or build tool versions.')}
    >
      <div className="space-y-2.5">
        <div className="flex flex-wrap items-center gap-1.5">
          {switchable.map((language) => (
            <RuntimePill
              key={language.name}
              id={`${idPrefix}-${language.name}`}
              language={language}
              selectedVersion={values.runtimes[language.name]}
              savedValue={saved[language.name]}
              enabled={enabled}
              readOnly={readOnly}
              onSelect={(version) => setVersion(language.name, version)}
            />
          ))}
          {overrideCount > 0 && !readOnly ? (
            <Button
              type="button"
              variant="ghost"
              size="xs"
              className="h-7 px-2 font-normal text-muted-foreground hover:text-foreground"
              onClick={() => onChange({ ...values, runtimes: {} })}
            >
              {msg('environmentRuntimes.resetAll', 'Reset all')}
            </Button>
          ) : null}
        </div>
        {fixed.length ? (
          <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-xs text-muted-foreground">
            <span>{msg('environmentRuntimes.fixedBuiltIn', 'Fixed in image')}</span>
            {fixed.map((item) => (
              <span key={item.name} className="inline-flex items-center gap-1">
                <span>{runtimeDisplayName(item)}</span>
                {item.default_version ? <span className="font-mono tabular-nums">{item.default_version}</span> : null}
              </span>
            ))}
          </div>
        ) : null}
      </div>
    </EnvironmentSection>
  );
}

function RuntimePill({
  id,
  language,
  selectedVersion,
  savedValue,
  enabled,
  readOnly,
  onSelect,
}: {
  id: string;
  language: EnvironmentRuntimeLanguage;
  selectedVersion?: string;
  savedValue?: string;
  enabled: boolean;
  readOnly?: boolean;
  onSelect: (version: string | null) => void;
}) {
  const { msg } = useI18n();
  const [open, setOpen] = useState(false);
  const name = runtimeDisplayName(language);
  const isOverridden = Boolean(selectedVersion);
  const canEdit = !readOnly && language.versions.length > 0 && (enabled || isOverridden || Boolean(savedValue));
  const versionText = selectedVersion || language.default_version || msg('environmentRuntimes.default', 'Default');
  if (!canEdit) {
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
        <span className={isOverridden ? 'font-medium' : undefined}>{name}</span>
        <span className={cn('font-mono tabular-nums', isOverridden ? 'font-medium' : '')}>{versionText}</span>
      </span>
    );
  }
  const pick = (version: string | null) => {
    onSelect(version);
    setOpen(false);
  };
  if (isOverridden) {
    return (
      <div className="inline-flex h-7 items-center overflow-hidden rounded-md border-[0.5px] border-foreground/30 bg-muted/50 text-xs">
        <Popover open={open} onOpenChange={setOpen}>
          <PopoverTrigger
            render={
              <button
                id={id}
                type="button"
                role="combobox"
                aria-expanded={open}
                aria-label={name}
                className="inline-flex h-full items-center gap-1.5 px-2 text-left transition-colors hover:bg-muted focus-visible:outline-solid focus-visible:outline-[0.5px] focus-visible:outline-foreground"
              />
            }
          >
            <span className="size-1.5 shrink-0 rounded-full bg-[var(--blue-9)]" aria-hidden />
            <span className="font-medium text-foreground">{name}</span>
            <span className="font-mono font-medium tabular-nums text-foreground">{versionText}</span>
          </PopoverTrigger>
          {open ? (
            <RuntimeVersionPopover
              language={language}
              selectedVersion={selectedVersion}
              savedValue={savedValue}
              enabled={enabled}
              onSelect={pick}
            />
          ) : null}
        </Popover>
        <button
          type="button"
          aria-label={msg('environmentRuntimes.reset', 'Reset {name} to default', { name })}
          onClick={() => onSelect(null)}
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
            id={id}
            type="button"
            role="combobox"
            aria-expanded={open}
            aria-label={name}
            className="inline-flex h-7 items-center gap-1.5 rounded-md border-[0.5px] border-border bg-background px-2 text-xs transition-colors hover:bg-accent/60 focus-visible:outline-solid focus-visible:outline-[0.5px] focus-visible:outline-foreground"
          />
        }
      >
        <span className="text-foreground">{name}</span>
        <span className="font-mono tabular-nums text-muted-foreground">{versionText}</span>
        <ChevronDown className="size-3 shrink-0 text-muted-foreground" strokeWidth={1.5} aria-hidden />
      </PopoverTrigger>
      {open ? (
        <RuntimeVersionPopover
          language={language}
          selectedVersion={selectedVersion}
          savedValue={savedValue}
          enabled={enabled}
          onSelect={pick}
        />
      ) : null}
    </Popover>
  );
}

function RuntimeVersionPopover({
  language,
  selectedVersion,
  savedValue,
  enabled,
  onSelect,
}: {
  language: EnvironmentRuntimeLanguage;
  selectedVersion?: string;
  savedValue?: string;
  enabled: boolean;
  onSelect: (version: string | null) => void;
}) {
  const { msg } = useI18n();
  const name = runtimeDisplayName(language);
  const presets = runtimePresetList(language, enabled, [savedValue, selectedVersion]);
  const showCustom = Boolean(language.allow_custom_version && enabled);
  const customInitial = selectedVersion && !presets.includes(selectedVersion) ? selectedVersion : '';
  const presetGridClass = presets.length >= 4 ? 'grid-cols-4' : 'grid-cols-3';
  return (
    <PopoverContent className="w-64 gap-0 p-2" align="start">
      <div role="listbox" aria-label={name} className="space-y-2">
        <button
          type="button"
          role="option"
          aria-selected={!selectedVersion}
          onClick={() => onSelect(null)}
          className={cn(
            'flex w-full items-center justify-between gap-2 rounded-md px-2 py-1.5 text-sm transition-colors hover:bg-accent focus-visible:outline-solid focus-visible:outline-[0.5px] focus-visible:outline-foreground',
            !selectedVersion ? 'bg-accent/70 font-medium text-foreground' : 'text-foreground',
          )}
        >
          <span className="flex min-w-0 items-center gap-2">
            <span>{msg('environmentRuntimes.baseDefault', 'Default version')}</span>
            {language.default_version ? (
              <span className="truncate font-mono text-xs text-muted-foreground">{language.default_version}</span>
            ) : null}
          </span>
          {!selectedVersion ? <Check className="size-3.5 shrink-0" strokeWidth={1.75} aria-hidden /> : null}
        </button>
        {presets.length ? (
          <div className="space-y-1.5 border-t-[0.5px] border-border pt-2">
            <div className="px-1 text-xs text-muted-foreground">
              {msg('environmentRuntimes.presetVersions', 'Switch version')}
            </div>
            <div className={cn('grid gap-1.5', presetGridClass)}>
              {presets.map((version) => {
                const active = selectedVersion === version;
                return (
                  <button
                    key={version}
                    type="button"
                    role="option"
                    aria-selected={active}
                    onClick={() => onSelect(version)}
                    className={cn(
                      'inline-flex h-7 items-center justify-center rounded-md border-[0.5px] px-2 font-mono text-xs tabular-nums transition-colors focus-visible:outline-solid focus-visible:outline-[0.5px] focus-visible:outline-foreground',
                      active
                        ? 'border-foreground/40 bg-accent font-medium text-foreground'
                        : 'border-border bg-background text-foreground hover:bg-accent/60',
                    )}
                  >
                    {version}
                  </button>
                );
              })}
            </div>
          </div>
        ) : null}
      </div>
      {showCustom ? (
        <RuntimeCustomVersionField
          name={name}
          example={runtimeCustomExamples[language.name] || '1.2.3'}
          initialValue={customInitial}
          onApply={(version) => onSelect(version)}
        />
      ) : null}
    </PopoverContent>
  );
}

function RuntimeCustomVersionField({
  name,
  example,
  initialValue,
  onApply,
}: {
  name: string;
  example: string;
  initialValue: string;
  onApply: (version: string) => void;
}) {
  const { msg } = useI18n();
  const [draft, setDraft] = useState(initialValue);
  const [submitted, setSubmitted] = useState(false);
  const normalized = normalizeCustomVersion(draft);
  const valid = isValidCustomVersion(normalized);
  const hasInput = Boolean(draft.trim());
  const typingIncomplete = INCOMPLETE_VERSION_PATTERN.test(normalized);
  const showError = hasInput && !valid && (submitted || !typingIncomplete);
  const apply = () => {
    setSubmitted(true);
    if (valid) onApply(normalized);
  };
  return (
    <div className="mt-2 space-y-1.5 border-t-[0.5px] border-border pt-2">
      <div className="px-1 text-xs text-muted-foreground">
        {msg('environmentRuntimes.customVersion', 'Custom version')}
      </div>
      <div className="flex items-center gap-1.5">
        <Input
          value={draft}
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
          aria-label={msg('environmentRuntimes.customVersionInput', 'Custom {name} version', { name })}
          aria-invalid={showError || undefined}
          placeholder={msg('environmentRuntimes.customVersionPlaceholder', 'e.g. {example}', { example })}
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
          {msg('environmentRuntimes.invalidVersionHint', 'Enter a numeric version (e.g. {example}).', { example })}
        </p>
      ) : null}
    </div>
  );
}
