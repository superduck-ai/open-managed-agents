import { ReasoningEffortId, type LlmCallConfig, type LlmModelReasoningInfo, type LlmResolvedModelInfo } from "@deepseek-ai/dsh-llm";
import type { Assignment, ModelConfig } from "./assignment.ts";
import { DEFAULT_CONTEXT_WINDOW, DEFAULT_MAX_OUTPUT_TOKENS } from "./model-defaults.ts";

export const modelEffortLevels = ["low", "medium", "high", "xhigh", "max"] as const;

export function isModelEffort(value: unknown): value is (typeof modelEffortLevels)[number] {
  return typeof value === "string" && (modelEffortLevels as readonly string[]).includes(value);
}

function modelConfig(assignment: Assignment | undefined, model: string): ModelConfig | undefined {
  const models = assignment?.launch.models;
  return models && Object.hasOwn(models, model) ? models[model] : undefined;
}

function allowedEfforts(efforts: readonly string[] | undefined): string[] {
  return (efforts ?? []).filter((level) => isModelEffort(level));
}

function modelReasoning(efforts: readonly string[] | undefined): LlmModelReasoningInfo | undefined {
  const allowed = allowedEfforts(efforts);
  return allowed.length ? { efforts: allowed.map((level) => ({ id: ReasoningEffortId(level), name: level })) } : undefined;
}

export function omaModelInfo(assignment: Assignment | undefined, provider: string, model: string): LlmResolvedModelInfo {
  const config = modelConfig(assignment, model);
  const reasoning = modelReasoning(config?.efforts);
  return { provider, id: model, name: model,
    ...(reasoning ? { reasoning } : {}),
    inputModalities: config?.input_modalities ?? ["text"],
    context: { contextWindow: config?.context_window ?? DEFAULT_CONTEXT_WINDOW },
    ...(config?.max_output_tokens === undefined ? {} : { defaultMaxTokens: config.max_output_tokens }) };
}

export function selectedModel(config: { provider: string; model: string; reasoningEffort?: LlmCallConfig["reasoningEffort"] }) {
  return { provider: config.provider, model: config.model, ...(config.reasoningEffort ? { reasoningEffort: config.reasoningEffort } : {}) };
}

export function reasoningEffortFor(effort: string | undefined, allowed: readonly string[] | undefined) {
  return effort !== undefined && allowedEfforts(allowed).includes(effort) ? ReasoningEffortId(effort) : undefined;
}

export function configureOmaModel(assignment: Assignment, provider: string, call: LlmCallConfig): LlmCallConfig {
  return applyModelEffort(
    { ...call, provider, maxTokens: modelConfig(assignment, call.model)?.max_output_tokens ?? DEFAULT_MAX_OUTPUT_TOKENS },
    assignment.launch.model_effort,
    modelConfig(assignment, call.model)?.efforts,
  );
}

export function applyModelEffort(call: LlmCallConfig, effort: string | undefined, allowed: readonly string[] | undefined): LlmCallConfig {
  const reasoningEffort = reasoningEffortFor(effort, allowed);
  if (reasoningEffort !== undefined) return { ...call, reasoningEffort };
  if (call.reasoningEffort === undefined) return call;
  const rest = { ...call };
  delete rest.reasoningEffort;
  return rest;
}
