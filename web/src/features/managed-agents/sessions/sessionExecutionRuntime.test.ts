import { describe, expect, it } from 'bun:test';
import { createManagedEntityBody } from '../api';
import { initialFormValues } from '../resources/model';
import type { I18nMsg } from '../types';
import {
  BRAIN_RUNTIME,
  CLOUD_HARNESS_RUNTIME,
  executionRuntimeLabel,
  executionRuntimeOptions,
  hasSelectableExecutionRuntimes,
  resolveSelectedExecutionRuntime,
} from './sessionExecutionRuntime';

const msg: I18nMsg = (_id, fallback) => fallback;

describe('sessionExecutionRuntime', () => {
  it('detects when multiple runtimes are selectable', () => {
    expect(hasSelectableExecutionRuntimes(undefined)).toBe(false);
    expect(hasSelectableExecutionRuntimes([BRAIN_RUNTIME])).toBe(false);
    expect(hasSelectableExecutionRuntimes([CLOUD_HARNESS_RUNTIME, BRAIN_RUNTIME])).toBe(true);
  });

  it('filters out cloud_harness for non-cloud environments and resolves defaults', () => {
    const available = [CLOUD_HARNESS_RUNTIME, BRAIN_RUNTIME];
    expect(executionRuntimeOptions(available, true, msg).map((option) => option.id)).toEqual([
      CLOUD_HARNESS_RUNTIME,
      BRAIN_RUNTIME,
    ]);
    expect(executionRuntimeOptions(available, false, msg).map((option) => option.id)).toEqual([BRAIN_RUNTIME]);
    expect(resolveSelectedExecutionRuntime('', available, CLOUD_HARNESS_RUNTIME, true)).toBe(CLOUD_HARNESS_RUNTIME);
    expect(resolveSelectedExecutionRuntime(CLOUD_HARNESS_RUNTIME, available, CLOUD_HARNESS_RUNTIME, false)).toBe(
      BRAIN_RUNTIME,
    );
    expect(resolveSelectedExecutionRuntime(BRAIN_RUNTIME, available, CLOUD_HARNESS_RUNTIME, true)).toBe(BRAIN_RUNTIME);
  });

  it('formats labels and includes execution_runtime in session create payload when selected', () => {
    expect(executionRuntimeLabel(CLOUD_HARNESS_RUNTIME, msg)).toBe('Cloud Harness');
    expect(executionRuntimeLabel(BRAIN_RUNTIME, msg)).toBe('OMA Brain (DSH)');
    expect(executionRuntimeLabel('', msg)).toBe('OMA Brain (DSH)');

    const base = {
      ...initialFormValues('sessions'),
      agentId: 'agent_1',
      environmentId: 'env_1',
    };
    expect(createManagedEntityBody('sessions', base)).not.toHaveProperty('execution_runtime');
    expect(createManagedEntityBody('sessions', { ...base, executionRuntime: BRAIN_RUNTIME })).toMatchObject({
      execution_runtime: BRAIN_RUNTIME,
    });
    expect(createManagedEntityBody('sessions', { ...base, executionRuntime: CLOUD_HARNESS_RUNTIME })).toMatchObject({
      execution_runtime: CLOUD_HARNESS_RUNTIME,
    });
  });
});
