import type { JSONSchema7 } from "@ai-sdk/provider";
import type { GenerateOptions } from "@deepseek-ai/dsh-llm";
import { canonicalJson } from "../ccrv2/json-equality.ts";
import type { ProjectedWireTool } from "../llm-ai-sdk/route.ts";
import { compareUtf8Bytes, sha256Hex } from "./cards.ts";
import { TOOL_SEARCH_NAME, type ToolSearchMode } from "./contracts.ts";

type WireInputTool = NonNullable<GenerateOptions["tools"]>[number];

export interface FrozenPlanConfig {
  planId: string;
  mode: ToolSearchMode;
  replayFormat: string;
  routeFingerprint: string;
  systemDigest: string;
  searchToolName?: string;
  pinnedTools?: ReadonlySet<string>;
}

export interface FrozenPlan {
  planId: string;
  mode: ToolSearchMode;
  replayFormat: string;
  routeFingerprint: string;
  stableSystemDigest: string;
  tools: readonly ProjectedWireTool[];
  orderedNames: readonly string[];
  deferredNames: ReadonlySet<string>;
  systemCacheControl?: { readonly type: "ephemeral" };
  toolsDigest: string;
}

export interface WireInspection {
  hTools: string;
  hSystem: string;
  hPrefix: string;
  rawToolsBytes: number;
  rawSystemBytes: number;
  duplicateTopKeys: readonly string[];
}

export interface PrefixDriftEvent {
  turn: number;
  firstDriftLayer: "tools" | "system" | "prefix" | "history";
  expectedHash: string;
  actualHash: string;
}

const HASH_PREFIX_SEP = new Uint8Array([0]);
const OPTION_KEYS = ["model", "tool_choice", "thinking", "reasoning", "output_config", "store"] as const;
const TEXT_DECODER = new TextDecoder();

function lengthPrefixedFrame(parts: readonly Uint8Array[]): Uint8Array {
  const out = new Uint8Array(parts.reduce((sum, p) => sum + 4 + p.byteLength, 0));
  const view = new DataView(out.buffer);
  for (let offset = 0, i = 0; i < parts.length; i++) {
    const part = parts[i]!;
    view.setUint32(offset, part.byteLength, false);
    out.set(part, offset + 4);
    offset += 4 + part.byteLength;
  }
  return out;
}

export function buildFrozenPlan(config: FrozenPlanConfig, rawTools: readonly WireInputTool[]): FrozenPlan {
  const seen = new Set<string>();
  const sorted = [...rawTools].sort((a, b) => compareUtf8Bytes(a.name, b.name));
  const searchName = config.searchToolName ?? TOOL_SEARCH_NAME;
  const pinned = config.pinnedTools ?? new Set<string>();
  const allowDefer = config.mode === "messages_references" && config.replayFormat === "oma-messages-v1";
  const tools: ProjectedWireTool[] = [];
  const deferredNames = new Set<string>();
  const digestLines: string[] = [];

  for (const tool of sorted) {
    if (seen.has(tool.name)) throw new Error(`Duplicate wire tool declaration rejected: ${tool.name}`);
    seen.add(tool.name);
    const inputSchema = canonicalJson(tool.parameters ?? { type: "object", properties: {} }) as JSONSchema7;
    const isColdMcp = allowDefer && tool.name.startsWith("mcp__") && !tool.name.endsWith("__connect") && tool.name !== searchName && !pinned.has(tool.name);
    if (isColdMcp) deferredNames.add(tool.name);
    digestLines.push(`${tool.name}:${sha256Hex(JSON.stringify([tool.name, tool.description, inputSchema, isColdMcp]))}`);
    tools.push({ type: "function", name: tool.name, description: tool.description, inputSchema, ...(isColdMcp ? { providerOptions: { anthropic: { deferLoading: true } } } : {}) });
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
    toolsDigest: sha256Hex(digestLines.join("\n")),
  };
}

function skipWs(bytes: Uint8Array, pos: number): number {
  while (pos < bytes.length && (bytes[pos] === 0x20 || bytes[pos] === 0x09 || bytes[pos] === 0x0a || bytes[pos] === 0x0d)) pos++;
  return pos;
}

