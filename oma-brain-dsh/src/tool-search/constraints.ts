import type { CapabilityCard } from "./cards.ts";
import {
  ACTION_INDEX, ACTION_LIST, ACTION_MATCHER,
  OBJECT_LIST, OBJECT_MATCHER, READ_ONLY_ACTIONS,
  SERVER_LIST, SERVER_MATCHER,
  detectConceptScores, normalizeQueryFast,
} from "./lexicon.ts";

export interface DeniedRule {
  readonly actionMask: number;
  readonly objectMaskLo: number;
  readonly objectMaskHi: number;
  readonly serverMask: number;
  readonly denyWrites: boolean;
}

export type AllowScope = {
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

export type ConstraintOutcome = { readonly kind: "none" | "ask"; readonly reason: string } | AllowScope;

const WRITE_ACTION_MASK = ACTION_LIST.reduce((m, a, i) => (READ_ONLY_ACTIONS.has(a) ? m : m | (1 << i)), 0);
const DELETE_ACTION_ID = ACTION_INDEX.get("delete")!;
const RESTORE_ACTION_ID = ACTION_INDEX.get("restore")!;
const ARCHIVE_ACTION_ID = ACTION_INDEX.get("archive")!;

const BAD_ACTION_SCRATCH = new Float32Array(ACTION_LIST.length);
const BAD_OBJECT_SCRATCH = new Float32Array(OBJECT_LIST.length);
const BAD_SERVER_SCRATCH = new Float32Array(SERVER_LIST.length);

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

export function maskFromWeights(weights: Float32Array): number {
  let mask = 0;
  for (let i = 0; i < weights.length; i++) if (weights[i]! > 0) mask |= 1 << i;
  return mask;
}

export function splitMaskFromWeights(weights: Float32Array): { lo: number; hi: number } {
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

type CardConstraintFields = Pick<CapabilityCard, "actionMask" | "objectMaskLo" | "objectMaskHi" | "serverId" | "risk">;

function matchesDenied(card: CardConstraintFields, denied: readonly DeniedRule[]): boolean {
  for (let i = 0; i < denied.length; i++) {
    const rule = denied[i]!;
    if (rule.denyWrites && card.risk !== "read") return true;
    if ((card.actionMask & rule.actionMask) === 0) continue;
    if (
      (rule.objectMaskLo !== 0 || rule.objectMaskHi !== 0) &&
      ((card.objectMaskLo & rule.objectMaskLo) | (card.objectMaskHi & rule.objectMaskHi)) === 0
    ) {
      continue;
    }
    if (rule.serverMask !== 0 && (card.serverId < 0 || (rule.serverMask & (1 << card.serverId)) === 0)) continue;
    return true;
  }
  return false;
}

export function extractConstraintScope(rawQuery: string, dynamicServerMap?: ReadonlyMap<string, number>): ConstraintOutcome {
  const q = normalizeQueryFast(rawQuery).replace(/只读|read[ -]only/g, ",no writes,");
  if (META_PATTERN.test(q)) return { kind: "none", reason: "meta_query" };
  if (DOUBLE_NEGATION_PATTERN.test(q)) return { kind: "ask", reason: "double_negation" };

  const goodClauses: string[] = [];
  const denied: DeniedRule[] = [];
  let inheritedObjLo = 0;
  let inheritedObjHi = 0;
  let inheritedSrvMask = 0;
  let guarded = false;
  let denyAllWrites = false;

  for (const clause of q.split(CLAUSE_SPLIT_PATTERN)) {
    const vetoMatch = VETO_PATTERN.exec(clause);
    if (!vetoMatch) {
      if (clause.trim()) goodClauses.push(clause);
      continue;
    }
    guarded = true;
    const before = clause.slice(0, vetoMatch.index).trim();
    if (before) goodClauses.push(before);
    const bad = clause.slice(vetoMatch.index + vetoMatch[0].length);

    detectConceptScores(bad, ACTION_MATCHER, BAD_ACTION_SCRATCH);
    detectConceptScores(bad, OBJECT_MATCHER, BAD_OBJECT_SCRATCH);
    detectConceptScores(bad, SERVER_MATCHER, BAD_SERVER_SCRATCH, dynamicServerMap);

    let badActionMask = maskFromWeights(BAD_ACTION_SCRATCH);
    const denyWrites = WRITE_WORD_PATTERN.test(bad);
    if (denyWrites) {
      badActionMask |= WRITE_ACTION_MASK;
      denyAllWrites = true;
    }
    if (badActionMask === 0) return { kind: "ask", reason: "unscoped_negation" };
    const objMasks = splitMaskFromWeights(BAD_OBJECT_SCRATCH);
    const serverMask = maskFromWeights(BAD_SERVER_SCRATCH);
    denied.push({ actionMask: badActionMask, objectMaskLo: objMasks.lo, objectMaskHi: objMasks.hi, serverMask, denyWrites });
    inheritedObjLo |= objMasks.lo;
    inheritedObjHi |= objMasks.hi;
    inheritedSrvMask |= serverMask;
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

  const positiveActionMask = maskFromWeights(actionWeights);
  let posObj = splitMaskFromWeights(objectWeights);
  let positiveServerMask = maskFromWeights(serverWeights);

  if (guarded) {
    if (positiveActionMask === 0) return { kind: "none", reason: "pure_prohibition" };
    if (posObj.lo === 0 && posObj.hi === 0 && (inheritedObjLo !== 0 || inheritedObjHi !== 0)) {
      posObj = { lo: inheritedObjLo, hi: inheritedObjHi };
      for (let i = 0; i < OBJECT_LIST.length; i++) {
        if ((i < 30 ? inheritedObjLo & (1 << i) : inheritedObjHi & (1 << (i - 30))) !== 0) objectWeights[i] = 1.0;
      }
    }
    if (positiveServerMask === 0 && inheritedSrvMask !== 0) {
      positiveServerMask = inheritedSrvMask;
      for (let i = 0; i < SERVER_LIST.length; i++) if ((inheritedSrvMask & (1 << i)) !== 0) serverWeights[i] = 1.0;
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

export function isCardPermittedByScope(card: CapabilityCard, scope: AllowScope): boolean {
  if (!card.enabled || (card.kind === "skill" && !card.modelInvocable)) return false;
  if (scope.positiveServerMask !== 0 && (card.serverId < 0 || (scope.positiveServerMask & (1 << card.serverId)) === 0)) return false;
  if (scope.denyAllWrites && card.risk !== "read") return false;
  if (scope.denied.length === 0) return true;
  if (scope.positiveActionMask !== 0 && (card.actionMask & scope.positiveActionMask) === 0) return false;
  if (
    (scope.positiveObjectMaskLo !== 0 || scope.positiveObjectMaskHi !== 0) &&
    ((card.objectMaskLo & scope.positiveObjectMaskLo) | (card.objectMaskHi & scope.positiveObjectMaskHi)) === 0
  ) {
    return false;
  }
  return !matchesDenied(card, scope.denied);
}

export function isActionRiskAllowed(card: CardConstraintFields, scope: ConstraintOutcome): boolean {
  return scope.kind === "allow" && (!scope.denyAllWrites || card.risk === "read") && !matchesDenied(card, scope.denied);
}
