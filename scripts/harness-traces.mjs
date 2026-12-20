import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { createHash } from "node:crypto";
import {
  mkdirSync,
  readFileSync,
  readdirSync,
  writeFileSync,
  mkdtempSync,
} from "node:fs";
import { resolve } from "node:path";
import { pathToFileURL } from "node:url";

const version = "0.35.0";
const actions = {
  ledger: "change lose partial settle replay late raiseLimit retry",
  usageRollup: "begin appendEnd replay revise removeEnd rebuild",
  metering:
    "rollback premium free standard duplicate raiseLimit retry resume finish",
  renewal:
    "lost rollback blocked probe release expire win late stale takeover start finish",
  commitUnknown:
    "claimLost claimRollback resolveClaim repeat claim start writeLost writeRollback finishRetry ack",
  shardOutbox:
    "joinWorker refresh mark crashPublisher republish replay claimOld claimNew conflict expire deferRetry late commit ack",
  compactionQueue:
    "textReply toolResult claim probe expire late failAttempt save resume interrupt claimNext finishNext",
  budgetHarness:
    "reach start park raiseLimit lateCap publish redeliver claim stalePark commit",
  subagentWake:
    "park report reject failChild settleTool retryTool latePark publish resume duplicate interrupt lateResult",
  approvalExecution:
    "grant deny inspect accept claim begin interrupt stop finish nextTurn lateChoice",
  queueCancel:
    "scan publish claim interrupt commit redeliver rescan claimNext finishNext",
  harness:
    "move expire redeliver delayedNak wake ack claim:w response:w crash:w deferRetry:w lostLease:w commit:w failTurn:w rejectTurn:w busy:w parkBudget:w resumeBudget parkTool:w resumeTool",
  approval: "readChoice:u grant:u deny:u promote execute interrupt nextTurn",
  requestCrash:
    "beforeSend send disconnect loseBuffered partial receive trailing loseUsage recover switchWorker late abandon improve sweep commit redeliver",
  softBudget:
    "finishOther mark park loseAtPark start retryInline retryDeferred restart transient deferRetry crash takeover staleWorker finish replay",
  budget: "request:t finish:t park:t raiseLimit wake:t",
  cancellation:
    "dispatch toolReply resume prepare commit interrupt deliverSignal loseSignal archive terminate deleteSession",
  compaction:
    "toolResult claim enqueue appendInput expire saveContinue:e saveFinal:e resume",
  outbox:
    "scan:i accept:i pubAck:i mark:i crash:i expire commit:i ack:i advance",
  sandbox:
    "bindRow sendCreate created:a record:a crash expire recover remove complete:a nextGeneration pause:a sweep:a cleanupFailed:a kill:a",
  shardOwnership: "membership refresh:w pull:k:w expire:k commit:k late:k",
  subagent: "start:i succeedChild:i failChild:i stopChild:i park cancel resume",
  toolExecution:
    "accept ack dispatch begin execute receive persist succeedCall failCall crash recover waitOAuth lateResult conflictAudit resumeOAuth requestCancel stopped publish duplicate consume",
  toolWake: "event:id retry:id publish runB resumeModel",
  transcriptSegments:
    "startTurn appendMessage compact:cut finishTurn discardTurn register:w uploadOk:w uploadCorrupt:w verifyUpload:w attach:w crash:w expireCrashed:id expireSlow:id takeOver:w:id resume:w pruneBound pruneVerify pruneCommit pruneAbort deleteSession gc:id exportSnapshot exportReadTail exportFinish",
  turnQueue:
    "publish:t:id claim:t waitTool:t wake:t finish:t:id interrupt:t loseHint:t rescan:t",
};
const nextWake = "advance scan:2 accept:2 pubAck:2 mark:2 commit:2 ack:2";
const fixedActions = {
  stickyDispatch:
    "accepted lostReply dropDirect due publish markWith:g claim:w expire sweep lateWith commit",
};

