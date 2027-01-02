import { createHash } from "node:crypto";
import { canonicalJson } from "../ccrv2/json-equality.ts";
import type { CapabilityRisk, ToolSearchKind } from "./contracts.ts";
import {
  ACTION_CONCEPTS,
  ACTION_INDEX,
  ACTION_LIST,
  ACTION_MATCHER,
  OBJECT_CONCEPTS,
  OBJECT_INDEX,
  OBJECT_LIST,
  OBJECT_MATCHER,
  READ_ONLY_ACTIONS,
  SERVER_CONCEPTS,
  SERVER_INDEX,
  SERVER_LIST,
  SERVER_MATCHER,
  detectConceptScores,
  isAsciiAlnum,
  isCjkCharCode,
  normalizeQueryFast,
  stemAsciiWord,
} from "./lexicon.ts";

export const CARD_SCHEMA_VERSION = "v2";

export interface CapabilitySource {
  kind: ToolSearchKind;
  name: string;
  bareName?: string;
  server?: string;
  description: string;
  inputSchema?: Record<string, unknown>;
  readOnlyHint?: boolean;
  version?: string;
  directory?: string;
  enabled?: boolean;
  modelInvocable?: boolean;
  pinned?: boolean;
  explicitAction?: string;
  explicitObject?: string;
  explicitAliases?: readonly string[];
}

export interface CapabilityCard {
  readonly id: number;
  readonly kind: ToolSearchKind;
  readonly name: string;
  readonly bareName: string;
  readonly server: string;
  readonly description: string;
  readonly parametersText: string;
  readonly actionIds: readonly number[];
  readonly objectIds: readonly number[];
  readonly serverId: number;
  readonly actionMask: number;
  readonly objectMaskLo: number;
  readonly objectMaskHi: number;
  readonly aliasesText: string;
  readonly examplesText: string;
  readonly risk: CapabilityRisk;
  readonly identityDigest: string;
  readonly schemaDigest: string;
  readonly version: string;
  readonly enabled: boolean;
  readonly modelInvocable: boolean;
  readonly pinned: boolean;
}

const MAX_PARAM_TEXT_LEN = 1024;
const ACTION_SCRATCH = new Float32Array(ACTION_LIST.length);
const OBJECT_SCRATCH = new Float32Array(OBJECT_LIST.length);
const SERVER_SCRATCH = new Float32Array(SERVER_LIST.length);

export function sha256Hex(text: string): string {
  return createHash("sha256").update(text).digest("hex");
}

export function extractParameterText(inputSchema?: Record<string, unknown>): string {
  if (!inputSchema || typeof inputSchema !== "object") return "";
  const properties = inputSchema.properties;
  if (!properties || typeof properties !== "object" || Array.isArray(properties)) return "";
  const parts: string[] = [];
  let length = 0;
  for (const [key, value] of Object.entries(properties as Record<string, unknown>)) {
    let segment = key;
    if (value && typeof value === "object" && !Array.isArray(value)) {
      const desc = (value as Record<string, unknown>).description;
      if (typeof desc === "string" && desc.trim()) {
        segment = `${key} ${desc.trim()}`;
      }
    }
    if (length + segment.length > MAX_PARAM_TEXT_LEN) {
      const remaining = MAX_PARAM_TEXT_LEN - length;
      if (remaining > 0) parts.push(segment.slice(0, remaining));
      break;
    }
    parts.push(segment);
    length += segment.length + 1;
  }
  return parts.join(" ");
}

export function extractTerms(text: string, includeSubwords: boolean): string[] {
  const normalized = normalizeQueryFast(text);
  const terms: string[] = [];
  const len = normalized.length;
  let i = 0;
  while (i < len) {
    const code = normalized.charCodeAt(i);
    if (isAsciiAlnum(code)) {
      const start = i;
      i++;
      while (i < len && isAsciiAlnum(normalized.charCodeAt(i))) i++;
      const word = normalized.slice(start, i);
      terms.push(word);
      const stemmed = stemAsciiWord(word);
      if (stemmed !== word && stemmed.length >= 3) terms.push(stemmed);
      if (includeSubwords && word.length >= 4) {
        for (let off = 0; off <= word.length - 3; off++) {
          terms.push(`#${word.slice(off, off + 3)}`);
        }
      }
    } else if (isCjkCharCode(code)) {
      const start = i;
      i++;
      while (i < len && isCjkCharCode(normalized.charCodeAt(i))) i++;
      for (let pos = start; pos < i; pos++) {
        terms.push(normalized[pos]!);
      }
      for (let pos = start; pos < i - 1; pos++) {
        terms.push(normalized.slice(pos, pos + 2));
      }
    } else {
      i++;
    }
  }
  return terms;
}

