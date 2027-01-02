import type { CapabilityCard } from "./cards.ts";
import type { CapabilityRisk } from "./contracts.ts";
import {
  ACTION_INDEX,
  ACTION_LIST,
  ACTION_MATCHER,
  OBJECT_LIST,
  OBJECT_MATCHER,
  READ_ONLY_ACTIONS,
  SERVER_LIST,
  SERVER_MATCHER,
  detectConceptScores,
  normalizeQueryFast,
} from "./lexicon.ts";

export interface DeniedRule {
  readonly actionMask: number;
  readonly objectMaskLo: number;
  readonly objectMaskHi: number;
  readonly serverMask: number;
  readonly denyWrites: boolean;
}

export type ConstraintOutcome =
  | { readonly kind: "none"; readonly reason: string }
  | { readonly kind: "ask"; readonly reason: string }
  | {
      readonly kind: "allow";
      readonly positiveText: string;
      readonly actionWeights: Float32Array;
      readonly objectWeights: Float32Array;
      readonly serverWeights: Float32Array;
      readonly positiveActionMask: number;
      readonly positiveObjectMaskLo: number;
      readonly positiveObjectMaskHi: number;
      readonly positiveServerMask: number;
      readonly denied: readonly DeniedRule[];
      readonly denyAllWrites: boolean;
      readonly guarded: boolean;
    };

const WRITE_ACTION_MASK = (() => {
  let mask = 0;
  for (let i = 0; i < ACTION_LIST.length; i++) {
    if (!READ_ONLY_ACTIONS.has(ACTION_LIST[i]!)) mask |= 1 << i;
  }
  return mask;
})();

const DELETE_ACTION_ID = ACTION_INDEX.get("delete")!;
const RESTORE_ACTION_ID = ACTION_INDEX.get("restore")!;
const ARCHIVE_ACTION_ID = ACTION_INDEX.get("archive")!;

const META_PATTERN =
  /不调用|不用工具|只回复|只解释|解释一下|是什么意思|怎么翻译|仅解释|定义是什么|术语|\b(?:define|explain|meaning of|what does|what is|no tools|without tools|just reply|difference between)\b/;
const DOUBLE_NEGATION_PATTERN = /不是不|并非不|不是别|\bnot (?:not|never)\b/;
const CLAUSE_SPLIT_PATTERN =
  /[,，。;；!?！？\n]|\.(?:\s|$)|但(?:是|要)?|只(?:要|需|能|想)?|改为|而是|\b(?:but|just|only|instead(?! of)|then)\b/;
