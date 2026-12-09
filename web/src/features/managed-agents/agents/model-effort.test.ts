import { expect, test } from 'bun:test';
import { catalogEffortsFor, effortChoices, modelOptionKeepsEffort, type AgentEffortCatalog } from './model-effort';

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

test('a stored effort stays visible when the catalog omits it', () => {
  expect(effortChoices(undefined, 'max')).toEqual(['max']);
  expect(effortChoices(['low', 'high'], 'max')).toEqual(['low', 'high', 'max']);
  expect(effortChoices(['low', 'high'], 'low')).toEqual(['low', 'high']);
  expect(effortChoices(undefined, undefined)).toEqual([]);
});

test('an unknown catalog keeps a stored effort and a loaded catalog drops an unlisted one', () => {
  expect(modelOptionKeepsEffort({ effortsKnown: false }, 'low')).toBe(true);
  expect(modelOptionKeepsEffort({ efforts: ['high'] }, 'low')).toBe(false);
  expect(modelOptionKeepsEffort({ efforts: ['low', 'high'] }, 'low')).toBe(true);
  expect(modelOptionKeepsEffort({}, 'low')).toBe(false);
  expect(modelOptionKeepsEffort({ effortsKnown: false }, undefined)).toBe(false);
});
