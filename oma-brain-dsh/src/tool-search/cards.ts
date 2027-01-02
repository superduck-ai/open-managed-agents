import { createHash } from "node:crypto";
import type { CapabilityRisk, ToolSearchKind } from "./contracts.ts";
import {
  ACTION_CONCEPTS, ACTION_INDEX, ACTION_LIST, ACTION_MATCHER,
  OBJECT_CONCEPTS, OBJECT_INDEX, OBJECT_LIST, OBJECT_MATCHER,
  READ_ONLY_ACTIONS, SERVER_CONCEPTS, SERVER_INDEX, SERVER_LIST, SERVER_MATCHER,
  detectConceptScores, isAsciiAlnum, isCjkCharCode, normalizeQueryFast, stemAsciiWord,
  type FastConceptMatcher,
} from "./lexicon.ts";

export interface CapabilitySource {
  kind: ToolSearchKind;
  name: string;
  bareName?: string;
  server?: string;
  description: string;
  inputSchema?: Record<string, unknown>;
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
  readonly actionIds: readonly number[];
  readonly objectIds: readonly number[];
  readonly serverId: number;
  readonly actionMask: number;
  readonly objectMaskLo: number;
  readonly objectMaskHi: number;
  readonly risk: CapabilityRisk;
  readonly enabled: boolean;
  readonly modelInvocable: boolean;
}

const ACTION_SCRATCH = new Float32Array(ACTION_LIST.length);
const OBJECT_SCRATCH = new Float32Array(OBJECT_LIST.length);
const SERVER_SCRATCH = new Float32Array(SERVER_LIST.length);

export function sha256Hex(data: Uint8Array | string): string {
  return createHash("sha256").update(data).digest("hex");
}

export function compareUtf8Bytes(left: string, right: string): number {
  return left === right ? 0 : Buffer.compare(Buffer.from(left, "utf8"), Buffer.from(right, "utf8"));
}

export function extractParameterText(inputSchema?: Record<string, unknown>): string {
  const props = inputSchema?.properties;
  if (!props || typeof props !== "object" || Array.isArray(props)) return "";
  const parts: string[] = [];
  let length = 0;
  for (const [key, value] of Object.entries(props as Record<string, unknown>)) {
    const desc = value && typeof value === "object" && !Array.isArray(value) ? (value as Record<string, unknown>).description : undefined;
    const segment = typeof desc === "string" && desc.trim() ? `${key} ${desc.trim()}` : key;
    if (length + segment.length > 1024) {
      if (1024 - length > 0) parts.push(segment.slice(0, 1024 - length));
      break;
    }
    parts.push(segment);
    length += segment.length + 1;
  }
  return parts.join(" ");
}

export function cardIndexTexts(card: CapabilityCard, inputSchema?: Record<string, unknown>): readonly string[] {
  const aliases: string[] = [];
  for (const aid of card.actionIds) aliases.push(ACTION_LIST[aid]!, ...ACTION_CONCEPTS[ACTION_LIST[aid]!]!);
  for (const oid of card.objectIds) aliases.push(OBJECT_LIST[oid]!, ...OBJECT_CONCEPTS[OBJECT_LIST[oid]!]!);
  if (card.serverId >= 0) aliases.push(SERVER_LIST[card.serverId]!, ...SERVER_CONCEPTS[SERVER_LIST[card.serverId]!]!);
  else if (card.server) aliases.push(card.server);

  const examples: string[] = [];
  if (card.actionIds.length > 0 && card.objectIds.length > 0) {
    const aKey = ACTION_LIST[card.actionIds[0]!]!;
    const oKey = OBJECT_LIST[card.objectIds[0]!]!;
    const aTerms = ACTION_CONCEPTS[aKey]!;
    const oTerms = OBJECT_CONCEPTS[oKey]!;
    examples.push(
      `${aTerms[0] ?? aKey}${oTerms[0] ?? oKey}`,
      `${aTerms[1] ?? aKey} ${oTerms[1] ?? oKey}`,
      `${aKey} ${oKey}${card.server ? ` ${card.server}` : ""}`,
    );
  }
  return [card.name, card.description, extractParameterText(inputSchema), aliases.join(" "), examples.join(" ")];
}

function pushTerm(term: string, out: string[], seen?: Set<string>): void {
  if (seen) {
    if (seen.has(term)) return;
    seen.add(term);
  }
  out.push(term);
}

