import { scanTermsInto, type CapabilityCard } from "./cards.ts";
import type { ToolSearchKind, ToolSearchStatus } from "./contracts.ts";
import {
  extractConstraintScope,
  isCardPermittedByScope,
  maskFromWeights,
  PAST_DELETED_RESTORE_PATTERN,
  splitMaskFromWeights,
  type ConstraintOutcome,
} from "./constraints.ts";
import {
  ACTION_INDEX,
  ACTION_LIST,
  ACTION_MATCHER,
  OBJECT_LIST,
  OBJECT_MATCHER,
  SERVER_LIST,
  SERVER_MATCHER,
  isAsciiAlnum,
  normalizeQueryFast,
  type FastConceptMatcher,
} from "./lexicon.ts";

export interface LocalSearchOptions {
  kind?: ToolSearchKind;
  server?: string;
  limit?: number;
  signal?: AbortSignal;
  userConstraintScope?: ConstraintOutcome;
  allowedIds?: ReadonlySet<number>;
}

export interface ScoredHit {
  readonly card: CapabilityCard;
  readonly score: number;
  readonly lexicalScore: number;
  readonly conceptScore: number;
}

export interface LocalSearchStats {
  readonly postingsVisited: number;
  readonly bytesScanned: number;
  readonly candidatesEvaluated: number;
  readonly elapsedMs: number;
}

export interface LocalSearchResult {
  readonly status: ToolSearchStatus;
  readonly hits: readonly ScoredHit[];
  readonly scope: ConstraintOutcome;
  readonly stats: LocalSearchStats;
}

export interface IndexFootprint {
  readonly numCards: number;
  readonly numTerms: number;
  readonly numPostings: number;
  readonly typedArrayBytes: number;
}

const FIELD_WEIGHTS = [3.0, 1.5, 0.5, 2.0, 1.0] as const;
const SPAN_STRIDE = 65536;
const EXACT_NAME_PATTERN = /[a-z0-9]+(?:(?:__|[-_])[a-z0-9]+)+/g;
const BARE_SNAKE_PATTERN = /[a-z]+(?:_[a-z]+)+/g;
const DELETE_ACTION_ID = ACTION_INDEX.get("delete")!;
const RESTORE_ACTION_ID = ACTION_INDEX.get("restore")!;
const ARCHIVE_ACTION_ID = ACTION_INDEX.get("archive")!;

function editDistanceAtMostOne(a: string, b: string): boolean {
  const la = a.length;
  const lb = b.length;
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
  const shorter = la < lb ? a : b;
  const longer = la < lb ? b : a;
  let i = 0;
  let j = 0;
  let skipped = false;
  while (i < shorter.length && j < longer.length) {
    if (shorter.charCodeAt(i) === longer.charCodeAt(j)) {
      i++;
      j++;
    } else if (!skipped) {
      skipped = true;
      j++;
    } else {
      return false;
    }
  }
  return true;
}

function buildFuzzyTable(matcher: FastConceptMatcher): Map<number, string[]> {
  const byLen = new Map<number, string[]>();
  for (const word of matcher.asciiWordMap.keys()) {
    if (word.length < 4) continue;
    let bucket = byLen.get(word.length);
    if (!bucket) byLen.set(word.length, (bucket = []));
    bucket.push(word);
  }
  return byLen;
}

const ACTION_FUZZY = buildFuzzyTable(ACTION_MATCHER);
const OBJECT_FUZZY = buildFuzzyTable(OBJECT_MATCHER);
const SERVER_FUZZY = buildFuzzyTable(SERVER_MATCHER);

