import {
  buildCapabilityCard, cardIndexTexts, compareUtf8Bytes, scanTermsInto, sha256Hex,
  type CapabilityCard, type CapabilitySource,
} from "./cards.ts";
import type { ToolSearchKind, ToolSearchStatus } from "./contracts.ts";
import {
  extractConstraintScope, isCardPermittedByScope, maskFromWeights,
  PAST_DELETED_RESTORE_PATTERN, splitMaskFromWeights,
  type AllowScope, type ConstraintOutcome,
} from "./constraints.ts";
import {
  ACTION_INDEX, ACTION_LIST, ACTION_MATCHER, OBJECT_LIST, OBJECT_MATCHER,
  SERVER_LIST, SERVER_MATCHER, isAsciiAlnum, normalizeQueryFast, type FastConceptMatcher,
} from "./lexicon.ts";

export interface LocalSearchOptions {
  kind?: ToolSearchKind;
  server?: string;
  limit?: number;
  signal?: AbortSignal;
  userConstraintScope?: ConstraintOutcome;
  allowedIds?: ReadonlySet<number>;
}

export interface LocalSearchResult {
  readonly status: ToolSearchStatus;
  readonly hits: readonly { readonly card: CapabilityCard; readonly score: number }[];
  readonly scope: ConstraintOutcome;
  readonly stats: { readonly postingsVisited: number; readonly bytesScanned: number; readonly candidatesEvaluated: number };
}

const FIELD_WEIGHTS = [3.0, 1.5, 0.5, 2.0, 1.0] as const;
const SPAN_STRIDE = 65536;
const EXACT_NAME_PATTERN = /[a-z0-9]+(?:(?:__|[-_])[a-z0-9]+)+/g;
const BARE_SNAKE_PATTERN = /[a-z]+(?:_[a-z]+)+/g;
const DELETE_ID = ACTION_INDEX.get("delete")!;
const RESTORE_ID = ACTION_INDEX.get("restore")!;
const ARCHIVE_ID = ACTION_INDEX.get("archive")!;

function pushBucket<K, V>(map: Map<K, V[]>, key: K, val: V): void {
  let list = map.get(key);
  if (!list) map.set(key, (list = []));
  list.push(val);
}

function editDistanceAtMostOne(a: string, b: string): boolean {
  const la = a.length, lb = b.length;
  if (Math.abs(la - lb) > 1) return false;
  if (la === lb) {
    let diff = 0;
    for (let i = 0; i < la; i++) {
      if (a.charCodeAt(i) !== b.charCodeAt(i)) {
        if (i + 1 < la && a.charCodeAt(i) === b.charCodeAt(i + 1) && a.charCodeAt(i + 1) === b.charCodeAt(i)) i++;
        if (++diff > 1) return false;
      }
    }
    return diff === 1;
  }
  const [shorter, longer] = la < lb ? [a, b] : [b, a];
  for (let i = 0, j = 0, skipped = false; i < shorter.length && j < longer.length; ) {
    if (shorter.charCodeAt(i) === longer.charCodeAt(j)) { i++; j++; }
    else if (!skipped) { skipped = true; j++; }
    else return false;
  }
  return true;
}

function buildFuzzyTable(matcher: FastConceptMatcher): Map<number, string[]> {
  const byLen = new Map<number, string[]>();
  for (const word of matcher.asciiWordMap.keys()) if (word.length >= 4) pushBucket(byLen, word.length, word);
  return byLen;
}

const ACTION_FUZZY = buildFuzzyTable(ACTION_MATCHER);
const OBJECT_FUZZY = buildFuzzyTable(OBJECT_MATCHER);
const SERVER_FUZZY = buildFuzzyTable(SERVER_MATCHER);

