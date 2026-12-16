import { overlayFor, refundMutation } from "./harness-overlay.mjs";
import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { execFileSync, spawnSync } from "node:child_process";
import {
  mkdirSync,
  mkdtempSync,
  readFileSync,
  readdirSync,
  rmSync,
  writeFileSync,
} from "node:fs";
import { resolve } from "node:path";
import { pathToFileURL } from "node:url";
import { isDeepStrictEqual } from "node:util";
import { compileTrace } from "./harness-traces.mjs";

const races = {
  metering: [
    ["retry", "raiseLimit"],
    ["duplicate", "finish"],
  ],
  renewal: [
    ["stale", "takeover"],
    ["late", "finish"],
  ],
  commitUnknown: [
    ["resolveClaim", "claim"],
    ["resolveClaim", "start"],
  ],
  budgetHarness: [
    ["start", "reach"],
    ["start", "raiseLimit"],
    ["park", "raiseLimit"],
  ],
  queueCancel: [
    ["publish", "interrupt"],
    ["commit", "interrupt"],
  ],
};
const faults = {
  metering: ["rollback"],
  renewal: ["stale"],
  commitUnknown: ["repeat"],
  budgetHarness: ["lateCap", "redeliver"],
  queueCancel: ["redeliver"],
};
const version = "0.35.0";
const key = (state) => JSON.stringify(state, Object.keys(state).sort());
const json = (path, value) => writeFileSync(path, JSON.stringify(value) + "\n");
const read = (path) => JSON.parse(readFileSync(path));

export function transitions(traces) {
  const graph = new Map();
  const initial = traces[0].steps[0];
  for (const trace of traces) {
    assert.deepEqual(trace.steps[0], initial);
    for (let i = 1; i < trace.steps.length; i++) {
      const from = key(trace.steps[i - 1].expect);
      const step = trace.steps[i];
      assert.deepEqual(step.args, []);
      if (!graph.has(from)) graph.set(from, new Map());
      const row = graph.get(from);
      if (row.has(step.op))
        assert.deepEqual(row.get(step.op), step, "ambiguous edge");
      row.set(step.op, step);
    }
  }
  return (ops) => {
    const steps = [initial];
    for (const op of ops) {
      const step = graph.get(key(steps.at(-1).expect))?.get(op);
      if (!step) return null;
      steps.push(step);
    }
    return steps;
  };
}

export function windows(traces, pairs, walk) {
  const cases = new Map();
  for (const { steps } of traces) {
    const prefix = [];
    for (const step of steps) {
      if (step.op !== "init") prefix.push(step.op);
      for (const pair of pairs) {
        const forward = walk([...prefix, ...pair]);
        const reverse = walk([...prefix, ...pair.toReversed()]);
        if (!forward || !reverse) continue;
        const id = JSON.stringify([key(step.expect), pair]);
        if (!cases.has(id)) cases.set(id, { prefix: [...prefix], pair });
      }
    }
  }
  for (const pair of pairs)
    assert(
      [...cases.values()].some((c) => isDeepStrictEqual(c.pair, pair)),
      "missing race " + pair,
    );
  return [...cases.values()];
}

export function* injections(ops, events, walk) {
  for (const event of events) {
    for (let i = 0; i <= ops.length; i++) {
      const candidate = ops.toSpliced(i, 0, event);
      if (walk(candidate)) yield candidate;
    }
  }
}

export function difference(op, want, got) {
  const changes = [...new Set([...Object.keys(want), ...Object.keys(got)])]
    .sort()
    .filter((k) => !isDeepStrictEqual(want[k], got[k]))
    .map((k) => [k, want[k], got[k]]);
  return changes.length ? JSON.stringify([op, changes]) : null;
}

function* subsequences(ops, n, start = 0) {
  if (!n) {
    yield [];
    return;
  }
  for (let i = start; i <= ops.length - n; i++) {
    for (const rest of subsequences(ops, n - 1, i + 1)) yield [ops[i], ...rest];
  }
}

export function minimize(prefix, signature, probe) {
  for (let n = 0; n < prefix.length; n++) {
    const seen = new Set();
    for (const candidate of subsequences(prefix, n)) {
      const id = JSON.stringify(candidate);
      if (seen.has(id)) continue;
      seen.add(id);
      if (probe(candidate) === signature) return candidate;
    }
  }
  return prefix;
}

