import type { JSONSchema7, SharedV4ProviderOptions } from "@ai-sdk/provider";
import type { GenerateOptions } from "@deepseek-ai/dsh-llm";
import { createHash } from "node:crypto";
import { canonicalJson } from "../ccrv2/json-equality.ts";
import { compareUtf8Bytes } from "./catalog.ts";
import { TOOL_SEARCH_NAME, type ToolSearchMode } from "./contracts.ts";

type WireInputTool = NonNullable<GenerateOptions["tools"]>[number];

export interface FrozenWireTool {
  readonly name: string;
  readonly description: string;
  readonly inputSchema: JSONSchema7;
  readonly deferLoading: boolean;
  readonly providerOptions?: SharedV4ProviderOptions;
}

export interface FrozenPlanConfig {
  readonly planId: string;
  readonly mode: ToolSearchMode;
  readonly replayFormat: string;
  readonly routeFingerprint: string;
  readonly systemDigest: string;
  readonly searchToolName?: string;
  readonly pinnedTools?: ReadonlySet<string>;
}

export interface FrozenPlan {
  readonly planId: string;
  readonly mode: ToolSearchMode;
  readonly replayFormat: string;
  readonly routeFingerprint: string;
  readonly stableSystemDigest: string;
  readonly tools: readonly FrozenWireTool[];
  readonly orderedNames: readonly string[];
  readonly deferredNames: ReadonlySet<string>;
  readonly systemCacheControl?: { readonly type: "ephemeral" };
  readonly toolsDigest: string;
}

export interface WireFieldSlice {
  readonly start: number;
  readonly end: number;
  readonly raw: Uint8Array;
}

export interface WireInspection {
  readonly hTools: string;
  readonly hSystem: string;
  readonly hPrefix: string;
  readonly rawToolsBytes: number;
  readonly rawSystemBytes: number;
  readonly duplicateTopKeys: readonly string[];
}

export interface PrefixDriftEvent {
  readonly turn: number;
  readonly firstDriftLayer: "tools" | "system" | "prefix" | "history";
  readonly expectedHash: string;
  readonly actualHash: string;
}

const HASH_PREFIX_SEP = new Uint8Array([0]);
const OPTION_KEYS = ["model", "tool_choice", "thinking", "reasoning", "output_config", "store"] as const;
const TEXT_DECODER = new TextDecoder();

function sha256Bytes(data: Uint8Array | string): string {
  return createHash("sha256").update(data).digest("hex");
}

function lengthPrefixedFrame(parts: readonly Uint8Array[]): Uint8Array {
  let total = 0;
  for (const part of parts) total += 4 + part.byteLength;
  const out = new Uint8Array(total);
  const view = new DataView(out.buffer);
  let offset = 0;
  for (const part of parts) {
    view.setUint32(offset, part.byteLength, false);
    offset += 4;
    out.set(part, offset);
    offset += part.byteLength;
  }
  return out;
}

export function buildFrozenPlan(config: FrozenPlanConfig, rawTools: readonly WireInputTool[]): FrozenPlan {
  const seen = new Set<string>();
  const sorted = [...rawTools].sort((a, b) => compareUtf8Bytes(a.name, b.name));
  const searchName = config.searchToolName ?? TOOL_SEARCH_NAME;
  const pinned = config.pinnedTools ?? new Set<string>();
  const allowAnthropicDefer = config.mode === "messages_references" && config.replayFormat === "oma-messages-v1";

  const tools: FrozenWireTool[] = [];
  const deferredNames = new Set<string>();
  const digestLines: string[] = [];

  for (const tool of sorted) {
    if (seen.has(tool.name)) throw new Error(`Duplicate wire tool declaration rejected: ${tool.name}`);
    seen.add(tool.name);
    const inputSchema = canonicalJson(tool.parameters ?? { type: "object", properties: {} }) as JSONSchema7;
    const isColdMcp =
      allowAnthropicDefer &&
      tool.name.startsWith("mcp__") &&
      !tool.name.endsWith("__connect") &&
      tool.name !== searchName &&
      !pinned.has(tool.name);
    if (isColdMcp) deferredNames.add(tool.name);
    digestLines.push(`${tool.name}:${sha256Bytes(JSON.stringify([tool.name, tool.description, inputSchema, isColdMcp]))}`);
    tools.push({
      name: tool.name,
      description: tool.description,
      inputSchema,
      deferLoading: isColdMcp,
      ...(isColdMcp ? { providerOptions: { anthropic: { deferLoading: true } } } : {}),
    });
  }

  return {
    planId: config.planId,
    mode: config.mode,
    replayFormat: config.replayFormat,
    routeFingerprint: config.routeFingerprint,
    stableSystemDigest: config.systemDigest,
    tools,
    orderedNames: tools.map(t => t.name),
    deferredNames,
    systemCacheControl: config.replayFormat === "oma-messages-v1" ? ({ type: "ephemeral" } as const) : undefined,
    toolsDigest: sha256Bytes(digestLines.join("\n")),
  };
}

