import { expect, test } from "bun:test";
import { SpanByteBudget, SpanExporter, type SpanRecord } from "../src/observability/span-exporter.ts";

const TRACE_ID = "4bf92f3577b34da6a3ce929d0e0e4736";
const SPAN_ID = "00f067aa0ba902b7";

function makeSpan(index: number, payload = "x"): SpanRecord {
  return {
    traceId: TRACE_ID,
    spanId: SPAN_ID,
    name: `span-${index}`,
    startMs: 1_000 + index,
    endMs: 1_010 + index,
    attributes: { payload },
  };
}

test("slow receiver does not bypass queue bound via unbounded promise chain and stops after close deadline", async () => {
  const resolvers: Array<() => void> = [];
  const signals: AbortSignal[] = [];
  let fetchCount = 0;
  let totalSpansSent = 0;
  let activeFetches = 0;
  let maxConcurrentFetches = 0;

  const fetcher = (async (_url: string, init?: RequestInit) => {
    fetchCount++;
    activeFetches++;
    maxConcurrentFetches = Math.max(maxConcurrentFetches, activeFetches);
    if (init?.signal) signals.push(init.signal);
    const parsed = JSON.parse(String(init?.body ?? "{}"));
    const batchSpans = parsed.resourceSpans?.[0]?.scopeSpans?.[0]?.spans ?? [];
    totalSpansSent += batchSpans.length;
    try {
      await new Promise<void>((resolve, reject) => {
        if (init?.signal?.aborted) {
          reject(new Error("aborted"));
          return;
        }
        const onAbort = () => reject(new Error("aborted"));
        init?.signal?.addEventListener("abort", onAbort, { once: true });
        resolvers.push(() => {
          init?.signal?.removeEventListener("abort", onAbort);
          resolve();
        });
      });
      return new Response(null, { status: 200 });
    } finally {
      activeFetches--;
    }
  }) as unknown as typeof fetch;

  const exporter = new SpanExporter("http://oma/traces", () => "token", fetcher, "cse_slow");

  for (let i = 0; i < 3_000; i++) {
    exporter.add(makeSpan(i, "a".repeat(256)));
  }

  await new Promise((resolve) => setTimeout(resolve, 10));
  expect(maxConcurrentFetches).toBe(1);
  expect(fetchCount).toBe(1);

  await exporter.close(40);
  const countAtClose = fetchCount;
  expect(signals[0]?.aborted).toBe(true);

  while (resolvers.length > 0) {
    resolvers.shift()?.();
    await new Promise((resolve) => setTimeout(resolve, 5));
  }
  await new Promise((resolve) => setTimeout(resolve, 25));

  expect(fetchCount).toBe(countAtClose);
  expect(totalSpansSent).toBeLessThanOrEqual(2048);
});

test("slow receiver caps total accepted spans to bounded queue across repeated flushes", async () => {
  const resolvers: Array<() => void> = [];
  let totalSpansSent = 0;

  const fetcher = (async (_url: string, init?: RequestInit) => {
    const parsed = JSON.parse(String(init?.body ?? "{}"));
    const batchSpans = parsed.resourceSpans?.[0]?.scopeSpans?.[0]?.spans ?? [];
    totalSpansSent += batchSpans.length;
    await new Promise<void>((resolve) => resolvers.push(resolve));
    return new Response(null, { status: 200 });
  }) as unknown as typeof fetch;

  const exporter = new SpanExporter("http://oma/traces", () => "token", fetcher, "cse_cap");

  for (let i = 0; i < 4_000; i++) {
    exporter.add(makeSpan(i, "b".repeat(128)));
  }

  const closePromise = exporter.close(5_000);
  for (let tick = 0; tick < 50; tick++) {
    while (resolvers.length > 0) {
      resolvers.shift()?.();
    }
    await new Promise((resolve) => setTimeout(resolve, 2));
  }
  await closePromise;

  expect(totalSpansSent).toBeLessThanOrEqual(2048);
});

test("shared byte budget enforces hard ceiling and releases exactly once across drain and close", async () => {
  const budget = new SpanByteBudget(1024);
  const resolvers: Array<() => void> = [];
  let maxObservedBytes = 0;

  const fetcher = (async (_url: string, init?: RequestInit) => {
    maxObservedBytes = Math.max(maxObservedBytes, budget.usedBytes());
    await new Promise<void>((resolve, reject) => {
      const onAbort = () => reject(new Error("aborted"));
      init?.signal?.addEventListener("abort", onAbort, { once: true });
      resolvers.push(() => {
        init?.signal?.removeEventListener("abort", onAbort);
        resolve();
      });
    });
    return new Response(null, { status: 200 });
  }) as unknown as typeof fetch;

  const exporter = new SpanExporter("http://oma/traces", () => "token", fetcher, "cse_budget", {
    maxQueue: 100,
    maxQueueBytes: 1024,
    maxBatch: 2,
    maxBatchBytes: 1024,
    budget,
  });

  let accepted = 0;
  let rejected = 0;
  for (let i = 0; i < 30; i++) {
    if (exporter.add(makeSpan(i, "z".repeat(120)))) accepted++;
    else rejected++;
    expect(budget.usedBytes()).toBeLessThanOrEqual(1024);
  }
  expect(accepted).toBeGreaterThan(0);
  expect(rejected).toBeGreaterThan(0);
  expect(exporter.stats().droppedCount).toBe(rejected);

  await exporter.close(30);
  await new Promise((resolve) => setTimeout(resolve, 15));

  expect(maxObservedBytes).toBeLessThanOrEqual(1024);
  expect(budget.usedBytes()).toBe(0);
  expect(exporter.stats().queuedCount).toBe(0);
  expect(exporter.stats().queuedBytes).toBe(0);
  expect(exporter.stats().inflightCount).toBe(0);
  expect(exporter.stats().inflightBytes).toBe(0);
  expect(exporter.add(makeSpan(999, "after-close"))).toBe(false);
});

test("close(0), repeated close, and synchronous send errors release byte budget cleanly", async () => {
  const budget = new SpanByteBudget(4096);
  let calls = 0;
  const syncThrowFetcher = (() => {
    calls++;
    throw new Error("sync failure");
  }) as unknown as typeof fetch;

  const failing = new SpanExporter("http://oma/traces", () => "token", syncThrowFetcher, "cse_sync_err", {
    maxBatch: 1,
    budget,
  });
  expect(failing.add(makeSpan(1, "sync"))).toBe(true);
  await failing.flush();
  expect(calls).toBe(1);
  expect(budget.usedBytes()).toBe(0);
  await failing.close(0);
  await failing.close(0);

  let zeroCloseCalls = 0;
  const zeroExporter = new SpanExporter(
    "http://oma/traces",
    () => "token",
    (async () => {
      zeroCloseCalls++;
      return new Response(null, { status: 200 });
    }) as unknown as typeof fetch,
    "cse_zero",
    { maxBatch: 10, flushDelayMs: 10_000, budget },
  );
  expect(zeroExporter.add(makeSpan(2, "queued"))).toBe(true);
  expect(budget.usedBytes()).toBeGreaterThan(0);
  await zeroExporter.close(0);
  expect(zeroCloseCalls).toBe(0);
  expect(budget.usedBytes()).toBe(0);
});
