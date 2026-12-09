import { expect, test } from 'bun:test';
import { catalogEffortsFor, type AgentEffortCatalog } from './model-effort';

const catalog = new Map<string, AgentEffortCatalog>([
  [
    'glm-5.3-flash',
    {
      messages: ['low', 'high', 'max'],
      chat_completions: ['low', 'high', 'xhigh', 'max'],
    },
  ],
]);

test('catalog efforts follow the model route backend', () => {
  expect(catalogEffortsFor('provider/glm-5.3-flash', 'messages', catalog)).toEqual(['low', 'high', 'max']);
  expect(catalogEffortsFor('provider/glm-5.3-flash', 'chat_completions', catalog)).toEqual([
    'low',
    'high',
    'xhigh',
    'max',
  ]);
  expect(catalogEffortsFor('provider/glm-5.3-flash', 'responses', catalog)).toBeUndefined();
  expect(catalogEffortsFor('provider/glm-5.3-flash', undefined, catalog)).toBeUndefined();
});
