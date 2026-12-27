import { expect, spyOn, test } from "bun:test";
import { Context } from "@deepseek-ai/cordis";
import { OmaApi } from "../src/api.ts";
import { type ClaimedTask, type ClaimClient, type ReleaseReason } from "../src/claim.ts";
import { readMaxActiveSessions } from "../src/config.ts";
import { mountOma } from "../src/plugin.ts";
import { brainMetrics } from "../src/telemetry.ts";
import { startWorkers } from "../src/worker.ts";
import { Backend, eventually } from "./backend.ts";

test.each([
  { maxSessions: 1000, maxActiveSessions: undefined, expected: 1000 },
  { maxSessions: 1000, maxActiveSessions: 24, expected: 24 },
  { maxSessions: 2, maxActiveSessions: 24, expected: 2 },
])("worker reports its effective capacity for $maxSessions sessions and $maxActiveSessions active limit", async ({ maxSessions, maxActiveSessions, expected }) => {
  const ctx = new Context();
  const api = new OmaApi("http://127.0.0.1:1");
  const client = await mountOma(ctx, api);
  const metric = spyOn(brainMetrics().sessionsCapacity, "add");
  const info = spyOn(console, "info").mockImplementation(() => {});
  const claims: ClaimClient = {
    claim: async (_blockMs, signal) => {
      if (!signal.aborted) await Bun.sleep(5);
      return undefined;
    },
    release: async () => {},
  };
  try {
    await startWorkers(ctx, api, client, claims, {
      maxSessions, maxActiveSessions: maxActiveSessions ?? readMaxActiveSessions(maxSessions, {}), claimConcurrency: 1,
    });
    expect(metric.mock.calls.filter(([value]) => value !== 0)).toEqual([[expected]]);
    const ready = info.mock.calls.map(([line]) => String(line)).find(line => line.includes('"event":"oma_brain_ready"'));
    expect(JSON.parse(ready!)).toMatchObject({ max_sessions: maxSessions, max_active_sessions: expected });
    await ctx.fiber.dispose();
    expect(metric.mock.calls.filter(([value]) => value !== 0)).toEqual([[expected], [-expected]]);
  } finally {
    await ctx.fiber.dispose();
    metric.mockRestore();
    info.mockRestore();
  }
});

test("idle claims beyond the cap wait for inbound grace then evict and release the previous owner", async () => {
  const backends = Array.from({ length: 5 }, () => new Backend());
  await Promise.all(backends.map(backend => backend.ready));
  const router = Bun.serve({
    hostname: "127.0.0.1", port: 0,
    fetch: request => {
      const path = new URL(request.url).pathname;
      const backend = backends.find(backend => path.includes(backend.a.session_id));
      return backend ? backend.route(request) : new Response(null, { status: 404 });
    },
  });
  const ctx = new Context();
  const api = new OmaApi(router.url.toString());
  const client = await mountOma(ctx, api);
  const queue = backends.map(backend => ({
    session_id: backend.a.session_id, worker_epoch: backend.a.worker_epoch,
    ingress_token: backend.a.ingress_token, model_token: backend.a.model_token,
  }));
  const released: { task: ClaimedTask; reason: ReleaseReason; forgotten: boolean; streams: number }[] = [];
  let clockOffset = 0;
  const realNow = Date.now.bind(Date);
  const clock = spyOn(Date, "now").mockImplementation(() => realNow() + clockOffset);
  const info = spyOn(console, "info").mockImplementation(() => {});
  const claims: ClaimClient = {
    claim: async (_blockMs, signal) => {
      if (!signal.aborted) await Bun.sleep(5);
      return queue.shift();
    },
    release: async (task, reason) => {
      const backend = backends.find(backend => backend.a.session_id === task.session_id)!;
      released.push({ task, reason, forgotten: !api.assignments.has(task.session_id), streams: backend.streams.size });
    },
  };
  const connections = () => backends.reduce((total, backend) => total + backend.connections, 0);
  try {
    await startWorkers(ctx, api, client, claims, { maxSessions: 1000, maxActiveSessions: 2, claimConcurrency: 4 });
    await eventually(() => connections() === 2);
    await Bun.sleep(200);
    expect(queue).toHaveLength(3);
    expect(api.assignments.size).toBe(2);
    expect(released).toEqual([]);
    clockOffset += 15_000;
    await eventually(() => connections() === 4 && released.length === 2);
    await Bun.sleep(200);
    expect(queue).toHaveLength(1);
    expect(api.assignments.size).toBe(2);
    clockOffset += 15_000;
    await eventually(() => connections() === 5 && released.length === 3);
    expect(queue).toHaveLength(0);
    expect(api.assignments.size).toBe(2);
    expect(backends.reduce((total, backend) => total + backend.streams.size, 0)).toBe(2);
    expect(released.every(release => release.reason === "idle" && release.forgotten && release.streams === 0)).toBe(true);
    expect(new Set(released.map(release => release.task.session_id)).size).toBe(3);
    expect(backends.map(backend => backend.registrations)).toEqual([1, 1, 1, 1, 1]);
  } finally {
    clock.mockRestore();
    await ctx.fiber.dispose();
    info.mockRestore();
    router.stop(true);
    for (const backend of backends) backend.stop();
  }
});
