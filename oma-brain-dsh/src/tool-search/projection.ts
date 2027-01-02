import type { JSONSchema7, SharedV4ProviderOptions } from "@ai-sdk/provider";
import type { GenerateOptions } from "@deepseek-ai/dsh-llm";

type WireInputTool = NonNullable<GenerateOptions["tools"]>[number];
import { createHash } from "node:crypto";
import { canonicalJson } from "../ccrv2/json-equality.ts";
import { compareUtf8Bytes } from "./catalog.ts";
import { TOOL_SEARCH_NAME, type ToolSearchMode } from "./contracts.ts";

export interface FrozenWireTool {
  readonly name: string;
  readonly description: string;
  readonly inputSchema: JSONSchema7;
  readonly deferLoading: boolean;
  readonly definitionDigest: string;
  readonly providerOptions?: SharedV4ProviderOptions;
}

export interface FrozenPlanConfig {
  readonly planId: string;
  readonly mode: ToolSearchMode;
  readonly wireVersion: number;
  readonly owner: string;
  readonly replayFormat: string;
  readonly routeFingerprint: string;
  readonly systemDigest: string;
  readonly searchToolName?: string;
  readonly pinnedTools?: ReadonlySet<string>;
  readonly enableSystemCacheBreakpoint?: boolean;
}

