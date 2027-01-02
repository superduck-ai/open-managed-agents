import { extractUniqueTermsInto, type CapabilityCard } from "./cards.ts";
import { isCardPermittedByScope, type ConstraintOutcome } from "./constraints.ts";
import { ACTION_CONCEPTS, ACTION_LIST, OBJECT_CONCEPTS, OBJECT_LIST, SERVER_CONCEPTS, SERVER_LIST } from "./lexicon.ts";
import type { LocalCapabilityIndex, ScoredHit } from "./rank-b.ts";

const BLAKE2S_IV = new Uint32Array([
  0x6a09e667, 0xbb67ae85, 0x3c6ef372, 0xa54ff53a,
  0x510e527f, 0x9b05688c, 0x1f83d9ab, 0x5be0cd19,
]);

const BLAKE2S_SIGMA = new Uint8Array([
  0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15,
  14, 10, 4, 8, 9, 15, 13, 6, 1, 12, 0, 2, 11, 7, 5, 3,
  11, 8, 12, 0, 5, 2, 15, 13, 10, 14, 3, 6, 7, 1, 9, 4,
  7, 9, 3, 1, 13, 12, 11, 14, 2, 6, 5, 10, 4, 0, 15, 8,
  9, 0, 5, 7, 2, 4, 10, 15, 14, 1, 11, 12, 6, 8, 3, 13,
  2, 12, 6, 10, 0, 11, 8, 3, 4, 13, 7, 5, 15, 14, 1, 9,
  12, 5, 1, 15, 14, 13, 4, 10, 0, 7, 6, 3, 9, 2, 8, 11,
  13, 11, 7, 14, 12, 1, 3, 9, 5, 0, 15, 4, 8, 6, 2, 10,
  6, 15, 14, 9, 11, 3, 0, 8, 12, 2, 13, 7, 1, 4, 10, 5,
  10, 2, 8, 4, 7, 6, 1, 5, 15, 11, 9, 14, 3, 12, 13, 0,
]);

const TEXT_ENCODER = new TextEncoder();
const STATE_V = new Uint32Array(16);
const BLOCK_M = new Uint32Array(16);
const BLOCK_BYTES = new Uint8Array(64);
const STATE_H = new Uint32Array(8);

function rotr32(x: number, n: number): number {
  return (x >>> n) | (x << (32 - n));
}

function mixG(v: Uint32Array, a: number, b: number, c: number, d: number, x: number, y: number): void {
  v[a] = (v[a]! + v[b]! + x) >>> 0;
  v[d] = rotr32(v[d]! ^ v[a]!, 16);
  v[c] = (v[c]! + v[d]!) >>> 0;
  v[b] = rotr32(v[b]! ^ v[c]!, 12);
  v[a] = (v[a]! + v[b]! + y) >>> 0;
  v[d] = rotr32(v[d]! ^ v[a]!, 8);
  v[c] = (v[c]! + v[d]!) >>> 0;
  v[b] = rotr32(v[b]! ^ v[c]!, 7);
}

