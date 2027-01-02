import type { CapabilityCard } from "./cards.ts";
import type { ToolSearchStatus } from "./contracts.ts";
import { isCardPermittedByScope, type ConstraintOutcome } from "./constraints.ts";
import { ACTION_LIST, OBJECT_LIST, SERVER_LIST } from "./lexicon.ts";
import { conceptLabelsOf, type LocalSearchResult, type ScoredHit } from "./rank-b.ts";

export type Verdict = { kind: "rank"; ids: number[] } | { kind: "ask" | "none" };

export type RankCard = Readonly<{
  id: number;
  action: string;
  object: string;
  service: string;
  hint: string;
}>;

export interface DecisionRanker {
  readonly version: string;
  rank(
    input: Readonly<{ intent: string; cards: readonly RankCard[]; limit: number }>,
    signal: AbortSignal,
  ): Promise<Verdict>;
}

export type DecisionMode = "off" | "shadow" | "rerank";

export interface DecisionGuardConfig {
  mode: DecisionMode;
  totalDeadlineMs?: number;
  cancelSlowPathMs?: number;
  maxConcurrency?: number;
  maxQueue?: number;
  breakerFailureThreshold?: number;
  breakerWindowMs?: number;
  breakerCooldownMs?: number;
  marginThreshold?: number;
  now?: () => number;
  onShadowComparison?: (record: ShadowComparisonRecord) => void;
}

export interface ShadowComparisonRecord {
  readonly rankerVersion: string;
  readonly localNames: readonly string[];
  readonly rerankedNames: readonly string[];
  readonly verdictKind: Verdict["kind"] | "fallback";
  readonly fallbackReason?: string;
  readonly elapsedMs: number;
}

export interface DecisionOutcome {
  readonly status: ToolSearchStatus;
  readonly hits: readonly ScoredHit[];
  readonly source: "local_b" | "decision_ranker" | "fallback_b";
  readonly fallbackReason?: string;
  readonly elapsedMs: number;
}

export class LocalDeterministicRanker implements DecisionRanker {
  readonly version = "local-deterministic-v1";

  async rank(
    input: Readonly<{ intent: string; cards: readonly RankCard[]; limit: number }>,
    signal: AbortSignal,
  ): Promise<Verdict> {
    signal.throwIfAborted();
    if (input.cards.length === 0) return { kind: "none" };
    return {
      kind: "rank",
      ids: input.cards.slice(0, input.limit).map(card => card.id),
    };
  }
}

export function buildSanitizedIntent(scope: Extract<ConstraintOutcome, { kind: "allow" }>): string {
  const parts: string[] = [];
  for (let i = 0; i < scope.actionWeights.length; i++) {
    if (scope.actionWeights[i]! > 0) parts.push(`action:${ACTION_LIST[i]!}`);
  }
  for (let i = 0; i < scope.objectWeights.length; i++) {
    if (scope.objectWeights[i]! > 0) parts.push(`object:${OBJECT_LIST[i]!}`);
  }
  for (let i = 0; i < scope.serverWeights.length; i++) {
    if (scope.serverWeights[i]! > 0) parts.push(`service:${SERVER_LIST[i]!}`);
  }
  return parts.length > 0 ? parts.join(" ") : "intent:unspecified";
}

export function buildSanitizedRankCards(candidates: readonly ScoredHit[]): RankCard[] {
  return candidates.slice(0, 30).map((hit, idx) => {
    const labels = conceptLabelsOf(hit.card);
    return {
      id: idx,
      action: labels.action,
      object: labels.object,
      service: labels.service,
      hint: `${hit.card.kind}:${labels.action}:${labels.object}:${labels.service}:${hit.card.risk}`,
    };
  });
}

export class GuardedDecisionRanker {
  private readonly ranker: DecisionRanker;
  private readonly mode: DecisionMode;
  private readonly totalDeadlineMs: number;
  private readonly cancelSlowPathMs: number;
  private readonly maxConcurrency: number;
  private readonly maxQueue: number;
  private readonly breakerFailureThreshold: number;
  private readonly breakerWindowMs: number;
  private readonly breakerCooldownMs: number;
  private readonly marginThreshold: number;
  private readonly now: () => number;
  private readonly onShadowComparison?: (record: ShadowComparisonRecord) => void;

