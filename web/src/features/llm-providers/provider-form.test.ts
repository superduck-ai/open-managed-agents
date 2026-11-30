import { expect, test } from 'bun:test';
import { providerBaseURL, providerRequestURL, providerForm, providerFormInput } from './provider-form';
import type { LLMProvider } from './api';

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
  const provider: LLMProvider = {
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
  const form = providerForm(provider);
  form.name = 'Renamed';
  const result = providerFormInput(form, provider, false, (_key, fallback) => fallback);
  expect('input' in result && result.input.models[0]?.image_input).toEqual({ max_images: 3, max_pixels: 1048576 });
});

test('omits unset input types and keeps explicit ones', () => {
  const provider: LLMProvider = {
    api_backend: 'messages',
    type: 'llm_provider',
    created_by: null,
    can_manage: true,
    id: 'provider',
    name: 'Gateway',
    slug: 'gateway',
    base_url: 'https://models.example.com',
    has_api_key: true,
    api_key_last4: 'test',
    created_at: '',
    updated_at: '',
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