const schedules = {
  stickyDispatch: {
    acceptedCrash: "accepted dropDirect due publish markWith:1 claim:2 commit",
    lostReply: "lostReply claim:1 markWith:1 commit",
    lateReceipt:
      "lostReply claim:1 expire sweep markWith:1 publish markWith:2 claim:2 lateWith commit",
  },
  requestCrash: {
    trailing: "send trailing commit redeliver",
    stale: "send switchWorker late send receive commit redeliver",
    beforeSend: "beforeSend recover send receive commit redeliver",
    disconnected: "send disconnect recover send receive commit redeliver",
    buffered: "send loseBuffered recover send receive commit redeliver",
    afterUsage: "send receive loseUsage recover send receive commit redeliver",
    interrupted: "send partial recover send receive commit redeliver",
    afterCommit: "send receive commit sweep redeliver",
    abandoned: "send receive loseUsage abandon sweep",
    lostSweep: "send receive loseUsage sweep recover send receive commit redeliver",
    liveSweep: "send receive sweep commit redeliver",
    lateSweep: "send switchWorker late sweep send receive commit redeliver",
    upgraded: "send partial improve sweep recover send receive commit redeliver",
    upgradedAdmission: "send partial improve recover send receive commit redeliver",
  },
  softBudget: {
    inlineCap: "start transient finishOther retryInline park",
    inlineMarked: "start finishOther mark transient retryInline park",
    expiredInline: "start transient crash takeover staleWorker finishOther restart park",
    lostResponse: "start crash finishOther takeover staleWorker restart park",
    afterClaim: "start crash takeover finishOther restart park",
    paidCrash: "start deferRetry crash takeover replay finishOther restart park",
    paidSwitch: "start deferRetry finishOther takeover staleWorker restart park",
    deferredCap: "start deferRetry finishOther retryDeferred park",
    equal: "finishOther start park",
    lostAtPark: "start transient finishOther retryInline loseAtPark takeover restart park",
    lostInitialPark: "finishOther start loseAtPark takeover restart park",
    settledOver: "start finishOther deferRetry takeover restart park",
    completeOver: "start finishOther mark finish replay",
    inlineAllowed: "start transient retryInline finishOther finish replay",
    recoverAllowed: "start crash takeover staleWorker restart finish finishOther",
    sameWorker: "start deferRetry retryDeferred finish replay finishOther",
    switchAllowed: "start deferRetry crash takeover staleWorker restart finishOther finish replay",
  },
  metering: {
    unmarked: "premium retry raiseLimit resume finish duplicate",
    beforeRetry: "premium duplicate raiseLimit retry finish",
    rollback: "rollback premium retry duplicate raiseLimit resume finish",
    late: "premium raiseLimit retry duplicate finish",
    free: "free retry duplicate finish",
    standard: "standard duplicate retry finish",
    replay: "rollback standard retry finish duplicate",
  },
  renewal: {
    lockWait: "blocked late stale takeover start finish",
    lateRenewal: "blocked takeover stale start late finish",
    overlap: "lost probe release takeover start finish late stale",
    lostExpiry: "lost expire takeover start late stale finish",
    rollbackExpiry: "rollback probe expire stale late takeover start finish",
    rollbackRelease: "rollback release takeover late start finish",
    oldWins: "lost probe win stale",
    beforeExpiry: "rollback win",
  },
  commitUnknown: {
    refund: "claimLost resolveClaim repeat claim start writeLost ack",
    reusedEpoch: "claimRollback claim resolveClaim repeat start writeLost ack",
    started: "claimRollback claim start resolveClaim writeLost ack",
    lateResolution: "claimRollback claim start writeLost ack resolveClaim",
    retry:
      "claimLost resolveClaim claim start writeRollback claim start finishRetry ack",
    doubleRollback:
      "claimRollback resolveClaim claim start writeRollback claim repeat start finishRetry ack",
    afterReclaim: "claimLost resolveClaim claim repeat start writeLost ack",
  },
  shardOutbox: {
    takeover:
      "claimOld joinWorker conflict refresh expire claimNew late commit mark ack",
    expiredFirst:
      "claimOld expire late crashPublisher joinWorker refresh claimNew commit ack",
    staleAfterAck:
      "claimOld joinWorker refresh expire claimNew commit ack late mark",
    duplicate:
      "crashPublisher joinWorker claimOld republish conflict refresh commit ack",
    latePublish:
      "crashPublisher joinWorker refresh claimNew commit ack replay ack",
    retry: "mark claimOld deferRetry joinWorker refresh claimNew commit ack",
    overlap: "joinWorker claimOld refresh conflict commit ack crashPublisher",
    rescan: "crashPublisher republish joinWorker refresh claimNew commit ack",
    oldOwner: "claimOld mark joinWorker refresh commit ack",
  },
  compactionQueue: {
    expiredInterrupt:
      "textReply claim expire late interrupt claimNext finishNext",
    takeover:
      "textReply claim expire probe claim save claimNext late finishNext",
    staleSummary:
      "toolResult claim expire claim save late resume claimNext finishNext",
    expired: "textReply claim expire late claim save claimNext finishNext",
    cancelled: "toolResult claim interrupt late claimNext finishNext",
    cancelResume: "toolResult claim save interrupt claimNext finishNext",
    exhausted:
      "toolResult claim failAttempt claim failAttempt claim failAttempt claimNext finishNext",
    retry: "textReply claim failAttempt claim save claimNext finishNext",
    afterTools: "toolResult claim save probe resume claimNext finishNext",
    final: "textReply probe claim save claimNext finishNext",
  },
  budgetHarness: {
    raiseFirst: "reach start raiseLimit park claim start commit",
    staleLease:
      "reach start park raiseLimit publish claim stalePark start commit",
    parked: "reach start park redeliver raiseLimit publish claim start commit",
    staleInput:
      "reach start park raiseLimit redeliver publish claim start commit",
    lateBudget:
      "reach start park raiseLimit publish redeliver claim start lateCap stalePark commit",
    lateCommit: "start reach commit",
    raisedBeforeStart: "reach raiseLimit lateCap start commit",
    normal: "start commit",
  },
  subagentWake: {
    rejectLast: "park settleTool reject publish resume duplicate",
    rejectFirst: "reject park settleTool publish resume",
    inline: "report settleTool latePark resume duplicate",
    earlyTool: "settleTool latePark retryTool report publish resume",
    childWake: "park settleTool report retryTool publish resume",
    toolWake: "park report settleTool retryTool publish resume duplicate",
    failedChild: "settleTool failChild publish resume",
    cancelled: "park interrupt lateResult",
    cancelPending: "settleTool report interrupt lateResult",
    cancelPublished: "park report settleTool publish interrupt lateResult",
  },
  approvalExecution: {
    pendingSibling: "grant inspect accept interrupt",
    delayedStart: "grant inspect accept claim interrupt begin",
    runningSibling: "grant inspect accept claim begin interrupt stop",
    lateSuccess: "grant inspect accept claim begin interrupt finish",
    delayedAccept: "grant inspect interrupt nextTurn accept lateChoice",
    denyWins: "deny lateChoice",
    grantWins: "grant lateChoice inspect accept claim begin finish",
    crossTurn: "interrupt nextTurn lateChoice",
    settled: "grant inspect accept claim begin finish interrupt",
  },
  queueCancel: {
    cancelDuringPublish:
      "scan interrupt publish rescan claimNext finishNext redeliver",
    oldDeliveryBeforeRescan:
      "scan publish claim interrupt redeliver rescan claimNext commit finishNext",
    normalHandoff:
      "scan publish claim commit redeliver rescan claimNext finishNext",
    publishAfterDrain:
      "scan interrupt rescan claimNext finishNext publish redeliver",
    staleWriteBeforeClaim:
      "scan publish claim interrupt rescan redeliver commit claimNext finishNext",
    publishDuringHandoff:
      "scan interrupt rescan publish redeliver claimNext finishNext",
    oldDeliveryBeforeCancel:
      "scan publish claim commit rescan claimNext redeliver interrupt",
    oldWriteAfterDrain:
      "scan publish claim interrupt rescan claimNext redeliver finishNext commit",
    cancelAfterRedelivery:
      "scan publish claim commit rescan redeliver interrupt",
    normalDrain:
      "scan publish claim commit rescan claimNext finishNext redeliver",
    releaseBeforeHandoff:
      "scan publish claim interrupt redeliver commit rescan claimNext finishNext",
    cancelPublishedNext: "scan publish claim commit rescan interrupt redeliver",
    cancelAfterCompletion: "scan publish claim commit redeliver interrupt",
    oldWriteBeforeRedelivery:
      "scan publish claim interrupt rescan commit claimNext redeliver finishNext",
    oldWriteAfterCompletion:
      "scan publish claim interrupt rescan claimNext finishNext commit redeliver",
    cancelWins:
      "scan publish claim interrupt rescan claimNext commit redeliver finishNext",
    commitWins: "scan publish claim commit interrupt redeliver",
    queuedCancel: "interrupt rescan claimNext finishNext",
    latePublish: "scan interrupt rescan claimNext publish redeliver finishNext",
    publishedCancel:
      "scan publish interrupt redeliver rescan claimNext finishNext",
    delayedCommit:
      "scan publish claim interrupt rescan claimNext finishNext redeliver commit",
    secondRunning:
      "scan publish claim commit rescan claimNext interrupt redeliver",
    lostSignal:
      "scan publish claim interrupt commit redeliver rescan claimNext finishNext",
  },
  harness: {
    responseCrash:
      "claim:1 response:1 crash:1 expire move redeliver claim:2 response:2 commit:2 ack",
    staleCommit:
      "claim:1 response:1 move expire redeliver claim:2 lostLease:1 response:2 commit:2 ack",
    staleAfterCommit:
      "claim:1 response:1 expire move redeliver claim:2 response:2 commit:2 lostLease:1 ack",
    expiredCommit:
      "claim:1 response:1 expire lostLease:1 redeliver claim:1 response:1 commit:1 ack",
    lostAck: "claim:1 response:1 commit:1 move redeliver ack",
    delayedRetry:
      "claim:1 deferRetry:1 delayedNak move wake claim:2 response:2 commit:2 ack",
    lostNak:
      "claim:1 deferRetry:1 move redeliver claim:2 deferRetry:2 move delayedNak wake claim:1 failTurn:1 ack",
    busyTakeover:
      "claim:1 move redeliver busy:2 crash:1 expire wake claim:2 response:2 commit:2 ack",
    rejected: "claim:1 rejectTurn:1 redeliver ack",
    staleReject:
      "claim:1 move expire redeliver claim:2 lostLease:1 rejectTurn:2 ack",
  },
  toolExecution: {
    conflictingResult:
      "accept ack dispatch begin execute crash recover publish consume lateResult conflictAudit",
    lateOAuth:
      "accept ack dispatch begin waitOAuth crash recover lateResult resumeOAuth publish consume",
    lostResponse:
      "accept ack dispatch begin execute crash recover publish consume",
    beforePersist:
      "accept ack dispatch begin execute receive crash recover lateResult publish consume",
    beforeStart:
      "accept ack dispatch crash recover dispatch begin execute receive persist succeedCall publish consume",
    startedOnly: "accept dispatch begin crash recover ack publish consume",
    cancelled:
      "accept ack dispatch begin requestCancel stopped publish consume",
    cancelLost:
      "accept ack dispatch begin execute requestCancel crash recover publish consume",
    finalizeFailure:
      "accept dispatch begin execute receive persist failCall publish consume ack",
    duplicateEvent:
      "accept ack dispatch begin execute receive persist succeedCall publish duplicate consume consume",
  },
  outbox: {
    beforeSend:
      "scan:1 crash:1 scan:2 accept:2 pubAck:2 mark:2 commit:1 ack:1 " +
      nextWake,
    lostPubAck:
      "scan:1 accept:1 crash:1 scan:2 accept:2 pubAck:2 mark:2 commit:1 ack:1 " +
      nextWake,
    beforeMark:
      "scan:1 accept:1 pubAck:1 crash:1 scan:2 commit:1 ack:1 accept:2 pubAck:2 mark:2 " +
      nextWake,
    expiredDedup:
      "scan:1 accept:1 pubAck:1 crash:1 expire scan:2 accept:2 pubAck:2 mark:2 commit:1 ack:1 ack:1 " +
      nextWake,
    staleMark:
      "scan:1 accept:1 pubAck:1 commit:1 ack:1 advance mark:1 scan:2 accept:2 pubAck:2 mark:2 commit:2 ack:2",
    concurrent:
      "scan:1 scan:2 accept:2 accept:1 pubAck:1 mark:1 commit:1 ack:1 advance pubAck:2 mark:2 scan:1 accept:1 pubAck:1 mark:1 commit:2 ack:2",
  },
  sandbox: {
    recoveryGap:
      "bindRow crash expire recover bindRow crash expire recover nextGeneration bindRow sendCreate created:3 record:3 complete:3",
    lostCreate:
      "bindRow sendCreate created:1 crash expire recover pause:1 sweep:1 cleanupFailed:1 sweep:1 kill:1 bindRow sendCreate created:2 record:2 complete:2",
    lateRecord:
      "bindRow sendCreate expire recover bindRow sendCreate created:1 record:1 sweep:1 kill:1 created:2 record:2 complete:2",
    knownCreate:
      "bindRow sendCreate created:1 record:1 crash expire recover kill:1 bindRow sendCreate created:2 record:2 complete:2",
  },
  toolWake: {
    lockRecheck: "event:C event:A event:A event:C event:C event:A runB",
    pendingWake: "event:A event:A event:C event:C event:A runB event:C",
    afterB:
      "event:A event:A retry:A event:A runB event:C event:C publish event:C resumeModel",
    resend: "event:A event:A retry:A event:A event:C event:C runB event:C",
    publishFirst:
      "event:C event:C event:A event:A publish runB event:C event:A",
  },
  transcriptSegments: {
    happyPath:
      "startTurn appendMessage finishTurn compact:1 register:1 uploadOk:1 verifyUpload:1 attach:1 pruneBound pruneVerify pruneCommit startTurn appendMessage appendMessage finishTurn compact:3 register:1 uploadOk:1 verifyUpload:1 attach:1 pruneBound pruneVerify pruneCommit",
    discardFallback:
      "startTurn appendMessage finishTurn compact:1 register:1 uploadOk:1 verifyUpload:1 attach:1 pruneBound pruneVerify pruneCommit startTurn appendMessage discardTurn compact:2 register:1 uploadOk:1 verifyUpload:1 attach:1 pruneBound pruneVerify pruneCommit",
    corruptRecovery:
      "startTurn appendMessage appendMessage finishTurn compact:2 register:1 uploadCorrupt:1 verifyUpload:1 gc:1 register:2 uploadOk:2 verifyUpload:2 attach:2 pruneBound pruneVerify pruneCommit startTurn appendMessage finishTurn compact:3 register:1 uploadOk:1 verifyUpload:1 attach:1 pruneBound pruneVerify pruneCommit",
    crashTakeover:
      "startTurn appendMessage appendMessage finishTurn compact:2 register:1 uploadOk:1 crash:1 expireCrashed:1 takeOver:2:1 resume:2 attach:2 pruneBound pruneVerify pruneCommit startTurn appendMessage finishTurn compact:3 register:1 uploadOk:1 verifyUpload:1 attach:1 pruneBound pruneVerify pruneCommit",
    staleAttach:
      "startTurn appendMessage appendMessage finishTurn compact:2 register:1 uploadOk:1 verifyUpload:1 expireSlow:1 takeOver:2:1 attach:1 resume:2 attach:2 pruneBound pruneVerify pruneCommit startTurn appendMessage finishTurn compact:3 register:1 uploadOk:1 verifyUpload:1 attach:1 pruneBound pruneVerify pruneCommit",
    atomicExport:
      "startTurn appendMessage appendMessage finishTurn compact:2 exportSnapshot register:1 uploadOk:1 verifyUpload:1 attach:1 pruneBound pruneVerify pruneCommit exportReadTail exportFinish startTurn appendMessage finishTurn compact:3 register:1 uploadOk:1 verifyUpload:1 attach:1 pruneBound pruneVerify pruneCommit",
    pruneContention:
      "startTurn appendMessage finishTurn compact:1 register:1 uploadOk:1 verifyUpload:1 attach:1 pruneBound pruneVerify pruneAbort pruneBound pruneVerify pruneCommit startTurn appendMessage finishTurn compact:2 register:1 uploadOk:1 verifyUpload:1 attach:1 pruneBound pruneVerify pruneCommit",
    sessionDeleteGc:
      "startTurn appendMessage finishTurn register:1 uploadOk:1 verifyUpload:1 attach:1 startTurn appendMessage appendMessage register:1 deleteSession uploadOk:1 gc:1 gc:2",
  },
};

