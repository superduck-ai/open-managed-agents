import '../../../test/setup';
import { afterEach, expect, test } from 'bun:test';
import { listCreateAgentModels } from './create-dialog-api';

const originalFetch = globalThis.fetch;

afterEach(() => {
  globalThis.fetch = originalFetch;
});

function jsonResponse(body: unknown, status = 200) {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

test('reads oma_effort from /v1/models without requesting llm_model_capabilities', async () => {
  const urls: string[] = [];
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    urls.push(String(input));
    return jsonResponse({
      data: [
        {
          id: 'zai/glm-5.3',
          display_name: 'GLM 5.3',
          api_backend: 'messages',
          oma_effort: { status: 'supported', levels: ['low', 'max', 'invalid', 'low'] },
        },
        {
          id: 'pro/gpt-6.3-astra-ptu',
          display_name: 'pro/gpt-6.3-astra-ptu',
          api_backend: 'responses',
          oma_effort: { status: 'unknown' },
        },
        {
          id: 'legacy/older-server-model',
          display_name: 'Legacy Model',
          api_backend: 'messages',
        },
        {
          id: 'legacy/malformed-effort',
          display_name: 'Malformed',
          api_backend: 'messages',
          oma_effort: { status: 'supported', levels: [] },
        },
      ],
    });
  }) as typeof fetch;

  const models = await listCreateAgentModels('sample');
  expect(models).toEqual([
    { id: 'zai/glm-5.3', displayName: 'GLM 5.3', effort: { status: 'supported', levels: ['low', 'max'] } },
    { id: 'pro/gpt-6.3-astra-ptu', displayName: 'pro/gpt-6.3-astra-ptu', effort: { status: 'unknown' } },
    { id: 'legacy/older-server-model', displayName: 'Legacy Model' },
    { id: 'legacy/malformed-effort', displayName: 'Malformed' },
  ]);
  expect(urls).toHaveLength(1);
  expect(urls[0]).toContain('/v1/models');
  expect(urls.some((url) => url.includes('llm_model_capabilities'))).toBe(false);
});
