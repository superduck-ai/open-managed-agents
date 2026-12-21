import { useEffect, useMemo, useRef, useState, type FormEvent, type ReactNode, type SetStateAction } from 'react';
import { useI18n } from '../../shared/i18n';
import { Button } from '../../shared/ui/button';
import { FieldError } from '../../shared/ui/field';
import { Sheet, SheetContent, SheetFooter, SheetHeader, SheetTitle } from '../../shared/ui/sheet';
import { toast } from '../../shared/ui/sonner';
import { Tabs, TabsContent, TabsList, TabsTrigger } from '../../shared/ui/tabs';
import type {
  APIBackend,
  LLMProvider,
  LLMProviderInput,
  LLMProviderPreset,
  ModelCapability,
  ProviderPresetCatalog,
} from './api';
import { readableError } from './catalog';
import { modelCapabilityIndex } from './model-capabilities';
import { ModelDiscoveryDialog } from './ModelDiscoveryDialog';
import { ProviderAdvancedSettings } from './ProviderAdvancedSettings';
import { ProviderAPIKeyField, ProviderConnectionFields } from './ProviderConnectionFields';
import {
  ProviderModelsEditor,
  newModelDraft,
  type ForcedModelExpand,
  type ProviderModelDraft,
} from './ProviderModelsEditor';
import { ProviderPresetPicker } from './ProviderPresetPicker';
import {
  formSnapshot,
  hasEndpointChanged,
  isRetainedModelDraft,
  providerBaseURL,
  providerForm,
  providerFormInput,
  remainingModelQuota,
  type ProviderFieldErrors,
  type ProviderForm,
} from './provider-form';

export type ProviderEditorTab = 'connection' | 'models';

type ProviderDraft = {
  form: ProviderForm;
  presetId: string;
  advanced: boolean;
  baseline: string;
};

type MessageFormatter = ReturnType<typeof useI18n>['msg'];

function discoveryValidationErrors(
  form: ProviderForm,
  provider: LLMProvider | null,
  msg: MessageFormatter,
): ProviderFieldErrors | null {
  const baseUrl = providerBaseURL(form.baseUrl);
  const apiKey = form.apiKey.trim();
  if (!baseUrl || (!apiKey && !provider)) {
    return {
      ...(!baseUrl ? { baseUrl: msg('llmModels.baseUrlRequired', 'API URL is required.') } : {}),
      ...(!apiKey && !provider ? { apiKey: msg('llmModels.apiKeyRequired', 'API key is required.') } : {}),
    };
  }
  if (provider && !apiKey && hasEndpointChanged(form, provider)) {
    return {
      apiKey: msg(
        'llmModels.fetchChangedEndpoint',
        'Enter an API key to fetch models after changing the endpoint or protocol.',
      ),
    };
  }
  return null;
}

function normalizedTargetChanged(previous: ProviderForm, next: ProviderForm, hasExistingProvider: boolean): boolean {
  if (!hasExistingProvider) return false;
  return providerBaseURL(previous.baseUrl) !== providerBaseURL(next.baseUrl) || previous.apiBackend !== next.apiBackend;
}

