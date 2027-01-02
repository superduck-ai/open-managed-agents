import type { Context } from "@deepseek-ai/cordis";
import { HarnessError } from "@deepseek-ai/dsh-llm";
import { pluginRecordOf, type SessionEvent } from "@deepseek-ai/dsh-session";
import { ToolArgsError } from "@deepseek-ai/dsh-tools";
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
    const descLen = typeof candidate.description === "string" ? Array.from(candidate.description).length : 0;
    if (descLen < 1 || descLen > 1024)
      throw new Error(`Invalid custom tool description: ${candidate.name}`);
    const schema = candidate.input_schema;
    if (!isPlainRecord(schema) || schema.type !== "object")
      throw new Error(`Invalid custom tool input_schema: ${candidate.name}`);
    if (Object.keys(schema).some(key => key !== "properties" && key.toLowerCase() === "properties"))
      throw new Error(`Invalid custom tool input_schema: ${candidate.name}`);
  }
}

function isPlainRecord(value: unknown): value is Record<string, unknown> {
  return Boolean(value) && typeof value === "object" && !Array.isArray(value);
}

function matchesJsonType(type: unknown, value: unknown): boolean {
  switch (type) {
    case "object": return isPlainRecord(value);
    case "array": return Array.isArray(value);
    case "string": return typeof value === "string";
    case "number": return typeof value === "number" && Number.isFinite(value);
    case "integer": return typeof value === "number" && Number.isInteger(value);
    case "boolean": return typeof value === "boolean";
    case "null": return value === null;
    default: return true;
  }
}

function validateObjectArgs(schema: Record<string, unknown>, record: Record<string, unknown>, path: string): string | undefined {
  if (Array.isArray(schema.required)) {
    for (const key of schema.required) {
      if (typeof key === "string" && (!Object.hasOwn(record, key) || record[key] === undefined))
        return `missing required property "${path ? `${path}.${key}` : key}"`;
    }
  }
  const props = isPlainRecord(schema.properties) ? schema.properties : undefined;
  const patternEntries: [RegExp, Record<string, unknown>][] = [];
  let patternCompileFailed = false;
  if (isPlainRecord(schema.patternProperties)) {
    for (const [pattern, child] of Object.entries(schema.patternProperties)) {
      if (!isPlainRecord(child)) continue;
      try { patternEntries.push([new RegExp(pattern), child]); }
      catch { patternCompileFailed = true; }
    }
  }
  for (const [key, val] of Object.entries(record)) {
    if (val === undefined) continue;
    const childPath = path ? `${path}.${key}` : key;
    const inProps = Boolean(props && Object.hasOwn(props, key));
    if (inProps && isPlainRecord(props![key])) {
      const err = validateCustomToolArgs(props![key], val, childPath);
      if (err) return err;
    }
    let matchedPattern = false;
    for (const [re, patSchema] of patternEntries) {
      if (!re.test(key)) continue;
      matchedPattern = true;
      const err = validateCustomToolArgs(patSchema, val, childPath);
      if (err) return err;
    }
    if (schema.additionalProperties === false && !inProps && !matchedPattern && !patternCompileFailed)
      return `unexpected property "${childPath}"`;
  }
  return undefined;
}

function validateArrayArgs(schema: Record<string, unknown>, value: unknown[], path: string): string | undefined {
  const label = path || "arguments";
  if (typeof schema.minItems === "number" && value.length < schema.minItems)
    return `${label} must have at least ${schema.minItems} items`;
  if (typeof schema.maxItems === "number" && value.length > schema.maxItems)
    return `${label} must have at most ${schema.maxItems} items`;
  let itemsStart = 0;
  if (Array.isArray(schema.prefixItems)) {
    itemsStart = schema.prefixItems.length;
    for (let i = 0; i < Math.min(value.length, itemsStart); i++) {
      const prefixSchema = schema.prefixItems[i];
      if (!isPlainRecord(prefixSchema)) continue;
      const err = validateCustomToolArgs(prefixSchema, value[i], `${path}[${i}]`);
      if (err) return err;
    }
  }
  if (schema.items === false && value.length > itemsStart)
    return `${label} must have at most ${itemsStart} items`;
  if (Array.isArray(schema.items)) {
    const tupleLen = schema.items.length;
    for (let i = 0; i < Math.min(value.length, tupleLen); i++) {
      const itemSchema = schema.items[i];
      if (!isPlainRecord(itemSchema)) continue;
      const err = validateCustomToolArgs(itemSchema, value[i], `${path}[${i}]`);
      if (err) return err;
    }
    if (schema.additionalItems === false && value.length > tupleLen)
      return `${label} must have at most ${tupleLen} items`;
    if (isPlainRecord(schema.additionalItems)) {
      for (let i = tupleLen; i < value.length; i++) {
        const err = validateCustomToolArgs(schema.additionalItems, value[i], `${path}[${i}]`);
        if (err) return err;
      }
    }
  } else if (isPlainRecord(schema.items)) {
    for (let i = itemsStart; i < value.length; i++) {
      const err = validateCustomToolArgs(schema.items, value[i], `${path}[${i}]`);
      if (err) return err;
    }
  }
  return undefined;
}

function jsonValuesEqual(a: unknown, b: unknown): boolean {
  if (Object.is(a, b)) return true;
  if (Array.isArray(a) && Array.isArray(b))
    return a.length === b.length && a.every((item, i) => jsonValuesEqual(item, b[i]));
  if (isPlainRecord(a) && isPlainRecord(b)) {
    const keysA = Object.keys(a);
    const keysB = Object.keys(b);
    return keysA.length === keysB.length && keysA.every(key => Object.hasOwn(b, key) && jsonValuesEqual(a[key], b[key]));
  }
  return false;
}

export function validateCustomToolArgs(schema: Record<string, unknown>, value: unknown, path = ""): string | undefined {
  const label = path || "arguments";
  if (typeof schema.type === "string" && !matchesJsonType(schema.type, value))
    return `${label} must be ${schema.type}`;
  if (Array.isArray(schema.type) && !schema.type.some(t => matchesJsonType(t, value)))
    return `${label} must match one of [${schema.type.join(", ")}]`;
  if (Array.isArray(schema.enum) && !schema.enum.some(choice => jsonValuesEqual(choice, value)))
    return `${label} must be one of the allowed values`;
  if (isPlainRecord(value)) return validateObjectArgs(schema, value, path);
  if (Array.isArray(value)) return validateArrayArgs(schema, value, path);
  return undefined;
}

export function validateCustomToolRawArgs(schema: Record<string, unknown>, raw: unknown): string | undefined {
  let parsed: unknown;
  try { parsed = typeof raw === "string" ? (raw ? JSON.parse(raw) : {}) : raw; }
  catch { return "arguments must be valid JSON"; }
  return validateCustomToolArgs(schema, parsed);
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
      isConcurrencySafe: () => true,
      finalizeContent: (_exec, result) =>
        result.isError && result.error?.info?.code === CUSTOM_TOOL_ERROR_CODE
          ? [{ type: "text", text: result.error.message }]
          : undefined,
      execute: async (args, exec) => {
        const violation = validateCustomToolArgs(tool.input_schema, args);
        if (violation)
          throw new ToolArgsError([violation]);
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