  private activeCount = 0;
  private queuedCount = 0;
  private readonly failureTimestamps: number[] = [];
  private circuitOpenUntil = 0;
  private halfOpenInFlight = false;

  constructor(ranker: DecisionRanker, config: DecisionGuardConfig) {
    this.ranker = ranker;
    this.mode = config.mode;
    this.totalDeadlineMs = config.totalDeadlineMs ?? 150;
    this.cancelSlowPathMs = config.cancelSlowPathMs ?? Math.max(1, this.totalDeadlineMs - 10);
    this.maxConcurrency = config.maxConcurrency ?? 2;
    this.maxQueue = config.maxQueue ?? 16;
    this.breakerFailureThreshold = config.breakerFailureThreshold ?? 3;
    this.breakerWindowMs = config.breakerWindowMs ?? 30_000;
    this.breakerCooldownMs = config.breakerCooldownMs ?? 60_000;
    this.marginThreshold = config.marginThreshold ?? 3.5;
    this.now = config.now ?? (() => Date.now());
    this.onShadowComparison = config.onShadowComparison;
  }

  get circuitState(): "closed" | "open" | "half_open" {
    const current = this.now();
    if (this.circuitOpenUntil === 0) return "closed";
    if (current < this.circuitOpenUntil) return "open";
    return "half_open";
  }

  shouldTriggerRerank(localResult: LocalSearchResult): boolean {
    if (localResult.status !== "hit" || localResult.hits.length < 2) return false;
    const top1 = localResult.hits[0]!;
    const top2 = localResult.hits[1]!;
    if (top1.score >= 100) return false;
    return top1.score - top2.score < this.marginThreshold;
  }

  async resolve(
    localResult: LocalSearchResult,
    poolCandidates: readonly ScoredHit[],
    limit: number,
    options: {
      signal?: AbortSignal;
      generation?: number;
      currentGeneration?: () => number;
      isAuthorized?: (card: CapabilityCard) => boolean;
    } = {},
  ): Promise<DecisionOutcome> {
    const startedAt = this.now();
    const validLocalHits = this.filterCurrentValid(localResult.hits, localResult.scope, options.isAuthorized);
    const localStatus: ToolSearchStatus = localResult.status === "hit" && validLocalHits.length === 0 ? "none" : localResult.status;

    if (this.mode === "off" || localResult.scope.kind !== "allow" || localStatus !== "hit") {
      return {
        status: localStatus,
        hits: validLocalHits.slice(0, limit),
        source: "local_b",
        elapsedMs: this.now() - startedAt,
      };
    }

    const candidates = this.filterCurrentValid(
      poolCandidates.length > 0 ? poolCandidates : validLocalHits,
      localResult.scope,
      options.isAuthorized,
    ).slice(0, 30);

    if (candidates.length === 0) {
      return {
        status: "none",
        hits: [],
        source: "local_b",
        elapsedMs: this.now() - startedAt,
      };
    }

    if (this.mode === "shadow") {
      this.enqueueShadow(localResult.scope, validLocalHits.slice(0, limit), candidates, limit, options.signal);
      return {
        status: localStatus,
        hits: validLocalHits.slice(0, limit),
        source: "local_b",
        elapsedMs: this.now() - startedAt,
      };
    }

    if (!this.shouldTriggerRerank(localResult)) {
      return {
        status: localStatus,
        hits: validLocalHits.slice(0, limit),
        source: "local_b",
        elapsedMs: this.now() - startedAt,
      };
    }

    const fallback = (reason: string): DecisionOutcome => {
      const freshLocal = this.filterCurrentValid(localResult.hits, localResult.scope, options.isAuthorized);
      return {
        status: freshLocal.length > 0 ? "hit" : "unavailable",
        hits: freshLocal.slice(0, limit),
        source: "fallback_b",
        fallbackReason: reason,
        elapsedMs: this.now() - startedAt,
      };
    };

    const gate = this.acquireSlot();
    if (!gate.ok) return fallback(gate.reason);

    try {
      const verdict = await this.invokeWithDeadline(localResult.scope, candidates, limit, options.signal);
      if (options.generation !== undefined && options.currentGeneration && options.currentGeneration() !== options.generation) {
        return fallback("generation_changed");
      }
      if (verdict.kind !== "rank") {
        this.recordSuccess();
        return {
          status: verdict.kind,
          hits: [],
          source: "decision_ranker",
          elapsedMs: this.now() - startedAt,
        };
      }
      const mapped = this.validateRankedVerdict(verdict.ids, candidates, limit, localResult.scope, options.isAuthorized);
      if (!mapped.ok) {
        this.recordFailure();
        return fallback(mapped.reason);
      }
      this.recordSuccess();
      return {
        status: "hit",
        hits: mapped.hits,
        source: "decision_ranker",
        elapsedMs: this.now() - startedAt,
      };
    } catch (error) {
      if (options.signal?.aborted) {
        return {
          status: "unavailable",
          hits: [],
          source: "fallback_b",
          fallbackReason: "parent_aborted",
          elapsedMs: this.now() - startedAt,
        };
      }
      this.recordFailure();
      const reason = error instanceof Error ? error.message : "ranker_error";
      return fallback(reason);
    } finally {
      this.releaseSlot(gate.isHalfOpenProbe);
    }
  }