export function ProviderFormDialog({
  provider,
  initialTab = 'connection',
  error,
  isPending,
  onClose,
  onSubmit,
  onDiscoverModels,
  presetCatalog,
  presetError,
  onReloadPresets,
  modelCapabilities,
}: {
  modelCapabilities?: ModelCapability[];
  presetCatalog?: ProviderPresetCatalog;
  presetError?: string;
  onReloadPresets?: () => void;
  provider: LLMProvider | null;
  initialTab?: ProviderEditorTab;
  error: string;
  isPending: boolean;
  onClose: () => void;
  onSubmit: (input: LLMProviderInput) => Promise<boolean>;
  onDiscoverModels: (
    baseUrl: string,
    apiKey: string,
    apiBackend: APIBackend,
    provider?: LLMProvider,
  ) => Promise<string[]>;
}) {
  const { msg } = useI18n();
  const [open, setOpen] = useState(true);
  const [mode, setMode] = useState(onReloadPresets ? 'preset' : 'custom');
  const [tab, setTab] = useState<ProviderEditorTab>(initialTab);
  const [presetId, setPresetId] = useState('');
  const [advanced, setAdvanced] = useState(false);
  const [candidates, setCandidates] = useState<string[] | null>(null);
  const [forcedExpand, setForcedExpand] = useState<ForcedModelExpand | null>(null);
  const discoveryVersion = useRef(0);
  const forceSeq = useRef(0);
  const wasSelecting = useRef(false);
  const drafts = useRef<Record<string, ProviderDraft>>({});
  const presetMode = mode === 'preset' && !provider;
  const capabilities = useMemo(() => modelCapabilityIndex(modelCapabilities), [modelCapabilities]);

  const [form, setForm] = useState<ProviderForm>(() => ({ ...providerForm(provider) }));
  const [baselineSnapshot, setBaselineSnapshot] = useState(() => formSnapshot(providerForm(provider)));
  const isDirty = formSnapshot(form) !== baselineSnapshot;
  const [formError, setFormError] = useState('');
  const [fieldErrors, setFieldErrors] = useState<ProviderFieldErrors>({});
  const [validationAttempt, setValidationAttempt] = useState(0);
  const [discovering, setDiscovering] = useState(false);
  const formRef = useRef<HTMLFormElement>(null);
  const errorRef = useRef<HTMLDivElement>(null);
  const message = formError || error;

  useEffect(
    () => () => {
      discoveryVersion.current++;
    },
    [],
  );

  useEffect(() => {
    if (candidates) {
      wasSelecting.current = true;
    } else if (wasSelecting.current) {
      if (tab === 'models' || presetMode) {
        formRef.current?.querySelector<HTMLElement>('[data-model-discovery-trigger]')?.focus();
      }
      wasSelecting.current = false;
    }
  }, [candidates, presetMode, tab]);

  useEffect(() => {
    if (validationAttempt) formRef.current?.querySelector<HTMLElement>('[aria-invalid="true"]')?.focus();
  }, [validationAttempt]);

  useEffect(() => {
    if (message) errorRef.current?.focus();
  }, [message]);

  const existingModelIds = useMemo(
    () => new Set(form.models.map((model) => model.id.trim()).filter(Boolean)),
    [form.models],
  );
  const remainingQuota = remainingModelQuota(form.models);

  const cancelDiscovery = () => {
    discoveryVersion.current++;
    wasSelecting.current = false;
    setDiscovering(false);
    setCandidates(null);
  };

  const handleTabChange = (nextTab: ProviderEditorTab) => {
    if (nextTab !== 'models' && (candidates || discovering)) {
      cancelDiscovery();
    }
    setTab(nextTab);
  };

  const fetchModels = async () => {
    const version = ++discoveryVersion.current;
    setFormError('');
    const validationErrors = discoveryValidationErrors(form, provider, msg);
    if (validationErrors) {
      setFieldErrors(validationErrors);
      setTab('connection');
      if (validationErrors.baseUrl) setAdvanced(true);
      setValidationAttempt((value) => value + 1);
      return;
    }
    setDiscovering(true);
    try {
      const modelIds = await onDiscoverModels(
        providerBaseURL(form.baseUrl),
        form.apiKey.trim(),
        form.apiBackend,
        provider ?? undefined,
      );
      if (version !== discoveryVersion.current) return;
      if (modelIds.length === 0) {
        toast.info(msg('llmModels.discoverEmpty', 'The provider returned no models. You can add model IDs later.'), {
          id: 'llm-models-discover',
        });
        return;
      }
      setCandidates(modelIds);
    } catch (err) {
      if (version === discoveryVersion.current) toast.error(readableError(err, msg), { id: 'llm-models-discover' });
    } finally {
      if (version === discoveryVersion.current) setDiscovering(false);
    }
  };

  const submit = async (event: FormEvent) => {
    event.preventDefault();
    if (!open || isPending || discovering || candidates) return;
    if (presetMode && !presetId) {
      setFieldErrors({ supplier: msg('llmModels.supplierRequired', 'Select a model supplier.') });
      setTab('connection');
      setValidationAttempt((value) => value + 1);
      return;
    }
    const result = providerFormInput(form, provider, msg);
    if ('errors' in result) {
      setFieldErrors(result.errors);
      setTab('connection');
      if (result.errors.name || result.errors.baseUrl || result.errors.slug) setAdvanced(true);
      setFormError('');
      setValidationAttempt((value) => value + 1);
      return;
    }
    setFieldErrors({});
    setFormError('');
    if ('error' in result) {
      setFormError(result.error);
      if (presetMode) setAdvanced(true);
      else setTab('models');
      if (result.modelKey) {
        setForcedExpand({ key: result.modelKey, seq: ++forceSeq.current });
      }
      return;
    }
    if (await onSubmit(result.input)) setOpen(false);
  };

  const updateConnectionForm = (update: SetStateAction<ProviderForm>) => {
    const rawNext = typeof update === 'function' ? update(form) : update;
    const endpointChanged = normalizedTargetChanged(form, rawNext, Boolean(provider));
    const next = endpointChanged ? { ...rawNext, apiKey: '' } : rawNext;
    setFieldErrors((current) => {
      const remaining = { ...current };
      for (const key of ['name', 'slug', 'baseUrl', 'apiKey'] as const) {
        if (form[key] !== next[key]) delete remaining[key];
      }
      if (endpointChanged) delete remaining.apiKey;
      return remaining;
    });
    if (candidates || discovering) cancelDiscovery();
    setForm(next);
  };

  const clearApiKeyError = () => {
    setFieldErrors((current) => {
      if (!current.apiKey) return current;
      const remaining = { ...current };
      delete remaining.apiKey;
      return remaining;
    });
  };

  const switchMode = (value: string) => {
    cancelDiscovery();
    drafts.current[mode] = { form, presetId, advanced, baseline: baselineSnapshot };
    const next = drafts.current[value];
    const nextForm = next?.form ?? providerForm(null);
    setMode(value);
    setTab('connection');
    setPresetId(next?.presetId ?? '');
    setAdvanced(next?.advanced ?? false);
    setForm(nextForm);
    setBaselineSnapshot(next?.baseline ?? formSnapshot(providerForm(null)));
    setFormError('');
    setFieldErrors({});
  };

  const selectPreset = (preset: LLMProviderPreset) => {
    cancelDiscovery();
    const nextForm = { ...providerForm({ ...preset, slug: preset.id }), apiKey: '' };
    setPresetId(preset.id);
    setFormError('');
    setFieldErrors({});
    setForm(nextForm);
    setBaselineSnapshot(formSnapshot(nextForm));
  };

  const handleOpenChange = (nextOpen: boolean, details: { reason?: string; cancel: () => void }) => {
    if (!nextOpen && candidates) {
      details.cancel();
      setCandidates(null);
      return;
    }
    if (!nextOpen && (details.reason === 'focus-out' || isPending)) {
      details.cancel();
      return;
    }
    if (!nextOpen) discoveryVersion.current++;
    setOpen(nextOpen);
  };

  const modelsEditor = (
    <ProviderModelsEditor
      selection={
        candidates ? (
          <ModelDiscoveryDialog
            models={candidates}
            existingIds={existingModelIds}
            remainingQuota={remainingQuota}
            onClose={() => setCandidates(null)}
            onAccept={(ids) => {
              setForm((current) => ({ ...current, models: mergeModels(current.models, ids) }));
              setCandidates(null);
            }}
          />
        ) : null
      }
      models={form.models}
      capabilities={capabilities}
      discovering={discovering}
      forcedExpand={forcedExpand}
      onChange={(models) => setForm((value) => ({ ...value, models }))}
      onFetch={() => void fetchModels()}
    />
  );

  const formElement = (
    <form ref={formRef} noValidate onSubmit={submit} className="grid min-h-0 flex-1 grid-rows-[minmax(0,1fr)_auto]">
      <div className="subtle-scrollbar-auto min-h-0 space-y-5 overflow-y-auto px-5 py-5">
        {message ? (
          <FieldError
            ref={errorRef}
            tabIndex={-1}
            className="min-w-0 rounded-md border border-destructive bg-destructive/10 p-3 outline-none [overflow-wrap:anywhere]"
          >
            {message}
          </FieldError>
        ) : null}

        <fieldset disabled={isPending || discovering} className="grid min-w-0 gap-5">
          <ProviderCreationFields
            provider={provider}
            mode={mode}
            catalog={presetCatalog}
            error={fieldErrors.supplier || presetError}
            presetId={presetId}
            onReload={onReloadPresets}
            onModeChange={switchMode}
            onPresetChange={selectPreset}
          />

          <ProviderFormSections
            presetMode={presetMode}
            presetId={presetId}
            advanced={advanced}
            onAdvancedChange={(nextOpen) => {
              if (!nextOpen && (candidates || discovering)) cancelDiscovery();
              setAdvanced(nextOpen);
            }}
            form={form}
            errors={fieldErrors}
            provider={provider}
            setForm={updateConnectionForm}
            onClearApiKeyError={clearApiKeyError}
            modelsEditor={modelsEditor}
          />
        </fieldset>
      </div>

      <SheetFooter
        hidden={Boolean(candidates)}
        className="flex-row items-center justify-end gap-2 border-t-[0.5px] border-border bg-muted/20 px-5 py-3.5"
      >
        <Button
          type="button"
          variant="outline"
          disabled={isPending}
          onClick={() => {
            discoveryVersion.current++;
            setOpen(false);
          }}
        >
          {msg('common.cancel', 'Cancel')}
        </Button>
        <Button type="submit" disabled={isPending || discovering || Boolean(candidates)}>
          {isPending ? msg('common.saving', 'Saving...') : msg('common.save', 'Save')}
        </Button>
      </SheetFooter>
    </form>
  );

  return (
    <Sheet open={open} onOpenChange={handleOpenChange} onOpenChangeComplete={(nextOpen) => !nextOpen && onClose()}>
      <SheetContent
        closeButtonDisabled={isPending}
        className="flex flex-col gap-0 overflow-hidden p-0 sm:inset-y-2.5 sm:right-2.5 sm:h-[calc(100%-1.25rem)] sm:max-w-[560px] sm:rounded-xl sm:border-[0.5px]"
      >
        {presetMode ? (
          <>
            <ProviderSheetHeader
              provider={provider}
              isDirty={isDirty}
              showTabs={false}
              modelCount={existingModelIds.size}
            />
            {formElement}
          </>
        ) : (
          <Tabs
            value={tab}
            onValueChange={(value) => handleTabChange(value as ProviderEditorTab)}
            className="flex min-h-0 flex-1 flex-col gap-0"
          >
            <ProviderSheetHeader provider={provider} isDirty={isDirty} showTabs modelCount={existingModelIds.size} />
            {formElement}
          </Tabs>
        )}
      </SheetContent>
    </Sheet>
  );
}