function applyFuzzyConceptBoost(
  normalizedText: string,
  matcher: FastConceptMatcher,
  fuzzyBuckets: Map<number, string[]>,
  outWeights: Float32Array,
): boolean {
  let matched = false;
  const len = normalizedText.length;
  let i = 0;
  while (i < len) {
    if (!isAsciiAlnum(normalizedText.charCodeAt(i))) {
      i++;
      continue;
    }
    const start = i++;
    while (i < len && isAsciiAlnum(normalizedText.charCodeAt(i))) i++;
    const wordLen = i - start;
    if (wordLen < 5 || wordLen > 20) continue;
    const word = normalizedText.slice(start, i);
    if (matcher.asciiWordMap.has(word)) continue;
    for (let candidateLen = wordLen - 1; candidateLen <= wordLen + 1; candidateLen++) {
      const bucket = fuzzyBuckets.get(candidateLen);
      if (!bucket) continue;
      for (let b = 0; b < bucket.length; b++) {
        const target = bucket[b]!;
        if (target.charCodeAt(0) !== word.charCodeAt(0) && target.charCodeAt(target.length - 1) !== word.charCodeAt(wordLen - 1)) continue;
        if (!editDistanceAtMostOne(word, target)) continue;
        for (const hit of matcher.asciiWordMap.get(target)!) {
          const w = hit.weight * 0.9;
          if (w > outWeights[hit.id]!) {
            outWeights[hit.id] = w;
            matched = true;
          }
        }
      }
    }
  }
  return matched;
}

function countBits(mask: number): number {
  let n = mask;
  let count = 0;
  while (n !== 0) {
    n &= n - 1;
    count++;
  }
  return count;
}

function firstBit(mask: number): number {
  return mask === 0 ? -1 : 31 - Math.clz32(mask & -mask);
}

function emptyResult(
  status: ToolSearchStatus,
  scope: ConstraintOutcome,
  startNs: number,
  postingsVisited = 0,
  bytesScanned = 0,
  candidatesEvaluated = 0,
): LocalSearchResult {
  return {
    status,
    hits: [],
    scope,
    stats: { postingsVisited, bytesScanned, candidatesEvaluated, elapsedMs: (Bun.nanoseconds() - startNs) / 1e6 },
  };
}

interface EvalContext {
  limit: number;
  kindFilter: number;
  explicitServerFilter: string | undefined;
  hasServerConstraint: boolean;
  hasConceptSignal: boolean;
  effectiveDenied: boolean;
  queryDenied: boolean;
  denyAllWrites: boolean;
  positiveActionMask: number;
  positiveObjectMaskLo: number;
  positiveObjectMaskHi: number;
  positiveServerMask: number;
  actionWeights: Float32Array;
  objectWeights: Float32Array;
  serverWeights: Float32Array;
  effectiveScope: Extract<ConstraintOutcome, { kind: "allow" }>;
  queryScope: Extract<ConstraintOutcome, { kind: "allow" }>;
  allowedIds: ReadonlySet<number> | undefined;
  exactSet: ReadonlySet<number> | undefined;
  activeLexEpoch: number;
  activeEvalEpoch: number;
  topCount: number;
  candidatesEvaluated: number;
}

export class LocalCapabilityIndex {
  readonly cards: readonly CapabilityCard[];
  readonly footprint: IndexFootprint;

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

  private readonly cardActionMask: Int32Array;
  private readonly cardObjectMaskLo: Int32Array;
  private readonly cardObjectMaskHi: Int32Array;
  private readonly cardServerId: Int16Array;
  private readonly cardPrimaryAction: Int16Array;
  private readonly cardPrimaryObject: Int16Array;
  private readonly cardIsSkill: Uint8Array;
  private readonly cardRiskCode: Uint8Array;
  private readonly cardEnabled: Uint8Array;
  private readonly cardModelInvocable: Uint8Array;

  private readonly lexScores: Float32Array;
  private readonly lexEpoch: Uint32Array;
  private readonly evalEpoch: Uint32Array;
  private readonly touchedDocs: Int32Array;
  private readonly queryTermSet = new Set<string>();
  private readonly queryTerms: string[] = [];
  private readonly topIds = new Int32Array(16);
  private readonly topScores = new Float32Array(16);
  private readonly topLex = new Float32Array(16);
  private readonly topConcept = new Float32Array(16);
  private epoch = 0;
  private evalRunEpoch = 0;