function corpus(root, model) {
  const cwd = resolve(root, model);
  mkdirSync(cwd);
  const source = readFileSync("specs/cloud-harness/" + model + ".qnt");
  writeFileSync(resolve(cwd, model + ".qnt"), source);
  const sha256 = createHash("sha256").update(source).digest("hex");
  const dir = "internal/db/testdata/harness";
  const traces = readdirSync(dir)
    .filter((f) => f.startsWith(model + "-"))
    .sort()
    .map((f) => read(resolve(dir, f)));
  for (const tr of traces)
    assert(
      tr.model === model &&
        tr.sha256 === sha256 &&
        tr.quint === version &&
        tr.schema === 1,
      "stale fixed trace " + tr.name,
    );
  execFileSync(
    "npm",
    [
      "exec",
      "--prefer-offline",
      "--yes",
      "--package=@informalsystems/quint@" + version,
      "--",
      "quint",
      "run",
      model + ".qnt",
      "--backend=typescript",
      "--verbosity=0",
      "--mbt",
      "--seed=42",
      "--max-samples=64",
      "--n-traces=64",
      "--max-steps=24",
      "--out-itf={seq}.itf.json",
    ],
    { cwd, stdio: "inherit" },
  );
  const edges = new Map();
  for (let i = 0; i < 64; i++) {
    const steps = compileTrace(
      model,
      read(resolve(cwd, i + ".itf.json")),
      null,
      edges,
    );
    traces.push({
      schema: 1,
      model,
      sha256,
      quint: version,
      seed: "42",
      name: String(i),
      steps,
    });
  }
  return traces;
}

export function classify(result, match) {
  const output = result.stdout + result.stderr;
  assert(
    !result.error &&
      !result.signal &&
      !/--- SKIP|panic:|\[build failed\]/.test(output),
    output,
  );
  if (result.status === 0) {
    assert(output.includes("--- PASS: " + match + " ("), output);
    return null;
  }
  assert(
    result.status === 1 && output.includes("--- FAIL: " + match + " ("),
    output,
  );
  const hits = [
    ...output.matchAll(
      / (\w+)\/search seed=42 step=(\d+) (\w+)\[\]: want (\{.*\}), got (\{.*\})$/gm,
    ),
  ];
  assert.equal(hits.length, 1, output);
  const [, model, index, op, want, got] = hits[0];
  return {
    model,
    index: Number(index),
    signature: difference(op, JSON.parse(want), JSON.parse(got)),
  };
}