export function normalize(value) {
  if (typeof value === "string" || typeof value === "boolean") return value;
  assert(value && typeof value === "object");
  if (Array.isArray(value)) return value.map(normalize);
  const keys = Object.keys(value).sort();
  if (keys.some((k) => k.startsWith("#"))) {
    assert.equal(keys.length, 1);
    const data = value[keys[0]];
    switch (keys[0]) {
      case "#bigint":
        assert(
          typeof data === "string" &&
            /^-?\d+$/.test(data) &&
            Number.isSafeInteger(Number(data)),
        );
        return Number(data);
      case "#set":
        return data
          .map(normalize)
          .sort((a, b) => (JSON.stringify(a) < JSON.stringify(b) ? -1 : 1));
      case "#tup":
        return data.map(normalize);
      case "#map": {
        const pairs = data.map((pair) => {
          assert.equal(pair.length, 2);
          const [key, v] = pair.map(normalize);
          assert(["number", "string"].includes(typeof key));
          return [String(key), v];
        });
        const result = Object.fromEntries(
          pairs.sort(([a], [b]) => (a < b ? -1 : 1)),
        );
        assert.equal(Object.keys(result).length, pairs.length);
        return result;
      }
      default:
        throw Error("Unknown ITF type " + keys[0]);
    }
  }
  return Object.fromEntries(keys.map((k) => [k, normalize(value[k])]));
}