function applyFuzzyConceptBoost(text: string, matcher: FastConceptMatcher, buckets: Map<number, string[]>, out: Float32Array): boolean {
  let matched = false;
  for (let i = 0, len = text.length; i < len; ) {
    if (!isAsciiAlnum(text.charCodeAt(i))) { i++; continue; }
    const start = i++;
    while (i < len && isAsciiAlnum(text.charCodeAt(i))) i++;
    const wordLen = i - start;
    if (wordLen < 5 || wordLen > 20) continue;
    const word = text.slice(start, i);
    if (matcher.asciiWordMap.has(word)) continue;
    for (let candLen = wordLen - 1; candLen <= wordLen + 1; candLen++) {
      const bucket = buckets.get(candLen);
      if (!bucket) continue;
      for (let b = 0; b < bucket.length; b++) {
        const target = bucket[b]!;
        if (target.charCodeAt(0) !== word.charCodeAt(0) && target.charCodeAt(target.length - 1) !== word.charCodeAt(wordLen - 1)) continue;
        if (!editDistanceAtMostOne(word, target)) continue;
        for (const hit of matcher.asciiWordMap.get(target)!) {
          const w = hit.weight * 0.9;
          if (w > out[hit.id]!) { out[hit.id] = w; matched = true; }
        }
      }
    }
  }
  return matched;
}

function countBits(mask: number): number {
  let count = 0;
  for (let n = mask; n !== 0; n &= n - 1) count++;
  return count;
}

function maxWeight(ids: readonly number[], weights: Float32Array): number {
  let best = 0;
  for (let i = 0; i < ids.length; i++) if (weights[ids[i]!]! > best) best = weights[ids[i]!]!;
  return best;
}

function emptyResult(status: ToolSearchStatus, scope: ConstraintOutcome, postingsVisited = 0, bytesScanned = 0, candidatesEvaluated = 0): LocalSearchResult {
  return { status, hits: [], scope, stats: { postingsVisited, bytesScanned, candidatesEvaluated } };
}

interface EvalContext {
  limit: number;
  kindFilter: number;
  explicitServer?: string;
  hasConcept: boolean;
  effectiveDenied: boolean;
  queryDenied: boolean;
  actionMask: number;
  objLo: number;
  objHi: number;
  serverMask: number;
  effectiveScope: AllowScope;
  queryScope: AllowScope;
  allowedIds?: ReadonlySet<number>;
  exactSet?: ReadonlySet<number>;
  lexEpoch: number;
  evalEpoch: number;
}

export class LocalCapabilityIndex {
  readonly cards: readonly CapabilityCard[];
  readonly typedArrayBytes: number;

  private readonly nameToId = new Map<string, number>();
  private readonly bareToIds = new Map<string, number[]>();
  private readonly serverNameToIds = new Map<string, Int32Array>();
  private readonly dynamicServerMap = new Map<string, number>();
  private readonly validTriples = new Set<number>();
  private readonly termToSpan = new Map<string, number>();
  private readonly postingDocIds: Int32Array;
  private readonly postingWeights: Float32Array;
  private readonly serverToDocs: readonly Int32Array[];
  private readonly objectToDocs: readonly Int32Array[];
  private readonly actionToDocs: readonly Int32Array[];
  private readonly cardServerId: Int16Array;
  private readonly cardFlags: Uint8Array;

  private readonly lexScores: Float32Array;
  private readonly lexEpoch: Uint32Array;
  private readonly evalEpoch: Uint32Array;
  private readonly touchedDocs: Int32Array;
  private readonly queryTermSet = new Set<string>();
  private readonly queryTerms: string[] = [];
  private readonly topIds = new Int32Array(16);
  private readonly topScores = new Float32Array(16);
  private epoch = 0;
  private evalRunEpoch = 0;
  private topCount = 0;
  private candidatesEvaluated = 0;