export interface FrozenPlan {
  readonly planId: string;
  readonly mode: ToolSearchMode;
  readonly wireVersion: number;
  readonly owner: string;
  readonly replayFormat: string;
  readonly routeFingerprint: string;
  readonly stableSystemDigest: string;
  readonly tools: readonly FrozenWireTool[];
  readonly orderedNames: readonly string[];
  readonly toolDigests: ReadonlyMap<string, string>;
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

export function canonicalizeSchema(schema: unknown): JSONSchema7 {
  return canonicalJson(schema ?? { type: "object", properties: {} }) as JSONSchema7;
}

export function buildFrozenPlan(
  config: FrozenPlanConfig,
  rawTools: readonly WireInputTool[],
): FrozenPlan {
  const seen = new Set<string>();
  const sorted = [...rawTools].sort((a, b) => compareUtf8Bytes(a.name, b.name));
  const searchName = config.searchToolName ?? TOOL_SEARCH_NAME;
  const pinned = config.pinnedTools ?? new Set<string>();
  const allowAnthropicDefer = config.mode === "messages_references" && config.replayFormat === "oma-messages-v1";

  const tools: FrozenWireTool[] = [];
  const toolDigests = new Map<string, string>();
  const deferredNames = new Set<string>();

  for (const tool of sorted) {
    if (seen.has(tool.name)) {
      throw new Error(`Duplicate wire tool declaration rejected: ${tool.name}`);
    }
    seen.add(tool.name);
    const inputSchema = canonicalizeSchema(tool.parameters);
    const isColdMcp =
      allowAnthropicDefer &&
      tool.name.startsWith("mcp__") &&
      !tool.name.endsWith("__connect") &&
      tool.name !== searchName &&
      !pinned.has(tool.name);
    const providerOptions: SharedV4ProviderOptions | undefined = isColdMcp
      ? { anthropic: { deferLoading: true } }
      : undefined;
    const definitionDigest = sha256Bytes(
      JSON.stringify([tool.name, tool.description, inputSchema, isColdMcp]),
    );
    if (isColdMcp) deferredNames.add(tool.name);
    toolDigests.set(tool.name, definitionDigest);
    tools.push({
      name: tool.name,
      description: tool.description,
      inputSchema,
      deferLoading: isColdMcp,
      definitionDigest,
      ...(providerOptions ? { providerOptions } : {}),
    });
  }

  const systemCacheControl =
    config.replayFormat === "oma-messages-v1" && (config.enableSystemCacheBreakpoint ?? true)
      ? ({ type: "ephemeral" } as const)
      : undefined;

  const toolsDigest = sha256Bytes(tools.map(t => `${t.name}:${t.definitionDigest}`).join("\n"));

  return {
    planId: config.planId,
    mode: config.mode,
    wireVersion: config.wireVersion,
    owner: config.owner,
    replayFormat: config.replayFormat,
    routeFingerprint: config.routeFingerprint,
    stableSystemDigest: config.systemDigest,
    tools,
    orderedNames: tools.map(t => t.name),
    toolDigests,
    deferredNames,
    systemCacheControl,
    toolsDigest,
  };
}

export function verifyPlanCompatibility(plan: FrozenPlan, incomingRouteFingerprint: string, incomingSystemDigest: string): {
  compatible: boolean;
  reason?: string;
} {
  if (plan.routeFingerprint !== incomingRouteFingerprint) {
    return { compatible: false, reason: "route_fingerprint_changed" };
  }
  if (plan.stableSystemDigest !== incomingSystemDigest) {
    return { compatible: false, reason: "system_prompt_changed" };
  }
  return { compatible: true };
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
    if (c === 0x2c || c === 0x7d || c === 0x5d || c === 0x20 || c === 0x09 || c === 0x0a || c === 0x0d) {
      return i;
    }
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
  const decoder = new TextDecoder();
  let pos = skipWhitespace(rawUtf8, 0);
  if (rawUtf8[pos] !== 0x7b) {
    throw new Error("Wire JSON payload must be a top-level object");
  }
  pos = skipWhitespace(rawUtf8, pos + 1);
  while (pos < rawUtf8.length && rawUtf8[pos] !== 0x7d) {
    if (rawUtf8[pos] !== 0x22) {
      throw new Error("Expected JSON object key");
    }
    const keyEnd = scanJsonStringEnd(rawUtf8, pos);
    const key = JSON.parse(decoder.decode(rawUtf8.subarray(pos, keyEnd))) as string;
    pos = skipWhitespace(rawUtf8, keyEnd);
    if (rawUtf8[pos] !== 0x3a) {
      throw new Error("Expected colon after JSON key");
    }
    const valStart = skipWhitespace(rawUtf8, pos + 1);
    const valEnd = scanJsonValueEnd(rawUtf8, valStart);
    if (fields.has(key)) duplicateKeys.push(key);
    fields.set(key, { start: valStart, end: valEnd, raw: rawUtf8.subarray(valStart, valEnd) });
    pos = skipWhitespace(rawUtf8, valEnd);
    if (rawUtf8[pos] === 0x2c) {
      pos = skipWhitespace(rawUtf8, pos + 1);
    } else if (rawUtf8[pos] !== 0x7d) {
      throw new Error("Expected comma or closing brace in JSON object");
    }
  }
  return { fields, duplicateKeys };
}

function extractLeadingSystemSliceFromArray(arrayBytes: Uint8Array): Uint8Array {
  const decoder = new TextDecoder();
  let pos = skipWhitespace(arrayBytes, 0);
  if (arrayBytes[pos] !== 0x5b) return new Uint8Array(0);
  pos = skipWhitespace(arrayBytes, pos + 1);
  const slices: Uint8Array[] = [];
  while (pos < arrayBytes.length && arrayBytes[pos] !== 0x5d) {
    const itemEnd = scanJsonValueEnd(arrayBytes, pos);
    const itemRaw = arrayBytes.subarray(pos, itemEnd);
    const { fields } = extractTopLevelJsonSlices(itemRaw);
    const roleSlice = fields.get("role");
    if (!roleSlice) break;
    const role = JSON.parse(decoder.decode(roleSlice.raw)) as string;
    if (role !== "system" && role !== "developer") break;
    slices.push(itemRaw);
    pos = skipWhitespace(arrayBytes, itemEnd);
    if (arrayBytes[pos] === 0x2c) {
      pos = skipWhitespace(arrayBytes, pos + 1);
    } else {
      break;
    }
  }
  return lengthPrefixedFrame(slices);
}

export function inspectWirePayload(
  rawUtf8: Uint8Array | string,
  routeTag: string,
  cachePolicyTag = "default",
): WireInspection {
  const bytes = typeof rawUtf8 === "string" ? Buffer.from(rawUtf8, "utf8") : rawUtf8;
  const { fields, duplicateKeys } = extractTopLevelJsonSlices(bytes);
  const toolsSlice = fields.get("tools")?.raw ?? new Uint8Array(0);
  let systemSlice = fields.get("system")?.raw;
  if (!systemSlice) {
    const instructions = fields.get("instructions")?.raw;
    if (instructions) {
      systemSlice = instructions;
    } else {
      const messagesOrInput = fields.get("messages")?.raw ?? fields.get("input")?.raw;
      systemSlice = messagesOrInput ? extractLeadingSystemSliceFromArray(messagesOrInput) : new Uint8Array(0);
    }
  }

  const optionKeys = ["model", "tool_choice", "thinking", "reasoning", "output_config", "store"] as const;
  const optionParts: Uint8Array[] = [];
  for (const key of optionKeys) {
    const slice = fields.get(key);
    optionParts.push(Buffer.from(key, "utf8"));
    optionParts.push(slice ? slice.raw : HASH_PREFIX_SEP);
  }

  const hTools = sha256Bytes(toolsSlice);
  const hSystem = sha256Bytes(systemSlice);
  const hPrefix = sha256Bytes(
    lengthPrefixedFrame([
      Buffer.from(routeTag, "utf8"),
      Buffer.from(cachePolicyTag, "utf8"),
      toolsSlice,
      systemSlice,
      ...optionParts,
    ]),
  );

  return {
    hTools,
    hSystem,
    hPrefix,
    rawToolsBytes: toolsSlice.byteLength,
    rawSystemBytes: systemSlice.byteLength,
    duplicateTopKeys: duplicateKeys,
  };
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
    const inspection = inspectWirePayload(bytes, routeTag, cachePolicyTag);
    const historyItems = extractHistoryItemSlices(bytes);
    const turn = this.turns++;

    if (!this.baseline) {
      this.baseline = inspection;
      this.previousHistoryItems = historyItems;
      return inspection;
    }

    if (inspection.hTools !== this.baseline.hTools) {
      this.toolsChanges++;
      this.drifts.push({
        turn,
        firstDriftLayer: "tools",
        expectedHash: this.baseline.hTools,
        actualHash: inspection.hTools,
      });
    }
    if (inspection.hSystem !== this.baseline.hSystem) {
      this.systemChanges++;
      this.drifts.push({
        turn,
        firstDriftLayer: "system",
        expectedHash: this.baseline.hSystem,
        actualHash: inspection.hSystem,
      });
    }
    if (inspection.hPrefix !== this.baseline.hPrefix) {
      this.prefixChanges++;
      if (inspection.hTools === this.baseline.hTools && inspection.hSystem === this.baseline.hSystem) {
        this.drifts.push({
          turn,
          firstDriftLayer: "prefix",
          expectedHash: this.baseline.hPrefix,
          actualHash: inspection.hPrefix,
        });
      }
    }

    if (historyItems.length < this.previousHistoryItems.length) {
      this.historyRewrites++;
      this.drifts.push({
        turn,
        firstDriftLayer: "history",
        expectedHash: String(this.previousHistoryItems.length),
        actualHash: String(historyItems.length),
      });
    } else {
      for (let i = 0; i < this.previousHistoryItems.length; i++) {
        if (Buffer.compare(this.previousHistoryItems[i]!, historyItems[i]!) !== 0) {
          this.historyRewrites++;
          this.drifts.push({
            turn,
            firstDriftLayer: "history",
            expectedHash: sha256Bytes(this.previousHistoryItems[i]!),
            actualHash: sha256Bytes(historyItems[i]!),
          });
          break;
        }
      }
    }
    this.previousHistoryItems = historyItems;
    return inspection;
  }

  get summary(): {
    turns: number;
    hotTransitions: number;
    toolsChanges: number;
    systemChanges: number;
    prefixChanges: number;
    historyRewrites: number;
  } {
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

function extractHistoryItemSlices(bytes: Uint8Array): Uint8Array[] {
  const { fields } = extractTopLevelJsonSlices(bytes);
  const arraySlice = fields.get("messages")?.raw ?? fields.get("input")?.raw;
  if (!arraySlice) return [];
  let pos = skipWhitespace(arraySlice, 0);
  if (arraySlice[pos] !== 0x5b) return [];
  pos = skipWhitespace(arraySlice, pos + 1);
  const items: Uint8Array[] = [];
  while (pos < arraySlice.length && arraySlice[pos] !== 0x5d) {
    const end = scanJsonValueEnd(arraySlice, pos);
    items.push(arraySlice.subarray(pos, end));
    pos = skipWhitespace(arraySlice, end);
    if (arraySlice[pos] === 0x2c) pos = skipWhitespace(arraySlice, pos + 1);
    else break;
  }
  return items;
}