  constructor(cards: readonly CapabilityCard[]) {
    this.cards = cards;
    const n = cards.length;
    this.cardActionMask = new Int32Array(n);
    this.cardObjectMaskLo = new Int32Array(n);
    this.cardObjectMaskHi = new Int32Array(n);
    this.cardServerId = new Int16Array(n);
    this.cardPrimaryAction = new Int16Array(n);
    this.cardPrimaryObject = new Int16Array(n);
    this.cardIsSkill = new Uint8Array(n);
    this.cardRiskCode = new Uint8Array(n);
    this.cardEnabled = new Uint8Array(n);
    this.cardModelInvocable = new Uint8Array(n);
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
        const bareKey = card.bareName.toLowerCase();
        const bareList = this.bareToIds.get(bareKey) ?? [];
        if (bareList.length === 0) this.bareToIds.set(bareKey, bareList);
        bareList.push(i);
        const srvKey = card.server.toLowerCase();
        const srvList = serverNameBuckets.get(srvKey) ?? [];
        if (srvList.length === 0) serverNameBuckets.set(srvKey, srvList);
        srvList.push(i);
        if (card.serverId >= 0) {
          this.dynamicServerMap.set(srvKey, card.serverId);
          serverBuckets[card.serverId]!.push(i);
        }
      }
      for (const oid of card.objectIds) objectBuckets[oid]!.push(i);
      for (const aid of card.actionIds) actionBuckets[aid]!.push(i);

      this.cardActionMask[i] = card.actionMask;
      this.cardObjectMaskLo[i] = card.objectMaskLo;
      this.cardObjectMaskHi[i] = card.objectMaskHi;
      this.cardServerId[i] = card.serverId;
      this.cardPrimaryAction[i] = card.actionIds[0] ?? -1;
      this.cardPrimaryObject[i] = card.objectIds[0] ?? -1;
      this.cardIsSkill[i] = card.kind === "skill" ? 1 : 0;
      this.cardRiskCode[i] = card.risk === "read" ? 0 : card.risk === "write" ? 1 : 2;
      this.cardEnabled[i] = card.enabled ? 1 : 0;
      this.cardModelInvocable[i] = card.modelInvocable ? 1 : 0;

      if (card.enabled && (card.kind === "mcp" || card.modelInvocable)) {
        const srvKey = card.serverId >= 0 ? card.serverId + 1 : 0;
        for (const aid of card.actionIds) {
          for (const oid of card.objectIds) this.validTriples.add((aid << 12) | (oid << 6) | srvKey);
        }
      }