  constructor(cards: readonly CapabilityCard[], schemas?: readonly (Record<string, unknown> | undefined)[]) {
    this.cards = cards;
    const n = cards.length;
    this.cardServerId = new Int16Array(n);
    this.cardFlags = new Uint8Array(n);
    this.lexScores = new Float32Array(n);
    this.lexEpoch = new Uint32Array(n);
    this.evalEpoch = new Uint32Array(n);
    this.touchedDocs = new Int32Array(n);

    const serverBuckets: number[][] = Array.from({ length: SERVER_LIST.length }, () => []);
    const objectBuckets: number[][] = Array.from({ length: OBJECT_LIST.length }, () => []);
    const actionBuckets: number[][] = Array.from({ length: ACTION_LIST.length }, () => []);
    const serverNameBuckets = new Map<string, number[]>();
    const docFieldTermCounts: Map<string, number>[][] = new Array(n);
    const fieldTotals = new Float64Array(5);
    const fieldNonEmpty = new Int32Array(5);
    const termScratch: string[] = [];

    for (let i = 0; i < n; i++) {
      const card = cards[i]!;
      this.nameToId.set(card.name.toLowerCase(), i);
      if (card.kind === "mcp") {
        pushBucket(this.bareToIds, card.bareName.toLowerCase(), i);
        const srvKey = card.server.toLowerCase();
        pushBucket(serverNameBuckets, srvKey, i);
        if (card.serverId >= 0) {
          this.dynamicServerMap.set(srvKey, card.serverId);
          serverBuckets[card.serverId]!.push(i);
        }
      }
      for (const oid of card.objectIds) objectBuckets[oid]!.push(i);
      for (const aid of card.actionIds) actionBuckets[aid]!.push(i);
      this.cardServerId[i] = card.serverId;
      this.cardFlags[i] = (card.enabled ? 1 : 0) | (card.kind === "skill" ? 2 : 0) | (card.modelInvocable ? 4 : 0) | (card.risk !== "read" ? 8 : 0);

      if (card.enabled && (card.kind === "mcp" || card.modelInvocable)) {
        const srvKey = card.serverId >= 0 ? card.serverId + 1 : 0;
        for (const aid of card.actionIds) for (const oid of card.objectIds) this.validTriples.add((aid << 12) | (oid << 6) | srvKey);
      }

      const fieldTexts = cardIndexTexts(card, schemas?.[i]);
      const fieldMaps: Map<string, number>[] = new Array(5);
      for (let f = 0; f < 5; f++) {
        scanTermsInto(fieldTexts[f]!, f <= 1, termScratch);
        const map = new Map<string, number>();
        for (let t = 0; t < termScratch.length; t++) map.set(termScratch[t]!, (map.get(termScratch[t]!) ?? 0) + 1);
        fieldMaps[f] = map;
        if (termScratch.length > 0) { fieldTotals[f]! += termScratch.length; fieldNonEmpty[f]! += 1; }
      }
      docFieldTermCounts[i] = fieldMaps;
    }

    for (const [key, list] of serverNameBuckets) this.serverNameToIds.set(key, Int32Array.from(list));
    this.serverToDocs = serverBuckets.map(list => Int32Array.from(list));
    this.objectToDocs = objectBuckets.map(list => Int32Array.from(list));
    this.actionToDocs = actionBuckets.map(list => Int32Array.from(list));

    const fieldMeans = Float64Array.from({ length: 5 }, (_, f) => (fieldNonEmpty[f]! > 0 ? fieldTotals[f]! / fieldNonEmpty[f]! : 1));
    const rawPostings = new Map<string, number[]>();
    const weightedTf = new Map<string, number>();
    for (let i = 0; i < n; i++) {
      weightedTf.clear();
      const fieldMaps = docFieldTermCounts[i]!;
      for (let f = 0; f < 5; f++) {
        const map = fieldMaps[f]!;
        if (map.size === 0) continue;
        let fieldLen = 0;
        for (const count of map.values()) fieldLen += count;
        const factor = FIELD_WEIGHTS[f]! / (0.25 + 0.75 * (fieldLen / fieldMeans[f]!));
        for (const [term, count] of map) weightedTf.set(term, (weightedTf.get(term) ?? 0) + count * factor);
      }
      for (const [term, tf] of weightedTf) {
        let list = rawPostings.get(term);
        if (!list) rawPostings.set(term, (list = []));
        list.push(i, (2.2 * tf) / (1.2 + tf));
      }
    }

    let totalPostings = 0;
    for (const list of rawPostings.values()) totalPostings += list.length >> 1;
    this.postingDocIds = new Int32Array(totalPostings);
    this.postingWeights = new Float32Array(totalPostings);
    let offset = 0;
    for (const [term, list] of rawPostings) {
      const df = list.length >> 1;
      const idf = Math.log((n + 1) / (df + 0.5)) * (term.length === 1 || term.charCodeAt(0) === 35 ? 0.25 : 1);
      this.termToSpan.set(term, offset * SPAN_STRIDE + df);
      for (let p = 0; p < list.length; p += 2) {
        this.postingDocIds[offset] = list[p]!;
        this.postingWeights[offset++] = list[p + 1]! * idf;
      }
    }

    this.typedArrayBytes = [
      this.postingDocIds, this.postingWeights, this.cardServerId, this.cardFlags,
      this.lexScores, this.lexEpoch, this.evalEpoch, this.touchedDocs,
      ...this.serverToDocs, ...this.objectToDocs, ...this.actionToDocs,
    ].reduce((sum, arr) => sum + arr.byteLength, 0);
  }