function skipWhitespace(bytes: Uint8Array, pos: number): number {
  let i = pos;
  while (i < bytes.length) {
    const c = bytes[i]!;
    if (c === 0x20 || c === 0x09 || c === 0x0a || c === 0x0d) i++;
    else break;
  }
  return i;
}

function scanJsonStringEnd(bytes: Uint8Array, start: number): number {
  let i = start + 1;
  while (i < bytes.length) {
    const c = bytes[i]!;
    if (c === 0x5c) {
      i += 2;
      continue;
    }
    if (c === 0x22) return i + 1;
    i++;
  }
  throw new Error("Unterminated JSON string in wire payload");
}

function scanJsonValueEnd(bytes: Uint8Array, start: number): number {
  const first = bytes[start];
  if (first === undefined) throw new Error("Unexpected end of JSON value");
  if (first === 0x22) return scanJsonStringEnd(bytes, start);
  if (first === 0x7b || first === 0x5b) {
    let depth = 0;
    let i = start;
    while (i < bytes.length) {
      const c = bytes[i]!;
      if (c === 0x22) {
        i = scanJsonStringEnd(bytes, i);
        continue;
      }
      if (c === 0x7b || c === 0x5b) depth++;
      else if (c === 0x7d || c === 0x5d) {
        depth--;
        if (depth === 0) return i + 1;
      }
      i++;
    }
    throw new Error("Unterminated JSON container in wire payload");
  }
  let i = start;
  while (i < bytes.length) {
    const c = bytes[i]!;
    if (c === 0x2c || c === 0x7d || c === 0x5d || c === 0x20 || c === 0x09 || c === 0x0a || c === 0x0d) return i;
    i++;
  }
  return i;
}

export function extractTopLevelJsonSlices(rawUtf8: Uint8Array): {
  fields: Map<string, WireFieldSlice>;
  duplicateKeys: string[];
} {
  const fields = new Map<string, WireFieldSlice>();
  const duplicateKeys: string[] = [];
  let pos = skipWhitespace(rawUtf8, 0);
  if (rawUtf8[pos] !== 0x7b) throw new Error("Wire JSON payload must be a top-level object");
  pos = skipWhitespace(rawUtf8, pos + 1);
  let expectEntry = false;
  while (pos < rawUtf8.length && rawUtf8[pos] !== 0x7d) {
    if (rawUtf8[pos] !== 0x22) throw new Error("Expected JSON object key");
    const keyEnd = scanJsonStringEnd(rawUtf8, pos);
    const key = JSON.parse(TEXT_DECODER.decode(rawUtf8.subarray(pos, keyEnd))) as string;
    pos = skipWhitespace(rawUtf8, keyEnd);
    if (rawUtf8[pos] !== 0x3a) throw new Error("Expected colon after JSON key");
    const valStart = skipWhitespace(rawUtf8, pos + 1);
    const valEnd = scanJsonValueEnd(rawUtf8, valStart);
    if (fields.has(key)) duplicateKeys.push(key);
    fields.set(key, { start: valStart, end: valEnd, raw: rawUtf8.subarray(valStart, valEnd) });
    pos = skipWhitespace(rawUtf8, valEnd);
    if (rawUtf8[pos] === 0x2c) {
      expectEntry = true;
      pos = skipWhitespace(rawUtf8, pos + 1);
    } else {
      expectEntry = false;
      if (rawUtf8[pos] !== 0x7d) throw new Error("Expected comma or closing brace in JSON object");
    }
  }
  if (expectEntry || rawUtf8[pos] !== 0x7d) throw new Error("Unterminated JSON object in wire payload");
  if (skipWhitespace(rawUtf8, pos + 1) !== rawUtf8.length) throw new Error("Unexpected trailing JSON data");
  return { fields, duplicateKeys };
}

function iterateJsonArraySlices(arrayBytes: Uint8Array | undefined): Uint8Array[] {
  if (!arrayBytes) return [];
  let pos = skipWhitespace(arrayBytes, 0);
  if (arrayBytes[pos] !== 0x5b) return [];
  pos = skipWhitespace(arrayBytes, pos + 1);
  const items: Uint8Array[] = [];
  while (pos < arrayBytes.length && arrayBytes[pos] !== 0x5d) {
    const end = scanJsonValueEnd(arrayBytes, pos);
    items.push(arrayBytes.subarray(pos, end));
    pos = skipWhitespace(arrayBytes, end);
    if (arrayBytes[pos] === 0x2c) pos = skipWhitespace(arrayBytes, pos + 1);
    else break;
  }
  return items;
}

