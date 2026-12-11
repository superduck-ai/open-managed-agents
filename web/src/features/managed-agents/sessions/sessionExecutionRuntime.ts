import type { EntityOption, I18nMsg } from '../types';

export const CLOUD_HARNESS_RUNTIME = 'cloud_harness';
export const BRAIN_RUNTIME = 'oma_brain_dsh';

export function hasSelectableExecutionRuntimes(available?: string[]) {
  return Boolean(available && available.length > 1);
}

export function executionRuntimeLabel(runtime: string | undefined | null, msg: I18nMsg) {
  if (runtime === CLOUD_HARNESS_RUNTIME) {
    return msg('managedAgents.sessions.harness.cloudHarness', 'Cloud Harness');
  }
  return msg('managedAgents.sessions.harness.omaBrainDsh', 'OMA Brain (DSH)');
}

export function executionRuntimeOptions(
  available: string[] | undefined,
  cloudEnvironment: boolean,
  msg: I18nMsg,
): EntityOption[] {
  const runtimes = (available ?? []).filter((runtime) => cloudEnvironment || runtime !== CLOUD_HARNESS_RUNTIME);
  return runtimes.map((runtime) => ({
    id: runtime,
    label: executionRuntimeLabel(runtime, msg),
    secondary: runtime,
  }));
}

export function resolveSelectedExecutionRuntime(
  current: string | undefined,
  available: string[] | undefined,
  defaultRuntime: string | undefined,
  cloudEnvironment: boolean,
) {
  const allowed = (available ?? []).filter((runtime) => cloudEnvironment || runtime !== CLOUD_HARNESS_RUNTIME);
  if (current && allowed.includes(current)) {
    return current;
  }
  if (defaultRuntime && allowed.includes(defaultRuntime)) {
    return defaultRuntime;
  }
  return allowed[0] ?? '';
}