function ProviderSheetHeader({
  provider,
  isDirty,
  showTabs,
  modelCount,
}: {
  provider: LLMProvider | null;
  isDirty: boolean;
  showTabs: boolean;
  modelCount: number;
}) {
  const { msg } = useI18n();
  return (
    <SheetHeader className="border-b-[0.5px] border-border px-5 pt-5 pb-3.5">
      <div className="flex flex-wrap items-center gap-2 pr-8">
        <SheetTitle className="text-base font-semibold">
          {provider ? provider.name || provider.slug : msg('llmModels.addProvider', 'Add provider')}
        </SheetTitle>
        {provider ? <code className="font-mono text-xs text-muted-foreground">{provider.slug}</code> : null}
        {isDirty ? (
          <span className="inline-flex items-center gap-1.5 text-xs text-[var(--amber-11)]">
            <span aria-hidden className="size-1.5 rounded-full bg-[var(--amber-9)]" />
            {msg('llmModels.unsavedChanges', 'Unsaved')}
          </span>
        ) : null}
      </div>
      {showTabs ? (
        <TabsList className="mt-2">
          <TabsTrigger value="connection">{msg('llmModels.connectionTab', 'Connection & key')}</TabsTrigger>
          <TabsTrigger value="models">
            {msg('llmModels.modelsTab', 'Models')} ({modelCount})
          </TabsTrigger>
        </TabsList>
      ) : null}
    </SheetHeader>
  );
}

