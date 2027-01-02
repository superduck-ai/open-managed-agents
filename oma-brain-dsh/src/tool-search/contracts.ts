export const TOOL_SEARCH_NAME = "tool_search";

export const TOOL_SEARCH_DESCRIPTION =
  "按意图发现当前可用能力。结果仅供选择。Skill 用 skill 按原名加载，MCP 按完整函数名调用。ask 先澄清，none 停止，partial 可补充限定重查一次";

export const MAX_TOOL_SEARCH_INPUT_BYTES = 4 * 1024;
export const MAX_TOOL_SEARCH_QUERY_CODEPOINTS = 500;
export const MAX_TOOL_SEARCH_SERVER_CODEPOINTS = 128;
export const DEFAULT_TOOL_SEARCH_LIMIT = 5;
export const MAX_TOOL_SEARCH_LIMIT = 10;
export const MAX_TOOL_SEARCH_SUMMARY_CHARS = 240;
export const MAX_TOOL_SEARCH_SUMMARY_BYTES = 512;
export const MAX_TOOL_SEARCH_OUTPUT_BYTES = 8 * 1024;
export const MAX_SEARCHES_PER_INPUT = 2;

export type ToolSearchKind = "skill" | "mcp";
export type ToolSearchStatus = "hit" | "partial" | "none" | "ask" | "unavailable";
export type ToolSearchMode = "off" | "shadow" | "compact_skills" | "messages_references" | "responses_client";
export type CapabilityRisk = "read" | "write" | "unknown";

export interface ToolSearchInput {
  query: string;
  kind?: ToolSearchKind;
  server?: string;
  limit: number;
}

export interface ToolSearchItem {
  kind: ToolSearchKind;
  name: string;
  summary: string;
}

export interface ToolSearchOutput {
  status: ToolSearchStatus;
  items: ToolSearchItem[];
}

export const TOOL_SEARCH_INPUT_SCHEMA = {
  $schema: "http://json-schema.org/draft-07/schema#",
  title: "ToolSearchInput",
  type: "object",
  additionalProperties: false,
  required: ["query"],
  properties: {
    query: { type: "string", minLength: 1, maxLength: MAX_TOOL_SEARCH_QUERY_CODEPOINTS, pattern: "\\S" },
    kind: { type: "string", enum: ["skill", "mcp"] },
    server: { type: "string", minLength: 1, maxLength: MAX_TOOL_SEARCH_SERVER_CODEPOINTS, pattern: "\\S" },
    limit: { type: "integer", minimum: 1, maximum: MAX_TOOL_SEARCH_LIMIT, default: DEFAULT_TOOL_SEARCH_LIMIT },
  },
  not: {
    required: ["kind", "server"],
    properties: { kind: { const: "skill" } },
  },
} as const;

export const TOOL_SEARCH_OUTPUT_SCHEMA = {
  $schema: "http://json-schema.org/draft-07/schema#",
  title: "ToolSearchOutput",
  type: "object",
  additionalProperties: false,
  required: ["status", "items"],
  properties: {
    status: { enum: ["hit", "partial", "none", "ask", "unavailable"] },
    items: {
      type: "array",
      maxItems: MAX_TOOL_SEARCH_LIMIT,
      uniqueItems: true,
      items: {
        type: "object",
        additionalProperties: false,
        required: ["kind", "name", "summary"],
        properties: {
          kind: { enum: ["skill", "mcp"] },
          name: { type: "string", minLength: 1, maxLength: 256 },
          summary: { type: "string", minLength: 1, maxLength: MAX_TOOL_SEARCH_SUMMARY_CHARS },
        },
      },
    },
  },
  oneOf: [
    { properties: { status: { const: "hit" }, items: { minItems: 1 } } },
    { properties: { status: { const: "partial" } } },
    { properties: { status: { enum: ["none", "ask", "unavailable"] }, items: { maxItems: 0 } } },
  ],
} as const;

const ALLOWED_INPUT_KEYS = new Set(["query", "kind", "server", "limit"]);
const CONTROL_CHAR_PATTERN = /[\u0000-\u0008\u000B\u000C\u000E-\u001F\u007F]/;

export class ToolSearchValidationError extends Error {
  constructor(message: string) {
    super(message);
    this.name = "ToolSearchValidationError";
  }
}

export function codePointLength(value: string): number {
  let count = 0;
  for (let i = 0; i < value.length; i++) {
    const code = value.charCodeAt(i);
    if (code >= 0xd800 && code <= 0xdbff && i + 1 < value.length) {
      const next = value.charCodeAt(i + 1);
      if (next >= 0xdc00 && next <= 0xdfff) i++;
    }
    count++;
  }
  return count;
}