function scanStringEnd(bytes: Uint8Array, start: number): number {
  for (let i = start + 1; i < bytes.length; i++) {
    if (bytes[i] === 0x5c) i++;
    else if (bytes[i] === 0x22) return i + 1;
  }
  throw new Error("Unterminated JSON string in wire payload");
}

function scanValueEnd(bytes: Uint8Array, start: number): number {
  const first = bytes[start];
  if (first === undefined) throw new Error("Unexpected end of JSON value");
  if (first === 0x22) return scanStringEnd(bytes, start);
  if (first === 0x7b || first === 0x5b) {
    for (let depth = 0, i = start; i < bytes.length; i++) {
      const c = bytes[i]!;
      if (c === 0x22) { i = scanStringEnd(bytes, i) - 1; continue; }
      if (c === 0x7b || c === 0x5b) depth++;
      else if ((c === 0x7d || c === 0x5d) && --depth === 0) return i + 1;
    }
    throw new Error("Unterminated JSON container in wire payload");
  }
  let i = start;
  while (i < bytes.length && bytes[i] !== 0x2c && bytes[i] !== 0x7d && bytes[i] !== 0x5d && bytes[i] !== 0x20 && bytes[i] !== 0x09 && bytes[i] !== 0x0a && bytes[i] !== 0x0d) i++;
  return i;
}

export function extractTopLevelJsonSlices(rawUtf8: Uint8Array): { fields: Map<string, Uint8Array>; duplicateKeys: string[] } {
  const fields = new Map<string, Uint8Array>();
  const duplicateKeys: string[] = [];
  let pos = skipWs(rawUtf8, 0);
  if (rawUtf8[pos] !== 0x7b) throw new Error("Wire JSON payload must be a top-level object");
  pos = skipWs(rawUtf8, pos + 1);
  let expectEntry = false;
  while (pos < rawUtf8.length && rawUtf8[pos] !== 0x7d) {
    if (rawUtf8[pos] !== 0x22) throw new Error("Expected JSON object key");
    const keyEnd = scanStringEnd(rawUtf8, pos);
    const key = JSON.parse(TEXT_DECODER.decode(rawUtf8.subarray(pos, keyEnd))) as string;
    pos = skipWs(rawUtf8, keyEnd);
    if (rawUtf8[pos] !== 0x3a) throw new Error("Expected colon after JSON key");
    const valStart = skipWs(rawUtf8, pos + 1);
    const valEnd = scanValueEnd(rawUtf8, valStart);
    if (fields.has(key)) duplicateKeys.push(key);
    fields.set(key, rawUtf8.subarray(valStart, valEnd));
    pos = skipWs(rawUtf8, valEnd);
    if (rawUtf8[pos] === 0x2c) { expectEntry = true; pos = skipWs(rawUtf8, pos + 1); }
    else { expectEntry = false; if (rawUtf8[pos] !== 0x7d) throw new Error("Expected comma or closing brace in JSON object"); }
  }
  if (expectEntry || rawUtf8[pos] !== 0x7d) throw new Error("Unterminated JSON object in wire payload");
  if (skipWs(rawUtf8, pos + 1) !== rawUtf8.length) throw new Error("Unexpected trailing JSON data");
  return { fields, duplicateKeys };
}

function iterateArraySlices(arrayBytes: Uint8Array | undefined): Uint8Array[] {
  if (!arrayBytes) return [];
  let pos = skipWs(arrayBytes, 0);
  if (arrayBytes[pos] !== 0x5b) return [];
  pos = skipWs(arrayBytes, pos + 1);
  const items: Uint8Array[] = [];
  while (pos < arrayBytes.length && arrayBytes[pos] !== 0x5d) {
    const end = scanValueEnd(arrayBytes, pos);
    items.push(arrayBytes.subarray(pos, end));
    pos = skipWs(arrayBytes, end);
    if (arrayBytes[pos] === 0x2c) pos = skipWs(arrayBytes, pos + 1);
    else break;
  }
  return items;
}