export function compileTrace(model, itf, commands, edges = new Map()) {
  const vocabulary = actions[model] ?? (commands && fixedActions[model]);
  assert.equal(typeof vocabulary, "string", "unknown model " + model);
  const ops = new Map(
    ("init idleStep " + vocabulary).split(" ").map((token) => {
      const [op, ...names] = token.split(":");
      return [op, names];
    }),
  );
  assert.equal(itf["#meta"].format, "ITF");
  assert.equal(
    itf["#meta"].source,
    model + (commands ? "Replay" : "") + ".qnt",
  );
  assert.equal(itf["#meta"].status, commands ? "passed" : "ok");
  assert(itf.states.length > 0);
  if (commands) assert.equal(itf.states.length, commands.length);
  const steps = [];
  for (const [index, state] of itf.states.entries()) {
    assert.equal(state["#meta"].index, index);
    let [op, ...args] = commands
      ? commands[index].split(":")
      : [state["mbt::actionTaken"]];
    assert(ops.has(op), "unknown action " + model + "." + op);
    assert.equal(op === "init", index === 0);
    const names = ops.get(op);
    if (!commands)
      args = names.map((k) => {
        const pick = state["mbt::nondetPicks"]?.[k];
        assert(pick?.tag === "Some", "missing pick " + k);
        const value = normalize(pick.value);
        assert(["number", "string"].includes(typeof value));
        return String(value);
      });
    assert.equal(args.length, names.length);
    const prev = steps.at(-1)?.expect;
    if (model === "toolWake" && op === "event") {
      const checked = prev.inspected.includes(args[0]);
      op = prev.stored.includes(args[0])
        ? checked
          ? "confirm"
          : "replay"
        : checked
          ? "settle"
          : "inspect";
    }
    const expect = normalize(state.s);
    if (op === "idleStep") {
      assert.deepEqual(prev, expect);
      continue;
    }
    const key = JSON.stringify([model, prev, op, args]);
    if (edges.has(key))
      assert.deepEqual(expect, edges.get(key), "ambiguous " + model + "." + op);
    edges.set(key, expect);
    steps.push({ op, args, expect });
  }
  if (model === "toolExecution") {
    steps[0].args = [
      steps.some((step) => step.op === "waitOAuth") ? "bash" : "write",
    ];
  }
  return steps;
}