function compress(h: Uint32Array, block: Uint8Array, tLo: number, tHi: number, last: boolean): void {
  for (let i = 0; i < 8; i++) {
    STATE_V[i] = h[i]!;
    STATE_V[i + 8] = BLAKE2S_IV[i]!;
  }
  STATE_V[12] = (STATE_V[12]! ^ tLo) >>> 0;
  STATE_V[13] = (STATE_V[13]! ^ tHi) >>> 0;
  if (last) STATE_V[14] = (STATE_V[14]! ^ 0xffffffff) >>> 0;

  for (let i = 0; i < 16; i++) {
    const o = i << 2;
    BLOCK_M[i] = (block[o]! | (block[o + 1]! << 8) | (block[o + 2]! << 16) | (block[o + 3]! << 24)) >>> 0;
  }

  for (let r = 0; r < 10; r++) {
    const s = r << 4;
    mixG(STATE_V, 0, 4, 8, 12, BLOCK_M[BLAKE2S_SIGMA[s]!]!, BLOCK_M[BLAKE2S_SIGMA[s + 1]!]!);
    mixG(STATE_V, 1, 5, 9, 13, BLOCK_M[BLAKE2S_SIGMA[s + 2]!]!, BLOCK_M[BLAKE2S_SIGMA[s + 3]!]!);
    mixG(STATE_V, 2, 6, 10, 14, BLOCK_M[BLAKE2S_SIGMA[s + 4]!]!, BLOCK_M[BLAKE2S_SIGMA[s + 5]!]!);
    mixG(STATE_V, 3, 7, 11, 15, BLOCK_M[BLAKE2S_SIGMA[s + 6]!]!, BLOCK_M[BLAKE2S_SIGMA[s + 7]!]!);
    mixG(STATE_V, 0, 5, 10, 15, BLOCK_M[BLAKE2S_SIGMA[s + 8]!]!, BLOCK_M[BLAKE2S_SIGMA[s + 9]!]!);
    mixG(STATE_V, 1, 6, 11, 12, BLOCK_M[BLAKE2S_SIGMA[s + 10]!]!, BLOCK_M[BLAKE2S_SIGMA[s + 11]!]!);
    mixG(STATE_V, 2, 7, 8, 13, BLOCK_M[BLAKE2S_SIGMA[s + 12]!]!, BLOCK_M[BLAKE2S_SIGMA[s + 13]!]!);
    mixG(STATE_V, 3, 4, 9, 14, BLOCK_M[BLAKE2S_SIGMA[s + 14]!]!, BLOCK_M[BLAKE2S_SIGMA[s + 15]!]!);
  }

  for (let i = 0; i < 8; i++) {
    h[i] = (h[i]! ^ STATE_V[i]! ^ STATE_V[i + 8]!) >>> 0;
  }
}

export function blake2sDigest(input: Uint8Array, digestLength = 12): Uint8Array {
  if (digestLength < 1 || digestLength > 32) {
    throw new RangeError("BLAKE2s digest length must be between 1 and 32");
  }
  for (let i = 0; i < 8; i++) STATE_H[i] = BLAKE2S_IV[i]!;
  STATE_H[0] = (STATE_H[0]! ^ (0x01010000 | digestLength)) >>> 0;

  let offset = 0;
  const len = input.length;
  while (len - offset > 64) {
    BLOCK_BYTES.set(input.subarray(offset, offset + 64));
    offset += 64;
    compress(STATE_H, BLOCK_BYTES, offset >>> 0, Math.floor(offset / 0x100000000) >>> 0, false);
  }
  BLOCK_BYTES.fill(0);
  const remaining = len - offset;
  if (remaining > 0) BLOCK_BYTES.set(input.subarray(offset, len));
  compress(STATE_H, BLOCK_BYTES, len >>> 0, Math.floor(len / 0x100000000) >>> 0, true);

  const out = new Uint8Array(digestLength);
  for (let i = 0; i < digestLength; i++) {
    out[i] = (STATE_H[i >> 2]! >>> ((i & 3) << 3)) & 0xff;
  }
  return out;
}

export const PROJECTION_DIMS = 768;
const ROLE_WEIGHTS = [3.3, 4.0, 3.0] as const;