  search(query: string, options: LocalSearchOptions = {}): LocalSearchResult {
    const limit = Math.max(1, Math.min(10, options.limit ?? 5));
    if (options.signal?.aborted) return emptyResult("unavailable", { kind: "none", reason: "aborted" });

    const queryScope = extractConstraintScope(query, this.dynamicServerMap);
    const effectiveScope = options.userConstraintScope ?? queryScope;
    if (effectiveScope.kind !== "allow") return emptyResult(effectiveScope.kind, effectiveScope);
    if (queryScope.kind !== "allow") return emptyResult(queryScope.kind, queryScope);

    const masks = this.resolveMasks(queryScope);
    const explicitServer = options.server?.toLowerCase();
    const explicitServerIds = explicitServer !== undefined ? this.serverNameToIds.get(explicitServer) : undefined;
    if (explicitServer !== undefined && !explicitServerIds) return emptyResult("none", effectiveScope);

    const normQuery = normalizeQueryFast(queryScope.positiveText);
    const exactIds = this.findExactMatches(normQuery);
    if (exactIds.length === 0 && masks.server === 0 && explicitServer === undefined) {
      const ambiguousCount = this.findAmbiguousBareCount(normQuery, options.allowedIds);
      if (ambiguousCount > 1) return emptyResult("ask", { kind: "ask", reason: "ambiguous_bare_name" }, 0, 0, ambiguousCount);
    }
    if (exactIds.length === 0 && explicitServer === undefined && options.kind === undefined && this.isImpossibleTriple(masks.action, masks.objLo, masks.objHi, masks.server)) {
      return emptyResult("none", effectiveScope);
    }

    const activeLexEpoch = this.bumpEpoch(true);
    const { touchedCount, postingsVisited, bytesScanned } = this.scoreLexical(queryScope.positiveText, activeLexEpoch);
    if (exactIds.length === 0 && masks.objLo === 0 && masks.objHi === 0 && masks.server === 0 && explicitServer === undefined && !this.hasStrongLexicalHit(touchedCount)) {
      return emptyResult("none", effectiveScope, postingsVisited, bytesScanned, touchedCount);
    }

    this.topCount = 0;
    this.candidatesEvaluated = 0;
    const ctx: EvalContext = {
      limit,
      kindFilter: options.kind === "skill" ? 2 : options.kind === "mcp" ? 0 : -1,
      explicitServer,
      hasConcept: masks.action !== 0 || masks.objLo !== 0 || masks.objHi !== 0 || masks.server !== 0,
      effectiveDenied: effectiveScope.denied.length > 0 || effectiveScope.denyAllWrites,
      queryDenied: queryScope !== effectiveScope && (queryScope.denied.length > 0 || queryScope.denyAllWrites),
      actionMask: masks.action,
      objLo: masks.objLo,
      objHi: masks.objHi,
      serverMask: masks.server,
      effectiveScope,
      queryScope,
      allowedIds: options.allowedIds,
      exactSet: exactIds.length > 0 ? new Set(exactIds) : undefined,
      lexEpoch: activeLexEpoch,
      evalEpoch: this.bumpEpoch(false),
    };

    if (explicitServerIds) {
      this.evaluateList(explicitServerIds, ctx);
    } else if (masks.server !== 0) {
      this.evaluateMask(masks.server, this.serverToDocs, 0, ctx);
      for (const id of exactIds) this.evaluateDoc(id, ctx);
    } else if (masks.objLo !== 0 || masks.objHi !== 0) {
      this.evaluateMask(masks.objLo, this.objectToDocs, 0, ctx);
      this.evaluateMask(masks.objHi, this.objectToDocs, 30, ctx);
      for (const id of exactIds) this.evaluateDoc(id, ctx);
    } else if (masks.action !== 0) {
      this.evaluateMask(masks.action, this.actionToDocs, 0, ctx);
      for (let i = 0; i < touchedCount; i++) this.evaluateDoc(this.touchedDocs[i]!, ctx);
    } else {
      for (let i = 0; i < touchedCount; i++) {
        if ((i & 255) === 255 && options.signal?.aborted) {
          return emptyResult("unavailable", effectiveScope, postingsVisited, bytesScanned + this.candidatesEvaluated * 24, this.candidatesEvaluated);
        }
        this.evaluateDoc(this.touchedDocs[i]!, ctx);
      }
    }

    const hits = Array.from({ length: this.topCount }, (_, i) => ({ card: this.cards[this.topIds[i]!]!, score: this.topScores[i]! }));
    return {
      status: this.topCount > 0 ? "hit" : "none",
      hits,
      scope: effectiveScope,
      stats: { postingsVisited, bytesScanned: bytesScanned + this.candidatesEvaluated * 24, candidatesEvaluated: this.candidatesEvaluated },
    };
  }