  private enqueueShadow(
    scope: Extract<ConstraintOutcome, { kind: "allow" }>,
    localTop: readonly ScoredHit[],
    candidates: readonly ScoredHit[],
    limit: number,
    parentSignal?: AbortSignal,
  ): void {
    const gate = this.acquireSlot();
    if (!gate.ok) {
      this.onShadowComparison?.({
        rankerVersion: this.ranker.version,
        localNames: localTop.map(h => h.card.name),
        rerankedNames: [],
        verdictKind: "fallback",
        fallbackReason: gate.reason,
        elapsedMs: 0,
      });
      return;
    }
    const startedAt = this.now();
    void this.invokeWithDeadline(scope, candidates, limit, parentSignal)
      .then((verdict) => {
        if (verdict.kind === "rank") {
          const mapped = this.validateRankedVerdict(verdict.ids, candidates, limit, scope);
          if (!mapped.ok) {
            this.recordFailure();
            this.onShadowComparison?.({
              rankerVersion: this.ranker.version,
              localNames: localTop.map(h => h.card.name),
              rerankedNames: [],
              verdictKind: "fallback",
              fallbackReason: mapped.reason,
              elapsedMs: this.now() - startedAt,
            });
            return;
          }
          this.recordSuccess();
          this.onShadowComparison?.({
            rankerVersion: this.ranker.version,
            localNames: localTop.map(h => h.card.name),
            rerankedNames: mapped.hits.map(h => h.card.name),
            verdictKind: "rank",
            elapsedMs: this.now() - startedAt,
          });
          return;
        }
        this.recordSuccess();
        this.onShadowComparison?.({
          rankerVersion: this.ranker.version,
          localNames: localTop.map(h => h.card.name),
          rerankedNames: [],
          verdictKind: verdict.kind,
          elapsedMs: this.now() - startedAt,
        });
      })
      .catch((error) => {
        if (!parentSignal?.aborted) this.recordFailure();
        this.onShadowComparison?.({
          rankerVersion: this.ranker.version,
          localNames: localTop.map(h => h.card.name),
          rerankedNames: [],
          verdictKind: "fallback",
          fallbackReason: error instanceof Error ? error.message : "shadow_error",
          elapsedMs: this.now() - startedAt,
        });
      })
      .finally(() => {
        this.releaseSlot(gate.isHalfOpenProbe);
      });
  }

  private acquireSlot(): { ok: true; isHalfOpenProbe: boolean } | { ok: false; reason: string } {
    const state = this.circuitState;
    if (state === "open") return { ok: false, reason: "circuit_open" };
    if (state === "half_open") {
      if (this.halfOpenInFlight) return { ok: false, reason: "circuit_half_open_busy" };
      this.halfOpenInFlight = true;
      this.activeCount++;
      return { ok: true, isHalfOpenProbe: true };
    }
    if (this.activeCount >= this.maxConcurrency) {
      if (this.queuedCount >= this.maxQueue) return { ok: false, reason: "queue_full" };
      return { ok: false, reason: "concurrency_limit" };
    }
    this.activeCount++;
    return { ok: true, isHalfOpenProbe: false };
  }

