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
