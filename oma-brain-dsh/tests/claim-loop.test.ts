import { expect, spyOn, test } from "bun:test";
import { HttpError, OmaApi } from "../src/api.ts";
import { SessionCapacity, type CapacityMember } from "../src/capacity.ts";
import { CapacityExhaustedError, PermanentAdmissionError, claimTasks, type ClaimClient, type ClaimedTask, type ReleaseReason } from "../src/claim.ts";
import { ConfigurationError } from "../src/config.ts";
import { registerWorkerTask } from "../src/worker-registration.ts";
import { eventually } from "./backend.ts";

class FakeClaims implements ClaimClient {
  readonly queue: unknown[] = [];
  readonly calls: number[] = [];
  readonly releases: { task: ClaimedTask; reason: ReleaseReason }[] = [];
  failures: Error[] = [];

  async claim(blockMs: number, signal: AbortSignal): Promise<unknown | undefined> {
    this.calls.push(blockMs);
    const failure = this.failures.shift();
    if (failure) throw failure;
    const deadline = Date.now() + Math.min(blockMs, 50);
    while (this.queue.length === 0 && Date.now() < deadline && !signal.aborted) await Bun.sleep(5);
    return this.queue.shift();
  }

  async release(task: ClaimedTask, reason: ReleaseReason): Promise<void> {
    this.releases.push({ task, reason });
  }
}

const task = (id: string) => ({ session_id: id, worker_epoch: 2, ingress_token: "ingress", model_token: "model" });

test("startup rejects an unauthorized claim token", async () => {
  const claims = new FakeClaims();
  claims.failures.push(new HttpError(401));
  const abort = new AbortController();
  await expect(claimTasks(claims, abort.signal, {
    concurrency: 1, capacity: () => 1, slotFreed: async () => {}, admit: async () => {},
  })).rejects.toBeInstanceOf(ConfigurationError);
});

test("startup retries transient probe failures before reporting ready", async () => {
  const claims = new FakeClaims();
  claims.failures.push(new HttpError(503));
  const abort = new AbortController();
  let ready = false;
  const running = claimTasks(claims, abort.signal, {
    concurrency: 1, blockMs: 50, capacity: () => 1, slotFreed: async () => {}, admit: async () => {},
    ready: () => { ready = true; },
  });
  await Bun.sleep(100);
  expect(ready).toBe(false);
  await eventually(() => ready, 3_000);
  expect(claims.calls.slice(0, 2)).toEqual([0, 0]);
  abort.abort();
  await running;
});

test("failed and invalid admissions are released without blocking later claims", async () => {
  const claims = new FakeClaims();
  claims.queue.push("not a task", task("broken"), task("invalid-context"), task("full"), task("healthy"));
  const abort = new AbortController();
  const admitted: string[] = [];
  const running = claimTasks(claims, abort.signal, {
    concurrency: 1, blockMs: 50, capacity: () => 1, slotFreed: async () => {},
    admit: async (value) => {
      const id = (value as ClaimedTask).session_id;
      if (typeof value !== "object") throw new Error("Invalid task envelope");
      if (id === "broken") throw new HttpError(503);
      if (id === "invalid-context") throw new PermanentAdmissionError("Invalid session_context");
      if (id === "full") throw new CapacityExhaustedError();
      admitted.push(id);
    },
  });
  await eventually(() => admitted.includes("healthy"));
  abort.abort();
  await running;
  expect(claims.releases).toEqual([
    { task: { session_id: "broken", worker_epoch: 2 }, reason: "admission_failed" },
    { task: { session_id: "invalid-context", worker_epoch: 2 }, reason: "permanent" },
    { task: { session_id: "full", worker_epoch: 2 }, reason: "shutdown" },
  ]);
});

test("claims stop while local capacity is exhausted", async () => {
  const claims = new FakeClaims();
  const abort = new AbortController();
  let free = 0;
  let wake = () => {};
  const running = claimTasks(claims, abort.signal, {
    concurrency: 3, blockMs: 50, capacity: () => free,
    slotFreed: (signal) => new Promise((resolve) => {
      wake = resolve;
      signal.addEventListener("abort", () => resolve(), { once: true });
    }),
    admit: async () => {},
  });
  await eventually(() => claims.calls.length === 1);
  await Bun.sleep(100);
  expect(claims.calls).toEqual([0]);
  free = 1;
  wake();
  await eventually(() => claims.calls.length >= 3);
  expect(claims.calls.slice(1).every((blockMs) => blockMs === 50)).toBe(true);
  abort.abort();
  wake();
  await running;
});

test("shutdown during admission releases the claim for another worker", async () => {
  const claims = new FakeClaims();
  claims.queue.push(task("admitting"));
  const abort = new AbortController();
  const running = claimTasks(claims, abort.signal, {
    concurrency: 1, blockMs: 50, capacity: () => 1, slotFreed: async () => {},
    admit: async () => {
      abort.abort();
      throw new Error("cancelled");
    },
  });
  await running;
  expect(claims.releases).toEqual([{ task: { session_id: "admitting", worker_epoch: 2 }, reason: "shutdown" }]);
});

test("transient claim failures back off and recover", async () => {
  const claims = new FakeClaims();
  const abort = new AbortController();
  const admitted: string[] = [];
  const running = claimTasks(claims, abort.signal, {
    concurrency: 1, blockMs: 50, capacity: () => 1, slotFreed: async () => {},
    admit: async (value) => { admitted.push((value as ClaimedTask).session_id); },
  });
  await eventually(() => claims.calls.length >= 1);
  claims.failures.push(new HttpError(503));
  claims.queue.push(task("after-retry"));
  await eventually(() => admitted.includes("after-retry"), 5_000);
  abort.abort();
  await running;
});

