import { describe, expect, test } from 'bun:test';
import { qualifiedModelId, groupCatalogProviders, isValidSlug, providerHost, readableError } from './catalog';
import type { LLMProvider } from './api';

const dashScope = provider('llmprov_dash', 'DashScope', 'dashscope', ['kimi-k2.5', 'glm-4.7']);
const moonshot = provider('llmprov_moon', 'Moonshot', 'default', ['moonshot-v1']);
describe('LLM model catalog helpers', () => {
  test('explains server ownership and creator authentication failures', () => {
    expect(readableError({ code: 'llm_provider_management_denied' }, englishMessage)).toBe(
      'Only the creator or an organization administrator can manage this provider.',
    );
    expect(readableError({ code: 'llm_provider_creator_required' }, englishMessage)).toBe(
      'An authenticated account is required to create an LLM provider.',
    );
  });

  test('keeps providers with the same raw model ID separately addressable', () => {
    const organization = provider('llmprov_org', 'Organization', 'organization', ['shared-model', 'org-only']);
    const workspace = provider('llmprov_ws', 'Workspace', 'workspace', ['shared-model']);
    expect(
      groupCatalogProviders([organization, workspace], '').flatMap(({ provider, models }) =>
        models.map((model) => qualifiedModelId(provider.slug, model.id)),
      ),
    ).toEqual(['organization/shared-model', 'organization/org-only', 'workspace/shared-model']);
  });

  test('keeps model metadata and order when filtering by display name', () => {
    const models: LLMProvider['models'] = [
      { id: 'a', name: 'First Vision', context_window: 128000, input_modalities: ['image'] },
      { id: 'b', name: 'Second vision', max_output_tokens: 8000 },
    ];
    const gateway = { ...dashScope, models: [...models, { id: 'other' }] };
    expect(groupCatalogProviders([gateway], ' VISION ')).toEqual([{ provider: gateway, models }]);
  });

  test('validates provider IDs', () => {
    expect(isValidSlug('dashscope-cn')).toBe(true);
    expect(isValidSlug('default-2')).toBe(true);
    expect(isValidSlug('Dash/Scope')).toBe(false);
    expect(isValidSlug('-dash')).toBe(false);
    expect(isValidSlug('')).toBe(false);
  });

  test('filters catalog rows by qualified ID, provider name, or slug', () => {
    const ids = (query: string) =>
      groupCatalogProviders([dashScope, moonshot], query).flatMap(({ models }) => models.map((model) => model.id));
    expect(ids(' KIMI ')).toEqual(['kimi-k2.5']);
    expect(ids('moonshot')).toEqual(['moonshot-v1']);
    expect(ids('dashscope/glm')).toEqual(['glm-4.7']);
  });

  test('groups catalog rows under providers and keeps empty providers when not searching', () => {
    const empty = provider('llmprov_empty', 'Empty Gateway', 'empty-gw', []);
    const providers = [dashScope, moonshot, empty];

    expect(groupCatalogProviders(providers, '')).toEqual([
      { provider: dashScope, models: dashScope.models },
      { provider: moonshot, models: moonshot.models },
      { provider: empty, models: [] },
    ]);

    expect(groupCatalogProviders(providers, 'dashscope/glm')).toEqual([
      { provider: dashScope, models: [dashScope.models[1]] },
    ]);

    expect(groupCatalogProviders(providers, 'empty-gw')).toEqual([{ provider: empty, models: [] }]);
  });

  test('derives hosts and localized error text', () => {
    expect(providerHost('https://dashscope.aliyuncs.com/apps/anthropic')).toBe('dashscope.aliyuncs.com');
    expect(providerHost('not-a-url')).toBe('not-a-url');
    expect(readableError({ code: 'llm_provider_name_conflict', message: 'wording changed' }, englishMessage)).toBe(
      'A provider with this name already exists.',
    );
    expect(readableError({ code: 'llm_provider_slug_conflict', message: 'wording changed' }, englishMessage)).toBe(
      'A provider with this ID already exists.',
    );
    expect(readableError({ code: 'model_conflict', message: 'wording changed' }, englishMessage)).toBe(
      'Request failed. Please try again.',
    );
    expect(readableError({ message: 'upstream failed' }, englishMessage)).toBe('Request failed. Please try again.');
    expect(readableError('nope', englishMessage)).toBe('Request failed. Please try again.');
  });
});

function englishMessage(_id: string, defaultMessage: string, values?: Record<string, string>) {
  return Object.entries(values ?? {}).reduce(
    (message, [key, value]) => message.replace(`{${key}}`, value),
    defaultMessage,
  );
}

function provider(id: string, name: string, slug: string, modelIds: string[]): LLMProvider {
  return {
    type: 'llm_provider',
    created_by: { account_uuid: 'acct_test', name: 'Test creator' },
    can_manage: true,
    id,
    name,
    slug,
    api_backend: 'messages',
    base_url: `https://${name.toLowerCase()}.example.com/anthropic`,
    has_api_key: true,
    api_key_last4: '1111',
    models: modelIds.map((id) => ({ id })),
    created_at: '2026-08-20T00:00:00Z',
    updated_at: '2026-08-20T00:00:00Z',
  };
}
