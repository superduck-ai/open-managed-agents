import { createHash } from "node:crypto";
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
  type FastConceptMatcher,
} from "./lexicon.ts";

export interface CapabilitySource {
  kind: ToolSearchKind;
  name: string;
  bareName?: string;
  server?: string;
  description: string;
  inputSchema?: Record<string, unknown>;
  version?: string;
  directory?: string;
  enabled?: boolean;
  modelInvocable?: boolean;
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
  readonly enabled: boolean;
  readonly modelInvocable: boolean;
}

const MAX_PARAM_TEXT_LEN = 1024;
const ACTION_SCRATCH = new Float32Array(ACTION_LIST.length);
const OBJECT_SCRATCH = new Float32Array(OBJECT_LIST.length);
const SERVER_SCRATCH = new Float32Array(SERVER_LIST.length);

export function sha256Hex(text: string): string {
  return createHash("sha256").update(text).digest("hex");
}

export function extractParameterText(inputSchema?: Record<string, unknown>): string {
  const properties = inputSchema?.properties;
  if (!properties || typeof properties !== "object" || Array.isArray(properties)) return "";
  const parts: string[] = [];
  let length = 0;
  for (const [key, value] of Object.entries(properties as Record<string, unknown>)) {
    const desc = value && typeof value === "object" && !Array.isArray(value)
      ? (value as Record<string, unknown>).description
      : undefined;
    const segment = typeof desc === "string" && desc.trim() ? `${key} ${desc.trim()}` : key;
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

function pushTerm(term: string, out: string[], seen?: Set<string>): void {
  if (seen) {
    if (seen.has(term)) return;
    seen.add(term);
  }
  out.push(term);
}

export function scanTermsInto(
  text: string,
  includeSubwords: boolean,
  out: string[],
  seen?: Set<string>,
): void {
  seen?.clear();
  out.length = 0;
  const normalized = normalizeQueryFast(text);
  const len = normalized.length;
  let i = 0;
  while (i < len) {
    const code = normalized.charCodeAt(i);
    if (isAsciiAlnum(code)) {
      const start = i++;
      while (i < len && isAsciiAlnum(normalized.charCodeAt(i))) i++;
      const word = normalized.slice(start, i);
      pushTerm(word, out, seen);
      const stemmed = stemAsciiWord(word);
      if (stemmed !== word && stemmed.length >= 3) pushTerm(stemmed, out, seen);
      if (includeSubwords && word.length >= 4) {
        for (let off = 0; off <= word.length - 3; off++) pushTerm(`#${word.slice(off, off + 3)}`, out, seen);
      }
    } else if (isCjkCharCode(code)) {
      const start = i++;
      while (i < len && isCjkCharCode(normalized.charCodeAt(i))) i++;
      for (let pos = start; pos < i; pos++) pushTerm(normalized[pos]!, out, seen);
      for (let pos = start; pos < i - 1; pos++) pushTerm(normalized.slice(pos, pos + 2), out, seen);
    } else {
      i++;
    }
  }
}

function collectTopConceptIdsOnce(
  text: string,
  matcher: FastConceptMatcher,
  scratch: Float32Array,
  limit: number,
): number[] {
  detectConceptScores(text, matcher, scratch);
  const entries: { id: number; w: number }[] = [];
  for (let i = 0; i < scratch.length; i++) {
    if (scratch[i]! > 0) entries.push({ id: i, w: scratch[i]! });
  }
  entries.sort((a, b) => b.w - a.w || a.id - b.id);
  return entries.slice(0, limit).map(entry => entry.id);
}

function collectTopConceptIds(
  primaryText: string,
  fallbackText: string,
  matcher: FastConceptMatcher,
  scratch: Float32Array,
  limit: number,
): number[] {
  const matched = collectTopConceptIdsOnce(primaryText, matcher, scratch, limit);
  return matched.length > 0 || !fallbackText ? matched : collectTopConceptIdsOnce(fallbackText, matcher, scratch, limit);
}

function inferRisk(actionIds: readonly number[]): CapabilityRisk {
  if (actionIds.length === 0) return "unknown";
  for (const id of actionIds) {
    if (!READ_ONLY_ACTIONS.has(ACTION_LIST[id]!)) return "write";
  }
  return "read";
}

export function buildCapabilityCard(source: CapabilitySource, id: number): CapabilityCard {
  const server = source.server ?? "";
  const bareName = source.bareName ?? source.name;
  const parametersText = extractParameterText(source.inputSchema);
  const nameNorm = normalizeQueryFast(`${bareName} ${source.name}`);
  const descNorm = normalizeQueryFast(source.description);
  const structuredTokens = bareName.toLowerCase().split(/[-_]+/).filter(Boolean);
  const structuredAction = structuredTokens.length >= 2 ? ACTION_INDEX.get(structuredTokens[0]!) : undefined;

  const actionIds = structuredAction !== undefined
    ? [structuredAction]
    : collectTopConceptIds(nameNorm, descNorm, ACTION_MATCHER, ACTION_SCRATCH, 2);

  let objectIds: number[];
  if (structuredAction !== undefined) {
    const directObj = OBJECT_INDEX.get(structuredTokens.slice(1).join("-"));
    objectIds = directObj !== undefined
      ? [directObj]
      : collectTopConceptIds(normalizeQueryFast(structuredTokens.slice(1).join(" ")), "", OBJECT_MATCHER, OBJECT_SCRATCH, 2);
  } else {
    objectIds = collectTopConceptIds(nameNorm, descNorm, OBJECT_MATCHER, OBJECT_SCRATCH, 2);
  }

  let serverId = -1;
  if (server) {
    const known = SERVER_INDEX.get(server.toLowerCase());
    if (known !== undefined) {
      serverId = known;
    } else {
      const matched = collectTopConceptIds(normalizeQueryFast(server), "", SERVER_MATCHER, SERVER_SCRATCH, 1);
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
  for (const aid of actionIds) aliasParts.push(ACTION_LIST[aid]!, ...ACTION_CONCEPTS[ACTION_LIST[aid]!]!);
  for (const oid of objectIds) aliasParts.push(OBJECT_LIST[oid]!, ...OBJECT_CONCEPTS[OBJECT_LIST[oid]!]!);
  if (serverId >= 0) aliasParts.push(SERVER_LIST[serverId]!, ...SERVER_CONCEPTS[SERVER_LIST[serverId]!]!);
  else if (server) aliasParts.push(server);

  const exampleParts: string[] = [];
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
    enabled: source.enabled ?? true,
    modelInvocable: source.modelInvocable ?? true,
  };
}