test("claims rejected while running are reported once and keep retrying", async () => {
  const claims = new FakeClaims();
  const errors = spyOn(console, "error").mockImplementation(() => {});
  const abort = new AbortController();
  const admitted: string[] = [];
  try {
    const running = claimTasks(claims, abort.signal, {
      concurrency: 1, blockMs: 50, capacity: () => 1, slotFreed: async () => {},
      admit: async (value) => { admitted.push((value as ClaimedTask).session_id); },
    });
    await eventually(() => claims.calls.length >= 1);
    claims.failures.push(new HttpError(401), new HttpError(401));
    await eventually(() => claims.failures.length === 0, 6_000);
    claims.queue.push(task("after-rotation"));
    await eventually(() => admitted.includes("after-rotation"), 6_000);
    abort.abort();
    await running;
    const rejections = errors.mock.calls.filter(([message]) => String(message).includes("Brain claim rejected with HTTP 401"));
    expect(rejections).toHaveLength(1);
  } finally {
    errors.mockRestore();
  }
});

test("claiming slot hands off to capacity.reserve so capacity is not double-counted during concurrent admission", async () => {
  const claims = new FakeClaims();
  claims.queue.push(task("s1"), task("s2"), task("s3"));
  const abort = new AbortController();
  const sessions = new Map<string, CapacityMember>();
  const capacity = new SessionCapacity(2, sessions, new Map(), () => {}, 2);
  const admitting: string[] = [];
  const gate = Promise.withResolvers<void>();
  const running = claimTasks(claims, abort.signal, {
    concurrency: 3,
    blockMs: 50,
    capacity: () => capacity.available(),
    slotFreed: (signal) => new Promise((resolve) => {
      const timer = setTimeout(done, 20);
      function done() {
        clearTimeout(timer);
        signal.removeEventListener("abort", done);
        resolve();
      }
      signal.addEventListener("abort", done, { once: true });
    }),
    admit: async (value, _stage, releaseClaiming) => {
      const id = (value as ClaimedTask).session_id;
      const release = capacity.reserve();
      releaseClaiming();
      admitting.push(id);
      try {
        await gate.promise;
      } finally {
        release();
      }
    },
  });
  try {
    await eventually(() => admitting.length === 2, 1_500);
    expect(admitting).toEqual(["s1", "s2"]);
    await Bun.sleep(60);
    expect(admitting).toEqual(["s1", "s2"]);
    expect(claims.queue).toHaveLength(1);
  } finally {
    abort.abort();
    gate.resolve();
    await running;
  }
});

test("claiming slot stays held across async retire before capacity.reserve so concurrent loops do not over-claim", async () => {
  const claims = new FakeClaims();
  claims.queue.push(task("s1"), task("s2"));
  const abort = new AbortController();
  const sessions = new Map<string, CapacityMember>();
  const capacity = new SessionCapacity(1, sessions, new Map(), () => {}, 1);
  const admitting: string[] = [];
  const retireGate = Promise.withResolvers<void>();
  const openGate = Promise.withResolvers<void>();
  const running = claimTasks(claims, abort.signal, {
    concurrency: 2,
    blockMs: 50,
    capacity: () => capacity.available(),
    slotFreed: (signal) => new Promise((resolve) => {
      const timer = setTimeout(done, 15);
      function done() {
        clearTimeout(timer);
        signal.removeEventListener("abort", done);
        resolve();
      }
      signal.addEventListener("abort", done, { once: true });
    }),
    admit: async (value, _stage, releaseClaiming) => {
      const id = (value as ClaimedTask).session_id;
      admitting.push(id);
      if (id === "s1") await retireGate.promise;
      const release = capacity.reserve();
      releaseClaiming();
      try {
        if (id === "s1") await openGate.promise;
      } finally {
        release();
      }
    },
  });
  try {
    await eventually(() => admitting.length === 1, 1_500);
    await Bun.sleep(60);
    expect(admitting).toEqual(["s1"]);
    expect(claims.queue).toHaveLength(1);
    expect(claims.releases).toEqual([]);
    retireGate.resolve();
    await Bun.sleep(60);
    expect(admitting).toEqual(["s1"]);
    expect(claims.queue).toHaveLength(1);
    openGate.resolve();
    await eventually(() => admitting.length === 2, 1_500);
    expect(admitting).toEqual(["s1", "s2"]);
    expect(claims.releases).toEqual([]);
  } finally {
    abort.abort();
    retireGate.resolve();
    openGate.resolve();
    await running;
  }
});

test("registerWorkerTask treats 400 and 422 session context rejections as permanent while keeping other errors retryable", async () => {
  const makeApi = (contextStatus: number) => new OmaApi("http://oma.test", (async (input: URL | RequestInfo) => {
    const url = String(input);
    if (url.endsWith("/worker/register")) {
      return new Response(JSON.stringify({ worker_epoch: 2 }), { status: 200 });
    }
    return new Response(JSON.stringify({ error: { message: "bad context" } }), { status: contextStatus });
  }) as typeof fetch);

  for (const status of [400, 422]) {
    await expect(registerWorkerTask(makeApi(status), task(`s-${status}`))).rejects.toBeInstanceOf(PermanentAdmissionError);
  }
  for (const status of [401, 404, 409, 429, 500, 503]) {
    let caught: unknown;
    try {
      await registerWorkerTask(makeApi(status), task(`s-${status}`));
    } catch (error) {
      caught = error;
    }
    expect(caught).toBeInstanceOf(HttpError);
    expect(caught).not.toBeInstanceOf(PermanentAdmissionError);
    expect((caught as HttpError).status).toBe(status);
  }
});