function ProviderFormSections({
  presetMode,
  presetId,
  advanced,
  onAdvancedChange,
  form,
  errors,
  provider,
  setForm,
  onClearApiKeyError,
  modelsEditor,
}: {
  presetMode: boolean;
  presetId: string;
  advanced: boolean;
  onAdvancedChange: (open: boolean) => void;
  form: ProviderForm;
  errors: ProviderFieldErrors;
  provider: LLMProvider | null;
  setForm: (update: SetStateAction<ProviderForm>) => void;
  onClearApiKeyError: () => void;
  modelsEditor: ReactNode;
}) {
  const apiKeyField = (
    <ProviderAPIKeyField
      form={form}
      setForm={setForm}
      provider={provider}
      errors={errors}
      onClearApiKeyError={onClearApiKeyError}
    />
  );
  if (presetMode) {
    if (!presetId) return null;
    return (
      <>
        {apiKeyField}
        <ProviderAdvancedSettings enabled open={advanced} onOpenChange={onAdvancedChange}>
          <ProviderConnectionFields form={form} errors={errors} setForm={setForm} provider={provider} />
          {modelsEditor}
        </ProviderAdvancedSettings>
      </>
    );
  }
  return (
    <>
      <TabsContent value="connection" keepMounted className="grid min-w-0 gap-5 data-[hidden]:hidden">
        <ProviderConnectionFields form={form} errors={errors} setForm={setForm} provider={provider} />
        {apiKeyField}
      </TabsContent>
      <TabsContent value="models" keepMounted className="grid min-w-0 gap-5 data-[hidden]:hidden">
        {modelsEditor}
      </TabsContent>
    </>
  );
}

