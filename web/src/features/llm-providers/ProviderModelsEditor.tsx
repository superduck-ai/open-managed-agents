import { useState, type ReactNode } from 'react';
import type { ImageInput, InputModality } from './api';
import { ChevronRight, Download, Loader2, Plus, Search, Trash2 } from 'lucide-react';
import { cn } from '@/shared/lib/utils';
import { useI18n } from '../../shared/i18n';
import { Button } from '../../shared/ui/button';
import { Checkbox } from '../../shared/ui/checkbox';
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from '../../shared/ui/collapsible';
import { Field, FieldDescription, FieldLabel } from '../../shared/ui/field';
import { Input } from '../../shared/ui/input';
import { InputGroup, InputGroupAddon, InputGroupInput } from '../../shared/ui/input-group';
import { MAX_PROVIDER_MODELS } from './catalog';
import { formatTokenHint, recommendedCapabilities, type ModelCapabilityIndex } from './model-capabilities';

type ModelParametersDraft = {
  contextWindow: string;
  maxOutputTokens: string;
  inputModalities?: InputModality[];
};

export type ProviderModelDraft = ModelParametersDraft & {
  imageInput?: ImageInput;
  key: string;
  id: string;
  name: string;
  discoveryEdits?: Partial<ModelParametersDraft>;
};

export function withoutDiscoveredCapabilities(model: ProviderModelDraft): ProviderModelDraft {
  if (!model.discoveryEdits) return model;
  return { ...model, contextWindow: '', maxOutputTokens: '', inputModalities: undefined, ...model.discoveryEdits };
}

export type ForcedModelExpand = {
  key: string;
  seq: number;
};

export function newModelDraft(id = ''): ProviderModelDraft {
  return { key: crypto.randomUUID(), id, name: '', contextWindow: '', maxOutputTokens: '' };
}

export function parseContextWindow(text: string): number | undefined {
  if (!text.trim()) return undefined;
  const match = /^(\d+(?:\.\d+)?)\s*([km])?$/i.exec(text.trim());
  if (!match) return NaN;
  const value = Number(match[1]) * ({ k: 1000, m: 1000000 }[match[2]?.toLowerCase() ?? ''] ?? 1);
  return value > 0 ? value : NaN;
}

export function ProviderModelsEditor({
  models,
  capabilities,
  selection,
  discovering,
  forcedExpand,
  onChange,
  onFetch,
}: {
  models: ProviderModelDraft[];
  capabilities?: ModelCapabilityIndex;
  selection?: ReactNode;
  discovering: boolean;
  forcedExpand?: ForcedModelExpand | null;
  onChange: (models: ProviderModelDraft[]) => void;
  onFetch: () => void;
}) {
  const { msg } = useI18n();
  const [filterQuery, setFilterQuery] = useState('');
  const [openKeys, setOpenKeys] = useState<string[]>([]);
  const [lastForcedSeq, setLastForcedSeq] = useState(0);
  if (forcedExpand && forcedExpand.seq !== lastForcedSeq) {
    setLastForcedSeq(forcedExpand.seq);
    if (filterQuery) setFilterQuery('');
    if (!openKeys.includes(forcedExpand.key)) {
      setOpenKeys((current) => [...current, forcedExpand.key]);
    }
  }

  const patch = (index: number, value: Partial<ProviderModelDraft>) =>
    onChange(models.map((model, at) => (at === index ? { ...model, ...value } : model)));

  const toggleOpen = (key: string, nextOpen: boolean) => {
    setOpenKeys((current) => (nextOpen ? [...new Set([...current, key])] : current.filter((item) => item !== key)));
  };

  const addModel = () => {
    if (models.length >= MAX_PROVIDER_MODELS) return;
    const draft = newModelDraft();
    setFilterQuery('');
    setOpenKeys((current) => [...current, draft.key]);
    onChange([draft, ...models]);
  };

  const needle = filterQuery.trim().toLowerCase();
  const indexed = models.map((model, index) => ({ model, index }));
  const filtered = needle
    ? indexed.filter(
        ({ model }) =>
          openKeys.includes(model.key) ||
          model.id.toLowerCase().includes(needle) ||
          model.name.toLowerCase().includes(needle),
      )
    : indexed;

  return (
    <Field>
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex items-center gap-2">
          <FieldLabel>{msg('llmModels.modelCatalog', 'Model catalog')}</FieldLabel>
          <span className="text-xs text-muted-foreground tabular-nums">
            {models.filter((model) => model.id.trim()).length} / {MAX_PROVIDER_MODELS}
          </span>
        </div>
        <div className="flex items-center gap-1.5">
          <Button
            type="button"
            variant="outline"
            size="sm"
            data-model-discovery-trigger
            aria-busy={discovering}
            disabled={discovering || Boolean(selection)}
            onClick={onFetch}
          >
            {discovering ? <Loader2 className="animate-spin" aria-hidden /> : <Download aria-hidden />}
            {msg('llmModels.fetchModels', 'Get available models')}
          </Button>
          <Button
            type="button"
            variant="outline"
            size="sm"
            disabled={Boolean(selection) || models.length >= MAX_PROVIDER_MODELS}
            onClick={addModel}
          >
            <Plus aria-hidden />
            {msg('llmModels.addModel', 'Add model')}
          </Button>
        </div>
      </div>
      <FieldDescription>
        {msg('llmModels.modelNameHint', 'Display name is optional. Leave it blank to use the model ID.')}
      </FieldDescription>
      {selection}
      <div hidden={Boolean(selection)} className={selection ? 'hidden' : 'grid gap-3'}>
        {models.length > 0 ? (
          <InputGroup className="shadow-none">
            <InputGroupAddon>
              <Search aria-hidden />
            </InputGroupAddon>
            <InputGroupInput
              value={filterQuery}
              onChange={(event) => setFilterQuery(event.target.value)}
              placeholder={msg('llmModels.filterConfiguredModels', 'Filter configured models')}
              aria-label={msg('llmModels.filterConfiguredModels', 'Filter configured models')}
            />
          </InputGroup>
        ) : null}

        {models.length === 0 ? (
          <div className="rounded-lg border-[0.5px] border-dashed border-border px-4 py-6 text-center text-sm text-muted-foreground">
            {msg('llmModels.emptyModels', 'No models configured for this provider.')}
          </div>
        ) : filtered.length === 0 ? (
          <div className="rounded-lg border-[0.5px] border-border px-4 py-5 text-center text-sm text-muted-foreground">
            {msg('llmModels.noMatchingConfiguredModels', 'No configured models match this filter.')}
          </div>
        ) : (
          <div className="divide-y-[0.5px] divide-border overflow-hidden rounded-lg border-[0.5px] border-border bg-card">
            {filtered.map(({ model, index }) => (
              <EditableModelRow
                key={model.key}
                model={model}
                index={index}
                open={openKeys.includes(model.key)}
                capabilities={capabilities}
                onOpenChange={(nextOpen) => toggleOpen(model.key, nextOpen)}
                onChange={(value) => patch(index, value)}
                onRemove={() => {
                  setOpenKeys((current) => current.filter((item) => item !== model.key));
                  onChange(models.filter((_, at) => at !== index));
                }}
              />
            ))}
          </div>
        )}
      </div>
    </Field>
  );
}

