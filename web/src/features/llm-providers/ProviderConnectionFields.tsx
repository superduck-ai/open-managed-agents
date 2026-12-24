import { Eye, EyeOff } from 'lucide-react';
import { useState, type Dispatch, type SetStateAction } from 'react';
import { useI18n } from '../../shared/i18n';
import { Button } from '../../shared/ui/button';
import { Field, FieldDescription, FieldError, FieldLabel } from '../../shared/ui/field';
import { Input } from '../../shared/ui/input';
import { InputGroup, InputGroupAddon, InputGroupButton, InputGroupInput } from '../../shared/ui/input-group';
import type { LLMProvider } from './api';
import {
  hasEndpointChanged,
  providerBaseURL,
  providerRequestURL,
  type ProviderFieldErrors,
  type ProviderForm,
} from './provider-form';
import { ProviderBackendField } from './ProviderBackendField';

export function ProviderConnectionFields({
  form,
  setForm,
  provider,
  errors,
}: {
  form: ProviderForm;
  setForm: Dispatch<SetStateAction<ProviderForm>>;
  provider: LLMProvider | null;
  errors: ProviderFieldErrors;
}) {
  const { msg } = useI18n();
  return (
    <>
      {!provider ? (
        <ProviderIdField
          error={errors.slug}
          slug={form.slug}
          onChange={(slug) => setForm((value) => ({ ...value, slug }))}
        />
      ) : null}
      <Field>
        <FieldLabel htmlFor="llm-provider-name">{msg('llmModels.name', 'Display name')}</FieldLabel>
        <Input
          id="llm-provider-name"
          aria-invalid={Boolean(errors.name)}
          aria-describedby={errors.name ? 'llm-provider-name-error' : undefined}
          value={form.name}
          onChange={(event) => setForm((value) => ({ ...value, name: event.target.value }))}
          placeholder={form.slug || msg('llmModels.optionalName', 'Display name (optional)')}
          autoComplete="off"
        />
        {errors.name ? <FieldError id="llm-provider-name-error">{errors.name}</FieldError> : null}
      </Field>
      <Field>
        <FieldLabel htmlFor="llm-provider-url">{msg('llmModels.baseUrl', 'Base URL')}</FieldLabel>
        <Input
          id="llm-provider-url"
          aria-invalid={Boolean(errors.baseUrl)}
          aria-describedby={errors.baseUrl ? 'llm-provider-url-error' : undefined}
          type="url"
          value={form.baseUrl}
          onChange={(event) => {
            setForm((value) => ({ ...value, baseUrl: event.target.value }));
          }}
          placeholder="https://api.deepseek.com/anthropic"
          autoComplete="url"
        />
        <FieldDescription>
          {msg('llmModels.baseUrlHint', 'Request URL:')}{' '}
          <code className="break-all">{providerRequestURL(form.baseUrl, form.apiBackend) || '—'}</code>
        </FieldDescription>
        {errors.baseUrl ? <FieldError id="llm-provider-url-error">{errors.baseUrl}</FieldError> : null}
      </Field>
      <ProviderBackendField
        value={form.apiBackend}
        onChange={(apiBackend) => {
          setForm((value) => ({ ...value, apiBackend }));
        }}
      />
    </>
  );
}

export function ProviderAPIKeyField({
  form,
  setForm,
  provider,
  errors,
  onClearApiKeyError,
}: {
  form: ProviderForm;
  setForm: Dispatch<SetStateAction<ProviderForm>>;
  provider: LLMProvider | null;
  errors: ProviderFieldErrors;
  onClearApiKeyError?: () => void;
}) {
  const [replacing, setReplacing] = useState(false);
  const [revealed, setRevealed] = useState(false);
  const endpointKey = `${providerBaseURL(form.baseUrl)}|${form.apiBackend}`;
  const [lastEndpointKey, setLastEndpointKey] = useState(endpointKey);
  if (endpointKey !== lastEndpointKey) {
    setLastEndpointKey(endpointKey);
    if (revealed) setRevealed(false);
    if (replacing) setReplacing(false);
  }
  const endpointChanged = hasEndpointChanged(form, provider);
  const showReadOnly = Boolean(provider) && !replacing && !endpointChanged && !form.apiKey && !errors.apiKey;

  if (showReadOnly && provider) {
    return (
      <SavedApiKeyDisplay
        last4={provider.api_key_last4}
        onReplace={() => {
          setReplacing(true);
          setRevealed(false);
        }}
      />
    );
  }

  return (
    <EditableApiKeyField
      apiKey={form.apiKey}
      hasProvider={Boolean(provider)}
      endpointChanged={endpointChanged}
      revealed={revealed}
      error={errors.apiKey}
      onChange={(apiKey) => {
        setRevealed(false);
        setForm((value) => ({ ...value, apiKey }));
      }}
      onToggleReveal={() => setRevealed((current) => !current)}
      onCancelReplace={() => {
        setReplacing(false);
        setRevealed(false);
        onClearApiKeyError?.();
        setForm((value) => ({ ...value, apiKey: '' }));
      }}
    />
  );
}