function mergeModels(existing: ProviderModelDraft[], discovered: string[]) {
  const retained = existing.filter(isRetainedModelDraft);
  const known = new Set(retained.map((model) => model.id.trim()).filter(Boolean));
  const quota = remainingModelQuota(retained);
  const additions = discovered
    .filter((id) => !known.has(id))
    .slice(0, quota)
    .map((id) => newModelDraft(id));
  return [...retained, ...additions];
}

function ProviderCreationFields({
  provider,
  mode,
  catalog,
  error,
  presetId,
  onReload,
  onModeChange,
  onPresetChange,
}: {
  provider: LLMProvider | null;
  mode: string;
  catalog?: ProviderPresetCatalog;
  error?: string;
  presetId: string;
  onReload?: () => void;
  onModeChange: (mode: string) => void;
  onPresetChange: (preset: LLMProviderPreset) => void;
}) {
  const { msg } = useI18n();
  if (provider) return null;
  return (
    <>
      <Tabs value={mode} onValueChange={(value) => onModeChange(String(value))}>
        <TabsList className="w-full">
          <TabsTrigger value="preset">{msg('llmModels.supplier', 'Model supplier')}</TabsTrigger>
          <TabsTrigger value="custom">{msg('llmModels.customApi', 'Custom model API')}</TabsTrigger>
        </TabsList>
      </Tabs>
      {mode === 'preset' ? (
        <ProviderPresetPicker
          catalog={catalog}
          error={error}
          value={presetId}
          onReload={onReload}
          onChange={onPresetChange}
        />
      ) : null}
    </>
  );
}