function shardOutboxCoverage(traces) {
  const counts = {
    overlap: 0,
    takeover: 0,
    staleAfterAck: 0,
    retry: 0,
    replay: 0,
    lateMark: 0,
    done: 0,
  };
  for (const { steps } of traces) {
    for (const { op, expect: s } of steps) {
      if (op === "claimOld" && s.joined) counts.overlap++;
      if (op === "claimNew" && s.stale) counts.takeover++;
      if (op === "late" && !s.messages) counts.staleAfterAck++;
      if (op === "claimNew" && s.hydrated) counts.retry++;
      if (op === "replay") counts.replay++;
      if (op === "mark" && s.replies) counts.lateMark++;
    }
    const s = steps.at(-1).expect;
    if (
      s.synced &&
      s.publisher === "closed" &&
      !s.snapshot &&
      !s.stale &&
      s.replies === 1 &&
      !s.messages
    )
      counts.done++;
  }
  return counts;
}

function compactionQueueCoverage(traces) {
  const counts = {
    staleAfterClaim: 0,
    staleAfterSave: 0,
    retry: 0,
    exhausted: 0,
    cancelResume: 0,
    blockedResume: 0,
    done: 0,
  };
  for (const { steps } of traces) {
    for (const { op, expect: s } of steps) {
      if (op === "late" && s.second === "running") counts.staleAfterClaim++;
      if (op === "late" && s.phase === "resume") counts.staleAfterSave++;
      if (op === "save" && s.attempts > 1) counts.retry++;
      if (op === "failAttempt" && s.phase === "failed") counts.exhausted++;
      if (op === "interrupt" && s.writes === 1) counts.cancelResume++;
      if (op === "probe" && s.phase === "resume") counts.blockedResume++;
    }
    const last = steps.at(-1).expect;
    if (last.second === "completed" && !last.stale) counts.done++;
  }
  return counts;
}

function softBudgetCoverage(traces) {
  const counts = {
    inlineAllowed: 0,
    inlineBlocked: 0,
    lostAtPark: 0,
    lostResponse: 0,
    switched: 0,
    staleWorker: 0,
    paidRecovery: 0,
    inFlightOver: 0,
    done: 0,
  };
  for (const { steps } of traces) {
    for (const { op, expect: s } of steps) {
      if (op === "retryInline")
        counts[s.phase === "running" ? "inlineAllowed" : "inlineBlocked"]++;
      if (op === "loseAtPark") counts.lostAtPark++;
      if (op === "crash" && s.unknown) counts.lostResponse++;
      if (op === "takeover" && s.epoch > s.owner) counts.switched++;
      if (op === "staleWorker" && s.stale) counts.staleWorker++;
      if (op === "restart" && s.first > 0) counts.paidRecovery++;
      if (op === "finish" && s.spent > 8) counts.inFlightOver++;
    }
    const last = steps.at(-1).expect;
    if (last.other && ["blocked", "finished"].includes(last.phase)) counts.done++;
  }
  return counts;
}

function budgetHarnessCoverage(traces) {
  const counts = {
    refund: 0,
    parked: 0,
    stalePark: 0,
    lateCap: 0,
    staleInput: 0,
    cappedCommit: 0,
    done: 0,
  };
  for (const { steps } of traces) {
    for (const { op, expect } of steps) {
      if (op === "park") counts[expect.capped ? "parked" : "refund"]++;
      if (op === "stalePark" || op === "lateCap") counts[op]++;
      if (op === "redeliver" && expect.raised) counts.staleInput++;
      if (op === "commit" && expect.capped) counts.cappedCommit++;
    }
    if (steps.at(-1).expect.phase === "completed") counts.done++;
  }
  return counts;
}

function subagentWakeCoverage(traces) {
  const counts = {
    rejectFirst: 0,
    rejectLast: 0,
    toolWake: 0,
    childWake: 0,
    inline: 0,
    latePark: 0,
    duplicate: 0,
    lateAfterCancel: 0,
    done: 0,
  };
  for (const { steps } of traces) {
    for (let i = 1; i < steps.length; i++) {
      const { op, expect } = steps[i];
      const prev = steps[i - 1].expect;
      if (op === "reject") counts[prev.tool ? "rejectLast" : "rejectFirst"]++;
      if (op === "publish")
        counts[expect.sent === "tool_result" ? "toolWake" : "childWake"]++;
      if (op === "resume" && expect.inline) counts.inline++;
      if (op === "latePark") counts.latePark++;
      if (op === "duplicate") counts.duplicate++;
      if (op === "lateResult" && prev.sent !== "") counts.lateAfterCancel++;
    }
    if (["model", "interrupted"].includes(steps.at(-1).expect.phase))
      counts.done++;
  }
  return counts;
}