export function projectSparseVector(
  text: string,
  actionWeights: Float32Array,
  objectWeights: Float32Array,
  serverWeights: Float32Array,
): { dims: Int16Array; vals: Float32Array } {
  const proj = new Float32Array(PROJECTION_DIMS);
  const seen = new Set<string>();
  const terms: string[] = [];
  extractUniqueTermsInto(text, true, seen, terms);

  const addFeature = (feature: string, weight: number): void => {
    const hash = blake2sDigest(TEXT_ENCODER.encode(feature), 12);
    for (let off = 0; off < 12; off += 2) {
      const code = hash[off]! | (hash[off + 1]! << 8);
      const dim = code % PROJECTION_DIMS;
      proj[dim] = proj[dim]! + (code < 32768 ? weight : -weight);
    }
  };

  for (let i = 0; i < terms.length; i++) {
    const term = terms[i]!;
    addFeature(`t:${term}`, term.length === 1 ? 0.13 : 0.32);
  }

  for (let i = 0; i < actionWeights.length; i++) {
    const w = actionWeights[i]!;
    if (w > 0) addFeature(`0:${ACTION_LIST[i]!}`, ROLE_WEIGHTS[0] * w);
  }
  for (let i = 0; i < objectWeights.length; i++) {
    const w = objectWeights[i]!;
    if (w > 0) addFeature(`1:${OBJECT_LIST[i]!}`, ROLE_WEIGHTS[1] * w);
  }
  for (let i = 0; i < serverWeights.length; i++) {
    const w = serverWeights[i]!;
    if (w > 0) addFeature(`2:${SERVER_LIST[i]!}`, ROLE_WEIGHTS[2] * w);
  }

  let normSq = 0;
  let nonZero = 0;
  for (let d = 0; d < PROJECTION_DIMS; d++) {
    const v = proj[d]!;
    if (v !== 0) {
      normSq += v * v;
      nonZero++;
    }
  }
  const invScale = normSq > 0 ? 1 / Math.sqrt(normSq) : 1;
  const dims = new Int16Array(nonZero);
  const vals = new Float32Array(nonZero);
  let pos = 0;
  for (let d = 0; d < PROJECTION_DIMS; d++) {
    const v = proj[d]!;
    if (v !== 0) {
      dims[pos] = d;
      vals[pos] = v * invScale;
      pos++;
    }
  }
  return { dims, vals };
}

export interface HybridCandidatePool {
  readonly lexicalTop30: readonly number[];
  readonly denseTop30: readonly number[];
  readonly unionIds: readonly number[];
  readonly rrfTop30: readonly ScoredHit[];
  readonly elapsedMs: number;
}

export class ProjectionChannelIndex {
  private readonly cards: readonly CapabilityCard[];
  private readonly dimOffsets: Int32Array;
  private readonly dimLengths: Int32Array;
  private readonly postingDocIds: Int32Array;
  private readonly postingWeights: Float32Array;
  private readonly denseScores: Float32Array;
  private readonly denseEpoch: Uint32Array;
  private readonly touchedDocs: Int32Array;
  private epoch = 0;

  constructor(cards: readonly CapabilityCard[]) {
    this.cards = cards;
    const n = cards.length;
    this.denseScores = new Float32Array(n);
    this.denseEpoch = new Uint32Array(n);
    this.touchedDocs = new Int32Array(n);

    const buckets: number[][] = Array.from({ length: PROJECTION_DIMS }, () => []);
    const aBuf = new Float32Array(ACTION_LIST.length);
    const oBuf = new Float32Array(OBJECT_LIST.length);
    const sBuf = new Float32Array(SERVER_LIST.length);

    for (let i = 0; i < n; i++) {
      const card = cards[i]!;
      aBuf.fill(0);
      oBuf.fill(0);
      sBuf.fill(0);
      for (const aid of card.actionIds) aBuf[aid] = 1.0;
      for (const oid of card.objectIds) oBuf[oid] = 1.0;
      if (card.serverId >= 0) sBuf[card.serverId] = 1.0;

      const textParts = [card.name, card.description];
      for (const aid of card.actionIds) textParts.push(...ACTION_CONCEPTS[ACTION_LIST[aid]!]!.slice(0, 3));
      for (const oid of card.objectIds) textParts.push(...OBJECT_CONCEPTS[OBJECT_LIST[oid]!]!.slice(0, 3));
      if (card.serverId >= 0) textParts.push(...SERVER_CONCEPTS[SERVER_LIST[card.serverId]!]!);

      const vec = projectSparseVector(textParts.join(" "), aBuf, oBuf, sBuf);
      for (let k = 0; k < vec.dims.length; k++) {
        buckets[vec.dims[k]!]!.push(i, vec.vals[k]!);
      }
    }

    let total = 0;
    for (let d = 0; d < PROJECTION_DIMS; d++) total += buckets[d]!.length >> 1;
    this.dimOffsets = new Int32Array(PROJECTION_DIMS);
    this.dimLengths = new Int32Array(PROJECTION_DIMS);
    this.postingDocIds = new Int32Array(total);
    this.postingWeights = new Float32Array(total);

    let offset = 0;
    for (let d = 0; d < PROJECTION_DIMS; d++) {
      const list = buckets[d]!;
      const len = list.length >> 1;
      this.dimOffsets[d] = offset;
      this.dimLengths[d] = len;
      for (let p = 0; p < list.length; p += 2) {
        this.postingDocIds[offset] = list[p]!;
        this.postingWeights[offset] = list[p + 1]!;
        offset++;
      }
    }
  }

