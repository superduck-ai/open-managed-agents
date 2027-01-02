import { extractTerms, extractUniqueTermsInto, type CapabilityCard } from "./cards.ts";
import type { ToolSearchKind, ToolSearchStatus } from "./contracts.ts";
import {
  extractConstraintScope,
  isCardPermittedByScope,
  PAST_DELETED_RESTORE_PATTERN,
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
  budgetMs?: number;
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
  readonly timedOut: boolean;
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
        if (
          i + 1 < la &&
          a.charCodeAt(i) === b.charCodeAt(i + 1) &&
          a.charCodeAt(i + 1) === b.charCodeAt(i)
        ) {
          diff++;
          i++;
        } else {
          diff++;
        }
        if (diff > 1) return false;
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
    if (!bucket) {
      bucket = [];
      byLen.set(word.length, bucket);
    }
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
    const code = normalizedText.charCodeAt(i);
    if (isAsciiAlnum(code)) {
      const start = i;
      i++;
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
          if (target.charCodeAt(0) !== word.charCodeAt(0) && target.charCodeAt(target.length - 1) !== word.charCodeAt(wordLen - 1)) {
            continue;
          }
          if (editDistanceAtMostOne(word, target)) {
            const hits = matcher.asciiWordMap.get(target)!;
            for (let h = 0; h < hits.length; h++) {
              const hit = hits[h]!;
              const w = hit.weight * 0.9;
              if (w > outWeights[hit.id]!) {
                outWeights[hit.id] = w;
                matched = true;
              }
            }
          }
        }
      }
    } else {
      i++;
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
  if (mask === 0) return -1;
  return 31 - Math.clz32(mask & -mask);
}

interface EvalContext {
  limit: number;
  kindFilter: number;
  explicitServerFilter: string | undefined;
  hasServerConstraint: boolean;
  hasConceptSignal: boolean;
  hasAnyDenial: boolean;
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

  readonly footprint: IndexFootprint;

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

    for (let i = 0; i < n; i++) {
      const card = cards[i]!;
      this.nameToId.set(card.name.toLowerCase(), i);
      if (card.kind === "mcp") {
        const bareKey = card.bareName.toLowerCase();
        let bareList = this.bareToIds.get(bareKey);
        if (!bareList) {
          bareList = [];
          this.bareToIds.set(bareKey, bareList);
        }
        bareList.push(i);
        const srvKey = card.server.toLowerCase();
        let srvList = serverNameBuckets.get(srvKey);
        if (!srvList) {
          srvList = [];
          serverNameBuckets.set(srvKey, srvList);
        }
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
        for (const aid of card.actionIds) {
          for (const oid of card.objectIds) {
            const srvKey = card.serverId >= 0 ? card.serverId + 1 : 0;
            this.validTriples.add((aid << 12) | (oid << 6) | srvKey);
          }
        }
      }

      const fieldTexts = [
        card.name,
        card.description,
        card.parametersText,
        card.aliasesText,
        card.examplesText,
      ];
      const fieldMaps: Map<string, number>[] = new Array(5);
      for (let f = 0; f < 5; f++) {
        const terms = extractTerms(fieldTexts[f]!, f <= 1);
        const map = new Map<string, number>();
        for (let t = 0; t < terms.length; t++) {
          const term = terms[t]!;
          map.set(term, (map.get(term) ?? 0) + 1);
        }
        fieldMaps[f] = map;
        if (terms.length > 0) {
          fieldTotals[f] = fieldTotals[f]! + terms.length;
          fieldNonEmpty[f] = fieldNonEmpty[f]! + 1;
        }
      }
      docFieldTermCounts[i] = fieldMaps;
    }

    for (const [key, list] of serverNameBuckets.entries()) {
      this.serverNameToIds.set(key, Int32Array.from(list));
    }
    this.serverToDocs = serverBuckets.map(list => Int32Array.from(list));
    this.objectToDocs = objectBuckets.map(list => Int32Array.from(list));
    this.actionToDocs = actionBuckets.map(list => Int32Array.from(list));