function inspectFields(
  fields: Map<string, WireFieldSlice>,
  duplicateTopKeys: readonly string[],
  routeTag: string,
  cachePolicyTag: string,
): { inspection: WireInspection; historyItems: Uint8Array[] } {
  const toolsSlice = fields.get("tools")?.raw ?? new Uint8Array(0);
  const historyItems = iterateJsonArraySlices(fields.get("messages")?.raw ?? fields.get("input")?.raw);
  let systemSlice = fields.get("system")?.raw ?? fields.get("instructions")?.raw;
  if (!systemSlice) {
    const leading: Uint8Array[] = [];
    for (const itemRaw of historyItems) {
      if (itemRaw[0] !== 0x7b) break;
      const roleSlice = extractTopLevelJsonSlices(itemRaw).fields.get("role");
      if (!roleSlice) break;
      const role = JSON.parse(TEXT_DECODER.decode(roleSlice.raw)) as string;
      if (role !== "system" && role !== "developer") break;
      leading.push(itemRaw);
    }
    systemSlice = lengthPrefixedFrame(leading);
  }

  const optionParts: Uint8Array[] = [];
  for (const key of OPTION_KEYS) {
    const slice = fields.get(key);
    optionParts.push(Buffer.from(key, "utf8"), slice ? slice.raw : HASH_PREFIX_SEP);
  }

  return {
    inspection: {
      hTools: sha256Bytes(toolsSlice),
      hSystem: sha256Bytes(systemSlice),
      hPrefix: sha256Bytes(
        lengthPrefixedFrame([
          Buffer.from(routeTag, "utf8"),
          Buffer.from(cachePolicyTag, "utf8"),
          toolsSlice,
          systemSlice,
          ...optionParts,
        ]),
      ),
      rawToolsBytes: toolsSlice.byteLength,
      rawSystemBytes: systemSlice.byteLength,
      duplicateTopKeys,
    },
    historyItems,
  };
}

export function inspectWirePayload(rawUtf8: Uint8Array | string, routeTag: string, cachePolicyTag = "default"): WireInspection {
  const bytes = typeof rawUtf8 === "string" ? Buffer.from(rawUtf8, "utf8") : rawUtf8;
  const { fields, duplicateKeys } = extractTopLevelJsonSlices(bytes);
  return inspectFields(fields, duplicateKeys, routeTag, cachePolicyTag).inspection;
}

export class PrefixInvarianceTracker {
  private baseline?: WireInspection;
  private previousHistoryItems: Uint8Array[] = [];
  private turns = 0;
  private toolsChanges = 0;
  private systemChanges = 0;
  private prefixChanges = 0;
  private historyRewrites = 0;
  readonly drifts: PrefixDriftEvent[] = [];

  record(rawUtf8: Uint8Array | string, routeTag: string, cachePolicyTag = "default"): WireInspection {
    const bytes = typeof rawUtf8 === "string" ? Buffer.from(rawUtf8, "utf8") : rawUtf8;
    const { fields, duplicateKeys } = extractTopLevelJsonSlices(bytes);
    const { inspection, historyItems } = inspectFields(fields, duplicateKeys, routeTag, cachePolicyTag);
    const turn = this.turns++;

    if (!this.baseline) {
      this.baseline = inspection;
      this.previousHistoryItems = historyItems;
      return inspection;
    }

    if (inspection.hTools !== this.baseline.hTools) {
      this.toolsChanges++;
      this.drifts.push({ turn, firstDriftLayer: "tools", expectedHash: this.baseline.hTools, actualHash: inspection.hTools });
    }
    if (inspection.hSystem !== this.baseline.hSystem) {
      this.systemChanges++;
      this.drifts.push({ turn, firstDriftLayer: "system", expectedHash: this.baseline.hSystem, actualHash: inspection.hSystem });
    }
    if (inspection.hPrefix !== this.baseline.hPrefix) {
      this.prefixChanges++;
      if (inspection.hTools === this.baseline.hTools && inspection.hSystem === this.baseline.hSystem) {
        this.drifts.push({ turn, firstDriftLayer: "prefix", expectedHash: this.baseline.hPrefix, actualHash: inspection.hPrefix });
      }
    }
    this.checkHistory(turn, historyItems);
    this.previousHistoryItems = historyItems;
    return inspection;
  }

  private checkHistory(turn: number, historyItems: Uint8Array[]): void {
    if (historyItems.length < this.previousHistoryItems.length) {
      this.historyRewrites++;
      this.drifts.push({ turn, firstDriftLayer: "history", expectedHash: String(this.previousHistoryItems.length), actualHash: String(historyItems.length) });
      return;
    }
    for (let i = 0; i < this.previousHistoryItems.length; i++) {
      if (Buffer.compare(this.previousHistoryItems[i]!, historyItems[i]!) !== 0) {
        this.historyRewrites++;
        this.drifts.push({ turn, firstDriftLayer: "history", expectedHash: sha256Bytes(this.previousHistoryItems[i]!), actualHash: sha256Bytes(historyItems[i]!) });
        return;
      }
    }
  }

  get summary() {
    return {
      turns: this.turns,
      hotTransitions: Math.max(0, this.turns - 1),
      toolsChanges: this.toolsChanges,
      systemChanges: this.systemChanges,
      prefixChanges: this.prefixChanges,
      historyRewrites: this.historyRewrites,
    };
  }
}