export function scanTermsInto(text: string, includeSubwords: boolean, out: string[], seen?: Set<string>): void {
  seen?.clear();
  out.length = 0;
  const norm = normalizeQueryFast(text);
  for (let i = 0, len = norm.length; i < len; ) {
    const code = norm.charCodeAt(i);
    if (isAsciiAlnum(code)) {
      const start = i++;
      while (i < len && isAsciiAlnum(norm.charCodeAt(i))) i++;
      const word = norm.slice(start, i);
      pushTerm(word, out, seen);
      const stemmed = stemAsciiWord(word);
      if (stemmed !== word && stemmed.length >= 3) pushTerm(stemmed, out, seen);
      if (includeSubwords && word.length >= 4) {
        for (let off = 0; off <= word.length - 3; off++) pushTerm(`#${word.slice(off, off + 3)}`, out, seen);
      }
    } else if (isCjkCharCode(code)) {
      const start = i++;
      while (i < len && isCjkCharCode(norm.charCodeAt(i))) i++;
      for (let pos = start; pos < i; pos++) pushTerm(norm[pos]!, out, seen);
      for (let pos = start; pos < i - 1; pos++) pushTerm(norm.slice(pos, pos + 2), out, seen);
    } else {
      i++;
    }
  }
}

function scanTopConcepts(text: string, matcher: FastConceptMatcher, scratch: Float32Array, limit: number): number[] {
  detectConceptScores(text, matcher, scratch);
  const entries: { id: number; w: number }[] = [];
  for (let i = 0; i < scratch.length; i++) if (scratch[i]! > 0) entries.push({ id: i, w: scratch[i]! });
  entries.sort((a, b) => b.w - a.w || a.id - b.id);
  return entries.slice(0, limit).map(entry => entry.id);
}

function topConcepts(primary: string, fallback: string, matcher: FastConceptMatcher, scratch: Float32Array, limit: number): number[] {
  const matched = scanTopConcepts(primary, matcher, scratch, limit);
  return matched.length > 0 || !fallback ? matched : scanTopConcepts(fallback, matcher, scratch, limit);
}

export function buildCapabilityCard(source: CapabilitySource, id: number): CapabilityCard {
  const server = source.server ?? "";
  const bareName = source.bareName ?? source.name;
  const nameNorm = normalizeQueryFast(`${bareName} ${source.name}`);
  const descNorm = normalizeQueryFast(source.description);
  const tokens = bareName.toLowerCase().split(/[-_]+/).filter(Boolean);
  const structuredAction = tokens.length >= 2 ? ACTION_INDEX.get(tokens[0]!) : undefined;

  const actionIds = structuredAction !== undefined
    ? [structuredAction]
    : topConcepts(nameNorm, descNorm, ACTION_MATCHER, ACTION_SCRATCH, 2);

  const directObj = structuredAction !== undefined ? OBJECT_INDEX.get(tokens.slice(1).join("-")) : undefined;
  const objectIds = directObj !== undefined
    ? [directObj]
    : structuredAction !== undefined
      ? topConcepts(normalizeQueryFast(tokens.slice(1).join(" ")), "", OBJECT_MATCHER, OBJECT_SCRATCH, 2)
      : topConcepts(nameNorm, descNorm, OBJECT_MATCHER, OBJECT_SCRATCH, 2);

  const serverId = !server
    ? -1
    : (SERVER_INDEX.get(server.toLowerCase()) ?? topConcepts(normalizeQueryFast(server), "", SERVER_MATCHER, SERVER_SCRATCH, 1)[0] ?? -1);

  let actionMask = 0;
  for (const aid of actionIds) actionMask |= 1 << aid;
  let objectMaskLo = 0;
  let objectMaskHi = 0;
  for (const oid of objectIds) {
    if (oid < 30) objectMaskLo |= 1 << oid;
    else objectMaskHi |= 1 << (oid - 30);
  }
  const risk: CapabilityRisk = actionIds.length === 0
    ? "unknown"
    : actionIds.some(aid => !READ_ONLY_ACTIONS.has(ACTION_LIST[aid]!)) ? "write" : "read";

  return {
    id,
    kind: source.kind,
    name: source.name,
    bareName,
    server,
    description: source.description,
    actionIds,
    objectIds,
    serverId,
    actionMask,
    objectMaskLo,
    objectMaskHi,
    risk,
    enabled: source.enabled ?? true,
    modelInvocable: source.modelInvocable ?? true,
  };
}