function runSearch(root, model, binary, calibrate, saved) {
  const traces = corpus(root, model);
  const walk = transitions(traces);
  const plans = windows(traces, races[model], walk);
  const trace = (steps) => ({
    ...traces[0],
    seed: "42",
    name: "search",
    steps,
  });
  const dir = resolve(root, "cases");
  mkdirSync(resolve(dir, model), { recursive: true });
  const file = resolve(dir, model, model + "-search.json");
  let count = 0;
  function run(test, match, plan) {
    const name = resolve(root, model, String(++count));
    json(name + ".json", plan);
    const result = spawnSync(
      binary,
      ["-test.v", "-test.count=1", "-test.timeout=60s", "-test.run=" + test],
      {
        cwd: resolve("internal/db"),
        encoding: "utf8",
        timeout: 70000,
        env: {
          ...process.env,
          HARNESS_TRACE_DIR: dir,
          HARNESS_SCHEDULE: name + ".json",
        },
      },
    );
    writeFileSync(name + ".log", result.stdout + result.stderr);
    const failure = classify(result, match);
    if (failure) assert.equal(failure.model, model);
    return { failure, output: result.stdout };
  }
  function serial(ops) {
    const steps = walk(ops);
    if (!steps || !ops.length) return null;
    const tr = trace(steps);
    json(file, tr);
    const test = "TestHarnessTrace" + model[0].toUpperCase() + model.slice(1);
    const sub = model + "-search.json";
    const { failure } = run(
      "^" + test + "$/^" + model + "-search[.]json$",
      test + "/" + sub,
      tr,
    );
    return failure;
  }
  function concurrent(prefix, pair) {
    const a = walk([...prefix, ...pair]);
    const b = walk([...prefix, ...pair.toReversed()]);
    if (!a || !b) return null;
    const plan = { model, prefix: trace(a.slice(0, -2)), pair };
    const { failure, output } = run(
      "^TestHarnessSchedulePostgres$",
      "TestHarnessSchedulePostgres",
      plan,
    );
    if (failure) return failure;
    const hit = output.match(/schedule reversed=(true|false) got=(\{.*\})/);
    assert(hit, output);
    const reversed = hit[1] === "true";
    const order = reversed ? pair.toReversed() : pair;
    const signature = difference(
      order.join("->"),
      (reversed ? b : a).at(-1).expect,
      JSON.parse(hit[2]),
    );
    return signature ? { signature, pair } : null;
  }
  function reduce(ops, failure) {
    const { signature, pair } = failure;
    const prefix = pair ? ops : ops.slice(0, failure.index - 1);
    const tail = pair ?? [ops[failure.index - 1]];
    const probe = (p) =>
      (pair ? concurrent(p, pair) : serial([...p, ...tail]))?.signature;
    const reduced = minimize(prefix, signature, probe);
    const result = pair
      ? { model, prefix: trace(walk(reduced)), pair }
      : trace(walk([...reduced, ...tail]));

    json(resolve(root, "failure.json"), {
      model,
      ops,
      signature,
      tail,
      reduced,
    });
    assert.equal(probe(reduced), signature, "unstable failure");
    json(resolve(root, "minimum.json"), result);
    console.log(
      "reproduced",
      signature,
      "original",
      ops.length + (pair?.length ?? 0),
      "reduced",
      [...reduced, ...tail].join(" "),
    );
    if (!calibrate) throw Error("protocol divergence in " + model);
    assert.equal(
      signature,
      difference("park", { attempts: 0 }, { attempts: 1 }),
    );
    assert.deepEqual(
      [...reduced, ...tail],
      ["reach", "start", "raiseLimit", "park"],
    );
    return true;
  }
  if (saved) {
    const ops = (saved.prefix ?? saved).steps.slice(1).map((s) => s.op);
    const steps = walk(ops);
    assert.deepEqual(
      saved.prefix ?? saved,
      trace(steps),
      "stale or invalid replay",
    );
    if (saved.pair) {
      assert(races[model].some((p) => isDeepStrictEqual(p, saved.pair)));
      assert(
        walk([...ops, ...saved.pair]) &&
          walk([...ops, ...saved.pair.toReversed()]),
      );
    } else assert(ops.length);
    const failure = saved.pair ? concurrent(ops, saved.pair) : serial(ops);
    if (failure) reduce(ops, failure);
    console.log(model, "replay passed");
    return;
  }
  if (calibrate) {
    const long = traces
      .filter((t) => t.steps.some((s) => s.op === "park" && !s.expect.capped))
      .sort((a, b) => b.steps.length - a.steps.length)[0];
    const ops = long.steps.slice(1).map((s) => s.op);
    const failure = serial(ops);
    assert(failure, "mutation escaped detection");
    assert(
      failure.index > 4 && ops.length > failure.index,
      "calibration needs a removable prefix action and suffix",
    );
    return reduce(ops, failure);
  }
  const seen = new Set();
  let injected = 0;
  for (const { prefix, pair } of plans) {
    for (const order of [pair, pair.toReversed()]) {
      const base = [...prefix, ...order];
      for (const ops of [base, ...injections(base, faults[model], walk)]) {
        if (seen.has(ops.join(" "))) continue;
        seen.add(ops.join(" "));
        if (ops.length > base.length) injected++;
        const failure = serial(ops);
        if (failure) reduce(ops, failure);
      }
    }
    const failure = concurrent(prefix, pair);
    if (failure) reduce(prefix, failure);
  }
  assert(injected > 0, "no reachable fault window");
  console.log(
    model,
    seen.size - injected,
    "serial orders",
    injected,
    "injections",
    plans.length,
    "concurrent schedules",
  );
}

function main(mode) {
  assert(["search", "calibrate", "replay"].includes(mode));
  const saved = mode === "replay" ? read(process.argv[3]) : null;
  if (mode === "replay") assert(saved && Object.hasOwn(races, saved.model));
  assert(
    process.env.TEST_MIGRATION_DATABASE_URL,
    "isolated PostgreSQL required",
  );
  mkdirSync("tmp/harness-traces", { recursive: true });
  const root = mkdtempSync(resolve("tmp/harness-traces/.search-"));
  console.log(root);
  const binary = resolve(root, "db.test");
  const flags = [];
  if (mode === "calibrate") {
    const overlay = overlayFor(root, "lost-refund", ...refundMutation);
    flags.push("-overlay=" + overlay);
  }
  try {
    execFileSync(
      "go",
      [
        "test",
        "-c",
        "-tags=integration",
        ...flags,
        "-o",
        binary,
        "./internal/db",
      ],
      { stdio: "inherit", env: { ...process.env, PWD: process.cwd() } },
    );
    for (const model of saved
      ? [saved.model]
      : mode === "calibrate"
        ? ["budgetHarness"]
        : Object.keys(races))
      runSearch(root, model, binary, mode === "calibrate", saved);
  } finally {
    rmSync(binary, { force: true });
  }
}
if (import.meta.url === pathToFileURL(process.argv[1]).href)
  main(process.argv[2]);
