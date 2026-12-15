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

test('a failed effort catalog stays unknown and a loaded catalog only lists returned levels', async () => {
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const url = String(input);
    if (url.includes('/v1/models')) {
      return jsonResponse({
        data: [
          { id: 'provider/model-one', display_name: 'Model One', api_backend: 'messages' },
          { id: 'provider/model-two', display_name: 'Model Two', api_backend: 'messages' },
        ],
      });
    }
    return jsonResponse({ error: 'unavailable' }, 503);
  }) as typeof fetch;

  const unavailable = await listCreateAgentModels('sample', 'org');
  expect(unavailable).toEqual([
    { id: 'provider/model-one', displayName: 'Model One', effortsKnown: false },
    { id: 'provider/model-two', displayName: 'Model Two', effortsKnown: false },
  ]);

  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const url = String(input);
    if (url.includes('/v1/models')) {
      return jsonResponse({
        data: [
          { id: 'provider/model-one', display_name: 'Model One', api_backend: 'messages' },
          { id: 'provider/model-two', display_name: 'Model Two', api_backend: 'messages' },
        ],
      });
    }
    return jsonResponse({
      models: [{ id: 'model-one', efforts: { messages: ['low', 'max'] } }],
    });
  }) as typeof fetch;

  const loaded = await listCreateAgentModels('sample', 'org');
  expect(loaded).toEqual([
    { id: 'provider/model-one', displayName: 'Model One', efforts: ['low', 'max'] },
    { id: 'provider/model-two', displayName: 'Model Two' },
  ]);
});

test('models without an organization do not ask for the effort catalog', async () => {
  const urls: string[] = [];
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    urls.push(String(input));
    return jsonResponse({
      data: [{ id: 'provider/model-one', display_name: 'Model One', api_backend: 'messages' }],
    });
  }) as typeof fetch;

  const models = await listCreateAgentModels('sample');
  expect(models).toEqual([{ id: 'provider/model-one', displayName: 'Model One' }]);
  expect(urls.some((url) => url.includes('llm_model_capabilities'))).toBe(false);
});