  private scoreLexical(text: string, activeEpoch: number) {
    scanTermsInto(text, true, this.queryTerms, this.queryTermSet);
    let touchedCount = 0, postingsVisited = 0;
    const { queryTerms: terms, postingDocIds, postingWeights, lexScores, lexEpoch, touchedDocs } = this;
    for (let t = 0; t < terms.length; t++) {
      const span = this.termToSpan.get(terms[t]!);
      if (span === undefined) continue;
      const len = span % SPAN_STRIDE;
      const start = (span - len) / SPAN_STRIDE;
      postingsVisited += len;
      for (let p = start; p < start + len; p++) {
        const docId = postingDocIds[p]!;
        const w = postingWeights[p]!;
        if (lexEpoch[docId] !== activeEpoch) { lexEpoch[docId] = activeEpoch; lexScores[docId] = w; touchedDocs[touchedCount++] = docId; }
        else lexScores[docId] = lexScores[docId]! + w;
      }
    }
    return { touchedCount, postingsVisited, bytesScanned: postingsVisited * 8 + touchedCount * 8 };
  }

  private resolveMasks(scope: AllowScope) {
    let action = scope.positiveActionMask, objLo = scope.positiveObjectMaskLo, objHi = scope.positiveObjectMaskHi, server = scope.positiveServerMask;
    if (action === 0 || (action === (1 << DELETE_ID) && PAST_DELETED_RESTORE_PATTERN.test(scope.positiveText))) {
      if (applyFuzzyConceptBoost(scope.positiveText, ACTION_MATCHER, ACTION_FUZZY, scope.actionWeights)) {
        if (scope.actionWeights[RESTORE_ID]! > 0 && PAST_DELETED_RESTORE_PATTERN.test(scope.positiveText)) {
          scope.actionWeights[DELETE_ID] = 0;
          scope.actionWeights[ARCHIVE_ID] = 0;
        }
        action = maskFromWeights(scope.actionWeights);
      }
    }
    if (objLo === 0 && objHi === 0 && applyFuzzyConceptBoost(scope.positiveText, OBJECT_MATCHER, OBJECT_FUZZY, scope.objectWeights)) {
      ({ lo: objLo, hi: objHi } = splitMaskFromWeights(scope.objectWeights));
    }
    if (server === 0 && applyFuzzyConceptBoost(scope.positiveText, SERVER_MATCHER, SERVER_FUZZY, scope.serverWeights)) {
      server = maskFromWeights(scope.serverWeights);
    }
    return { action, objLo, objHi, server };
  }