function modelDraftSpec(
  model: ProviderModelDraft,
  capabilities: ModelCapabilityIndex | undefined,
  visionLabel: string,
): string {
  const recommended = recommendedCapabilities(
    capabilities,
    model.id,
    Boolean(model.contextWindow.trim() || model.maxOutputTokens.trim()),
  );
  const parts: string[] = [];
  const ctx = model.contextWindow.trim() || formatTokenHint(recommended.contextWindow);
  if (ctx) parts.push(ctx);
  const modalities = model.inputModalities ?? recommended.inputModalities;
  if (modalities.includes('image')) parts.push(visionLabel);
  return parts.join(' · ');
}

function EditableModelRow({
  model,
  index,
  open,
  capabilities,
  onOpenChange,
  onChange,
  onRemove,
}: {
  model: ProviderModelDraft;
  index: number;
  open: boolean;
  capabilities?: ModelCapabilityIndex;
  onOpenChange: (open: boolean) => void;
  onChange: (value: Partial<ProviderModelDraft>) => void;
  onRemove: () => void;
}) {
  const { msg } = useI18n();
  const spec = modelDraftSpec(model, capabilities, msg('llmModels.visionBadge', 'Vision'));
  const modelLabel = model.id.trim() || String(index + 1);

  return (
    <Collapsible open={open} onOpenChange={onOpenChange}>
      <div className="group flex min-w-0 items-center gap-1 pr-2 transition-colors hover:bg-accent/50">
        <CollapsibleTrigger
          render={<button type="button" />}
          aria-label={`${msg('llmModels.modelParameters', 'Model parameters')} ${index + 1}`}
          className="flex min-h-10 min-w-0 flex-1 items-center justify-between gap-3 px-3 py-2 text-left outline-none"
        >
          <span className="flex min-w-0 flex-1 items-center gap-2">
            <ChevronRight
              aria-hidden
              className={cn(
                'size-3.5 shrink-0 text-muted-foreground transition-transform',
                open && 'rotate-90 text-foreground',
              )}
            />
            <span
              className={cn(
                'truncate font-mono text-xs',
                model.id.trim() ? 'text-foreground' : 'text-muted-foreground',
              )}
            >
              {model.id.trim() || msg('llmModels.unnamedModel', 'Unnamed model')}
            </span>
            {model.name.trim() ? <span className="truncate text-xs text-muted-foreground">{model.name}</span> : null}
          </span>
          {spec ? <span className="shrink-0 text-xs text-muted-foreground tabular-nums">{spec}</span> : null}
        </CollapsibleTrigger>
        <Button
          type="button"
          variant="ghost"
          size="icon-xs"
          aria-label={msg('llmModels.removeModelNamed', 'Remove model {model}', { model: modelLabel })}
          className="shrink-0 text-muted-foreground hover:text-destructive"
          onClick={onRemove}
        >
          <Trash2 className="size-3.5" aria-hidden />
        </Button>
      </div>
      <CollapsibleContent>
        <div className="space-y-3 border-t-[0.5px] border-border bg-muted/25 px-3.5 py-3">
          <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
            <Field>
              <FieldLabel htmlFor={`model-id-${index}`} className="font-normal text-muted-foreground">
                {msg('llmModels.modelId', 'Model ID')}
              </FieldLabel>
              <Input
                id={`model-id-${index}`}
                value={model.id}
                onChange={(event) => onChange({ ...withoutDiscoveredCapabilities(model), id: event.target.value })}
                placeholder="kimi-k3"
                autoComplete="off"
                aria-label={`${msg('llmModels.modelId', 'Model ID')} ${index + 1}`}
                className="font-mono"
              />
            </Field>
            <Field>
              <FieldLabel htmlFor={`model-name-${index}`} className="font-normal text-muted-foreground">
                {msg('llmModels.modelName', 'Display name')}
              </FieldLabel>
              <Input
                id={`model-name-${index}`}
                value={model.name}
                onChange={(event) => onChange({ name: event.target.value })}
                placeholder={model.id || msg('llmModels.modelNameOptional', 'Display name (optional)')}
                aria-label={`${msg('llmModels.modelName', 'Display name')} ${index + 1}`}
                maxLength={100}
                autoComplete="off"
              />
            </Field>
          </div>
          <ModelParameters
            model={model}
            index={index}
            capabilities={capabilities}
            onChange={(value) =>
              onChange({
                ...value,
                discoveryEdits: model.discoveryEdits && { ...model.discoveryEdits, ...value },
              })
            }
          />
        </div>
      </CollapsibleContent>
    </Collapsible>
  );
}

