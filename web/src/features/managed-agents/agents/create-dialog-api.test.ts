import '../../../test/setup';
import { afterEach, expect, test } from 'bun:test';
import { cancelScopeRequests, setConsoleRequestContext } from '../../../shared/api/client';
import { listCreateAgentModels } from './create-dialog-api';

const originalFetch = globalThis.fetch;

afterEach(() => {
  globalThis.fetch = originalFetch;
  setConsoleRequestContext({});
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

test('preserves X-Organization-UUID alongside X-Workspace-ID when listing models in a switched organization', async () => {
  setConsoleRequestContext({
    organizationUuid: 'org-switched-123',
    workspaceId: 'ws-default',
    csrfToken: 'csrf-switched',
  });
  let capturedHeaders: Headers | null = null;
  globalThis.fetch = (async (_input: RequestInfo | URL, init?: RequestInit) => {
    capturedHeaders = new Headers(init?.headers);
    return jsonResponse({
      data: [{ id: 'claude-sonnet-4-6', display_name: 'Claude Sonnet 4.6' }],
    });
  }) as typeof fetch;

  const models = await listCreateAgentModels('ws-target-456');
  expect(models).toEqual([{ id: 'claude-sonnet-4-6', displayName: 'Claude Sonnet 4.6' }]);
  expect(capturedHeaders?.get('x-organization-uuid')).toBe('org-switched-123');
  expect(capturedHeaders?.get('x-workspace-id')).toBe('ws-target-456');
  expect(capturedHeaders?.get('x-csrf-token')).toBe('csrf-switched');
  expect(capturedHeaders?.get('anthropic-version')).toBe('2023-06-01');
});

test('normalizes an unconfigured model catalog as HTTP 503', async () => {
  globalThis.fetch = (async () =>
    jsonResponse(
      {
        error: {
          type: 'api_error',
          message: 'This workspace has no LLM provider configured',
        },
      },
      503,
    )) as typeof fetch;

  await expect(listCreateAgentModels('unconfigured')).rejects.toEqual({
    status: 503,
    code: 'api_error',
    message: 'This workspace has no LLM provider configured',
  });
});

test('rejects stalled /v1/models requests when timeout elapses', async () => {
  globalThis.fetch = ((_input: RequestInfo | URL, init?: RequestInit) =>
    new Promise<Response>((_resolve, reject) => {
      init?.signal?.addEventListener('abort', () => {
        reject(init.signal?.reason ?? new DOMException('Timed out', 'TimeoutError'));
      });
    })) as typeof fetch;

  await expect(listCreateAgentModels('ws-timeout', 15)).rejects.toThrow();
});

test('aborts in-flight /v1/models request when workspace scope is canceled', async () => {
  setConsoleRequestContext({ organizationUuid: 'org-1', workspaceId: 'ws-1' });
  let capturedSignal: AbortSignal | null | undefined;
  globalThis.fetch = ((_input: RequestInfo | URL, init?: RequestInit) => {
    capturedSignal = init?.signal;
    return new Promise<Response>((_resolve, reject) => {
      init?.signal?.addEventListener('abort', () => {
        reject(init.signal?.reason ?? new DOMException('Aborted', 'AbortError'));
      });
    });
  }) as typeof fetch;

  const pending = listCreateAgentModels('ws-1');
  expect(capturedSignal?.aborted).toBe(false);
  cancelScopeRequests();
  await expect(pending).rejects.toThrow();
  expect(capturedSignal?.aborted).toBe(true);
});
