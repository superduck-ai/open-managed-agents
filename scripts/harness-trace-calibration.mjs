import { overlayFor, refundMutation } from "./harness-overlay.mjs";
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { mkdirSync, mkdtempSync, writeFileSync } from "node:fs";
import { resolve } from "node:path";

assert(process.env.TEST_MIGRATION_DATABASE_URL, "isolated PostgreSQL required");
mkdirSync("tmp/harness-traces", { recursive: true });
const dir = mkdtempSync(resolve("tmp/harness-traces/.calibrate-"));
console.log(dir);

function check(
  file,
  before,
  after,
  match,
  diagnostics,
  variant = file,
  target = "./internal/db",
) {
  const overlay = overlayFor(dir, variant, file, before, after);
  const result = spawnSync(
    "go",
    [
      "test",
      "-overlay=" + overlay,
      "-tags=integration",
      "-count=1",
      target,
      "-run",
      match,
      "-v",
    ],
    { encoding: "utf8", env: { ...process.env, PWD: process.cwd() } },
  );
  const output = result.stdout + result.stderr;
  writeFileSync(resolve(dir, variant + ".log"), output);
  assert.equal(result.status, 1, "expected regression: " + file);
  assert(
    !output.includes("--- SKIP") &&
      !output.includes("panic:") &&
      !output.includes("build failed"),
    file,
  );
  for (const expected of diagnostics) {
    assert(output.includes(expected), "missing divergence: " + expected);
    console.log("detected", expected);
  }
}

check(
  "harness_sandbox_provisions",
  "recovery.Provision = row.provision()\n\t\t\tif row.SandboxUUID == nil {",
  "recovery.Provision = row.provision()\n\t\t\tif row.SandboxUUID == nil || outcome == HarnessSandboxProvisionOutcomeFailed {",
  "^TestHarnessTraceSandbox$/recoveryGap",
  [
    "sandbox/recoveryGapTest seed=fixed step=8 recover[]: want",
    '"2":"creating"',
  ],
);
check(
  "harness_tool_events",
  'if tool.Result != nil {\n\t\tif row.State == "pending" && row.WakePending',
  'if tool.Result != nil || (row.State == "pending" && row.WakePending) {\n\t\tif row.State == "pending" && row.WakePending',
  "^TestHarnessTraceToolWake$/(lockRecheck|pendingWake)",
  [
    "toolWake/lockRecheckTest seed=fixed step=4 settle[C]: expected settled for C, got needs_wake",
    "toolWake/pendingWakeTest seed=fixed step=3 inspect[C]: expected ready for C, got needs_wake",
  ],
);
const staleWake = [
  "harness_wakes",
  "return NewCloudHarnessMapper(d.mapperDB).MarkInputPublished(ctx, input.Turn.normalized(), input.InputUUID)",
  `ready, err := d.ListReadyHarnessInputs(ctx, 16)
 if err != nil { return err }
 for _, wake := range ready {
  if wake.Turn == input.Turn { input.InputUUID = wake.InputUUID }
 }
 return NewCloudHarnessMapper(d.mapperDB).MarkInputPublished(ctx, input.Turn.normalized(), input.InputUUID)`,
];
check(
  ...staleWake,
  "^TestHarnessTraceOutbox$/staleMark",
  ["outbox/staleMarkTest seed=fixed step=7 mark[1]: want", '"pending":false'],
);
check(
  ...staleWake,
  "^TestHarnessTraceStickyDispatch$/stickyDispatch-lateReceiptTest",
  ['stickyDispatch/lateReceiptTest seed=fixed step=5 markWith[1]: want', '"wake":false'],
  "sticky-stale-receipt",
);
check(
  "sandbox_tool_calls",
  '\tcase "succeeded", "failed", "interrupted":\n\tdefault:\n\t\treturn ErrToolCallConflict\n\t}\n\tif row.State == "lost" {',
  '\tdefault:\n\t\tif row.State == "lost" {row.LateResult = report.Result; return nil}\n\t}\n\tif row.State == "lost" {',
  "^TestHarnessTraceToolExecution$/lateOAuth",
  [
    "toolExecution/lateOAuthTest seed=fixed step=9 resumeOAuth[]: lost call accepted OAuth resume: <nil>",
  ],
  "lost-audit",
);
check(
  "sandbox_tool_calls",
  'code := "executor_lost"\n\t\t\trow.State, row.FinishedAt, row.ErrorCode = "lost", &now, &code',
  "requeueSandboxToolCall(row)",
  "^TestHarnessTraceToolExecution$/lostResponse",
  [
    "toolExecution/lostResponseTest seed=fixed step=7 recover[]: want",
    '"call":"pending"',
  ],
  "blind-retry",
);

