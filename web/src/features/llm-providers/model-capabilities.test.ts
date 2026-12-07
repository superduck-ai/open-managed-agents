import { expect, test } from 'bun:test';
import { parseContextWindow } from './ProviderModelsEditor';
import { formatTokenHint, modelCapabilityIndex, recommendedCapabilities } from './model-capabilities';

test('falls back to platform defaults for unknown models', () => {
  const index = modelCapabilityIndex([{ id: 'glm-5.3', context_window: 1000000 }]);
  expect(recommendedCapabilities(index, 'unknown')).toEqual({
    contextWindow: 262144,
    maxOutputTokens: 32768,
    inputModalities: ['text'],
  });
  expect(recommendedCapabilities(index, ' glm-5.3 ')).toEqual({
    contextWindow: 1000000,
    maxOutputTokens: 32768,
    inputModalities: ['text'],
  });
});

test('falls back to platform capacity defaults once either capacity is configured', () => {
  const index = modelCapabilityIndex([
    { id: 'glm-5.3', context_window: 1000000, max_output_tokens: 131072, input_modalities: ['text', 'image'] },
  ]);
  expect(recommendedCapabilities(index, 'glm-5.3', true)).toEqual({
    contextWindow: 262144,
    maxOutputTokens: 32768,
    inputModalities: ['text', 'image'],
  });
});

test('formats token hints that parse back to the original value', () => {
  const values = [1000000, 1048576, 384000, 262144, 204800, 32768, 131072, 1500];
  expect(values.map(formatTokenHint)).toEqual(['1M', '1048576', '384K', '262144', '204800', '32768', '131072', '1500']);
  expect(values.map((value) => parseContextWindow(formatTokenHint(value)))).toEqual(values);
});

test('only exact HTTPS gateway hosts get the scoped recommendation', () => {
  const models = [{ id: 'manual', context_window: 1000000 }];
  const host = 'narrows-gateway.test.seewo.com';
  const modelsByHost = {
    [host]: [{ id: 'flash-0731', context_window: 1048576, max_output_tokens: 393216 }],
  };
  for (const protocol of ['http', 'https']) {
    for (const hostname of [host, host.toUpperCase(), `${host}.example`, `other.${host}`]) {
      for (const suffix of ['', ':443/v1', '/tenant/v1']) {
        const index = modelCapabilityIndex(models, modelsByHost, `${protocol}://${hostname}${suffix}`);
        const scoped = protocol === 'https' && hostname.toLowerCase() === host;
        expect(recommendedCapabilities(index, 'flash-0731')).toMatchObject({
          contextWindow: scoped ? 1048576 : 262144,
          maxOutputTokens: scoped ? 393216 : 32768,
        });
        expect(recommendedCapabilities(index, 'flash-0731', true).maxOutputTokens).toBe(32768);
        expect(recommendedCapabilities(index, 'flash').maxOutputTokens).toBe(32768);
        expect(recommendedCapabilities(index, 'manual').contextWindow).toBe(1000000);
      }
    }
  }
});
