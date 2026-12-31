import type { useI18n } from '../../shared/i18n';
import type { APIBackend, LLMModel, LLMProvider, LLMProviderInput } from './api';
import { newModelDraft, parseContextWindow, type ProviderModelDraft } from './ProviderModelsEditor';
import { MAX_PROVIDER_MODELS, isValidSlug } from './catalog';

export type ProviderForm = {
  apiBackend: APIBackend;
  name: string;
  slug: string;
  baseUrl: string;
  apiKey: string;
  models: ProviderModelDraft[];
};

export type ProviderFieldErrors = Partial<Record<'name' | 'slug' | 'baseUrl' | 'apiKey' | 'supplier', string>>;

type MessageFormatter = ReturnType<typeof useI18n>['msg'];

export function providerForm(
  provider: Pick<LLMProvider, 'api_backend' | 'name' | 'slug' | 'base_url' | 'models'> | null,
): ProviderForm {
  return provider
    ? {
        apiBackend: provider.api_backend,
        name: provider.name,
        slug: provider.slug,
        baseUrl: provider.base_url,
        apiKey: '',
        models: provider.models.map((model) => ({
          ...newModelDraft(model.id),
          imageInput: model.image_input,
          name: model.name ?? '',
          maxOutputTokens: String(model.max_output_tokens ?? ''),
          inputModalities: model.input_modalities,
          contextWindow: String(model.context_window ?? ''),
        })),
      }
    : {
        apiBackend: 'messages',
        name: '',
        slug: '',
        baseUrl: '',
        apiKey: '',
        models: [],
      };
}

function fillMissing(model: ProviderModelDraft, live?: LLMModel): ProviderModelDraft {
  if (!live) return model;
  const { contextWindow, maxOutputTokens, inputModalities } = model;
  const hasWindow = Boolean(contextWindow.trim());
  const hasOutput = Boolean(maxOutputTokens.trim());
  let windowValue = contextWindow;
  let outputValue = maxOutputTokens;
  if (!hasWindow && !hasOutput) {
    windowValue = live.context_window ? String(live.context_window) : contextWindow;
    outputValue = live.max_output_tokens ? String(live.max_output_tokens) : maxOutputTokens;
  } else if (!hasWindow) {
    const output = parseContextWindow(outputValue);
    if (live.context_window && output !== undefined && output < live.context_window) {
      windowValue = String(live.context_window);
    }
  } else if (!hasOutput) {
    const window = parseContextWindow(windowValue);
    if (live.max_output_tokens && window !== undefined && live.max_output_tokens < window) {
      outputValue = String(live.max_output_tokens);
    }
  }
  const modalities = inputModalities ?? live.input_modalities;
  if (windowValue === contextWindow && outputValue === maxOutputTokens && modalities === inputModalities) return model;
  return {
    ...model,
    contextWindow: windowValue,
    maxOutputTokens: outputValue,
    inputModalities: modalities,
    discoveryEdits: model.discoveryEdits ?? { contextWindow, maxOutputTokens, inputModalities },
  };
}

export function planModelDiscovery(existing: ProviderModelDraft[], candidates: LLMModel[]) {
  const byId = new Map(candidates.map((model) => [model.id, model]));
  const retained = existing.filter(isRetainedModelDraft);
  const filled = retained.map((model) => fillMissing(model, byId.get(model.id.trim())));
  const quota = remainingModelQuota(retained);
  return {
    ids: [...byId.keys()],
    fillCount: filled.filter((model, index) => model !== retained[index]).length,
    accept(ids: string[]) {
      const additions = ids.slice(0, quota).map((id) => fillMissing(newModelDraft(id), byId.get(id)));
      return [...filled, ...additions];
    },
  };
}

export function hasEndpointChanged(form: ProviderForm, provider: LLMProvider | null): boolean {
  if (!provider) return false;
  return (
    providerBaseURL(form.baseUrl) !== providerBaseURL(provider.base_url) || form.apiBackend !== provider.api_backend
  );
}

export function formSnapshot(form: ProviderForm): string {
  return JSON.stringify({
    apiBackend: form.apiBackend,
    name: form.name,
    slug: form.slug,
    baseUrl: form.baseUrl,
    apiKey: form.apiKey,
    models: form.models.map(({ key: _key, discoveryEdits: _edits, ...rest }) => rest),
  });
}

export function hasModelParameters(model: ProviderModelDraft): boolean {
  return Boolean(
    model.name.trim() ||
    model.contextWindow.trim() ||
    model.maxOutputTokens.trim() ||
    model.inputModalities ||
    model.imageInput,
  );
}

export function isRetainedModelDraft(model: ProviderModelDraft): boolean {
  return Boolean(model.id.trim() || hasModelParameters(model));
}