function approvalExecutionCoverage(traces) {
  const counts = {
    pending: 0,
    dispatched: 0,
    running: 0,
    lateAccept: 0,
    lateStart: 0,
    lateSuccess: 0,
    crossTurn: 0,
    denyWins: 0,
    grantWins: 0,
    done: 0,
  };
  for (const { steps } of traces) {
    for (let i = 1; i < steps.length; i++) {
      const { op } = steps[i];
      const prev = steps[i - 1].expect;
      if (
        op === "interrupt" &&
        ["pending", "dispatched", "running"].includes(prev.call)
      )
        counts[prev.call]++;
      if (op === "accept" && prev.cancelled) counts.lateAccept++;
      if (op === "begin" && prev.cancelled) counts.lateStart++;
      if (op === "finish" && prev.cancelled) counts.lateSuccess++;
      if (op === "lateChoice" && prev.next) counts.crossTurn++;
      if (op === "lateChoice" && !prev.cancelled && prev.decision === "allow")
        counts.grantWins++;
      if (op === "lateChoice" && !prev.cancelled && prev.decision === "deny")
        counts.denyWins++;
    }
    const s = steps.at(-1).expect;
    if (
      !s.snapshot &&
      !s.ticket &&
      (s.call === "succeeded" ||
        s.decision === "deny" ||
        (s.cancelled && ["none", "cancelled"].includes(s.call)))
    )
      counts.done++;
  }
  return counts;
}

function queueCancelCoverage(traces) {
  const counts = {
    latePublish: 0,
    lateCommit: 0,
    lateDelivery: 0,
    commitFirst: 0,
    cancelFirst: 0,
    done: 0,
  };
  for (const { steps } of traces) {
    for (let i = 1; i < steps.length; i++) {
      const prev = steps[i - 1].expect;
      const { op } = steps[i];
      if (op === "publish" && prev.first === "interrupted")
        counts.latePublish++;
      if (
        op === "commit" &&
        prev.first === "interrupted" &&
        prev.second === "running"
      )
        counts.lateCommit++;
      if (op === "redeliver" && prev.second === "running")
        counts.lateDelivery++;
      if (op === "interrupt" && prev.first === "completed")
        counts.commitFirst++;
      if (op === "interrupt" && prev.first === "running") counts.cancelFirst++;
    }
    const last = steps.at(-1).expect;
    if (
      last.status === "idle" &&
      !last.ticket &&
      !last.snapshot &&
      !last.replay
    )
      counts.done++;
  }
  return counts;
}

export function mainCoverage(traces) {
  const counts = {
    responseCrash: 0,
    staleCommit: 0,
    staleReject: 0,
    lostAck: 0,
    delayedRetry: 0,
    lostNak: 0,
    busy: 0,
    rejected: 0,
    duplicateResponse: 0,
    done: 0,
  };
  for (const { steps } of traces) {
    const hits = new Set();
    for (let i = 1; i < steps.length; i++) {
      const { op, args, expect } = steps[i];
      const prev = steps[i - 1].expect;
      const received = prev.received.includes(Number(args[0]));
      if (op === "crash" && received) hits.add("responseCrash");
      if (op === "lostLease")
        hits.add(received ? "staleCommit" : "staleReject");
      if (op === "redeliver" && prev.outcome === "completed")
        hits.add("lostAck");
      if (op === "redeliver" && prev.msg === "nakPending") hits.add("lostNak");
      if (op === "delayedNak") hits.add("delayedRetry");
      if (op === "busy") hits.add("busy");
      if (op === "rejectTurn") hits.add("rejected");
      if (expect.calls > 1 && expect.replies === 1)
        hits.add("duplicateResponse");
    }
    if (
      steps.at(-1).expect.msg === "acked" &&
      ["completed", "failed", "rejected"].includes(steps.at(-1).expect.outcome)
    )
      hits.add("done");
    for (const hit of hits) counts[hit]++;
  }
  return counts;
}

export function executionCoverage(traces) {
  const counts = {
    beforeStart: 0,
    beforeEffect: 0,
    responseLost: 0,
    beforePersist: 0,
    cancelLost: 0,
    cancelled: 0,
    finalizeFailure: 0,
    duplicateEvent: 0,
    lateOAuth: 0,
    conflictAudit: 0,
    done: 0,
  };
  for (const { steps } of traces) {
    const hits = new Set();
    for (let i = 1; i < steps.length; i++) {
      const { op } = steps[i];
      const prev = steps[i - 1].expect;
      if (op === "crash") {
        if (prev.call === "dispatched") hits.add("beforeStart");
        else if (prev.call === "cancel_requested") hits.add("cancelLost");
        else if (prev.inFlight) hits.add("responseLost");
        else if (prev.reply) hits.add("beforePersist");
        else if (prev.oauth === "none") hits.add("beforeEffect");
      }
      if (op === "stopped") hits.add("cancelled");
      if (op === "failCall") hits.add("finalizeFailure");
      if (op === "duplicate") hits.add("duplicateEvent");
      if (op === "resumeOAuth" && prev.audit) hits.add("lateOAuth");
      if (op === "conflictAudit" && prev.audit) hits.add("conflictAudit");
    }
    const last = steps.at(-1).expect;
    if (
      ["succeeded", "failed", "lost", "cancelled"].includes(last.call) &&
      last.acked &&
      last.settled === 1 &&
      last.events === 0 &&
      last.oauth !== "waiting"
    )
      hits.add("done");
    for (const key of hits) counts[key]++;
  }
  return counts;
}

