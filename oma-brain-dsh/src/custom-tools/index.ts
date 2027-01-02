import type { Context } from "@deepseek-ai/cordis";
import { HarnessError } from "@deepseek-ai/dsh-llm";
import { pluginRecordOf, type SessionEvent } from "@deepseek-ai/dsh-session";
import { ToolArgsError } from "@deepseek-ai/dsh-tools";
import AjvDraft7, { type ErrorObject, type ValidateFunction } from "ajv";
import Ajv2020 from "ajv/dist/2020.js";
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
export const TOOL_ARGS_ERROR_RECORD = "plugin:oma/tool-args-error";
export const STEP_EXTERNAL_CALLS_RECORD = "plugin:oma/step-external-calls";
const CUSTOM_TOOL_NAME_PATTERN = /^[A-Za-z0-9_-]{1,128}$/;
const CUSTOM_TOOL_ERROR_CODE = "CUSTOM_TOOL_ERROR";
const RESERVED_CUSTOM_TOOL_NAMES = new Set([
  "askuserquestion",
  "ask_user_question",
  "requestoauth",
  "request_oauth",
]);
const DRAFT_07_DIALECTS = new Set([
  "http://json-schema.org/draft-07/schema",
  "http://json-schema.org/draft-07/schema#",
  "https://json-schema.org/draft-07/schema",
  "https://json-schema.org/draft-07/schema#",
]);
const DRAFT_2020_DIALECTS = new Set([
  "https://json-schema.org/draft/2020-12/schema",
  "https://json-schema.org/draft/2020-12/schema#",
  "http://json-schema.org/draft/2020-12/schema",
  "http://json-schema.org/draft/2020-12/schema#",
]);

let ajv2020Instance: Ajv2020 | undefined;
let ajvDraft7Instance: AjvDraft7 | undefined;

function getAjv2020(): Ajv2020 {
  return (ajv2020Instance ??= new Ajv2020({ strict: false, allErrors: false }));
}

function getAjvDraft7(): AjvDraft7 {
  return (ajvDraft7Instance ??= new AjvDraft7({ strict: false, allErrors: false }));
}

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

function isPlainRecord(value: unknown): value is Record<string, unknown> {
  return Boolean(value) && typeof value === "object" && !Array.isArray(value);
}

export function compileCustomToolSchema(schema: Record<string, unknown>): ValidateFunction {
  const dialect = schema.$schema;
  let ajv: Ajv2020 | AjvDraft7;
  let target: Record<string, unknown> = schema;
  if (dialect === undefined) {
    ajv = getAjv2020();
  } else if (typeof dialect === "string" && DRAFT_07_DIALECTS.has(dialect)) {
    ajv = getAjvDraft7();
    if (dialect !== "http://json-schema.org/draft-07/schema#") {
      target = { ...schema, $schema: "http://json-schema.org/draft-07/schema#" };
    }
  } else if (typeof dialect === "string" && DRAFT_2020_DIALECTS.has(dialect)) {
    ajv = getAjv2020();
    if (dialect !== "https://json-schema.org/draft/2020-12/schema") {
      target = { ...schema, $schema: "https://json-schema.org/draft/2020-12/schema" };
    }
  } else {
    throw new Error(`Unsupported JSON Schema dialect: ${String(dialect)}`);
  }
  const schemaId = typeof target.$id === "string" ? target.$id : undefined;
  if (schemaId) ajv.removeSchema(schemaId);
  try {
    return ajv.compile(target);
  } finally {
    if (schemaId) ajv.removeSchema(schemaId);
    ajv.removeSchema(target);
  }
}

function formatValidationError(error: ErrorObject | undefined): string {
  if (!error) return "arguments failed schema validation";
  const path = error.instancePath ? error.instancePath.slice(1).replaceAll("/", ".") : "arguments";
  return error.message ? `${path} ${error.message}` : `${path} is invalid`;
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
    if (lower.startsWith("mcp__") || lower.startsWith("ant__") || RESERVED_CUSTOM_TOOL_NAMES.has(lower))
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
    try {
      compileCustomToolSchema(schema);
    } catch {
      throw new Error(`Invalid custom tool input_schema: ${candidate.name}`);
    }
  }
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
    const validate = compileCustomToolSchema(tool.input_schema);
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
        if (!validate(args))
          throw new ToolArgsError([formatValidationError(validate.errors?.[0])]);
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