export function validateToolSearchInput(raw: unknown): ToolSearchInput {
  if (!raw || typeof raw !== "object" || Array.isArray(raw)) {
    throw new ToolSearchValidationError("Tool search input must be a JSON object");
  }
  const serialized = JSON.stringify(raw);
  if (Buffer.byteLength(serialized, "utf8") > MAX_TOOL_SEARCH_INPUT_BYTES) {
    throw new ToolSearchValidationError("Tool search input exceeds 4 KiB limit");
  }
  const record = raw as Record<string, unknown>;
  for (const key of Object.keys(record)) {
    if (!ALLOWED_INPUT_KEYS.has(key)) {
      throw new ToolSearchValidationError(`Unsupported tool search parameter: ${key}`);
    }
  }
  if (typeof record.query !== "string") {
    throw new ToolSearchValidationError("Tool search query must be a string");
  }
  if (CONTROL_CHAR_PATTERN.test(record.query)) {
    throw new ToolSearchValidationError("Tool search query must not contain control characters");
  }
  const query = record.query.trim();
  const queryLen = codePointLength(query);
  if (queryLen < 1 || queryLen > MAX_TOOL_SEARCH_QUERY_CODEPOINTS) {
    throw new ToolSearchValidationError("Tool search query length must be between 1 and 500 code points");
  }
  let kind: ToolSearchKind | undefined;
  if (record.kind !== undefined) {
    if (record.kind !== "skill" && record.kind !== "mcp") {
      throw new ToolSearchValidationError("Tool search kind must be skill or mcp");
    }
    kind = record.kind;
  }
  let server: string | undefined;
  if (record.server !== undefined) {
    if (typeof record.server !== "string" || CONTROL_CHAR_PATTERN.test(record.server)) {
      throw new ToolSearchValidationError("Tool search server must be a clean string");
    }
    const trimmedServer = record.server.trim();
    const serverLen = codePointLength(trimmedServer);
    if (serverLen < 1 || serverLen > MAX_TOOL_SEARCH_SERVER_CODEPOINTS) {
      throw new ToolSearchValidationError("Tool search server length must be between 1 and 128 code points");
    }
    server = trimmedServer;
  }
  if (kind === "skill" && server !== undefined) {
    throw new ToolSearchValidationError("Tool search server cannot be combined with kind=skill");
  }
  let limit = DEFAULT_TOOL_SEARCH_LIMIT;
  if (record.limit !== undefined) {
    if (typeof record.limit !== "number" || !Number.isInteger(record.limit) || record.limit < 1 || record.limit > MAX_TOOL_SEARCH_LIMIT) {
      throw new ToolSearchValidationError("Tool search limit must be an integer from 1 through 10");
    }
    limit = record.limit;
  }
  return {
    query,
    ...(kind !== undefined ? { kind } : {}),
    ...(server !== undefined ? { server } : {}),
    limit,
  };
}

export function sanitizeSummary(text: string): string {
  const cleaned = text.replace(/[\u0000-\u001F\u007F]+/g, " ").replace(/\s+/g, " ").trim();
  if (!cleaned) return "-";
  let out = "";
  let chars = 0;
  let bytes = 0;
  for (const ch of cleaned) {
    const chBytes = Buffer.byteLength(ch, "utf8");
    if (chars + 1 > MAX_TOOL_SEARCH_SUMMARY_CHARS || bytes + chBytes > MAX_TOOL_SEARCH_SUMMARY_BYTES) break;
    out += ch;
    chars++;
    bytes += chBytes;
  }
  return out || "-";
}

export function formatToolSearchOutput(
  status: ToolSearchStatus,
  candidates: readonly ToolSearchItem[],
  limit: number,
  validNames?: ReadonlySet<string>,
): { output: ToolSearchOutput; serialized: string } {
  if (status === "none" || status === "ask" || status === "unavailable") {
    const output: ToolSearchOutput = { status, items: [] };
    return { output, serialized: JSON.stringify(output) };
  }
  const boundedLimit = Math.max(1, Math.min(MAX_TOOL_SEARCH_LIMIT, limit));
  const seen = new Set<string>();
  const accepted: ToolSearchItem[] = [];
  let effectiveStatus: ToolSearchStatus = status;
  for (const item of candidates) {
    if (accepted.length >= boundedLimit) break;
    if (!item.name || item.name.length > 256) continue;
    if (validNames && !validNames.has(item.name)) continue;
    const dedupeKey = `${item.kind}\0${item.name}`;
    if (seen.has(dedupeKey)) continue;
    const cleanItem: ToolSearchItem = {
      kind: item.kind,
      name: item.name,
      summary: sanitizeSummary(item.summary),
    };
    const nextItems = [...accepted, cleanItem];
    const nextJson = JSON.stringify({ status: effectiveStatus, items: nextItems });
    if (Buffer.byteLength(nextJson, "utf8") > MAX_TOOL_SEARCH_OUTPUT_BYTES) {
      effectiveStatus = "partial";
      break;
    }
    seen.add(dedupeKey);
    accepted.push(cleanItem);
  }
  if (effectiveStatus === "hit" && accepted.length === 0) {
    effectiveStatus = "none";
  }
  const output: ToolSearchOutput = { status: effectiveStatus, items: accepted };
  return { output, serialized: JSON.stringify(output) };
}