function outboxCoverage(traces) {
  const counts = {
    sendingCrash: 0,
    acceptedCrash: 0,
    confirmedCrash: 0,
    staleMark: 0,
    duplicates: 0,
    afterAck: 0,
    done: 0,
  };
  for (const { steps } of traces) {
    const hits = new Set();
    for (let i = 1; i < steps.length; i++) {
      const prev = steps[i - 1].expect;
      const { op, args, expect } = steps[i];
      const pub = prev.pubs[args[0]];
      if (op === "crash") hits.add(pub.stage + "Crash");
      if (op === "mark" && pub.gen !== prev.gen) hits.add("staleMark");
      if (Math.max(...Object.values(expect.queued)) > 1) hits.add("duplicates");
      if (op === "accept" && prev.effects[pub.gen] && !prev.queued[pub.gen])
        hits.add("afterAck");
    }
    const last = steps.at(-1).expect;
    if (
      Object.values(last.effects).every((n) => n === 1) &&
      Object.values(last.queued).every((n) => n === 0) &&
      Object.values(last.pubs).every((p) => p.stage === "idle")
    )
      hits.add("done");
    for (const key of hits) counts[key]++;
  }
  return counts;
}

function transcriptSegmentsCoverage(traces) {
  const counts = {
    discardFallback: 0,
    corruptUpload: 0,
    crashTakeover: 0,
    staleAttach: 0,
    atomicExport: 0,
    pruneAbort: 0,
    sessionDelete: 0,
    done: 0,
  };
  for (const { steps } of traces) {
    const hits = new Set();
    for (let i = 1; i < steps.length; i++) {
      const { op, args } = steps[i];
      const prev = steps[i - 1].expect;
      if (op === "discardTurn") hits.add("discardFallback");
      if (op === "uploadCorrupt") hits.add("corruptUpload");
      if (op === "expireCrashed") hits.add("crashTakeover");
      if (op === "attach" && prev.workers[args[0]]?.phase === "verified") {
        const seg = prev.segs[String(prev.workers[args[0]].seg)];
        if (seg && seg.token !== prev.workers[args[0]].token)
          hits.add("staleAttach");
      }
      if (op === "exportFinish") hits.add("atomicExport");
      if (op === "pruneAbort") hits.add("pruneAbort");
      if (op === "deleteSession") hits.add("sessionDelete");
    }
    const last = steps.at(-1).expect;
    const workersIdle = Object.values(last.workers).every(
      (w) => w.phase === "idle",
    );
    const segStates = Object.values(last.segs).map((seg) => seg.state);
    const quiet =
      workersIdle &&
      last.pruner.phase === "idle" &&
      last.exporter.phase === "idle" &&
      !segStates.includes("pending") &&
      !segStates.includes("abandoned") &&
      !segStates.includes("gc_pending") &&
      (!last.deleted || !segStates.includes("attached"));
    const finished =
      last.deleted ||
      (!last.active &&
        (last.tail === 3 || last.turns === 2) &&
        last.sealed === last.tail &&
        last.pruned === Math.min(last.sealed, last.compacted));
    if (quiet && finished) hits.add("done");
    for (const key of hits) counts[key]++;
  }
  return counts;
}

function selectSamples(root, model, traces) {
  const out = resolve(root, "pg", model);
  mkdirSync(out, { recursive: true });
  const unique = new Map();
  const unsupported = {};
  for (const trace of traces) {
    const stop = trace.steps.findIndex(
      (step, i) =>
        step.op === "remove" ||
        (model === "harness" && ["parkTool", "parkBudget"].includes(step.op)) ||
        (step.op === "nextGeneration" &&
          trace.steps[i - 1].expect.phase === "ready"),
    );
    if (stop >= 0) {
      const op = trace.steps[stop].op;
      unsupported[op] = (unsupported[op] || 0) + 1;
    }
    const steps = stop < 0 ? trace.steps : trace.steps.slice(0, stop);
    const name = trace.name + (stop < 0 ? "" : "-prefix");
    const key = JSON.stringify(steps.map((s) => [s.op, s.args]));
    if (steps.length > 1 && !unique.has(key))
      unique.set(key, { ...trace, name, steps });
  }
  const selected = [];
  const covered = new Set();
  const candidates = [...unique.values()].map((trace) => ({
    trace,
    pairs: new Set(
      trace.steps.slice(1).map((s, i) => trace.steps[i].op + ">" + s.op),
    ),
  }));
  while (selected.length < 4 && candidates.length) {
    const score = (c) =>
      [...c.pairs].filter((pair) => !covered.has(pair)).length;
    candidates.sort(
      (a, b) =>
        score(b) - score(a) || b.trace.steps.length - a.trace.steps.length,
    );
    const { trace, pairs } = candidates.shift();
    selected.push(trace);
    for (const pair of pairs) covered.add(pair);
  }
  for (const tr of selected)
    writeFileSync(
      resolve(out, model + "-" + tr.name + ".json"),
      JSON.stringify(tr) + "\n",
    );
  console.log(
    model,
    "unsupported boundaries",
    unsupported,
    "PG sample",
    selected.map((t) => t.name),
  );
}