export function remainingModelQuota(models: ProviderModelDraft[]): number {
  const retained = models.filter(isRetainedModelDraft).length;
  return Math.max(0, MAX_PROVIDER_MODELS - retained);
}

function invalidModelError(
  models: ProviderModelDraft[],
  msg: MessageFormatter,
): { error: string; modelKey?: string } | null {
  const missingId = models.find((model) => !model.id.trim() && hasModelParameters(model));
  if (missingId) {
    return {
      error: msg('llmModels.modelIdRequired', 'Model ID is required when model parameters are configured.'),
      modelKey: missingId.key,
    };
  }
  const invalidLimit = models.find(
    (model) =>
      model.id.trim() &&
      [model.contextWindow, model.maxOutputTokens].some(
        (value) => !Number.isSafeInteger(parseContextWindow(value) ?? 1),
      ),
  );
  if (invalidLimit) {
    return {
      error: msg(
        'llmModels.contextWindowInvalid',
        'Token limits must be positive integers; K and M suffixes are supported.',
      ),
      modelKey: invalidLimit.key,
    };
  }
  const configured = models.filter((model) => model.id.trim());
  if (configured.length > MAX_PROVIDER_MODELS) {
    return {
      error: msg('llmModels.errorModelIdsLimit', 'You can configure at most 100 model IDs.'),
    };
  }
  const seen = new Set<string>();
  const duplicate = configured.find((model) => {
    const id = model.id.trim();
    if (seen.has(id)) return true;
    seen.add(id);
    return false;
  });
  if (duplicate) {
    return {
      error: msg('llmModels.errorModelIdsDuplicate', 'Model IDs must not contain duplicates.'),
      modelKey: duplicate.key,
    };
  }
  return null;
}

export function providerFormInput(
  form: ProviderForm,
  provider: LLMProvider | null,
  msg: MessageFormatter,
): { input: LLMProviderInput } | { error: string; modelKey?: string } | { errors: ProviderFieldErrors } {
  const errors = providerFieldErrors(form, provider, msg);
  if (Object.keys(errors).length) return { errors };
  const modelError = invalidModelError(form.models, msg);
  if (modelError) return modelError;
  const slug = form.slug.trim();
  const input: LLMProviderInput = {
    api_backend: form.apiBackend,
    name: form.name.trim() || slug,
    slug,
    base_url: form.baseUrl.trim(),
    models: form.models
      .filter((model) => model.id.trim())
      .map((model) => ({
        id: model.id.trim(),
        ...(model.name.trim() ? { name: model.name.trim() } : {}),
        ...(model.contextWindow.trim() ? { context_window: parseContextWindow(model.contextWindow)! } : {}),
        ...(model.maxOutputTokens.trim() ? { max_output_tokens: parseContextWindow(model.maxOutputTokens)! } : {}),
        ...(model.inputModalities ? { input_modalities: model.inputModalities } : {}),
        ...(model.imageInput ? { image_input: model.imageInput } : {}),
      })),
  };
  if (form.apiKey.trim()) {
    input.api_key = form.apiKey.trim();
  }
  return { input };
}

export function providerFieldErrors(
  form: ProviderForm,
  provider: LLMProvider | null,
  msg: MessageFormatter,
): ProviderFieldErrors {
  const errors: ProviderFieldErrors = {};
  if (!form.baseUrl.trim()) errors.baseUrl = msg('llmModels.baseUrlRequired', 'API URL is required.');
  if (!provider && !form.apiKey.trim()) {
    errors.apiKey = msg('llmModels.apiKeyRequired', 'API key is required.');
  } else if (provider && hasEndpointChanged(form, provider) && !form.apiKey.trim()) {
    errors.apiKey = msg(
      'llmModels.changedEndpointKeyRequired',
      'Enter a new API key after changing the endpoint or protocol.',
    );
  }
  const slug = form.slug.trim();
  if (!slug) errors.slug = msg('llmModels.providerIdRequired', 'Provider ID is required.');
  else if (!provider && slug === 'organization')
    errors.slug = msg(
      'llmModels.errorSlugReserved',
      'Provider ID "organization" is reserved for the organization default provider.',
    );
  else if (!isValidSlug(slug))
    errors.slug = msg(
      'llmModels.errorSlugInvalid',
      'Provider ID must contain 1 to 32 lowercase letters, digits, ".", "_" or "-" and start with a letter or digit.',
    );
  return errors;
}

export function providerBaseURL(value: string): string {
  return value
    .trim()
    .replace(/\/+$/, '')
    .replace(/\/v1(?:\/messages|\/chat\/completions|\/responses)?$/, '');
}

export function providerRequestURL(value: string, backend: APIBackend): string {
  const base = providerBaseURL(value);
  return base
    ? `${base}${backend === 'messages' ? '/v1/messages' : backend === 'responses' ? '/v1/responses' : '/v1/chat/completions'}`
    : '';
}