    const fieldMeans = new Float64Array(5);
    for (let f = 0; f < 5; f++) {
      fieldMeans[f] = fieldNonEmpty[f]! > 0 ? fieldTotals[f]! / fieldNonEmpty[f]! : 1;
    }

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
        for (const [term, count] of map.entries()) {
          weightedTf.set(term, (weightedTf.get(term) ?? 0) + count * factor);
        }
      }
      for (const [term, tf] of weightedTf.entries()) {
        const sat = (2.2 * tf) / (1.2 + tf);
        let list = rawPostings.get(term);
        if (!list) {
          list = [];
          rawPostings.set(term, list);
        }
        list.push(i, sat);
      }
    }

    let totalPostings = 0;
    for (const list of rawPostings.values()) totalPostings += list.length >> 1;

    this.postingDocIds = new Int32Array(totalPostings);
    this.postingWeights = new Float32Array(totalPostings);

    let offset = 0;
    for (const [term, list] of rawPostings.entries()) {
      const df = list.length >> 1;
      let idf = Math.log((n + 1) / (df + 0.5));
      if (term.length === 1 || term.charCodeAt(0) === 35) {
        idf *= 0.25;
      }
      this.termToSpan.set(term, offset * SPAN_STRIDE + df);
      for (let p = 0; p < list.length; p += 2) {
        this.postingDocIds[offset] = list[p]!;
        this.postingWeights[offset] = list[p + 1]! * idf;
        offset++;
      }
    }

    let conceptListBytes = 0;
    for (const arr of this.serverToDocs) conceptListBytes += arr.byteLength;
    for (const arr of this.objectToDocs) conceptListBytes += arr.byteLength;
    for (const arr of this.actionToDocs) conceptListBytes += arr.byteLength;

    const typedArrayBytes =
      this.postingDocIds.byteLength +
      this.postingWeights.byteLength +
      conceptListBytes +
      this.cardActionMask.byteLength +
      this.cardObjectMaskLo.byteLength +
      this.cardObjectMaskHi.byteLength +
      this.cardServerId.byteLength +
      this.cardPrimaryAction.byteLength +
      this.cardPrimaryObject.byteLength +
      this.cardIsSkill.byteLength +
      this.cardRiskCode.byteLength +
      this.cardEnabled.byteLength +
      this.cardModelInvocable.byteLength +
      this.lexScores.byteLength +
      this.lexEpoch.byteLength +
      this.evalEpoch.byteLength +
      this.touchedDocs.byteLength;

    this.footprint = {
      numCards: n,
      numTerms: this.termToSpan.size,
      numPostings: totalPostings,
      typedArrayBytes,
    };
  }

  scoreLexical(text: string): {
    readonly scores: Float32Array;
    readonly epoch: Uint32Array;
    readonly activeEpoch: number;
    readonly touched: Int32Array;
    readonly touchedCount: number;
    readonly postingsVisited: number;
    readonly bytesScanned: number;
  } {
    const activeEpoch = this.nextEpoch();
    extractUniqueTermsInto(text, true, this.queryTermSet, this.queryTerms);
    let touchedCount = 0;
    let postingsVisited = 0;

    const terms = this.queryTerms;
    const postingDocIds = this.postingDocIds;
    const postingWeights = this.postingWeights;
    const lexScores = this.lexScores;
    const lexEpoch = this.lexEpoch;
    const touchedDocs = this.touchedDocs;

    for (let t = 0; t < terms.length; t++) {
      const span = this.termToSpan.get(terms[t]!);
      if (span === undefined) continue;
      const len = span % SPAN_STRIDE;
      const start = (span - len) / SPAN_STRIDE;
      const end = start + len;
      postingsVisited += len;
      for (let p = start; p < end; p++) {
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
      epoch: lexEpoch,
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
    const budgetMs = options.budgetMs ?? 10;

    if (options.signal?.aborted) {
      return {
        status: "unavailable",
        hits: [],
        scope: { kind: "none", reason: "aborted" },
        stats: { postingsVisited: 0, bytesScanned: 0, candidatesEvaluated: 0, elapsedMs: 0, timedOut: false },
      };
    }

    const queryScope = extractConstraintScope(query, this.dynamicServerMap);
    const effectiveScope = options.userConstraintScope ?? queryScope;
    if (effectiveScope.kind === "none" || effectiveScope.kind === "ask") {
      return {
        status: effectiveScope.kind,
        hits: [],
        scope: effectiveScope,
        stats: {
          postingsVisited: 0,
          bytesScanned: 0,
          candidatesEvaluated: 0,
          elapsedMs: (Bun.nanoseconds() - startNs) / 1e6,
          timedOut: false,
        },
      };
    }
    if (queryScope.kind === "none" || queryScope.kind === "ask") {
      return {
        status: queryScope.kind,
        hits: [],
        scope: queryScope,
        stats: {
          postingsVisited: 0,
          bytesScanned: 0,
          candidatesEvaluated: 0,
          elapsedMs: (Bun.nanoseconds() - startNs) / 1e6,
          timedOut: false,
        },
      };
    }

    let positiveActionMask = queryScope.positiveActionMask;
    let positiveObjectMaskLo = queryScope.positiveObjectMaskLo;
    let positiveObjectMaskHi = queryScope.positiveObjectMaskHi;
    let positiveServerMask = queryScope.positiveServerMask;
    const actionWeights = queryScope.actionWeights;
    const objectWeights = queryScope.objectWeights;
    const serverWeights = queryScope.serverWeights;

    if (positiveActionMask === 0 || (positiveActionMask === (1 << DELETE_ACTION_ID) && PAST_DELETED_RESTORE_PATTERN.test(queryScope.positiveText))) {
      if (applyFuzzyConceptBoost(queryScope.positiveText, ACTION_MATCHER, ACTION_FUZZY, actionWeights)) {
        if (actionWeights[RESTORE_ACTION_ID]! > 0 && PAST_DELETED_RESTORE_PATTERN.test(queryScope.positiveText)) {
          actionWeights[DELETE_ACTION_ID] = 0;
          actionWeights[ARCHIVE_ACTION_ID] = 0;
        }
        positiveActionMask = 0;
        for (let i = 0; i < actionWeights.length; i++) {
          if (actionWeights[i]! > 0) positiveActionMask |= 1 << i;
        }
      }
    }
    if (positiveObjectMaskLo === 0 && positiveObjectMaskHi === 0) {
      if (applyFuzzyConceptBoost(queryScope.positiveText, OBJECT_MATCHER, OBJECT_FUZZY, objectWeights)) {
        for (let i = 0; i < objectWeights.length; i++) {
          if (objectWeights[i]! > 0) {
            if (i < 30) positiveObjectMaskLo |= 1 << i;
            else positiveObjectMaskHi |= 1 << (i - 30);
          }
        }
      }
    }
    if (positiveServerMask === 0) {
      if (applyFuzzyConceptBoost(queryScope.positiveText, SERVER_MATCHER, SERVER_FUZZY, serverWeights)) {
        for (let i = 0; i < serverWeights.length; i++) {
          if (serverWeights[i]! > 0) positiveServerMask |= 1 << i;
        }
      }
    }

    const explicitServerFilter = options.server?.toLowerCase();
    const explicitServerIds = explicitServerFilter !== undefined ? this.serverNameToIds.get(explicitServerFilter) : undefined;
    if (explicitServerFilter !== undefined && !explicitServerIds) {
      return {
        status: "none",
        hits: [],
        scope: effectiveScope,
        stats: {
          postingsVisited: 0,
          bytesScanned: 0,
          candidatesEvaluated: 0,
          elapsedMs: (Bun.nanoseconds() - startNs) / 1e6,
          timedOut: false,
        },
      };
    }

    const exactMatchedIds: number[] = [];
    const normalizedQuery = normalizeQueryFast(queryScope.positiveText);
    EXACT_NAME_PATTERN.lastIndex = 0;
    for (let match = EXACT_NAME_PATTERN.exec(normalizedQuery); match !== null; match = EXACT_NAME_PATTERN.exec(normalizedQuery)) {
      const exactId = this.nameToId.get(match[0]);
      if (exactId !== undefined) exactMatchedIds.push(exactId);
    }

    if (exactMatchedIds.length === 0 && positiveServerMask === 0 && explicitServerFilter === undefined) {
      BARE_SNAKE_PATTERN.lastIndex = 0;
      for (let match = BARE_SNAKE_PATTERN.exec(normalizedQuery); match !== null; match = BARE_SNAKE_PATTERN.exec(normalizedQuery)) {
        const bareMatches = this.bareToIds.get(match[0]);
        if (bareMatches && bareMatches.length > 1) {
          let enabledCount = 0;
          for (let b = 0; b < bareMatches.length; b++) {
            const id = bareMatches[b]!;
            if (this.cardEnabled[id] === 1 && (!options.allowedIds || options.allowedIds.has(id))) {
              enabledCount++;
            }
          }
          if (enabledCount > 1) {
            return {
              status: "ask",
              hits: [],
              scope: { kind: "ask", reason: "ambiguous_bare_name" },
              stats: {
                postingsVisited: 0,
                bytesScanned: 0,
                candidatesEvaluated: enabledCount,
                elapsedMs: (Bun.nanoseconds() - startNs) / 1e6,
                timedOut: false,
              },
            };
          }
        }
      }
    }

    if (
      exactMatchedIds.length === 0 &&
      countBits(positiveActionMask) === 1 &&
      countBits(positiveObjectMaskLo) + countBits(positiveObjectMaskHi) === 1 &&
      countBits(positiveServerMask) <= 1 &&
      explicitServerFilter === undefined &&
      options.kind === undefined &&
      this.validTriples.size > 0
    ) {
      const aid = firstBit(positiveActionMask);
      const oid = positiveObjectMaskLo !== 0 ? firstBit(positiveObjectMaskLo) : 30 + firstBit(positiveObjectMaskHi);
      const sid = positiveServerMask !== 0 ? firstBit(positiveServerMask) + 1 : 0;
      const tripleKey = (aid << 12) | (oid << 6) | sid;
      if (!this.validTriples.has(tripleKey)) {
        return {
          status: "none",
          hits: [],
          scope: effectiveScope,
          stats: {
            postingsVisited: 0,
            bytesScanned: 0,
            candidatesEvaluated: 0,
            elapsedMs: (Bun.nanoseconds() - startNs) / 1e6,
            timedOut: false,
          },
        };
      }
    }

    const lex = this.scoreLexical(queryScope.positiveText);
    const hasConceptSignal =
      positiveActionMask !== 0 ||
      positiveObjectMaskLo !== 0 ||
      positiveObjectMaskHi !== 0 ||
      positiveServerMask !== 0;

    if (
      exactMatchedIds.length === 0 &&
      positiveObjectMaskLo === 0 &&
      positiveObjectMaskHi === 0 &&
      positiveServerMask === 0 &&
      explicitServerFilter === undefined &&
      !this.hasStrongDirectLexicalHit(lex.scores, lex.touched, lex.touchedCount)
    ) {
      return {
        status: "none",
        hits: [],
        scope: effectiveScope,
        stats: {
          postingsVisited: lex.postingsVisited,
          bytesScanned: lex.bytesScanned,
          candidatesEvaluated: lex.touchedCount,
          elapsedMs: (Bun.nanoseconds() - startNs) / 1e6,
          timedOut: false,
        },
      };
    }

    const effectiveDenied = effectiveScope.denied.length > 0 || effectiveScope.denyAllWrites;
    const queryDenied = queryScope !== effectiveScope && (queryScope.denied.length > 0 || queryScope.denyAllWrites);
    const evalCtx: EvalContext = {
      limit,
      kindFilter: options.kind === "skill" ? 1 : options.kind === "mcp" ? 0 : -1,
      explicitServerFilter,
      hasServerConstraint: positiveServerMask !== 0,
      hasConceptSignal,
      hasAnyDenial: effectiveDenied || queryDenied,
      effectiveDenied,
      queryDenied,
      denyAllWrites: effectiveScope.denyAllWrites,
      positiveActionMask,
      positiveObjectMaskLo,
      positiveObjectMaskHi,
      positiveServerMask,
      actionWeights,
      objectWeights,
      serverWeights,
      effectiveScope,
      queryScope,
      allowedIds: options.allowedIds,
      exactSet: exactMatchedIds.length > 0 ? new Set(exactMatchedIds) : undefined,
      activeLexEpoch: lex.activeEpoch,
      activeEvalEpoch: this.nextEvalEpoch(),
      topCount: 0,
      candidatesEvaluated: 0,
    };

    let timedOut = false;

    if (explicitServerIds) {
      this.evaluateList(explicitServerIds, evalCtx);
    } else if (positiveServerMask !== 0) {
      let mask = positiveServerMask;
      while (mask !== 0) {
        const bit = mask & -mask;
        const sid = 31 - Math.clz32(bit);
        mask ^= bit;
        this.evaluateList(this.serverToDocs[sid]!, evalCtx);
      }
      for (let i = 0; i < exactMatchedIds.length; i++) {
        this.evaluateDoc(exactMatchedIds[i]!, evalCtx);
      }
    } else if (positiveObjectMaskLo !== 0 || positiveObjectMaskHi !== 0) {
      let lo = positiveObjectMaskLo;
      while (lo !== 0) {
        const bit = lo & -lo;
        const oid = 31 - Math.clz32(bit);
        lo ^= bit;
        this.evaluateList(this.objectToDocs[oid]!, evalCtx);
      }
      let hi = positiveObjectMaskHi;
      while (hi !== 0) {
        const bit = hi & -hi;
        const oid = 30 + (31 - Math.clz32(bit));
        hi ^= bit;
        this.evaluateList(this.objectToDocs[oid]!, evalCtx);
      }
      for (let i = 0; i < exactMatchedIds.length; i++) {
        this.evaluateDoc(exactMatchedIds[i]!, evalCtx);
      }
    } else if (positiveActionMask !== 0) {
      let mask = positiveActionMask;
      while (mask !== 0) {
        const bit = mask & -mask;
        const aid = 31 - Math.clz32(bit);
        mask ^= bit;
        this.evaluateList(this.actionToDocs[aid]!, evalCtx);
      }
      for (let i = 0; i < lex.touchedCount; i++) {
        this.evaluateDoc(lex.touched[i]!, evalCtx);
      }
    } else {
      for (let i = 0; i < lex.touchedCount; i++) {
        if ((i & 255) === 255) {
          if (options.signal?.aborted) {
            return {
              status: "unavailable",
              hits: [],
              scope: effectiveScope,
              stats: {
                postingsVisited: lex.postingsVisited,
                bytesScanned: lex.bytesScanned + evalCtx.candidatesEvaluated * 24,
                candidatesEvaluated: evalCtx.candidatesEvaluated,
                elapsedMs: (Bun.nanoseconds() - startNs) / 1e6,
                timedOut: false,
              },
            };
          }
          if ((Bun.nanoseconds() - startNs) / 1e6 > budgetMs) {
            timedOut = true;
            break;
          }
        }
        this.evaluateDoc(lex.touched[i]!, evalCtx);
      }
    }

    if (timedOut) {
      if (exactMatchedIds.length > 0) {
        evalCtx.topCount = 0;
        evalCtx.activeEvalEpoch = this.nextEvalEpoch();
        for (const exactId of exactMatchedIds) this.evaluateDoc(exactId, evalCtx);
      } else {
        return {
          status: "unavailable",
          hits: [],
          scope: effectiveScope,
          stats: {
            postingsVisited: lex.postingsVisited,
            bytesScanned: lex.bytesScanned + evalCtx.candidatesEvaluated * 24,
            candidatesEvaluated: evalCtx.candidatesEvaluated,
            elapsedMs: (Bun.nanoseconds() - startNs) / 1e6,
            timedOut: true,
          },
        };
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
        timedOut: false,
      },
    };
  }

  private evaluateList(list: Int32Array, ctx: EvalContext): void {
    for (let i = 0; i < list.length; i++) {
      this.evaluateDoc(list[i]!, ctx);
    }
  }

  private evaluateDoc(docId: number, ctx: EvalContext): void {
    if (this.evalEpoch[docId] === ctx.activeEvalEpoch) return;
    this.evalEpoch[docId] = ctx.activeEvalEpoch;

    if (this.cardEnabled[docId] === 0) return;
    const isSkill = this.cardIsSkill[docId]!;
    if (isSkill === 1 && this.cardModelInvocable[docId] === 0) return;
    if (ctx.kindFilter !== -1 && isSkill !== ctx.kindFilter) return;
    if (ctx.allowedIds && !ctx.allowedIds.has(docId)) return;

    const srvId = this.cardServerId[docId]!;
    if (ctx.explicitServerFilter !== undefined && this.cards[docId]!.server.toLowerCase() !== ctx.explicitServerFilter) return;
    if (ctx.hasServerConstraint && (srvId < 0 || (ctx.positiveServerMask & (1 << srvId)) === 0)) return;

    if (ctx.hasAnyDenial) {
      const card = this.cards[docId]!;
      if (ctx.effectiveDenied && !isCardPermittedByScope(card, ctx.effectiveScope)) return;
      if (ctx.queryDenied && !isCardPermittedByScope(card, ctx.queryScope)) return;
    }

    if (ctx.denyAllWrites && this.cardRiskCode[docId] !== 0) return;

    ctx.candidatesEvaluated++;
    const v = this.lexEpoch[docId] === ctx.activeLexEpoch ? this.lexScores[docId]! : 0;

    let aConf = 0;
    const aMask = this.cardActionMask[docId]!;
    if ((aMask & ctx.positiveActionMask) !== 0) {
      const primaryA = this.cardPrimaryAction[docId]!;
      aConf = primaryA >= 0 ? ctx.actionWeights[primaryA]! : 0;
      if (aConf === 0) {
        const aids = this.cards[docId]!.actionIds;
        for (let k = 0; k < aids.length; k++) {
          const w = ctx.actionWeights[aids[k]!]!;
          if (w > aConf) aConf = w;
        }
      }
    }

    let oConf = 0;
    if ((this.cardObjectMaskLo[docId]! & ctx.positiveObjectMaskLo) !== 0 || (this.cardObjectMaskHi[docId]! & ctx.positiveObjectMaskHi) !== 0) {
      const primaryO = this.cardPrimaryObject[docId]!;
      oConf = primaryO >= 0 ? ctx.objectWeights[primaryO]! : 0;
      if (oConf === 0) {
        const oids = this.cards[docId]!.objectIds;
        for (let k = 0; k < oids.length; k++) {
          const w = ctx.objectWeights[oids[k]!]!;
          if (w > oConf) oConf = w;
        }
      }
    }

    const sConf = srvId >= 0 ? ctx.serverWeights[srvId]! : 0;
    const conceptScore = 5.0 * aConf + 7.0 * oConf + 6.0 * sConf;
    const exactBoost = ctx.exactSet?.has(docId) ? 100.0 : 0.0;

    if (exactBoost === 0 && conceptScore === 0 && v <= 0) return;
    if (exactBoost === 0 && !ctx.hasServerConstraint && oConf === 0 && aConf === 0 && ctx.hasConceptSignal && v < 4.0) return;

    const total = exactBoost + conceptScore + (3.0 * v) / (10.0 + v) + (isSkill === 1 ? 1.5 : 0.0);

    const topIds = this.topIds;
    const topScores = this.topScores;
    const topLex = this.topLex;
    const topConcept = this.topConcept;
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
  const action = card.actionIds.length > 0 ? ACTION_LIST[card.actionIds[0]!]! : "unknown";
  const object = card.objectIds.length > 0 ? OBJECT_LIST[card.objectIds[0]!]! : "unknown";
  const service = card.server || (card.serverId >= 0 ? SERVER_LIST[card.serverId]! : "skill");
  return { action, object, service };
}