function main(mode) {
  assert(["run", "check", "update"].includes(mode));
  mkdirSync("tmp/harness-traces", { recursive: true });
  const root = mkdtempSync(resolve("tmp/harness-traces", mode + "-"));
  console.log(root);
  const corpus = "internal/db/testdata/harness";
  const files = [];
  for (const model of Object.keys(mode === "run" ? actions : schedules)) {
    const cwd = resolve(root, model);
    mkdirSync(cwd);
    const source = readFileSync("specs/cloud-harness/" + model + ".qnt");
    writeFileSync(cwd + "/" + model + ".qnt", source);
    const sha256 = createHash("sha256").update(source).digest("hex");
    const quint = (...args) =>
      execFileSync(
        "npm",
        [
          "exec",
          "--prefer-offline",
          "--yes",
          "--package=@informalsystems/quint@" + version,
          "--",
          "quint",
          ...args,
          "--backend=typescript",
          "--verbosity=0",
        ],
        { cwd, stdio: "inherit" },
      );
    const edges = new Map();
    const traces = new Map();
    const samples = [];
    if (mode === "run") {
      quint(
        "run",
        model + ".qnt",
        "--mbt",
        "--seed=42",
        "--max-samples=64",
        "--n-traces=64",
        "--max-steps=24",
        "--out-itf={seq}.itf.json",
      );
      for (let i = 0; i < 64; i++) traces.set(String(i), null);
    } else {
      const lines = [
        "module " + model + "Replay {",
        "import " + model + '.* from "./' + model + '"',
      ];
      for (const [name, sequence] of Object.entries(schedules[model])) {
        const commands = ["init", ...sequence.split(" ")];
        traces.set(name + "Test", commands);
        const calls = commands.map((token) => {
          const [op, ...args] = token.split(":");
          const arg = args[0];
          if (model === "transcriptSegments") {
            if (op === "discardTurn") return "discardTurn(true)";
            if (op === "pruneBound") return "pruneBound(true,true,true)";
            if (op === "pruneVerify") return "pruneVerify(true,true,true,true)";
            if (op === "pruneCommit") return "pruneCommit(true,true,true)";
            if (op === "exportSnapshot") return "exportSnapshot(true)";
            if (op === "gc") return "gc(" + arg + ",true)";
            if (args.length > 0) return op + "(" + args.join(",") + ")";
            return op;
          }
          if (
            model === "harness" &&
            ["crash", "busy", "lostLease"].includes(op)
          )
            return op + "(" + arg + ",false)";
          if (model === "toolExecution" && op === "ack") return "ack(true)";
          if (model === "toolExecution" && op === "recover")
            return "recover(false)";
          if (model === "stickyDispatch" && op === "lateWith")
            return "lateWith(true)";
          if (!arg) return op;
          const param = model === "toolWake" ? JSON.stringify(arg) : arg;
          return (
            op +
            "(" +
            param +
            (["created", "record", "mark", "markWith"].includes(op)
              ? ",true"
              : op === "pubAck"
                ? ",false"
                : "") +
            ")"
          );
        });
        lines.push(
          "run " +
            name +
            "Test = " +
            calls.reduce((prev, call) => prev + ".then(" + call + ")") +
            ".expect(safe and done)",
        );
      }
      writeFileSync(
        cwd + "/" + model + "Replay.qnt",
        lines.join("\n") + "\n}\n",
      );
      quint("test", model + "Replay.qnt", "--out-itf={test}.itf.json");
    }
    for (const [name, commands] of traces) {
      const raw = JSON.parse(readFileSync(cwd + "/" + name + ".itf.json"));
      const steps = compileTrace(model, raw, commands, edges);
      const trace = {
        schema: 1,
        quint: version,
        model,
        sha256,
        seed: commands ? "fixed" : "42",
        name,
        steps,
      };
      if (Object.hasOwn(schedules, model)) samples.push(trace);
      const data = JSON.stringify(trace) + "\n";
      const file = model + "-" + name + ".json";
      writeFileSync(cwd + "/" + file, data);
      if (commands) {
        files.push(file);
        if (mode === "update") writeFileSync(corpus + "/" + file, data);
        else
          assert(
            readFileSync(corpus + "/" + file, "utf8") === data,
            "stale trace " + file,
          );
      }
    }
    const measure = {
      shardOutbox: shardOutboxCoverage,
      compactionQueue: compactionQueueCoverage,
      budgetHarness: budgetHarnessCoverage,
      requestCrash: (traces) => ({
        done: traces.filter(({ steps }) => {
          const s = steps.at(-1).expect;
          return (s.acked || s.phase === "abandoned") && s.due === 0 && s.tokens === s.observed;
        }).length,
        ...Object.fromEntries(actions.requestCrash.split(" ").map((op) => [
          op,
          traces.filter(({ steps }) => steps.some((step) => step.op === op)).length,
        ])),
      }),
      softBudget: softBudgetCoverage,
      subagentWake: subagentWakeCoverage,
      approvalExecution: approvalExecutionCoverage,
      queueCancel: queueCancelCoverage,
      harness: mainCoverage,
      outbox: outboxCoverage,
      toolExecution: executionCoverage,
      transcriptSegments: transcriptSegmentsCoverage,
    }[model];
    if (measure) {
      const coverage = measure(samples);
      console.log(model, "trace coverage", coverage);
      writeFileSync(
        resolve(cwd, "coverage.json"),
        JSON.stringify(coverage, null, 2) + "\n",
      );
      if (mode !== "run") {
        for (const [window, count] of Object.entries(coverage))
          assert(count > 0, "missing fixed window " + window);
        assert.equal(coverage.done, samples.length);
        if (model === "queueCancel") {
          const states = new Set(
            samples.flatMap(({ steps }) =>
              steps.map(({ expect }) => JSON.stringify(expect)),
            ),
          );
          assert.equal(states.size, 34, "queueCancel state coverage");
          assert.equal(
            edges.size,
            61,
            "queueCancel edge coverage including init",
          );
        }
      }
    }
    if (mode === "run" && samples.length) selectSamples(root, model, samples);
    console.log(
      model,
      traces.size,
      "traces",
      edges.size,
      "distinct transitions",
    );
  }
  if (mode === "run")
    console.log(
      "HARNESS_TRACE_DIR=" + resolve(root, "pg") + " just model-traces-pg",
    );
  else assert.deepEqual(readdirSync(corpus).sort(), files.sort());
}
if (import.meta.url === pathToFileURL(process.argv[1]).href)
  main(process.argv[2]);