      const fieldTexts = [card.name, card.description, card.parametersText, card.aliasesText, card.examplesText];
      const fieldMaps: Map<string, number>[] = new Array(5);
      for (let f = 0; f < 5; f++) {
        scanTermsInto(fieldTexts[f]!, f <= 1, termScratch);
        const map = new Map<string, number>();
        for (let t = 0; t < termScratch.length; t++) {
          const term = termScratch[t]!;
          map.set(term, (map.get(term) ?? 0) + 1);
        }
        fieldMaps[f] = map;
        if (termScratch.length > 0) {
          fieldTotals[f] = fieldTotals[f]! + termScratch.length;
          fieldNonEmpty[f] = fieldNonEmpty[f]! + 1;
        }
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
        this.postingWeights[offset] = list[p + 1]! * idf;
        offset++;
      }
    }

    const typedArrayBytes =
      [
        this.postingDocIds, this.postingWeights, this.cardActionMask, this.cardObjectMaskLo,
        this.cardObjectMaskHi, this.cardServerId, this.cardPrimaryAction, this.cardPrimaryObject,
        this.cardIsSkill, this.cardRiskCode, this.cardEnabled, this.cardModelInvocable,
        this.lexScores, this.lexEpoch, this.evalEpoch, this.touchedDocs,
        ...this.serverToDocs, ...this.objectToDocs, ...this.actionToDocs,
      ].reduce((sum, arr) => sum + arr.byteLength, 0);

    this.footprint = { numCards: n, numTerms: this.termToSpan.size, numPostings: totalPostings, typedArrayBytes };
  }

  scoreLexical(text: string): {
    readonly scores: Float32Array;
    readonly activeEpoch: number;
    readonly touched: Int32Array;
    readonly touchedCount: number;
    readonly postingsVisited: number;
    readonly bytesScanned: number;
  } {
    const activeEpoch = this.nextEpoch();
    scanTermsInto(text, true, this.queryTerms, this.queryTermSet);
    let touchedCount = 0;
    let postingsVisited = 0;

    const { queryTerms: terms, postingDocIds, postingWeights, lexScores, lexEpoch, touchedDocs } = this;
    for (let t = 0; t < terms.length; t++) {
      const span = this.termToSpan.get(terms[t]!);
      if (span === undefined) continue;
      const len = span % SPAN_STRIDE;
      const start = (span - len) / SPAN_STRIDE;
      postingsVisited += len;
      for (let p = start; p < start + len; p++) {
        const docId = postingDocIds[p]!;
        const weight = postingWeights[p]!;
        if (lexEpoch[docId] !== activeEpoch) {
          lexEpoch[docId] = activeEpoch;
          lexScores[docId] = weight;
          touchedDocs[touchedCount++] = docId;
        } else {
          lexScores[docId] = lexScores[docId]! + weight;
        }
      }
    }

    return {
      scores: lexScores,
      activeEpoch,
      touched: touchedDocs,
      touchedCount,
      postingsVisited,
      bytesScanned: postingsVisited * 8 + touchedCount * 8,
    };
  }

  search(query: string, options: LocalSearchOptions = {}): LocalSearchResult {
    const startNs = Bun.nanoseconds();
    const limit = Math.max(1, Math.min(10, options.limit ?? 5));
    if (options.signal?.aborted) return emptyResult("unavailable", { kind: "none", reason: "aborted" }, startNs);

    const queryScope = extractConstraintScope(query, this.dynamicServerMap);
    const effectiveScope = options.userConstraintScope ?? queryScope;
    if (effectiveScope.kind !== "allow") return emptyResult(effectiveScope.kind, effectiveScope, startNs);
    if (queryScope.kind !== "allow") return emptyResult(queryScope.kind, queryScope, startNs);

    const masks = this.resolveQueryConceptMasks(queryScope);
    const explicitServerFilter = options.server?.toLowerCase();
    const explicitServerIds = explicitServerFilter !== undefined ? this.serverNameToIds.get(explicitServerFilter) : undefined;
    if (explicitServerFilter !== undefined && !explicitServerIds) return emptyResult("none", effectiveScope, startNs);

    const normalizedQuery = normalizeQueryFast(queryScope.positiveText);
    const exactMatchedIds = this.findExactMatches(normalizedQuery);
    if (exactMatchedIds.length === 0 && masks.server === 0 && explicitServerFilter === undefined) {
      const ambiguousCount = this.findAmbiguousBareCount(normalizedQuery, options.allowedIds);
      if (ambiguousCount > 1) {
        return emptyResult("ask", { kind: "ask", reason: "ambiguous_bare_name" }, startNs, 0, 0, ambiguousCount);
      }
    }

    if (
      exactMatchedIds.length === 0 &&
      explicitServerFilter === undefined &&
      options.kind === undefined &&
      this.isImpossibleTriple(masks.action, masks.objLo, masks.objHi, masks.server)
    ) {
      return emptyResult("none", effectiveScope, startNs);
    }

    const lex = this.scoreLexical(queryScope.positiveText);
    if (
      exactMatchedIds.length === 0 &&
      masks.objLo === 0 &&
      masks.objHi === 0 &&
      masks.server === 0 &&
      explicitServerFilter === undefined &&
      !this.hasStrongDirectLexicalHit(lex.scores, lex.touched, lex.touchedCount)
    ) {
      return emptyResult("none", effectiveScope, startNs, lex.postingsVisited, lex.bytesScanned, lex.touchedCount);
    }

    const evalCtx: EvalContext = {
      limit,
      kindFilter: options.kind === "skill" ? 1 : options.kind === "mcp" ? 0 : -1,
      explicitServerFilter,
      hasServerConstraint: masks.server !== 0,
      hasConceptSignal: masks.action !== 0 || masks.objLo !== 0 || masks.objHi !== 0 || masks.server !== 0,
      effectiveDenied: effectiveScope.denied.length > 0 || effectiveScope.denyAllWrites,
      queryDenied: queryScope !== effectiveScope && (queryScope.denied.length > 0 || queryScope.denyAllWrites),
      denyAllWrites: effectiveScope.denyAllWrites,
      positiveActionMask: masks.action,
      positiveObjectMaskLo: masks.objLo,
      positiveObjectMaskHi: masks.objHi,
      positiveServerMask: masks.server,
      actionWeights: queryScope.actionWeights,
      objectWeights: queryScope.objectWeights,
      serverWeights: queryScope.serverWeights,
      effectiveScope,
      queryScope,
      allowedIds: options.allowedIds,
      exactSet: exactMatchedIds.length > 0 ? new Set(exactMatchedIds) : undefined,
      activeLexEpoch: lex.activeEpoch,
      activeEvalEpoch: this.nextEvalEpoch(),
      topCount: 0,
      candidatesEvaluated: 0,
    };

    if (explicitServerIds) {
      this.evaluateList(explicitServerIds, evalCtx);
    } else if (masks.server !== 0) {
      this.evaluateMask(masks.server, this.serverToDocs, 0, evalCtx);
      for (const id of exactMatchedIds) this.evaluateDoc(id, evalCtx);
    } else if (masks.objLo !== 0 || masks.objHi !== 0) {
      this.evaluateMask(masks.objLo, this.objectToDocs, 0, evalCtx);
      this.evaluateMask(masks.objHi, this.objectToDocs, 30, evalCtx);
      for (const id of exactMatchedIds) this.evaluateDoc(id, evalCtx);
    } else if (masks.action !== 0) {
      this.evaluateMask(masks.action, this.actionToDocs, 0, evalCtx);
      for (let i = 0; i < lex.touchedCount; i++) this.evaluateDoc(lex.touched[i]!, evalCtx);
    } else {
      for (let i = 0; i < lex.touchedCount; i++) {
        if ((i & 255) === 255 && options.signal?.aborted) {
          return emptyResult("unavailable", effectiveScope, startNs, lex.postingsVisited, lex.bytesScanned + evalCtx.candidatesEvaluated * 24, evalCtx.candidatesEvaluated);
        }
        this.evaluateDoc(lex.touched[i]!, evalCtx);
      }
    }

    const hits: ScoredHit[] = new Array(evalCtx.topCount);
    for (let i = 0; i < evalCtx.topCount; i++) {
      hits[i] = {
        card: this.cards[this.topIds[i]!]!,
        score: this.topScores[i]!,
        lexicalScore: this.topLex[i]!,
        conceptScore: this.topConcept[i]!,
      };
    }

    return {
      status: evalCtx.topCount > 0 ? "hit" : "none",
      hits,
      scope: effectiveScope,
      stats: {
        postingsVisited: lex.postingsVisited,
        bytesScanned: lex.bytesScanned + evalCtx.candidatesEvaluated * 24,
        candidatesEvaluated: evalCtx.candidatesEvaluated,
        elapsedMs: (Bun.nanoseconds() - startNs) / 1e6,
      },
    };
  }

  private resolveQueryConceptMasks(scope: Extract<ConstraintOutcome, { kind: "allow" }>) {
    let action = scope.positiveActionMask;
    let objLo = scope.positiveObjectMaskLo;
    let objHi = scope.positiveObjectMaskHi;
    let server = scope.positiveServerMask;
    if (action === 0 || (action === (1 << DELETE_ACTION_ID) && PAST_DELETED_RESTORE_PATTERN.test(scope.positiveText))) {
      if (applyFuzzyConceptBoost(scope.positiveText, ACTION_MATCHER, ACTION_FUZZY, scope.actionWeights)) {
        if (scope.actionWeights[RESTORE_ACTION_ID]! > 0 && PAST_DELETED_RESTORE_PATTERN.test(scope.positiveText)) {
          scope.actionWeights[DELETE_ACTION_ID] = 0;
          scope.actionWeights[ARCHIVE_ACTION_ID] = 0;
        }
        action = maskFromWeights(scope.actionWeights);
      }
    }
    if (objLo === 0 && objHi === 0 && applyFuzzyConceptBoost(scope.positiveText, OBJECT_MATCHER, OBJECT_FUZZY, scope.objectWeights)) {
      const split = splitMaskFromWeights(scope.objectWeights);
      objLo = split.lo;
      objHi = split.hi;
    }
    if (server === 0 && applyFuzzyConceptBoost(scope.positiveText, SERVER_MATCHER, SERVER_FUZZY, scope.serverWeights)) {
      server = maskFromWeights(scope.serverWeights);
    }
    return { action, objLo, objHi, server };
  }

  private findExactMatches(normalizedQuery: string): number[] {
    const exactMatchedIds: number[] = [];
    EXACT_NAME_PATTERN.lastIndex = 0;
    for (let m = EXACT_NAME_PATTERN.exec(normalizedQuery); m !== null; m = EXACT_NAME_PATTERN.exec(normalizedQuery)) {
      const exactId = this.nameToId.get(m[0]);
      if (exactId !== undefined) exactMatchedIds.push(exactId);
    }
    return exactMatchedIds;
  }

  private findAmbiguousBareCount(normalizedQuery: string, allowedIds?: ReadonlySet<number>): number {
    BARE_SNAKE_PATTERN.lastIndex = 0;
    for (let m = BARE_SNAKE_PATTERN.exec(normalizedQuery); m !== null; m = BARE_SNAKE_PATTERN.exec(normalizedQuery)) {
      const bareMatches = this.bareToIds.get(m[0]);
      if (!bareMatches || bareMatches.length <= 1) continue;
      let enabledCount = 0;
      for (const id of bareMatches) {
        if (this.cardEnabled[id] === 1 && (!allowedIds || allowedIds.has(id))) enabledCount++;
      }
      if (enabledCount > 1) return enabledCount;
    }
    return 0;
  }

  private isImpossibleTriple(actionMask: number, objLo: number, objHi: number, serverMask: number): boolean {
    if (
      this.validTriples.size === 0 ||
      countBits(actionMask) !== 1 ||
      countBits(objLo) + countBits(objHi) !== 1 ||
      countBits(serverMask) > 1
    ) {
      return false;
    }
    const aid = firstBit(actionMask);
    const oid = objLo !== 0 ? firstBit(objLo) : 30 + firstBit(objHi);
    const sid = serverMask !== 0 ? firstBit(serverMask) + 1 : 0;
    return !this.validTriples.has((aid << 12) | (oid << 6) | sid);
  }

  private evaluateMask(mask: number, lists: readonly Int32Array[], offset: number, ctx: EvalContext): void {
    let m = mask;
    while (m !== 0) {
      const bit = m & -m;
      m ^= bit;
      this.evaluateList(lists[offset + (31 - Math.clz32(bit))]!, ctx);
    }
  }

  private evaluateList(list: Int32Array, ctx: EvalContext): void {
    for (let i = 0; i < list.length; i++) this.evaluateDoc(list[i]!, ctx);
  }

  private evaluateDoc(docId: number, ctx: EvalContext): void {
    if (this.evalEpoch[docId] === ctx.activeEvalEpoch) return;
    this.evalEpoch[docId] = ctx.activeEvalEpoch;

    if (this.cardEnabled[docId] === 0) return;
    const isSkill = this.cardIsSkill[docId]!;
    if ((isSkill === 1 && this.cardModelInvocable[docId] === 0) || (ctx.kindFilter !== -1 && isSkill !== ctx.kindFilter)) return;
    if (ctx.allowedIds && !ctx.allowedIds.has(docId)) return;

    const srvId = this.cardServerId[docId]!;
    if (ctx.explicitServerFilter !== undefined && this.cards[docId]!.server.toLowerCase() !== ctx.explicitServerFilter) return;
    if (ctx.hasServerConstraint && (srvId < 0 || (ctx.positiveServerMask & (1 << srvId)) === 0)) return;
    if (ctx.denyAllWrites && this.cardRiskCode[docId] !== 0) return;
    if (ctx.effectiveDenied && !isCardPermittedByScope(this.cards[docId]!, ctx.effectiveScope)) return;
    if (ctx.queryDenied && !isCardPermittedByScope(this.cards[docId]!, ctx.queryScope)) return;

    ctx.candidatesEvaluated++;
    const v = this.lexEpoch[docId] === ctx.activeLexEpoch ? this.lexScores[docId]! : 0;

    let aConf = 0;
    if ((this.cardActionMask[docId]! & ctx.positiveActionMask) !== 0) {
      const primaryA = this.cardPrimaryAction[docId]!;
      aConf = primaryA >= 0 ? ctx.actionWeights[primaryA]! : 0;
      if (aConf === 0) {
        for (const aid of this.cards[docId]!.actionIds) {
          if (ctx.actionWeights[aid]! > aConf) aConf = ctx.actionWeights[aid]!;
        }
      }
    }

    let oConf = 0;
    if ((this.cardObjectMaskLo[docId]! & ctx.positiveObjectMaskLo) !== 0 || (this.cardObjectMaskHi[docId]! & ctx.positiveObjectMaskHi) !== 0) {
      const primaryO = this.cardPrimaryObject[docId]!;
      oConf = primaryO >= 0 ? ctx.objectWeights[primaryO]! : 0;
      if (oConf === 0) {
        for (const oid of this.cards[docId]!.objectIds) {
          if (ctx.objectWeights[oid]! > oConf) oConf = ctx.objectWeights[oid]!;
        }
      }
    }

    const sConf = srvId >= 0 ? ctx.serverWeights[srvId]! : 0;
    const conceptScore = 5.0 * aConf + 7.0 * oConf + 6.0 * sConf;
    const exactBoost = ctx.exactSet?.has(docId) ? 100.0 : 0.0;
    if (exactBoost === 0 && conceptScore === 0 && v <= 0) return;
    if (exactBoost === 0 && !ctx.hasServerConstraint && oConf === 0 && aConf === 0 && ctx.hasConceptSignal && v < 4.0) return;

    const total = exactBoost + conceptScore + (3.0 * v) / (10.0 + v) + (isSkill === 1 ? 1.5 : 0.0);
    this.insertTop(docId, total, v, conceptScore, ctx);
  }

  private insertTop(docId: number, total: number, v: number, conceptScore: number, ctx: EvalContext): void {
    const { topIds, topScores, topLex, topConcept } = this;
    const limit = ctx.limit;
    if (ctx.topCount < limit || total > topScores[ctx.topCount - 1]! || (total === topScores[ctx.topCount - 1]! && docId < topIds[ctx.topCount - 1]!)) {
      let pos = ctx.topCount < limit ? ctx.topCount++ : limit - 1;
      while (pos > 0) {
        const prevScore = topScores[pos - 1]!;
        const prevId = topIds[pos - 1]!;
        if (total > prevScore || (total === prevScore && docId < prevId)) {
          topIds[pos] = prevId;
          topScores[pos] = prevScore;
          topLex[pos] = topLex[pos - 1]!;
          topConcept[pos] = topConcept[pos - 1]!;
          pos--;
        } else {
          break;
        }
      }
      topIds[pos] = docId;
      topScores[pos] = total;
      topLex[pos] = v;
      topConcept[pos] = conceptScore;
    }
  }

  private hasStrongDirectLexicalHit(scores: Float32Array, touched: Int32Array, touchedCount: number): boolean {
    for (let i = 0; i < touchedCount; i++) {
      if (scores[touched[i]!]! >= 11.0) return true;
    }
    return false;
  }

  private nextEpoch(): number {
    this.epoch = (this.epoch + 1) >>> 0;
    if (this.epoch === 0) {
      this.lexEpoch.fill(0);
      this.epoch = 1;
    }
    return this.epoch;
  }

  private nextEvalEpoch(): number {
    this.evalRunEpoch = (this.evalRunEpoch + 1) >>> 0;
    if (this.evalRunEpoch === 0) {
      this.evalEpoch.fill(0);
      this.evalRunEpoch = 1;
    }
    return this.evalRunEpoch;
  }
}

export function conceptLabelsOf(card: CapabilityCard): { action: string; object: string; service: string } {
  return {
    action: card.actionIds.length > 0 ? ACTION_LIST[card.actionIds[0]!]! : "unknown",
    object: card.objectIds.length > 0 ? OBJECT_LIST[card.objectIds[0]!]! : "unknown",
    service: card.server || (card.serverId >= 0 ? SERVER_LIST[card.serverId]! : "skill"),
  };
}
