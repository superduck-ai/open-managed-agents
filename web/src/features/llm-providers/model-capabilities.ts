import type { InputModality, ModelCapability } from './api';

export type ModelCapabilityIndex = ReadonlyMap<string, ModelCapability>;

const DEFAULT_CONTEXT_WINDOW = 262144;
const DEFAULT_MAX_OUTPUT_TOKENS = 32768;
const DEFAULT_INPUT_MODALITIES: InputModality[] = ['text'];

export function modelCapabilityIndex(models: ModelCapability[] | undefined): ModelCapabilityIndex {
  return new Map((models ?? []).map((model) => [model.id, model]));
}

export function recommendedCapabilities(
  index: ModelCapabilityIndex | undefined,
  modelId: string,
  capacityConfigured = false,
) {
  const recommended = index?.get(modelId.trim());
  const capacity = capacityConfigured ? undefined : recommended;
  return {
    contextWindow: capacity?.context_window ?? DEFAULT_CONTEXT_WINDOW,
    maxOutputTokens: capacity?.max_output_tokens ?? DEFAULT_MAX_OUTPUT_TOKENS,
    inputModalities: recommended?.input_modalities ?? DEFAULT_INPUT_MODALITIES,
  };
}

export function formatTokenHint(value: number): string {
  for (const [unit, suffix] of [
    [1000000, 'M'],
    [1000, 'K'],
  ] as const) {
    if (value % unit === 0) return `${value / unit}${suffix}`;
  }
  return String(value);
}
