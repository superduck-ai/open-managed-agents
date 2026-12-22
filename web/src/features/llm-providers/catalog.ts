import type { LLMModel, LLMProvider } from './api';

type MessageFormatter = (id: string, defaultMessage: string, values?: Record<string, string>) => string;

const PROVIDER_ERROR_MESSAGES: Record<string, { id: string; defaultMessage: string }> = {
  api_key_required: {
    id: 'llmModels.errorApiKeyRequired',
    defaultMessage: 'API key is required.',
  },
  base_url_invalid: {
    id: 'llmModels.errorBaseUrlAbsolute',
    defaultMessage: 'Base URL must be an absolute HTTP or HTTPS URL.',
  },
  base_url_unsafe: {
    id: 'llmModels.errorBaseUrlUnsafe',
    defaultMessage: 'Base URL must not contain credentials, a query, or a fragment.',
  },
  model_id_invalid: {
    id: 'llmModels.errorModelIdLength',
    defaultMessage: 'Each model ID must contain 1 to 255 characters.',
  },
  upstream_models_unavailable: {
    id: 'llmModels.errorModelsListFailed',
    defaultMessage: 'Could not list models from this provider.',
  },
  llm_provider_not_found: {
    id: 'llmModels.errorProviderNotFound',
    defaultMessage: 'LLM provider not found.',
  },
  model_ids_limit: {
    id: 'llmModels.errorModelIdsLimit',
    defaultMessage: 'You can configure at most 100 model IDs.',
  },
  model_ids_duplicate: {
    id: 'llmModels.errorModelIdsDuplicate',
    defaultMessage: 'Model IDs must not contain duplicates.',
  },
  llm_provider_name_invalid: {
    id: 'llmModels.errorNameLength',
    defaultMessage: 'Display name must contain 1 to 100 characters.',
  },
  llm_provider_slug_invalid: {
    id: 'llmModels.errorSlugInvalid',
    defaultMessage:
      'Provider ID must contain 1 to 32 lowercase letters, digits, ".", "_" or "-" and start with a letter or digit.',
  },
  llm_provider_slug_conflict: {
    id: 'llmModels.errorSlugExists',
    defaultMessage: 'A provider with this ID already exists.',
  },
  llm_provider_slug_immutable: {
    id: 'llmModels.errorSlugImmutable',
    defaultMessage: 'Provider ID cannot be changed after creation.',
  },
  llm_provider_name_conflict: {
    id: 'llmModels.errorProviderNameExists',
    defaultMessage: 'A provider with this name already exists.',
  },
  organization_llm_provider_exists: {
    id: 'llmModels.errorOrganizationProviderExists',
    defaultMessage: 'This organization already has a default provider.',
  },
  llm_provider_configuration_invalid: {
    id: 'llmModels.errorInvalidConfiguration',
    defaultMessage: 'The provider configuration is invalid.',
  },
  llm_provider_management_denied: {
    id: 'llmModels.manageDenied',
    defaultMessage: 'Only the creator or an organization administrator can manage this provider.',
  },
  llm_provider_creator_required: {
    id: 'llmModels.creatorRequired',
    defaultMessage: 'An authenticated account is required to create an LLM provider.',
  },
};

export const MAX_PROVIDER_MODELS = 100;

const SLUG_PATTERN = /^[a-z0-9][a-z0-9._-]{0,31}$/;

export type CatalogGroup = {
  provider: LLMProvider;
  models: LLMModel[];
};

export function qualifiedModelId(slug: string, modelId: string): string {
  return `${slug}/${modelId}`;
}

export function isValidSlug(slug: string): boolean {
  return SLUG_PATTERN.test(slug);
}

export function groupCatalogProviders(providers: LLMProvider[], query: string): CatalogGroup[] {
  const needle = query.trim().toLowerCase();
  return providers.flatMap((provider) => {
    const { name, slug, models } = provider;
    if (!needle || name.toLowerCase().includes(needle) || slug.toLowerCase().includes(needle)) {
      return [{ provider, models }];
    }
    const matches = models.filter(
      (model) =>
        qualifiedModelId(slug, model.id).toLowerCase().includes(needle) || model.name?.toLowerCase().includes(needle),
    );
    return matches.length ? [{ provider, models: matches }] : [];
  });
}

export function providerHost(baseUrl: string): string {
  try {
    return new URL(baseUrl).host;
  } catch {
    return baseUrl;
  }
}

export function readableError(error: unknown, msg: MessageFormatter) {
  const code = errorCode(error);
  const localized = PROVIDER_ERROR_MESSAGES[code];
  if (localized) {
    return msg(localized.id, localized.defaultMessage);
  }
  return msg('llmModels.errorRequestFailed', 'Request failed. Please try again.');
}

function errorCode(error: unknown): string {
  if (error && typeof error === 'object' && 'code' in error && typeof error.code === 'string') {
    return error.code;
  }
  return '';
}