export function extractUniqueTermsInto(text: string, includeSubwords: boolean, seen: Set<string>, out: string[]): void {
  seen.clear();
  out.length = 0;
  const normalized = normalizeQueryFast(text);
  const len = normalized.length;
  let i = 0;
  while (i < len) {
    const code = normalized.charCodeAt(i);
    if (isAsciiAlnum(code)) {
      const start = i;
      i++;
      while (i < len && isAsciiAlnum(normalized.charCodeAt(i))) i++;
      const word = normalized.slice(start, i);
      if (!seen.has(word)) {
        seen.add(word);
        out.push(word);
      }
      const stemmed = stemAsciiWord(word);
      if (stemmed !== word && stemmed.length >= 3 && !seen.has(stemmed)) {
        seen.add(stemmed);
        out.push(stemmed);
      }
      if (includeSubwords && word.length >= 4) {
        for (let off = 0; off <= word.length - 3; off++) {
          const tri = `#${word.slice(off, off + 3)}`;
          if (!seen.has(tri)) {
            seen.add(tri);
            out.push(tri);
          }
        }
      }
    } else if (isCjkCharCode(code)) {
      const start = i;
      i++;
      while (i < len && isCjkCharCode(normalized.charCodeAt(i))) i++;
      for (let pos = start; pos < i; pos++) {
        const ch = normalized[pos]!;
        if (!seen.has(ch)) {
          seen.add(ch);
          out.push(ch);
        }
      }
      for (let pos = start; pos < i - 1; pos++) {
        const bi = normalized.slice(pos, pos + 2);
        if (!seen.has(bi)) {
          seen.add(bi);
          out.push(bi);
        }
      }
    } else {
      i++;
    }
  }
}

function collectMatchedIds(weights: Float32Array, limit: number): number[] {
  const entries: { id: number; w: number }[] = [];
  for (let i = 0; i < weights.length; i++) {
    if (weights[i]! > 0) entries.push({ id: i, w: weights[i]! });
  }
  entries.sort((a, b) => b.w - a.w || a.id - b.id);
  return entries.slice(0, limit).map(entry => entry.id);
}

function inferRisk(actionIds: readonly number[]): CapabilityRisk {
  if (actionIds.length === 0) return "unknown";
  let hasRead = false;
  let hasWrite = false;
  for (const id of actionIds) {
    const action = ACTION_LIST[id]!;
    if (READ_ONLY_ACTIONS.has(action)) hasRead = true;
    else hasWrite = true;
  }
  if (hasWrite) return "write";
  if (hasRead) return "read";
  return "unknown";
}