const VETO_PATTERN =
  /(?<!能)不进行|不允许|禁止使用|不需要|避免|不想|不准|不要|不许|禁止|(?<!能)不能|无需|不用|不得|(?<!识)(?<!分)(?<!区)别|切勿|勿|莫|严禁|\b(?:do not|don't|dont|never|avoid|without|no|not|mustn't|cannot|can't|skip|instead of|rather than)\b/;
const WRITE_WORD_PATTERN =
  /写|变更|操作|改动|动手|动任何|更动|动|\b(?:write|writes|changes|changing|modifications|modify|mutate|mutating|touch)\b/;
export const PAST_DELETED_RESTORE_PATTERN =
  /误删|已删|误撤|已归档|回收站|垃圾箱|\b(?:deleted|erased|archived|removed|trashed|retracted)\b/;
const RESTORE_INTENT_PATTERN =
  /找回|恢复|捞回|拉回来|救回|还原|重开|复原|\b(?:recover|restore|undelete|unarchive|reopen|reinstate|retrieve|bring back|get back)\b/;

function maskFromWeights(weights: Float32Array): number {
  let mask = 0;
  for (let i = 0; i < weights.length; i++) {
    if (weights[i]! > 0) mask |= 1 << i;
  }
  return mask;
}

function splitMaskFromWeights(weights: Float32Array): { lo: number; hi: number } {
  let lo = 0;
  let hi = 0;
  for (let i = 0; i < weights.length; i++) {
    if (weights[i]! > 0) {
      if (i < 30) lo |= 1 << i;
      else hi |= 1 << (i - 30);
    }
  }
  return { lo, hi };
}

function hasAnyOverlap(maskA: number, maskB: number): boolean {
  return (maskA & maskB) !== 0;
}

function hasObjectOverlap(loA: number, hiA: number, loB: number, hiB: number): boolean {
  return ((loA & loB) | (hiA & hiB)) !== 0;
}

export function extractConstraintScope(
  rawQuery: string,
  dynamicServerMap?: ReadonlyMap<string, number>,
): ConstraintOutcome {
  let q = normalizeQueryFast(rawQuery);
  q = q.replace(/只读|read[ -]only/g, ",no writes,");

  if (META_PATTERN.test(q)) {
    return { kind: "none", reason: "meta_query" };
  }
  if (DOUBLE_NEGATION_PATTERN.test(q)) {
    return { kind: "ask", reason: "double_negation" };
  }

  const goodClauses: string[] = [];
  const denied: DeniedRule[] = [];
  let inheritedObjectLo = 0;
  let inheritedObjectHi = 0;
  let inheritedServerMask = 0;
  let guarded = false;
  let denyAllWrites = false;

  const badActionBuf = new Float32Array(ACTION_LIST.length);
  const badObjectBuf = new Float32Array(OBJECT_LIST.length);
  const badServerBuf = new Float32Array(SERVER_LIST.length);

  const clauses = q.split(CLAUSE_SPLIT_PATTERN);
  for (const clause of clauses) {
    const vetoMatch = VETO_PATTERN.exec(clause);
    if (!vetoMatch) {
      if (clause.trim()) goodClauses.push(clause);
      continue;
    }
    guarded = true;
    const before = clause.slice(0, vetoMatch.index).trim();
    if (before) goodClauses.push(before);
    const bad = clause.slice(vetoMatch.index + vetoMatch[0].length);

    detectConceptScores(bad, ACTION_MATCHER, badActionBuf);
    detectConceptScores(bad, OBJECT_MATCHER, badObjectBuf);
    detectConceptScores(bad, SERVER_MATCHER, badServerBuf, dynamicServerMap);

    let badActionMask = maskFromWeights(badActionBuf);
    let ruleDeniesWrites = false;
    if (WRITE_WORD_PATTERN.test(bad)) {
      badActionMask |= WRITE_ACTION_MASK;
      ruleDeniesWrites = true;
      denyAllWrites = true;
    }
    if (badActionMask === 0) {
      return { kind: "ask", reason: "unscoped_negation" };
    }
    const objMasks = splitMaskFromWeights(badObjectBuf);
    const srvMask = maskFromWeights(badServerBuf);
    denied.push({
      actionMask: badActionMask,
      objectMaskLo: objMasks.lo,
      objectMaskHi: objMasks.hi,
      serverMask: srvMask,
      denyWrites: ruleDeniesWrites,
    });
    inheritedObjectLo |= objMasks.lo;
    inheritedObjectHi |= objMasks.hi;
    inheritedServerMask |= srvMask;
  }

  const positiveText = goodClauses.join(" ").trim();
  const actionWeights = new Float32Array(ACTION_LIST.length);
  const objectWeights = new Float32Array(OBJECT_LIST.length);
  const serverWeights = new Float32Array(SERVER_LIST.length);

  detectConceptScores(positiveText, ACTION_MATCHER, actionWeights);
  detectConceptScores(positiveText, OBJECT_MATCHER, objectWeights);
  detectConceptScores(positiveText, SERVER_MATCHER, serverWeights, dynamicServerMap);

  if (PAST_DELETED_RESTORE_PATTERN.test(positiveText) && RESTORE_INTENT_PATTERN.test(positiveText)) {
    actionWeights[DELETE_ACTION_ID] = 0;
    actionWeights[ARCHIVE_ACTION_ID] = 0;
    actionWeights[RESTORE_ACTION_ID] = Math.max(actionWeights[RESTORE_ACTION_ID]!, 1.0);
  }

  let positiveActionMask = maskFromWeights(actionWeights);
  let posObj = splitMaskFromWeights(objectWeights);
  let positiveServerMask = maskFromWeights(serverWeights);

  if (guarded) {
    if (positiveActionMask === 0) {
      return { kind: "none", reason: "pure_prohibition" };
    }
    if (posObj.lo === 0 && posObj.hi === 0 && (inheritedObjectLo !== 0 || inheritedObjectHi !== 0)) {
      posObj = { lo: inheritedObjectLo, hi: inheritedObjectHi };
      for (let i = 0; i < OBJECT_LIST.length; i++) {
        const bit = i < 30 ? (inheritedObjectLo & (1 << i)) : (inheritedObjectHi & (1 << (i - 30)));
        if (bit !== 0) objectWeights[i] = 1.0;
      }
    }
    if (positiveServerMask === 0 && inheritedServerMask !== 0) {
      positiveServerMask = inheritedServerMask;
      for (let i = 0; i < SERVER_LIST.length; i++) {
        if ((inheritedServerMask & (1 << i)) !== 0) serverWeights[i] = 1.0;
      }
    }
  }

  return {
    kind: "allow",
    positiveText,
    actionWeights,
    objectWeights,
    serverWeights,
    positiveActionMask,
    positiveObjectMaskLo: posObj.lo,
    positiveObjectMaskHi: posObj.hi,
    positiveServerMask,
    denied,
    denyAllWrites,
    guarded,
  };
}

export function isCardPermittedByScope(
  card: CapabilityCard,
  scope: Extract<ConstraintOutcome, { kind: "allow" }>,
): boolean {
  if (!card.enabled) return false;
  if (card.kind === "skill" && !card.modelInvocable) return false;

  if (scope.positiveServerMask !== 0) {
    if (card.serverId < 0 || (scope.positiveServerMask & (1 << card.serverId)) === 0) {
      return false;
    }
  }

  if (scope.denyAllWrites && card.risk !== "read") {
    return false;
  }

  if (scope.denied.length > 0) {
    if (scope.positiveActionMask !== 0 && !hasAnyOverlap(card.actionMask, scope.positiveActionMask)) {
      return false;
    }
    if (
      (scope.positiveObjectMaskLo !== 0 || scope.positiveObjectMaskHi !== 0) &&
      !hasObjectOverlap(card.objectMaskLo, card.objectMaskHi, scope.positiveObjectMaskLo, scope.positiveObjectMaskHi)
    ) {
      return false;
    }
    for (let i = 0; i < scope.denied.length; i++) {
      const rule = scope.denied[i]!;
      if (rule.denyWrites && card.risk !== "read") return false;
      const actionMatch = hasAnyOverlap(card.actionMask, rule.actionMask);
      if (!actionMatch) continue;
      const objectConstrained = rule.objectMaskLo !== 0 || rule.objectMaskHi !== 0;
      const objectMatch = !objectConstrained || hasObjectOverlap(card.objectMaskLo, card.objectMaskHi, rule.objectMaskLo, rule.objectMaskHi);
      if (!objectMatch) continue;
      const serverConstrained = rule.serverMask !== 0;
      const serverMatch = !serverConstrained || (card.serverId >= 0 && (rule.serverMask & (1 << card.serverId)) !== 0);
      if (serverMatch) return false;
    }
  }

  return true;
}

export function isActionRiskAllowed(
  actionMask: number,
  objectMaskLo: number,
  objectMaskHi: number,
  serverId: number,
  risk: CapabilityRisk,
  scope: ConstraintOutcome,
): boolean {
  if (scope.kind !== "allow") return false;
  if (scope.denyAllWrites && risk !== "read") return false;
  for (let i = 0; i < scope.denied.length; i++) {
    const rule = scope.denied[i]!;
    if (rule.denyWrites && risk !== "read") return false;
    if (actionMask !== 0 && !hasAnyOverlap(actionMask, rule.actionMask)) continue;
    if (actionMask === 0 && risk !== "read" && rule.denyWrites) return false;
    if (actionMask === 0) continue;
    const objectConstrained = rule.objectMaskLo !== 0 || rule.objectMaskHi !== 0;
    if (objectConstrained && !hasObjectOverlap(objectMaskLo, objectMaskHi, rule.objectMaskLo, rule.objectMaskHi)) continue;
    if (rule.serverMask !== 0 && (serverId < 0 || (rule.serverMask & (1 << serverId)) === 0)) continue;
    return false;
  }
  return true;
}