  retrievePool(
    indexB: LocalCapabilityIndex,
    scope: Extract<ConstraintOutcome, { kind: "allow" }>,
    poolSize = 30,
    allowedIds?: ReadonlySet<number>,
  ): HybridCandidatePool {
    const startNs = Bun.nanoseconds();
    const lex = indexB.scoreLexical(scope.positiveText);
    const activeEpoch = this.nextEpoch();

    const queryVec = projectSparseVector(
      scope.positiveText,
      scope.actionWeights,
      scope.objectWeights,
      scope.serverWeights,
    );
    let denseTouched = 0;
    for (let k = 0; k < queryVec.dims.length; k++) {
      const dim = queryVec.dims[k]!;
      const qv = queryVec.vals[k]!;
      const start = this.dimOffsets[dim]!;
      const end = start + this.dimLengths[dim]!;
      for (let p = start; p < end; p++) {
        const docId = this.postingDocIds[p]!;
        const w = this.postingWeights[p]! * qv;
        if (this.denseEpoch[docId] !== activeEpoch) {
          this.denseEpoch[docId] = activeEpoch;
          this.denseScores[docId] = w;
          this.touchedDocs[denseTouched++] = docId;
        } else {
          this.denseScores[docId] = this.denseScores[docId]! + w;
        }
      }
    }

    const lexCandidates: { id: number; score: number }[] = [];
    for (let i = 0; i < lex.touchedCount; i++) {
      const id = lex.touched[i]!;
      const v = lex.scores[id]!;
      if (v <= 0) continue;
      if (allowedIds && !allowedIds.has(id)) continue;
      if (!isCardPermittedByScope(this.cards[id]!, scope)) continue;
      lexCandidates.push({ id, score: v });
    }
    lexCandidates.sort((a, b) => b.score - a.score || a.id - b.id);
    const lexicalTop30 = lexCandidates.slice(0, poolSize).map(c => c.id);

    const denseCandidates: { id: number; score: number }[] = [];
    for (let i = 0; i < denseTouched; i++) {
      const id = this.touchedDocs[i]!;
      const v = this.denseScores[id]!;
      if (v <= 0.12) continue;
      if (allowedIds && !allowedIds.has(id)) continue;
      if (!isCardPermittedByScope(this.cards[id]!, scope)) continue;
      denseCandidates.push({ id, score: v });
    }
    denseCandidates.sort((a, b) => b.score - a.score || a.id - b.id);
    const denseTop30 = denseCandidates.slice(0, poolSize).map(c => c.id);

    const rrfMap = new Map<number, number>();
    for (let r = 0; r < lexicalTop30.length; r++) {
      const id = lexicalTop30[r]!;
      rrfMap.set(id, (rrfMap.get(id) ?? 0) + 1.0 / (10 + r + 1));
    }
    for (let r = 0; r < denseTop30.length; r++) {
      const id = denseTop30[r]!;
      rrfMap.set(id, (rrfMap.get(id) ?? 0) + 1.6 / (10 + r + 1));
    }

    const unionIds = [...rrfMap.keys()];
    const rrfEntries = [...rrfMap.entries()]
      .sort((a, b) => b[1] - a[1] || a[0] - b[0])
      .slice(0, poolSize);

    const rrfTop30: ScoredHit[] = rrfEntries.map(([id, score]) => ({
      card: this.cards[id]!,
      score,
      lexicalScore: lex.epoch[id] === lex.activeEpoch ? lex.scores[id]! : 0,
      conceptScore: this.denseEpoch[id] === activeEpoch ? this.denseScores[id]! : 0,
    }));

    return {
      lexicalTop30,
      denseTop30,
      unionIds,
      rrfTop30,
      elapsedMs: (Bun.nanoseconds() - startNs) / 1e6,
    };
  }

  private nextEpoch(): number {
    this.epoch = (this.epoch + 1) >>> 0;
    if (this.epoch === 0) {
      this.denseEpoch.fill(0);
      this.epoch = 1;
    }
    return this.epoch;
  }
}