function inspectRaw(rawUtf8: Uint8Array | string, routeTag: string, cachePolicyTag: string): { inspection: WireInspection; historyItems: Uint8Array[] } {
  const { fields, duplicateKeys } = extractTopLevelJsonSlices(typeof rawUtf8 === "string" ? Buffer.from(rawUtf8, "utf8") : rawUtf8);
  const toolsSlice = fields.get("tools") ?? new Uint8Array(0);
  const historyItems = iterateArraySlices(fields.get("messages") ?? fields.get("input"));
  let systemSlice = fields.get("system") ?? fields.get("instructions");
  if (!systemSlice) {
    const leading: Uint8Array[] = [];
    for (const item of historyItems) {
      if (item[0] !== 0x7b) break;
      const roleSlice = extractTopLevelJsonSlices(item).fields.get("role");
      const role = roleSlice ? (JSON.parse(TEXT_DECODER.decode(roleSlice)) as string) : "";
      if (role !== "system" && role !== "developer") break;
      leading.push(item);
    }
    systemSlice = lengthPrefixedFrame(leading);
  }
  const optionParts = OPTION_KEYS.flatMap(key => [Buffer.from(key, "utf8"), fields.get(key) ?? HASH_PREFIX_SEP]);
  return {
    inspection: {
      hTools: sha256Hex(toolsSlice),
      hSystem: sha256Hex(systemSlice),
      hPrefix: sha256Hex(lengthPrefixedFrame([Buffer.from(routeTag, "utf8"), Buffer.from(cachePolicyTag, "utf8"), toolsSlice, systemSlice, ...optionParts])),
      rawToolsBytes: toolsSlice.byteLength,
      rawSystemBytes: systemSlice.byteLength,
      duplicateTopKeys: duplicateKeys,
    },
    historyItems,
  };
}

export function inspectWirePayload(rawUtf8: Uint8Array | string, routeTag: string, cachePolicyTag = "default"): WireInspection {
  return inspectRaw(rawUtf8, routeTag, cachePolicyTag).inspection;
}

export class PrefixInvarianceTracker {
  private baseline?: WireInspection;
  private prevHistory: Uint8Array[] = [];
  private turns = 0;
  private toolsChanges = 0;
  private systemChanges = 0;
  private prefixChanges = 0;
  private historyRewrites = 0;
  readonly drifts: PrefixDriftEvent[] = [];

  record(rawUtf8: Uint8Array | string, routeTag: string, cachePolicyTag = "default"): WireInspection {
    const { inspection, historyItems } = inspectRaw(rawUtf8, routeTag, cachePolicyTag);
    const turn = this.turns++;
    if (!this.baseline) { this.baseline = inspection; this.prevHistory = historyItems; return inspection; }
    const add = (firstDriftLayer: PrefixDriftEvent["firstDriftLayer"], expectedHash: string, actualHash: string) =>
      this.drifts.push({ turn, firstDriftLayer, expectedHash, actualHash });
    if (inspection.hTools !== this.baseline.hTools) { this.toolsChanges++; add("tools", this.baseline.hTools, inspection.hTools); }
    if (inspection.hSystem !== this.baseline.hSystem) { this.systemChanges++; add("system", this.baseline.hSystem, inspection.hSystem); }
    if (inspection.hPrefix !== this.baseline.hPrefix) {
      this.prefixChanges++;
      if (inspection.hTools === this.baseline.hTools && inspection.hSystem === this.baseline.hSystem) add("prefix", this.baseline.hPrefix, inspection.hPrefix);
    }
    if (historyItems.length < this.prevHistory.length) {
      this.historyRewrites++;
      add("history", String(this.prevHistory.length), String(historyItems.length));
    } else {
      for (let i = 0; i < this.prevHistory.length; i++) {
        if (Buffer.compare(this.prevHistory[i]!, historyItems[i]!) !== 0) {
          this.historyRewrites++;
          add("history", sha256Hex(this.prevHistory[i]!), sha256Hex(historyItems[i]!));
          break;
        }
      }
    }
    this.prevHistory = historyItems;
    return inspection;
  }

  get summary() {
    return { turns: this.turns, hotTransitions: Math.max(0, this.turns - 1), toolsChanges: this.toolsChanges, systemChanges: this.systemChanges, prefixChanges: this.prefixChanges, historyRewrites: this.historyRewrites };
  }
}