  private findExactMatches(normQuery: string): number[] {
    const ids: number[] = [];
    EXACT_NAME_PATTERN.lastIndex = 0;
    for (let m = EXACT_NAME_PATTERN.exec(normQuery); m; m = EXACT_NAME_PATTERN.exec(normQuery)) {
      const id = this.nameToId.get(m[0]);
      if (id !== undefined) ids.push(id);
    }
    return ids;
  }

  private findAmbiguousBareCount(normQuery: string, allowedIds?: ReadonlySet<number>): number {
    BARE_SNAKE_PATTERN.lastIndex = 0;
    for (let m = BARE_SNAKE_PATTERN.exec(normQuery); m; m = BARE_SNAKE_PATTERN.exec(normQuery)) {
      const matches = this.bareToIds.get(m[0]);
      if (!matches || matches.length <= 1) continue;
      let enabled = 0;
      for (const id of matches) if ((this.cardFlags[id]! & 1) !== 0 && (!allowedIds || allowedIds.has(id))) enabled++;
      if (enabled > 1) return enabled;
    }
    return 0;
  }

  private isImpossibleTriple(actionMask: number, objLo: number, objHi: number, serverMask: number): boolean {
    if (this.validTriples.size === 0 || countBits(actionMask) !== 1 || countBits(objLo) + countBits(objHi) !== 1 || countBits(serverMask) > 1) return false;
    const aid = 31 - Math.clz32(actionMask & -actionMask);
    const oid = objLo !== 0 ? 31 - Math.clz32(objLo & -objLo) : 30 + (31 - Math.clz32(objHi & -objHi));
    const sid = serverMask !== 0 ? 32 - Math.clz32(serverMask & -serverMask) : 0;
    return !this.validTriples.has((aid << 12) | (oid << 6) | sid);
  }

  private evaluateMask(mask: number, lists: readonly Int32Array[], offset: number, ctx: EvalContext): void {
    for (let m = mask; m !== 0; ) {
      const bit = m & -m;
      m ^= bit;
      this.evaluateList(lists[offset + (31 - Math.clz32(bit))]!, ctx);
    }
  }

  private evaluateList(list: Int32Array, ctx: EvalContext): void {
    for (let i = 0; i < list.length; i++) this.evaluateDoc(list[i]!, ctx);
  }