function ModelParameters({
  model,
  index,
  capabilities,
  onChange,
}: {
  model: ProviderModelDraft;
  index: number;
  capabilities?: ModelCapabilityIndex;
  onChange: (value: Partial<ModelParametersDraft>) => void;
}) {
  const { msg } = useI18n();
  const recommended = recommendedCapabilities(
    capabilities,
    model.id,
    Boolean(model.contextWindow.trim() || model.maxOutputTokens.trim()),
  );
  const modalities = model.inputModalities ?? recommended.inputModalities;
  return (
    <>
      <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
        <Field>
          <FieldLabel htmlFor={`model-context-window-${index}`} className="font-normal text-muted-foreground">
            {msg('llmModels.contextWindow', 'Context window')}
          </FieldLabel>
          <Input
            id={`model-context-window-${index}`}
            value={model.contextWindow}
            onChange={(event) => onChange({ contextWindow: event.target.value })}
            aria-label={`${msg('llmModels.contextWindow', 'Context window')} ${index + 1}`}
            placeholder={formatTokenHint(recommended.contextWindow)}
          />
        </Field>
        <Field>
          <FieldLabel htmlFor={`model-output-${index}`} className="font-normal text-muted-foreground">
            {msg('llmModels.maxOutputTokens', 'Maximum output tokens')}
          </FieldLabel>
          <Input
            id={`model-output-${index}`}
            value={model.maxOutputTokens}
            onChange={(event) => onChange({ maxOutputTokens: event.target.value })}
            aria-label={`${msg('llmModels.maxOutputTokens', 'Maximum output tokens')} ${index + 1}`}
            placeholder={formatTokenHint(recommended.maxOutputTokens)}
          />
        </Field>
      </div>
      <Field>
        <div className="flex min-h-7 items-center justify-between gap-2">
          <FieldLabel className="font-normal text-muted-foreground">
            {msg('llmModels.inputModalities', 'Input types')}
          </FieldLabel>
          {model.inputModalities ? (
            <Button type="button" variant="ghost" size="xs" onClick={() => onChange({ inputModalities: undefined })}>
              {msg('llmModels.useRecommendedModalities', 'Use recommended')}
            </Button>
          ) : null}
        </div>
        <div className="flex gap-5">
          {(['text', 'image'] as const).map((modality) => (
            <div key={modality} className="flex items-center gap-2">
              <Checkbox
                id={`model-${modality}-${index}`}
                checked={modalities.includes(modality)}
                disabled={modalities.length === 1 && modalities.includes(modality)}
                onCheckedChange={(checked) =>
                  onChange({
                    inputModalities: (['text', 'image'] as const).filter((value) =>
                      value === modality ? checked : modalities.includes(value),
                    ),
                  })
                }
              />
              <FieldLabel htmlFor={`model-${modality}-${index}`} className="font-normal">
                {msg(`llmModels.modality.${modality}`, modality)}
              </FieldLabel>
            </div>
          ))}
        </div>
      </Field>
    </>
  );
}