check(
  "sandbox_tool_calls",
  "if len(row.LateResult) != 0 {",
  'if len(row.LateResult) != 0 && report.Event != "failed" {',
  "^TestHarnessTraceToolExecution$/conflictingResult",
  [
    "toolExecution/conflictingResultTest seed=fixed step=11 conflictAudit[]: conflicting late result accepted: <nil>",
  ],
  "overwrite-audit",
);
check(
  "cloud_harness_turns",
  "Rejected: phase == HarnessModelRejected",
  "Rejected: false",
  "^TestHarnessTraceMain$/harness-rejectedTest",
  [
    "harness/rejectedTest seed=fixed step=2 rejectTurn[1]: worker epoch mismatch",
  ],
  "reject-before-start",
);
check(
  "cloud_harness_turns",
  "LLMRetry:          row.llmRetry(task)",
  "LLMRetry:          nil",
  "^TestHarnessTraceMain$/harness-delayedRetryTest",
  ["harness/delayedRetryTest seed=fixed step=6 claim[2]: want", '"hydrated":0'],
  "lost-retry-state",
);
check(
  "cloud_harness_turns",
  "if err != nil || !hasNext {",
  "if err != nil || !hasNext || stopReason == HarnessInterrupted {",
  "^TestHarnessTraceQueueCancel$/queueCancel-cancelWinsTest",
  [
    "queueCancel/cancelWinsTest seed=fixed step=4 interrupt[]: want",
    '"status":"idle"',
  ],
  "missing-next-running",
);
check(
  "harness_interrupt",
  "stopHarnessSandboxBatch(ctx, NewSandboxToolCallMapper(executor), ref, batch)",
  "stopHarnessSandboxBatch(ctx, NewSandboxToolCallMapper(executor), ref, nil)",
  "^TestHarnessTraceApprovalExecution$/approvalExecution-pendingSiblingTest",
  [
    "approvalExecution/pendingSiblingTest seed=fixed step=4 interrupt[]: want",
    '"call":"pending"',
  ],
  "missed-sandbox-sibling",
);
check(
  "harness_subagents",
  "finishHarnessModelTx(ctx, mapper, lease, phase, childState)",
  "finishHarnessModelTx(ctx, mapper, lease, HarnessModelEnd, childState)",
  "^TestHarnessTraceSubagentWake$/subagentWake-rejectLastTest",
  [
    "subagentWake/rejectLastTest seed=fixed step=3 reject[]: worker epoch mismatch",
  ],
  "child-rejection",
);
check(
  "harness_subagents",
  "if wakeParent && parentFound {",
  "if wakeParent && parentFound && parentRow.State != HarnessWaitingSubagent {",
  "^TestHarnessTraceSubagentWake$/subagentWake-childWakeTest",
  [
    "subagentWake/childWakeTest seed=fixed step=3 report[]: want",
    '"phase":"waitingChild"',
  ],
  "missed-parent-wake",
);
check(
  ...refundMutation,
  "^TestHarnessTraceBudgetHarness$/budgetHarness-raiseFirstTest",
  [
    "budgetHarness/raiseFirstTest seed=fixed step=4 park[]: want",
    '"attempts":1',
  ],
  "lost-budget-refund",
);
check(
  "harness_compaction",
  "SaveSummary(ctx, key, completion.CompactionSummary, state.MessageCount)",
  "SaveSummary(ctx, key, completion.CompactionSummary, state.MessageCount + 1)",
  "^TestHarnessTraceCompactionQueue$/compactionQueue-afterToolsTest",
  [
    "compactionQueue/afterToolsTest seed=fixed step=3 save[]: want",
    '"cutoff":4',
  ],
  "compaction-covers-next-input",
);
check(
  "harness_shard_outbox_postgres_test",
  "return key == r.newKey",
  "return true",
  "^TestHarnessTraceShardOutbox$/shardOutbox-oldOwnerTest",
  [
    "shardOutbox/oldOwnerTest seed=fixed step=4 refresh[]: want",
    '"synced":false',
  ],
  "shard-overlap-after-refresh",
);
check(
  "cloud_harness_turns",
  "if err := lockHarnessModelLease(ctx, mapper, lease); err != nil {\n\t\t\treturn err\n\t\t}\n\t\tparked = locked.BudgetReachedAt != nil",
  "parked = locked.BudgetReachedAt != nil",
  "^TestHarnessTraceSoftBudget$/softBudget-lostAtParkTest",
  ["softBudget/lostAtParkTest seed=fixed step=5 loseAtPark[]: expired worker ack=1"],
  "soft-budget-expired-park",
  "./internal/harnessworker",
);
check(
  "../harnessworker/worker",
  "return !r.controlled && !errors.Is(err, db.ErrWorkerEpochMismatch)",
  "return !r.controlled",
  "^TestHarnessTraceSoftBudget$/softBudget-lostAtParkTest",
  ["softBudget/lostAtParkTest seed=fixed step=5 loseAtPark[]: observation: lost: db phase=pending"],
  "soft-budget-stale-release",
  "./internal/harnessworker",
);

check(
  "../messages/model_request",
  "o.buffer = o.buffer[:0]\n\t\t\t\tif o.observationEnded() {\n\t\t\t\t\treturn len(data), nil\n\t\t\t\t}",
  "o.buffer = o.buffer[:0]",
  "^TestHarnessTraceRequestCrash$/requestCrash-trailingTest",
  ["requestCrash/trailingTest seed=fixed step=2 trailing[]: want", '"observed":0'],
  "request-crash-trailing-usage",
  "./internal/harnessworker",
);
check(
  "harness_token_recovery",
  "if err != nil || len(rows) == 0 {",
  "if err != nil || len(rows) >= 0 {",
  "^TestHarnessTraceRequestCrash$/requestCrash-lostSweepTest",
  ["requestCrash/lostSweepTest seed=fixed step=4 sweep[]: want", '"due":1'],
  "token-recovery-omitted",
  "./internal/harnessworker",
);
check(
  "cloud_harness_turns",
  "if lease.LedgerAttemptUUID != \"\" {",
  "if false {",
  "^TestHarnessTraceRequestCrash$/requestCrash-afterCommitTest",
  ["requestCrash/afterCommitTest seed=fixed step=3 commit[]: want", '"due":1'],
  "token-recovery-unbound",
  "./internal/harnessworker",
);
