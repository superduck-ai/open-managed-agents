export const TOOL_SEARCH_NAME = "tool_search";
export const TOOL_SEARCH_DESCRIPTION =
  "按意图发现当前可用能力。结果仅供选择。Skill 用 skill 按原名加载，MCP 按完整函数名调用。ask 先澄清，none 停止，partial 可补充限定重查一次";
export const MAX_SEARCHES_PER_INPUT = 2;

export type ToolSearchKind = "skill" | "mcp";
export type ToolSearchStatus = "hit" | "partial" | "none" | "ask" | "unavailable";
export type ToolSearchMode = "off" | "compact_skills" | "messages_references";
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
    query: { type: "string", minLength: 1, maxLength: 500, pattern: "\\S" },
    kind: { type: "string", enum: ["skill", "mcp"] },
    server: { type: "string", minLength: 1, maxLength: 128, pattern: "\\S" },
    limit: { type: "integer", minimum: 1, maximum: 10, default: 5 },
  },
  not: { required: ["kind", "server"], properties: { kind: { const: "skill" } } },
} as const;

const ALLOWED_KEYS = new Set(["query", "kind", "server", "limit"]);
const CONTROL_CHARS = /[\u0000-\u0008\u000B\u000C\u000E-\u001F\u007F]/;

export class ToolSearchValidationError extends Error {
  constructor(message: string) {
    super(message);
    this.name = "ToolSearchValidationError";
  }
}

function cleanBoundedString(value: unknown, field: string, maxCodePoints: number): string {
  if (typeof value !== "string" || CONTROL_CHARS.test(value)) {
    throw new ToolSearchValidationError(`Tool search ${field} must be a clean string`);
  }
  const trimmed = value.trim();
  const len = [...trimmed].length;
  if (len < 1 || len > maxCodePoints) {
    throw new ToolSearchValidationError(`Tool search ${field} length must be between 1 and ${maxCodePoints} code points`);
  }
  return trimmed;
}

export function validateToolSearchInput(raw: unknown): ToolSearchInput {
  if (!raw || typeof raw !== "object" || Array.isArray(raw)) {
    throw new ToolSearchValidationError("Tool search input must be a JSON object");
  }
  if (Buffer.byteLength(JSON.stringify(raw), "utf8") > 4096) {
    throw new ToolSearchValidationError("Tool search input exceeds 4 KiB limit");
  }
  const record = raw as Record<string, unknown>;
  for (const key of Object.keys(record)) {
    if (!ALLOWED_KEYS.has(key)) throw new ToolSearchValidationError(`Unsupported tool search parameter: ${key}`);
  }
  const query = cleanBoundedString(record.query, "query", 500);
  const kind = record.kind;
  if (kind !== undefined && kind !== "skill" && kind !== "mcp") {
    throw new ToolSearchValidationError("Tool search kind must be skill or mcp");
  }
  const server = record.server !== undefined ? cleanBoundedString(record.server, "server", 128) : undefined;
  if (kind === "skill" && server !== undefined) {
    throw new ToolSearchValidationError("Tool search server cannot be combined with kind=skill");
  }
  const limit = record.limit ?? 5;
  if (typeof limit !== "number" || !Number.isInteger(limit) || limit < 1 || limit > 10) {
    throw new ToolSearchValidationError("Tool search limit must be an integer from 1 through 10");
  }
  return { query, ...(kind ? { kind } : {}), ...(server ? { server } : {}), limit };
}

export function sanitizeSummary(text: string): string {
  const cleaned = text.replace(/[\u0000-\u001F\u007F]+/g, " ").replace(/\s+/g, " ").trim();
  if (!cleaned) return "-";
  let out = "";
  for (let chars = 0, bytes = 0, i = 0; i < cleaned.length; ) {
    const cp = cleaned.codePointAt(i)!;
    const ch = String.fromCodePoint(cp);
    const chBytes = Buffer.byteLength(ch, "utf8");
    if (++chars > 240 || (bytes += chBytes) > 512) break;
    out += ch;
    i += ch.length;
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
  const boundedLimit = Math.max(1, Math.min(10, limit));
  const seen = new Set<string>();
  const items: ToolSearchItem[] = [];
  let effectiveStatus: ToolSearchStatus = status;
  for (const item of candidates) {
    if (items.length >= boundedLimit) break;
    if (!item.name || item.name.length > 256 || (validNames && !validNames.has(item.name))) continue;
    const key = `${item.kind}\0${item.name}`;
    if (seen.has(key)) continue;
    const cleanItem: ToolSearchItem = { kind: item.kind, name: item.name, summary: sanitizeSummary(item.summary) };
    if (Buffer.byteLength(JSON.stringify({ status: effectiveStatus, items: [...items, cleanItem] }), "utf8") > 8192) {
      effectiveStatus = "partial";
      break;
    }
    seen.add(key);
    items.push(cleanItem);
  }
  if (effectiveStatus === "hit" && items.length === 0) effectiveStatus = "none";
  const output: ToolSearchOutput = { status: effectiveStatus, items };
  return { output, serialized: JSON.stringify(output) };
}