  private evaluateDoc(docId: number, ctx: EvalContext): void {
    if (this.evalEpoch[docId] === ctx.evalEpoch) return;
    this.evalEpoch[docId] = ctx.evalEpoch;

    const flags = this.cardFlags[docId]!;
    if ((flags & 1) === 0 || (flags & 6) === 2) return;
    if (ctx.kindFilter !== -1 && (flags & 2) !== ctx.kindFilter) return;
    if (ctx.allowedIds && !ctx.allowedIds.has(docId)) return;

    const srvId = this.cardServerId[docId]!;
    if (ctx.serverMask !== 0 && (srvId < 0 || (ctx.serverMask & (1 << srvId)) === 0)) return;
    if (ctx.effectiveScope.denyAllWrites && (flags & 8) !== 0) return;

    const card = this.cards[docId]!;
    if (ctx.explicitServer !== undefined && card.server.toLowerCase() !== ctx.explicitServer) return;
    if (ctx.effectiveDenied && !isCardPermittedByScope(card, ctx.effectiveScope)) return;
    if (ctx.queryDenied && !isCardPermittedByScope(card, ctx.queryScope)) return;

    this.candidatesEvaluated++;
    const v = this.lexEpoch[docId] === ctx.lexEpoch ? this.lexScores[docId]! : 0;
    const aConf = (card.actionMask & ctx.actionMask) !== 0 ? maxWeight(card.actionIds, ctx.queryScope.actionWeights) : 0;
    const oConf = (card.objectMaskLo & ctx.objLo) !== 0 || (card.objectMaskHi & ctx.objHi) !== 0 ? maxWeight(card.objectIds, ctx.queryScope.objectWeights) : 0;
    const sConf = srvId >= 0 ? ctx.queryScope.serverWeights[srvId]! : 0;
    const conceptScore = 5.0 * aConf + 7.0 * oConf + 6.0 * sConf;
    const exactBoost = ctx.exactSet?.has(docId) ? 100.0 : 0.0;
    if (exactBoost === 0 && conceptScore === 0 && v <= 0) return;
    if (exactBoost === 0 && ctx.serverMask === 0 && oConf === 0 && aConf === 0 && ctx.hasConcept && v < 4.0) return;

    const total = exactBoost + conceptScore + (3.0 * v) / (10.0 + v) + ((flags & 2) !== 0 ? 1.5 : 0.0);
    const { topIds, topScores } = this;
    const last = this.topCount - 1;
    if (this.topCount < ctx.limit || total > topScores[last]! || (total === topScores[last]! && docId < topIds[last]!)) {
      let pos = this.topCount < ctx.limit ? this.topCount++ : ctx.limit - 1;
      while (pos > 0 && (total > topScores[pos - 1]! || (total === topScores[pos - 1]! && docId < topIds[pos - 1]!))) {
        topIds[pos] = topIds[pos - 1]!;
        topScores[pos] = topScores[pos - 1]!;
        pos--;
      }
      topIds[pos] = docId;
      topScores[pos] = total;
    }
  }

  private hasStrongLexicalHit(touchedCount: number): boolean {
    for (let i = 0; i < touchedCount; i++) if (this.lexScores[this.touchedDocs[i]!]! >= 11.0) return true;
    return false;
  }

  private bumpEpoch(lexical: boolean): number {
    if (lexical) {
      if ((this.epoch = (this.epoch + 1) >>> 0) === 0) { this.lexEpoch.fill(0); this.epoch = 1; }
      return this.epoch;
    }
    if ((this.evalRunEpoch = (this.evalRunEpoch + 1) >>> 0) === 0) { this.evalEpoch.fill(0); this.evalRunEpoch = 1; }
    return this.evalRunEpoch;
  }
}

export class CatalogSnapshot {
  readonly generation: number;
  readonly complete: boolean;
  readonly cards: readonly CapabilityCard[];
  readonly indexB: LocalCapabilityIndex;
  readonly validNames: ReadonlySet<string>;
  readonly byName: ReadonlyMap<string, CapabilityCard>;
  readonly catalogDigest: string;
  readonly buildMs: number;

  constructor(generation: number, sources: readonly CapabilitySource[], complete = true) {
    const startNs = Bun.nanoseconds();
    this.generation = generation;
    this.complete = complete;
    const sorted = [...sources].sort((a, b) => compareUtf8Bytes(a.name, b.name));
    const seen = new Set<string>();
    const cards: CapabilityCard[] = [];
    const schemas: (Record<string, unknown> | undefined)[] = [];
    for (const source of sorted) {
      if (seen.has(source.name)) throw new Error(`Duplicate capability name in catalog: ${source.name}`);
      seen.add(source.name);
      cards.push(buildCapabilityCard(source, cards.length));
      schemas.push(source.inputSchema);
    }
    this.cards = cards;
    this.byName = new Map(cards.map(c => [c.name, c]));
    this.validNames = new Set(cards.filter(c => c.enabled && (c.kind === "mcp" || c.modelInvocable)).map(c => c.name));
    this.catalogDigest = sha256Hex(cards.map(c => `${c.kind}:${c.name}:${c.server}:${c.description}:${c.enabled ? 1 : 0}:${c.modelInvocable ? 1 : 0}`).join("\n"));
    this.indexB = new LocalCapabilityIndex(cards, schemas);
    this.buildMs = (Bun.nanoseconds() - startNs) / 1e6;
  }

  searchLocal(query: string, options?: LocalSearchOptions): LocalSearchResult {
    return this.indexB.search(query, options);
  }
}
