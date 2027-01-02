import { isModelEffort, modelEffortLevels } from "./model-configs.ts";
import { MAX_MESSAGES_REQUEST_BODY_BYTES } from "./model-defaults.ts";
import type { CcrSubagentConfig } from "./ccrv2/contracts.ts";
import type { CustomToolDefinition, ToolPermissions } from "./runtime/contracts.ts";
import { validateCustomTools } from "./custom-tools/index.ts";
import { sessionBilling, type SessionBilling } from "./billing.ts";
import { sandboxToolDefinitions } from "./sandbox-tools/definitions.ts";
import { webToolDefinitions } from "./web-tools/definitions.ts";
import { portToolDefinition } from "./port-tools/definitions.ts";

import type { ImageInput } from "./llm-ai-sdk/images.ts";

export type ModelConfig = {
  image_input?: ImageInput;
  id: string;
  api_backend: "messages" | "chat_completions" | "responses";
  context_window?: number;
  max_output_tokens?: number;
  input_modalities?: ("text" | "image")[];
  efforts?: string[];
};

export interface Assignment {
  observability_enabled?: boolean;
  trace_export?: { content: boolean };
  registered_at?: number;
  session_id: string;
  worker_epoch: number;
  ingress_token: string;
  model_token: string;
  trace_parent?: string;
  mcp_config: unknown;
  external_mcp_config?: unknown;
  launch: {
    billing?: SessionBilling;
    version: number;
    model: string;
    model_effort?: string;
    models?: Record<string, ModelConfig>;
    work_dir: string;
    system: string;
    tools: string[];
    custom_tools?: CustomToolDefinition[];
    subagents?: CcrSubagentConfig;
    tool_permissions?: ToolPermissions;
    environment_prompt?: string;
    memory_catalog_prompt?: string;
    skills?: {
      name: string;
      description: string;
      path: string;
      version: string;
    }[];
  };
}
export function validateAssignment(a: Assignment): void {
  for (const key of [
    "session_id",
    "ingress_token",
    "model_token",
  ] as const) {
    if (typeof a[key] !== "string" || !a[key])
      throw new Error(`Missing assignment ${key}`);
  }
  if (!Number.isSafeInteger(a.worker_epoch) || a.worker_epoch <= 0)
    throw new Error("Invalid assignment epoch");
  if (![1, 2].includes(a.launch.version))
    throw new Error("Unsupported launch version");
  if (!a.launch.model || !a.launch.work_dir.startsWith("/"))
    throw new Error("Invalid launch model or work directory");
  assertOptionalModelEffort(a.launch.model_effort);
  validateModels(a.launch.models);
  const childTools = new Set([...sandboxToolDefinitions(), ...webToolDefinitions(), portToolDefinition()].map((tool) => tool.name));
  childTools.add("ask_user_question");
  if (!Array.isArray(a.launch.tools)
    || a.launch.tools.some((name) => !childTools.has(name)))
    throw new Error("Invalid launch tools");
  validateCustomTools(a.launch.custom_tools);
  sessionBilling(a.launch.billing);
  validateToolPermissions(a.launch.tool_permissions);
  const config = a.launch.subagents;
  if (config) {
    if (config.inlineAgents !== undefined && typeof config.inlineAgents !== "boolean")
      throw new Error("Invalid inlineAgents setting");
    if (config.agents !== undefined && !Array.isArray(config.agents))
      throw new Error("Invalid subagent definitions");
    const names = new Set<string>();
    for (const agent of config.agents ?? []) {
      if (!agent || typeof agent.name !== "string" || !agent.name || names.has(agent.name)
        || typeof agent.description !== "string" || typeof agent.systemPrompt !== "string"
        || (agent.model !== undefined && (typeof agent.model !== "string" || !agent.model))
        || (agent.effort !== undefined && !isModelEffort(agent.effort))
        || (agent.tools !== undefined && (!Array.isArray(agent.tools)
          || agent.tools.some((name) => !childTools.has(name)))))
        throw new Error("Invalid subagent definition");
      names.add(agent.name);
    }
    if (names.size > 20 || (config.inlineAgents === false && !names.size))
      throw new Error("Subagents require 1–20 predefined agents when inline agents are disabled");
  }
}

function assertOptionalModelEffort(value: unknown): void {
  if (value !== undefined && !isModelEffort(value)) throw new Error("Invalid model effort");
}

export function validateToolPermissions(permissions: unknown): asserts permissions is ToolPermissions | undefined {
  if (permissions !== undefined && (!permissions || typeof permissions !== "object" || Array.isArray(permissions)
    || Object.values(permissions).some((policy) => !["allow", "ask", "deny"].includes(policy))))
    throw new Error("Invalid launch tool permissions");
}

export function validateModels(value: unknown): asserts value is Record<string, ModelConfig> | undefined {
  if (value === undefined) return;
  if (!value || typeof value !== "object" || Array.isArray(value)) throw new Error("Invalid model catalog");
  for (const [key, model] of Object.entries(value)) {
    if (
      !key ||
      !model ||
      typeof model !== "object" ||
      Array.isArray(model) ||
      typeof model.id !== "string" ||
      !model.id ||
      !["messages", "chat_completions", "responses"].includes(model.api_backend)
    )
      throw new Error("Invalid model catalog");
    for (const capacity of [model.context_window, model.max_output_tokens]) {
      if (capacity !== undefined && (!Number.isSafeInteger(capacity) || capacity <= 0))
        throw new Error("Invalid model capacity");
    }
    if (model.image_input !== undefined && (!model.image_input || typeof model.image_input !== "object" || Array.isArray(model.image_input)
      || Object.values(model.image_input).some(value => !Number.isSafeInteger(value) || (value as number) < 0 || (value as number) > MAX_MESSAGES_REQUEST_BODY_BYTES)))
      throw new Error("Invalid image input limits");
    const inputs = model.input_modalities;
    if (
      inputs !== undefined &&
      (!Array.isArray(inputs) ||
        inputs.length === 0 ||
        inputs.length > 2 ||
        new Set(inputs).size !== inputs.length ||
        inputs.some((input) => input !== "text" && input !== "image"))
    )
      throw new Error("Invalid model input modalities");
    const efforts = model.efforts;
    if (
      efforts !== undefined &&
      (!Array.isArray(efforts) ||
        efforts.length === 0 ||
        efforts.length > modelEffortLevels.length ||
        new Set(efforts).size !== efforts.length ||
        efforts.some((level) => !isModelEffort(level)))
    )
      throw new Error("Invalid model effort");
  }
}
