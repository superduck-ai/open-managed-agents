import type { Context } from "@deepseek-ai/cordis";
import { approveToolCall } from "../runtime/tool-approvals.ts";
import type { CustomToolDefinition, ToolExecutionBridge } from "../runtime/contracts.ts";
import type { Payload } from "../json.ts";

export type { CustomToolDefinition };

export const name = "oma-custom-tools";
export const inject = ["tools"];

export interface Config {
  bridge: ToolExecutionBridge;
  customTools?: CustomToolDefinition[];
}

const CUSTOM_TOOL_NAME_PATTERN = /^[A-Za-z0-9_-]{1,128}$/;

const RESERVED_CUSTOM_TOOL_NAMES = new Set([
  "bash",
  "read",
  "write",
  "edit",
  "multiedit",
  "glob",
  "grep",
  "web_search",
  "websearch",
  "web_fetch",
  "webfetch",
  "ask_user_question",
  "askuserquestion",
  "get_port_url",
  "requestoauth",
  "request_oauth",
  "run_code",
  "skill",
  "subagent",
  "list_agents",
  "send_message",
  "interrupt_agent",
  "list_subagent_models",
  "todo_write",
]);

export function validateCustomTools(value: unknown): asserts value is CustomToolDefinition[] | undefined {
  if (value === undefined) return;
  if (!Array.isArray(value)) throw new Error("Invalid launch custom tools");
  const seen = new Set<string>();
  for (const tool of value) {
    if (!tool || typeof tool !== "object" || Array.isArray(tool)) {
      throw new Error("Invalid launch custom tool");
    }
    const candidate = tool as Record<string, unknown>;
    if (typeof candidate.name !== "string" || !CUSTOM_TOOL_NAME_PATTERN.test(candidate.name)) {
      throw new Error("Invalid custom tool name");
    }
    const lower = candidate.name.toLowerCase();
    if (lower.startsWith("mcp__") || lower.startsWith("ant__") || RESERVED_CUSTOM_TOOL_NAMES.has(lower)) {
      throw new Error(`Reserved custom tool name: ${candidate.name}`);
    }
    if (seen.has(candidate.name)) {
      throw new Error(`Duplicate custom tool name: ${candidate.name}`);
    }
    seen.add(candidate.name);
    if (typeof candidate.description !== "string" || candidate.description.length < 1 || candidate.description.length > 1024) {
      throw new Error(`Invalid custom tool description: ${candidate.name}`);
    }
    const schema = candidate.input_schema;
    if (!schema || typeof schema !== "object" || Array.isArray(schema) || (schema as Record<string, unknown>).type !== "object") {
      throw new Error(`Invalid custom tool input_schema: ${candidate.name}`);
    }
  }
}

export function renderCustomToolResult(
  externalResult: { content: { type: "text"; text: string }[]; isError: boolean },
): string {
  const text = externalResult.content.map((block) => block.text).join("\n");
  if (externalResult.isError) {
    throw new Error(text || "Custom tool execution failed.");
  }
  return text;
}

export function apply(ctx: Context, config: Config): void {
  for (const tool of config.customTools ?? []) {
    ctx.tools.register({
      name: tool.name,
      description: tool.description,
      parameters: tool.input_schema,
      output: {
        schema: { type: "string" },
        render: (_args, value) => [{ type: "text", text: String(value) }],
      },
      isConcurrencySafe: () => true,
      execute: async (args, exec) => {
        if (!args || typeof args !== "object" || Array.isArray(args)) {
          throw new Error(`Invalid arguments for custom tool ${tool.name}: expected a JSON object`);
        }
        const decision = await approveToolCall(config.bridge, {
          callId: exec.callId,
          toolName: tool.name,
          input: args as Payload,
          available: true,
        }, exec.signal);
        exec.signal.throwIfAborted();
        if (!decision.allowed) throw new Error(decision.reason || "Custom tool use was denied");
        if (!decision.externalResult) throw new Error("Missing custom tool result");
        return renderCustomToolResult(decision.externalResult);
      },
    });
  }
}