export function buildCapabilityCard(source: CapabilitySource, id: number): CapabilityCard {
  const server = source.server ?? "";
  const bareName = source.bareName ?? source.name;
  const parametersText = extractParameterText(source.inputSchema);
  const nameNorm = normalizeQueryFast(`${bareName} ${source.name}`);
  const descNorm = normalizeQueryFast(source.description);

  let actionIds: number[] = [];
  let objectIds: number[] = [];

  const structuredTokens = bareName.toLowerCase().split(/[-_]+/).filter(Boolean);
  if (source.explicitAction && ACTION_INDEX.has(source.explicitAction)) {
    actionIds = [ACTION_INDEX.get(source.explicitAction)!];
  } else if (structuredTokens.length >= 2 && ACTION_INDEX.has(structuredTokens[0]!)) {
    actionIds = [ACTION_INDEX.get(structuredTokens[0]!)!];
  } else {
    detectConceptScores(nameNorm, ACTION_MATCHER, ACTION_SCRATCH);
    actionIds = collectMatchedIds(ACTION_SCRATCH, 2);
    if (actionIds.length === 0) {
      detectConceptScores(descNorm, ACTION_MATCHER, ACTION_SCRATCH);
      actionIds = collectMatchedIds(ACTION_SCRATCH, 2);
    }
  }

  if (source.explicitObject && OBJECT_INDEX.has(source.explicitObject)) {
    objectIds = [OBJECT_INDEX.get(source.explicitObject)!];
  } else if (structuredTokens.length >= 2 && ACTION_INDEX.has(structuredTokens[0]!)) {
    const restKey = structuredTokens.slice(1).join("-");
    const directObj = OBJECT_INDEX.get(restKey);
    if (directObj !== undefined) {
      objectIds = [directObj];
    } else {
      detectConceptScores(normalizeQueryFast(structuredTokens.slice(1).join(" ")), OBJECT_MATCHER, OBJECT_SCRATCH);
      objectIds = collectMatchedIds(OBJECT_SCRATCH, 2);
    }
  } else {
    detectConceptScores(nameNorm, OBJECT_MATCHER, OBJECT_SCRATCH);
    objectIds = collectMatchedIds(OBJECT_SCRATCH, 2);
    if (objectIds.length === 0) {
      detectConceptScores(descNorm, OBJECT_MATCHER, OBJECT_SCRATCH);
      objectIds = collectMatchedIds(OBJECT_SCRATCH, 2);
    }
  }

  let serverId = -1;
  if (server) {
    const known = SERVER_INDEX.get(server.toLowerCase());
    if (known !== undefined) {
      serverId = known;
    } else {
      detectConceptScores(normalizeQueryFast(server), SERVER_MATCHER, SERVER_SCRATCH);
      const matched = collectMatchedIds(SERVER_SCRATCH, 1);
      if (matched.length > 0) serverId = matched[0]!;
    }
  }

  let actionMask = 0;
  for (const aid of actionIds) actionMask |= 1 << aid;
  let objectMaskLo = 0;
  let objectMaskHi = 0;
  for (const oid of objectIds) {
    if (oid < 30) objectMaskLo |= 1 << oid;
    else objectMaskHi |= 1 << (oid - 30);
  }

  const aliasParts: string[] = [];
  const exampleParts: string[] = [];
  for (const aid of actionIds) {
    const key = ACTION_LIST[aid]!;
    const terms = ACTION_CONCEPTS[key]!;
    aliasParts.push(key, ...terms);
  }
  for (const oid of objectIds) {
    const key = OBJECT_LIST[oid]!;
    const terms = OBJECT_CONCEPTS[key]!;
    aliasParts.push(key, ...terms);
  }
  if (serverId >= 0) {
    const key = SERVER_LIST[serverId]!;
    aliasParts.push(key, ...SERVER_CONCEPTS[key]!);
  } else if (server) {
    aliasParts.push(server);
  }
  if (source.explicitAliases?.length) {
    aliasParts.push(...source.explicitAliases);
  }

  if (actionIds.length > 0 && objectIds.length > 0) {
    const aKey = ACTION_LIST[actionIds[0]!]!;
    const oKey = OBJECT_LIST[objectIds[0]!]!;
    const aTerms = ACTION_CONCEPTS[aKey]!;
    const oTerms = OBJECT_CONCEPTS[oKey]!;
    exampleParts.push(
      `${aTerms[0] ?? aKey}${oTerms[0] ?? oKey}`,
      `${aTerms[1] ?? aKey} ${oTerms[1] ?? oKey}`,
      `${aKey} ${oKey}${server ? ` ${server}` : ""}`,
    );
  }

  const schemaDigest = sha256Hex(JSON.stringify(canonicalJson(source.inputSchema ?? {})));
  const version = source.version ?? "";
  const identityDigest = sha256Hex(
    JSON.stringify([
      CARD_SCHEMA_VERSION,
      source.kind,
      source.name,
      bareName,
      server,
      source.directory ?? "",
      version,
      schemaDigest,
      source.description,
    ]),
  );

  return {
    id,
    kind: source.kind,
    name: source.name,
    bareName,
    server,
    description: source.description,
    parametersText,
    actionIds,
    objectIds,
    serverId,
    actionMask,
    objectMaskLo,
    objectMaskHi,
    aliasesText: aliasParts.join(" "),
    examplesText: exampleParts.join(" "),
    risk: inferRisk(actionIds),
    identityDigest,
    schemaDigest,
    version,
    enabled: source.enabled ?? true,
    modelInvocable: source.modelInvocable ?? true,
    pinned: source.pinned ?? false,
  };
}