function SavedApiKeyDisplay({ last4, onReplace }: { last4: string; onReplace: () => void }) {
  const { msg } = useI18n();
  const masked = last4 ? `•••••••••••• ${last4}` : '••••••••••••';
  return (
    <Field>
      <FieldLabel>{msg('llmModels.apiKey', 'API key')}</FieldLabel>
      <div className="flex h-9 items-center justify-between gap-2 rounded-lg border-[0.5px] border-border bg-muted/40 pr-1.5 pl-3">
        <span className="font-mono text-sm text-muted-foreground">{masked}</span>
        <Button type="button" variant="ghost" size="sm" onClick={onReplace}>
          {msg('llmModels.replaceApiKey', 'Replace')}
        </Button>
      </div>
    </Field>
  );
}

function EditableApiKeyField({
  apiKey,
  hasProvider,
  endpointChanged,
  revealed,
  error,
  onChange,
  onToggleReveal,
  onCancelReplace,
}: {
  apiKey: string;
  hasProvider: boolean;
  endpointChanged: boolean;
  revealed: boolean;
  error?: string;
  onChange: (apiKey: string) => void;
  onToggleReveal: () => void;
  onCancelReplace: () => void;
}) {
  const { msg } = useI18n();
  const placeholder = !hasProvider
    ? undefined
    : endpointChanged
      ? msg('llmModels.enterNewKey', 'Enter a new API key')
      : msg('llmModels.keepKey', 'Leave blank to keep the current key');

  return (
    <Field>
      <FieldLabel htmlFor="llm-provider-key">{msg('llmModels.apiKey', 'API key')}</FieldLabel>
      <div className="flex items-center gap-2">
        <InputGroup className="flex-1 shadow-none">
          <InputGroupInput
            id="llm-provider-key"
            aria-invalid={Boolean(error)}
            aria-describedby={error ? 'llm-provider-key-error' : undefined}
            type={revealed ? 'text' : 'password'}
            value={apiKey}
            onChange={(event) => onChange(event.target.value)}
            placeholder={placeholder}
            autoComplete="new-password"
          />
          {apiKey ? (
            <InputGroupAddon align="inline-end">
              <InputGroupButton
                type="button"
                size="icon-xs"
                aria-label={
                  revealed ? msg('llmModels.hideApiKey', 'Hide API key') : msg('llmModels.showApiKey', 'Show API key')
                }
                aria-pressed={revealed}
                onClick={onToggleReveal}
              >
                {revealed ? <EyeOff aria-hidden /> : <Eye aria-hidden />}
              </InputGroupButton>
            </InputGroupAddon>
          ) : null}
        </InputGroup>
        {hasProvider && !endpointChanged ? (
          <Button type="button" variant="ghost" size="sm" onClick={onCancelReplace}>
            {msg('common.cancel', 'Cancel')}
          </Button>
        ) : null}
      </div>
      {endpointChanged && !error ? (
        <FieldDescription className="text-[var(--amber-11)]">
          {msg('llmModels.changedEndpointKeyRequired', 'Enter a new API key after changing the endpoint or protocol.')}
        </FieldDescription>
      ) : null}
      {error ? <FieldError id="llm-provider-key-error">{error}</FieldError> : null}
    </Field>
  );
}

function ProviderIdField({
  slug,
  error,
  onChange,
}: {
  slug: string;
  error?: string;
  onChange: (slug: string) => void;
}) {
  const { msg } = useI18n();
  return (
    <Field>
      <FieldLabel htmlFor="llm-provider-slug">{msg('llmModels.slug', 'Provider ID')}</FieldLabel>
      <Input
        id="llm-provider-slug"
        aria-invalid={Boolean(error)}
        aria-describedby={error ? 'llm-provider-slug-error' : undefined}
        value={slug}
        onChange={(event) => onChange(event.target.value)}
        placeholder="deepseek"
        autoComplete="off"
        className="font-mono"
      />
      <FieldDescription>
        {msg('llmModels.slugHint', 'Used in {modelId}. Provider ID cannot be changed after creation.', {
          modelId: `${slug || 'deepseek'}/<model-id>`,
        })}
      </FieldDescription>
      {error ? <FieldError id="llm-provider-slug-error">{error}</FieldError> : null}
    </Field>
  );
}
