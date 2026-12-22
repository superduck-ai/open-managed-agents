import { expect, test } from 'bun:test';
import {
  hasEndpointChanged,
  planModelDiscovery,
  providerBaseURL,
  providerForm,
  providerFormInput,
  providerRequestURL,
} from './provider-form';
import type { LLMModel, LLMProvider } from './api';

const baseProvider: LLMProvider = {
  api_backend: 'messages',
  type: 'llm_provider',
  created_by: { account_uuid: 'acct_test', name: 'Test creator' },
  can_manage: true,
  id: 'provider',
  name: 'Vision',
  slug: 'vision',
  base_url: 'https://models.example.com',
  has_api_key: true,
  api_key_last4: 'test',
  created_at: '',
  updated_at: '',
  models: [
    { id: 'vision-model', input_modalities: ['text', 'image'], image_input: { max_images: 3, max_pixels: 1048576 } },
  ],
};

test('normalizes full request URLs and preserves gateway prefixes', () => {
  for (const suffix of ['/v1/responses', '/v1/messages', '/v1/chat/completions/', '/v1', '']) {
    const input = ` https://api.deepseek.com/anthropic${suffix} `;
    expect(providerBaseURL(input)).toBe('https://api.deepseek.com/anthropic');
    expect(providerRequestURL(input, 'messages')).toBe('https://api.deepseek.com/anthropic/v1/messages');
  }
  expect(providerRequestURL('https://gateway.test/team/v1/chat/completions', 'chat_completions')).toBe(
    'https://gateway.test/team/v1/chat/completions',
  );
  expect(providerRequestURL('https://gateway.test/team/v1/responses', 'responses')).toBe(
    'https://gateway.test/team/v1/responses',
  );
  expect(providerRequestURL('', 'messages')).toBe('');
});

test('editing a provider retains image budgets on its model', () => {
  const form = providerForm(baseProvider);
  form.name = 'Renamed';
  const result = providerFormInput(form, baseProvider, (_key, fallback) => fallback);
  expect('input' in result && result.input.models[0]?.image_input).toEqual({ max_images: 3, max_pixels: 1048576 });
});

test('omits unset input types and keeps explicit ones', () => {
  const provider: LLMProvider = {
    ...baseProvider,
    created_by: null,
    name: 'Gateway',
    slug: 'gateway',
    models: [{ id: 'unset-model' }, { id: 'text-model', input_modalities: ['text'] }],
  };
  const form = providerForm(provider);
  expect(form.models[0]?.inputModalities).toBeUndefined();
  const result = providerFormInput(form, provider, (_key, fallback) => fallback);
  expect('input' in result && result.input.models).toEqual([
    { id: 'unset-model' },
    { id: 'text-model', input_modalities: ['text'] },
  ]);
});

test('requires a new API key when editing endpoint URL or API backend', () => {
  const form = providerForm(baseProvider);
  expect(hasEndpointChanged(form, baseProvider)).toBe(false);

  form.baseUrl = 'https://other.example.com';
  expect(hasEndpointChanged(form, baseProvider)).toBe(true);
  const urlResult = providerFormInput(form, baseProvider, (_key, fallback) => fallback);
  expect('errors' in urlResult && Boolean(urlResult.errors.apiKey)).toBe(true);

  form.baseUrl = baseProvider.base_url;
  form.apiBackend = 'chat_completions';
  expect(hasEndpointChanged(form, baseProvider)).toBe(true);
  const backendResult = providerFormInput(form, baseProvider, (_key, fallback) => fallback);
  expect('errors' in backendResult && Boolean(backendResult.errors.apiKey)).toBe(true);

  form.apiKey = 'sk-new-key';
  const ok = providerFormInput(form, baseProvider, (_key, fallback) => fallback);
  expect('input' in ok && ok.input.api_key).toBe('sk-new-key');
});

test('fills a missing capacity only when the combined pair fits', () => {
  const provider: LLMProvider = {
    ...baseProvider,
    models: [{ id: 'a', context_window: 100000 }, { id: 'b', max_output_tokens: 150000 }, { id: 'c' }],
  };
  const form = providerForm(provider);
  const candidates: LLMModel[] = [
    { id: 'a', context_window: 200000, max_output_tokens: 150000 },
    { id: 'b', context_window: 100000, max_output_tokens: 150000 },
    { id: 'c', context_window: 100000, max_output_tokens: 150000 },
  ];
  const plan = planModelDiscovery(form.models, candidates);
  expect(plan.fillCount).toBe(1);
  expect(
    plan.accept([]).map(({ id, contextWindow, maxOutputTokens }) => ({ id, contextWindow, maxOutputTokens })),
  ).toEqual([
    { id: 'a', contextWindow: '100000', maxOutputTokens: '' },
    { id: 'b', contextWindow: '', maxOutputTokens: '150000' },
    { id: 'c', contextWindow: '100000', maxOutputTokens: '150000' },
  ]);
});

test('treats image-budget-only rows as configured parameters when ID is cleared', () => {
  const imageOnlyProvider: LLMProvider = {
    ...baseProvider,
    models: [{ id: 'alpha', image_input: { max_images: 3 } }],
  };
  const form = providerForm(imageOnlyProvider);
  form.models[0]!.id = '   ';
  const result = providerFormInput(form, imageOnlyProvider, (_key, fallback) => fallback);
  expect('error' in result && result.error).toBe('Model ID is required when model parameters are configured.');
});
