import assert from "node:assert/strict";
import { test } from "node:test";
import {
  classify,
  injections,
  difference,
  minimize,
  transitions,
  windows,
} from "./harness-search.mjs";

function trace(...ops) {
  return {
    steps: ["init", ...ops].map((op, i) => ({
      op,
      args: [],
      expect: { phase: ops.slice(0, i).join("/") },
    })),
  };
}

test("reject missing reverse order and ambiguous successors", () => {
  const forward = trace("scan", "publish", "interrupt");
  const conflict = structuredClone(forward);
  conflict.steps.at(-1).expect.phase = "other";
  assert.throws(() => transitions([forward, conflict]), /ambiguous/);
  assert.throws(
    () =>
      windows([forward], [["publish", "interrupt"]], transitions([forward])),
    /missing race/,
  );
});

test("reject skipped, missing and unrelated failures", () => {
  const run = (stdout, status = 1) =>
    classify({ stdout, stderr: "", status }, "TestSearch");
  assert.throws(() => run("--- SKIP: TestSearch (1s)", 0));
  assert.throws(() => run("PASS", 0));
  assert.throws(() => run("--- FAIL: TestSearch (1s)\nconnection lost"));
  assert.throws(() => run("--- FAIL: TestSearch (1s)\npanic: crash"));
  assert.equal(run("--- PASS: TestSearch (1s)", 0), null);
  const failure = run(
    'budget.go:1: budgetHarness/search seed=42 step=5 park[]: want {"attempts":0}, got {"attempts":1}\n--- FAIL: TestSearch (1s)',
  );
  assert.equal(failure.index, 5);
  assert.equal(
    failure.signature,
    difference("park", { attempts: 0 }, { attempts: 1 }),
  );
});

test("deduplicate legal windows and recompute the projected successor", () => {
  const traces = [
    trace("scan", "publish", "interrupt"),
    trace("scan", "interrupt", "publish"),
    trace("scan", "publish", "interrupt", "deliver"),
  ];
  const walk = transitions(traces);
  assert.equal(walk(["publish"]), null);
  assert.deepEqual(windows(traces, [["publish", "interrupt"]], walk), [
    { prefix: ["scan"], pair: ["publish", "interrupt"] },
  ]);
  assert.equal(
    walk(["scan", "interrupt", "publish"]).at(-1).expect.phase,
    "scan/interrupt/publish",
  );
});

test("minimize only the original mismatch despite a shorter unrelated failure", () => {
  const signature = difference(
    "park",
    { attempts: 0, late: true },
    { attempts: 1, late: true },
  );
  const walk = transitions([
    trace("reach", "start", "raiseLimit", "lateCap", "park"),
    trace("reach", "start", "raiseLimit", "park"),
    trace("reach", "park"),
  ]);
  const result = minimize(
    ["reach", "start", "raiseLimit", "lateCap"],
    signature,
    (ops) => {
      if (!walk([...ops, "park"])) return null;
      return difference(
        "park",
        { attempts: 0, late: false },
        { attempts: ops.includes("raiseLimit") ? 1 : 2, late: false },
      );
    },
  );
  assert.deepEqual(result, ["reach", "start", "raiseLimit"]);
  assert.deepEqual(
    minimize(["scan"], signature, () => null),
    ["scan"],
  );
  assert.deepEqual(
    minimize(["scan"], signature, () => signature),
    [],
  );
});

test("fault placement keeps only enabled transitions", () => {
  const walk = transitions([
    trace("publish", "interrupt", "redeliver"),
    trace("publish", "interrupt"),
  ]);
  assert.deepEqual(
    [...injections(["publish", "interrupt"], ["redeliver"], walk)],
    [["publish", "interrupt", "redeliver"]],
  );
});
