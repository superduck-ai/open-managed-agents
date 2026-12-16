import { test } from "node:test";
import assert from "node:assert/strict";
import {
  compileTrace,
  executionCoverage,
  mainCoverage,
  normalize,
} from "./harness-traces.mjs";

function example(op = "created") {
  return {
    "#meta": { format: "ITF", source: "sandbox.qnt", status: "ok" },
    states: [
      {
        "#meta": { index: 0 },
        "mbt::actionTaken": "init",
        s: { phase: "queued" },
      },
      {
        "#meta": { index: 1 },
        "mbt::actionTaken": op,
        "mbt::nondetPicks": { a: { tag: "Some", value: { "#bigint": "2" } } },
        s: { phase: "running" },
      },
    ],
  };
}

test("reject malformed or ambiguous edges", () => {
  const itf = example();
  const edges = new Map();
  compileTrace("sandbox", itf, null, edges);
  itf.states[1].s.phase = "failed";
  assert.throws(() => compileTrace("sandbox", itf, null, edges), /ambiguous/);
  itf.states[1]["mbt::nondetPicks"].a = { tag: "None", value: { "#tup": [] } };
  assert.throws(() => compileTrace("sandbox", itf), /missing pick/);
  assert.throws(
    () => compileTrace("sandbox", example("unknown")),
    /unknown action/,
  );
  assert.throws(() => compileTrace("sandbox", example("idleStep")));
  assert.throws(() => compileTrace("other", itf), /unknown model/);
  assert.throws(() => normalize({ "#bigint": "9007199254740993" }));
  assert.throws(() =>
    normalize({
      "#map": [
        ["a", true],
        ["a", false],
      ],
    }),
  );
});

test("normalize constructors and limit arguments to declared picks", () => {
  assert.deepEqual(
    normalize({ "#map": [["a", { "#tup": [{ "#set": ["C", "A"] }, true] }]] }),
    { a: [["A", "C"], true] },
  );
  assert.deepEqual(compileTrace("sandbox", example())[1].args, ["2"]);
  assert.deepEqual(compileTrace("sandbox", example("bindRow"))[1].args, []);
  const same = example("crash");
  same.states[1].s = same.states[0].s;
  assert.equal(compileTrace("sandbox", same).length, 2);
  same.states[1]["mbt::actionTaken"] = "idleStep";
  assert.equal(compileTrace("sandbox", same).length, 1);
});

test("resolve tool events exclusively from the preceding state", () => {
  for (const [inspected, stored, op] of [
    [[], [], "inspect"],
    [["C"], [], "settle"],
    [["C"], ["C"], "confirm"],
    [[], ["C"], "replay"],
  ]) {
    const itf = example();
    itf["#meta"] = {
      format: "ITF",
      source: "toolWakeReplay.qnt",
      status: "passed",
    };
    itf.states[0].s = {
      inspected: { "#set": inspected },
      stored: { "#set": stored },
    };
    const commands = ["init", "event:C"];
    assert.equal(compileTrace("toolWake", itf, commands)[1].op, op);
    assert.throws(() => compileTrace("toolWake", itf, ["init"]));
    assert.throws(() => compileTrace("toolWake", itf, ["init", "event"]));
  }
});

test("classify execution failures from the worker state before a crash", () => {
  const traces = [
    { call: "running", inFlight: true },
    { call: "running", reply: true },
    { call: "cancel_requested", inFlight: true },
  ].map((expect) => ({
    steps: [
      { op: "init", expect },
      { op: "crash", expect: { call: "running" } },
    ],
  }));
  const counts = executionCoverage(traces);
  assert.equal(counts.responseLost, 1);
  assert.equal(counts.beforePersist, 1);
  assert.equal(counts.cancelLost, 1);
  assert.equal(counts.done, 0);
});

test("distinguish stale response from rejection by worker ticket", () => {
  const pending = {
    received: [1],
    calls: 1,
    replies: 0,
    msg: "flight",
    outcome: "pending",
  };
  const result = mainCoverage([
    {
      steps: [
        { op: "init", expect: { received: [] } },
        { op: "response", args: ["1"], expect: pending },
        { op: "lostLease", args: ["2"], expect: pending },
      ],
    },
  ]);
  assert.equal(result.staleReject, 1);
  assert.equal(result.staleCommit, 0);
  assert.equal(result.done, 0);
});
