import { expect, test } from 'bun:test';
import {
  agentEffortLevels,
  effortChoices,
  isUnsupportedStoredEffort,
  modelOptionKeepsEffort,
  parseModelEffort,
} from './model-effort';

test('parseModelEffort rejects invalid payloads and preserves supported and unknown shapes', () => {
  expect(parseModelEffort(undefined)).toBeUndefined();
  expect(parseModelEffort(null)).toBeUndefined();
  expect(parseModelEffort('unknown')).toBeUndefined();
  expect(parseModelEffort({ status: 'other' })).toBeUndefined();
  expect(parseModelEffort({ status: 'supported' })).toBeUndefined();
  expect(parseModelEffort({ status: 'supported', levels: [] })).toBeUndefined();
  expect(parseModelEffort({ status: 'supported', levels: ['turbo'] })).toBeUndefined();

  expect(parseModelEffort({ status: 'unknown' })).toEqual({ status: 'unknown' });
  expect(parseModelEffort({ status: 'supported', levels: ['low', 'high', 'low', 'turbo'] })).toEqual({
    status: 'supported',
    levels: ['low', 'high'],
  });
});

test('effortChoices exposes all levels for unknown models and preserves stored conflicts for supported models', () => {
  expect(effortChoices(undefined, undefined)).toEqual([]);
  expect(effortChoices(undefined, 'max')).toEqual(['max']);
  expect(effortChoices({ status: 'supported', levels: ['low', 'high'] }, 'max')).toEqual(['low', 'high', 'max']);
  expect(effortChoices({ status: 'supported', levels: ['low', 'high'] }, 'low')).toEqual(['low', 'high']);
  expect(effortChoices({ status: 'unknown' }, undefined)).toEqual([...agentEffortLevels]);
  expect(effortChoices({ status: 'unknown' }, 'high')).toEqual([...agentEffortLevels]);
});

test('isUnsupportedStoredEffort flags only stored levels outside a supported catalog list', () => {
  expect(isUnsupportedStoredEffort({ status: 'supported', levels: ['low', 'high'] }, 'max')).toBe(true);
  expect(isUnsupportedStoredEffort({ status: 'supported', levels: ['low', 'high'] }, 'low')).toBe(false);
  expect(isUnsupportedStoredEffort({ status: 'supported', levels: ['low', 'high'] }, undefined)).toBe(false);
  expect(isUnsupportedStoredEffort({ status: 'unknown' }, 'high')).toBe(false);
  expect(isUnsupportedStoredEffort(undefined, 'high')).toBe(false);
});

test('modelOptionKeepsEffort preserves effort for unknown, absent, and matching supported models', () => {
  expect(modelOptionKeepsEffort({ effort: { status: 'supported', levels: ['high'] } }, 'low')).toBe(false);
  expect(modelOptionKeepsEffort({ effort: { status: 'unknown' } }, undefined)).toBe(false);
  expect(modelOptionKeepsEffort({ effort: { status: 'supported', levels: ['low', 'high'] } }, 'low')).toBe(true);
  expect(modelOptionKeepsEffort({ effort: { status: 'unknown' } }, 'high')).toBe(true);
  expect(modelOptionKeepsEffort({}, 'high')).toBe(true);
});