  private releaseSlot(isHalfOpenProbe: boolean): void {
    this.activeCount = Math.max(0, this.activeCount - 1);
    if (isHalfOpenProbe) this.halfOpenInFlight = false;
  }

  private recordSuccess(): void {
    this.failureTimestamps.length = 0;
    this.circuitOpenUntil = 0;
  }

  private recordFailure(): void {
    const current = this.now();
    if (this.circuitOpenUntil !== 0 && current >= this.circuitOpenUntil) {
      this.circuitOpenUntil = current + this.breakerCooldownMs;
      return;
    }
    const cutoff = current - this.breakerWindowMs;
    while (this.failureTimestamps.length > 0 && this.failureTimestamps[0]! < cutoff) {
      this.failureTimestamps.shift();
    }
    this.failureTimestamps.push(current);
    if (this.failureTimestamps.length >= this.breakerFailureThreshold) {
      this.circuitOpenUntil = current + this.breakerCooldownMs;
      this.failureTimestamps.length = 0;
    }
  }

  private invokeWithDeadline(
    scope: Extract<ConstraintOutcome, { kind: "allow" }>,
    candidates: readonly ScoredHit[],
    limit: number,
    parentSignal?: AbortSignal,
  ): Promise<Verdict> {
    if (parentSignal?.aborted) return Promise.reject(new Error("parent_aborted"));
    const slowAbort = new AbortController();
    const combinedSignal = parentSignal ? AbortSignal.any([parentSignal, slowAbort.signal]) : slowAbort.signal;
    const intent = buildSanitizedIntent(scope);
    const rankCards = buildSanitizedRankCards(candidates);

    return new Promise<Verdict>((resolve, reject) => {
      let settled = false;
      const slowTimer = setTimeout(() => {
        slowAbort.abort(new Error("deadline_cancel"));
      }, this.cancelSlowPathMs);
      const hardTimer = setTimeout(() => {
        if (settled) return;
        settled = true;
        slowAbort.abort(new Error("deadline_exceeded"));
        reject(new Error("deadline_exceeded"));
      }, this.totalDeadlineMs);

      const finish = (fn: () => void) => {
        if (settled) return;
        settled = true;
        clearTimeout(slowTimer);
        clearTimeout(hardTimer);
        fn();
      };

      this.ranker.rank({ intent, cards: rankCards, limit }, combinedSignal).then(
        (verdict) => finish(() => resolve(verdict)),
        (error) => finish(() => reject(error)),
      );
    });
  }

  private validateRankedVerdict(
    ids: unknown,
    candidates: readonly ScoredHit[],
    limit: number,
    scope: Extract<ConstraintOutcome, { kind: "allow" }>,
    isAuthorized?: (card: CapabilityCard) => boolean,
  ): { ok: true; hits: ScoredHit[] } | { ok: false; reason: string } {
    if (!Array.isArray(ids) || ids.length === 0 || ids.length > limit) {
      return { ok: false, reason: "invalid_verdict_length" };
    }
    const seen = new Set<number>();
    const hits: ScoredHit[] = [];
    for (const rawId of ids) {
      if (typeof rawId !== "number" || !Number.isInteger(rawId) || rawId < 0 || rawId >= candidates.length) {
        return { ok: false, reason: "invalid_candidate_id" };
      }
      if (seen.has(rawId)) return { ok: false, reason: "duplicate_candidate_id" };
      seen.add(rawId);
      const hit = candidates[rawId]!;
      if (!isCardPermittedByScope(hit.card, scope)) return { ok: false, reason: "constraint_violation" };
      if (isAuthorized && !isAuthorized(hit.card)) return { ok: false, reason: "auth_revoked" };
      hits.push(hit);
    }
    return { ok: true, hits };
  }

  private filterCurrentValid(
    hits: readonly ScoredHit[],
    scope: ConstraintOutcome,
    isAuthorized?: (card: CapabilityCard) => boolean,
  ): ScoredHit[] {
    if (scope.kind !== "allow") return [];
    return hits.filter((hit) => isCardPermittedByScope(hit.card, scope) && (!isAuthorized || isAuthorized(hit.card)));
  }
}
