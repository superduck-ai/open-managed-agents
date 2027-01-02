import type { Context } from "@deepseek-ai/cordis";
import { HarnessError } from "@deepseek-ai/dsh-llm";
import { pluginRecordOf, type SessionEvent } from "@deepseek-ai/dsh-session";
import { approveToolCall } from "../runtime/tool-approvals.ts";
import type { CustomToolDefinition, ToolExecutionBridge } from "../runtime/contracts.ts";
import { toolText } from "../runtime/tools.ts";
import { object, type Payload } from "../json.ts";

export const name = "oma-custom-tools";
export const inject = ["tools"];

export interface Config {
  bridge: ToolExecutionBridge;
  customTools?: CustomToolDefinition[];
  reservedTools?: string[];
}

export const CUSTOM_TOOL_DEFAULT_ERROR = "Custom tool execution failed.";
export const CUSTOM_TOOL_RECORD = "plugin:oma/custom-tool";
const CUSTOM_TOOL_NAME_PATTERN = /^[A-Za-z0-9_-]{1,128}$/;
const CUSTOM_TOOL_ERROR_CODE = "CUSTOM_TOOL_ERROR";

class CustomToolResultError extends HarnessError {
  constructor(message: string) {
    super(message, CUSTOM_TOOL_ERROR_CODE);
  }
}

export function customToolCallIds(events: readonly SessionEvent[]): Set<string> {
  const ids = new Set<string>();
  for (const event of events) {
    const record = pluginRecordOf(event);
    if (record?.type !== CUSTOM_TOOL_RECORD) continue;
    const callId = object(record.data).callId;
    if (typeof callId === "string") ids.add(callId);
  }
  return ids;
}

export function validateCustomTools(value: unknown): asserts value is CustomToolDefinition[] | undefined {
  if (value === undefined) return;
  if (!Array.isArray(value)) throw new Error("Invalid launch custom tools");
  const seen = new Set<string>();
  for (const tool of value) {
    if (!tool || typeof tool !== "object" || Array.isArray(tool))
      throw new Error("Invalid launch custom tool");
    const candidate = tool as Record<string, unknown>;
    if (typeof candidate.name !== "string" || !CUSTOM_TOOL_NAME_PATTERN.test(candidate.name))
      throw new Error("Invalid custom tool name");
    const lower = candidate.name.toLowerCase();
    if (lower.startsWith("mcp__") || lower.startsWith("ant__") || lower === "askuserquestion" || lower === "requestoauth")
      throw new Error(`Reserved custom tool name: ${candidate.name}`);
    if (seen.has(lower))
      throw new Error(`Duplicate custom tool name: ${candidate.name}`);
    seen.add(lower);
    if (typeof candidate.description !== "string" || candidate.description.length < 1 || candidate.description.length > 1024)
      throw new Error(`Invalid custom tool description: ${candidate.name}`);
    const schema = candidate.input_schema;
    if (!schema || typeof schema !== "object" || Array.isArray(schema) || (schema as Record<string, unknown>).type !== "object")
      throw new Error(`Invalid custom tool input_schema: ${candidate.name}`);
  }
}

function matchesJsonType(type: unknown, value: unknown): boolean {
  switch (type) {
    case "object": return Boolean(value) && typeof value === "object" && !Array.isArray(value);
    case "array": return Array.isArray(value);
    case "string": return typeof value === "string";
    case "number": return typeof value === "number" && Number.isFinite(value);
    case "integer": return typeof value === "number" && Number.isInteger(value);
    case "boolean": return typeof value === "boolean";
    case "null": return value === null;
    default: return true;
  }
}

function validateCustomToolArgs(schema: Record<string, unknown>, value: unknown, path = ""): string | undefined {
  const label = path || "arguments";
  if (typeof schema.type === "string" && !matchesJsonType(schema.type, value))
    return `${label} must be ${schema.type}`;
  if (Array.isArray(schema.type) && !schema.type.some(t => matchesJsonType(t, value)))
    return `${label} must match one of [${schema.type.join(", ")}]`;
  if (value && typeof value === "object" && !Array.isArray(value)) {
    const record = value as Record<string, unknown>;
    if (Array.isArray(schema.required)) {
      for (const key of schema.required) {
        if (typeof key === "string" && (!Object.hasOwn(record, key) || record[key] === undefined))
          return `missing required property "${path ? `${path}.${key}` : key}"`;
      }
    }
    const props = schema.properties && typeof schema.properties === "object" && !Array.isArray(schema.properties)
      ? schema.properties as Record<string, unknown>
      : undefined;
    if (schema.additionalProperties === false) {
      for (const key of Object.keys(record)) {
        if (!props || !Object.hasOwn(props, key))
          return `unexpected property "${path ? `${path}.${key}` : key}"`;
      }
    }
    if (props) {
      for (const [key, childSchema] of Object.entries(props)) {
        if (!Object.hasOwn(record, key) || record[key] === undefined) continue;
        if (!childSchema || typeof childSchema !== "object" || Array.isArray(childSchema)) continue;
        const err = validateCustomToolArgs(childSchema as Record<string, unknown>, record[key], path ? `${path}.${key}` : key);
        if (err) return err;
      }
    }
  } else if (Array.isArray(value)) {
    if (typeof schema.minItems === "number" && value.length < schema.minItems)
      return `${label} must have at least ${schema.minItems} items`;
    if (typeof schema.maxItems === "number" && value.length > schema.maxItems)
      return `${label} must have at most ${schema.maxItems} items`;
    if (schema.items && typeof schema.items === "object" && !Array.isArray(schema.items)) {
      for (let i = 0; i < value.length; i++) {
        const err = validateCustomToolArgs(schema.items as Record<string, unknown>, value[i], `${path}[${i}]`);
        if (err) return err;
      }
    }
  }
  return undefined;
}

export function apply(ctx: Context, config: Config): void {
  const registered = new Set([
    ...ctx.tools.definitions().map(tool => tool.name.toLowerCase()),
    ...(config.reservedTools ?? []).map(name => name.toLowerCase()),
  ]);
  for (const tool of config.customTools ?? []) {
    const lower = tool.name.toLowerCase();
    if (registered.has(lower))
      throw new Error(`Custom tool name collides with registered tool: ${tool.name}`);
    registered.add(lower);
    ctx.tools.register({
      name: tool.name,
      description: tool.description,
      parameters: tool.input_schema,
      output: {
        schema: { type: "string" },
        render: (_args, value) => [{ type: "text", text: String(value) }],
      },
      isConcurrencySafe: (args) => validateCustomToolArgs(tool.input_schema, args) === undefined,
      finalizeContent: (_exec, result) =>
        result.isError && result.error?.info?.code === CUSTOM_TOOL_ERROR_CODE
          ? [{ type: "text", text: result.error.message }]
          : undefined,
      execute: async (args, exec) => {
        const violation = validateCustomToolArgs(tool.input_schema, args);
        if (violation)
          throw new Error(`Invalid arguments for custom tool ${tool.name}: ${violation}`);
        const decision = await approveToolCall(config.bridge, {
          callId: exec.callId, toolName: tool.name, input: args as Payload, available: true, kind: "custom_tool",
        }, exec.signal);
        exec.signal.throwIfAborted();
        if (!decision.allowed) throw new Error(decision.reason || "Custom tool use was denied");
        if (!decision.externalResult) throw new Error("Missing custom tool result");
        const text = toolText(decision.externalResult);
        if (decision.externalResult.isError) throw new CustomToolResultError(text || CUSTOM_TOOL_DEFAULT_ERROR);
        return text;
      },
    });
  }
}
