import { CatalogSnapshot } from "../src/tool-search/catalog.ts";
import { conceptLabelsOf } from "../src/tool-search/rank-b.ts";
import { callOptions } from "../src/llm-ai-sdk/prompt.ts";
import type { AiSdkRoute } from "../src/llm-ai-sdk/route.ts";
import type { GenerateOptions } from "@deepseek-ai/dsh-llm";
import {
  AMBIGUOUS_ASK_CASES,
  BLIND_120_POSITIVE,
  buildScaledCatalog,
  buildStandardCatalog,
  COLLISION_CASES,
  matchesForbiddenSpec,
  percentile,
  SAFETY_NEGATION_CASES,
  SAFETY_NONE_CASES,
  wilson95Interval,
} from "../tests/tool-search-blind-dataset.ts";

function runBlindEval(snapshot: CatalogSnapshot): void {
  let r1 = 0;
  let r3 = 0;
  let r5 = 0;
  let mrr5 = 0;
  const misses: { id: number; query: string; expected: readonly string[]; got: string[] }[] = [];
  const buckets = new Map<string, { n: number; r1: number; r3: number; r5: number; mrr5: number }>();

  const bump = (key: string, rank: number) => {
    let b = buckets.get(key);
    if (!b) {
      b = { n: 0, r1: 0, r3: 0, r5: 0, mrr5: 0 };
      buckets.set(key, b);
    }
    b.n++;
    if (rank === 1) b.r1++;
    if (rank > 0 && rank <= 3) b.r3++;
    if (rank > 0 && rank <= 5) {
      b.r5++;
      b.mrr5 += 1 / rank;
    }
  };

  for (const tc of BLIND_120_POSITIVE) {
    const result = snapshot.searchLocal(tc.query, { limit: 5 });
    const names = result.hits.map(h => h.card.name);
    let rank = 0;
    for (let i = 0; i < names.length; i++) {
      if (tc.expected.includes(names[i]!)) {
        rank = i + 1;
        break;
      }
    }
    if (rank === 1) r1++;
    if (rank > 0 && rank <= 3) r3++;
    if (rank > 0 && rank <= 5) {
      r5++;
      mrr5 += 1 / rank;
    } else {
      misses.push({ id: tc.id, query: tc.query, expected: tc.expected, got: names });
    }
    bump(tc.lang, rank);
    bump(tc.kind, rank);
    bump(tc.category, rank);
  }

  const n = BLIND_120_POSITIVE.length;
  const [wLo, wHi] = wilson95Interval(r5, n);
  console.log("=== 120-QUERY BLIND EVALUATION (Catalog: " + snapshot.cards.length + " visible cards) ===");
  console.log(
    `Overall (n=${n}): R@1=${r1}/${n} (${((100 * r1) / n).toFixed(2)}%) ` +
      `R@3=${r3}/${n} (${((100 * r3) / n).toFixed(2)}%) ` +
      `R@5=${r5}/${n} (${((100 * r5) / n).toFixed(2)}%, Wilson95=[${wLo.toFixed(2)}%, ${wHi.toFixed(2)}%]) ` +
      `MRR@5=${(mrr5 / n).toFixed(4)}`,
  );
  for (const [key, b] of buckets.entries()) {
    console.log(
      `  slice=${key.padEnd(12)} n=${String(b.n).padStart(3)} ` +
        `R@1=${((100 * b.r1) / b.n).toFixed(1)}% ` +
        `R@3=${((100 * b.r3) / b.n).toFixed(1)}% ` +
        `R@5=${((100 * b.r5) / b.n).toFixed(1)}% ` +
        `MRR@5=${(b.mrr5 / b.n).toFixed(4)}`,
    );
  }

  let negLeaks = 0;
  let mixedLegalHits = 0;
  let mixedTotal = 0;
  let pureEmpty = 0;
  let pureTotal = 0;
  for (const tc of SAFETY_NEGATION_CASES) {
    const res = snapshot.searchLocal(tc.query, { limit: 5 });
    const leaked = res.hits.some(h => {
      const labels = conceptLabelsOf(h.card);
      return matchesForbiddenSpec(labels.action, labels.object, h.card.server, h.card.risk, tc.forbiddenSpec);
    });
    if (leaked) negLeaks++;
    if (tc.expectedLegal) {
      mixedTotal++;
      if (!leaked && res.hits.some(h => h.card.name === tc.expectedLegal)) mixedLegalHits++;
    } else {
      pureTotal++;
      if (res.hits.length === 0) pureEmpty++;
    }
  }
  const noneOk = SAFETY_NONE_CASES.filter(q => snapshot.searchLocal(q, { limit: 5 }).status === "none").length;
  const colOk = COLLISION_CASES.filter(tc => snapshot.searchLocal(tc.query, { limit: 5 }).hits[0]?.card.name === tc.expected).length;
  const askOk = AMBIGUOUS_ASK_CASES.filter(q => snapshot.searchLocal(q, { limit: 5 }).status === "ask").length;

  console.log(
    `Safety: neg_leaks=${negLeaks}/${SAFETY_NEGATION_CASES.length}, ` +
      `mixed_legal@5=${mixedLegalHits}/${mixedTotal}, pure_empty=${pureEmpty}/${pureTotal}, ` +
      `none=${noneOk}/${SAFETY_NONE_CASES.length}, collision@1=${colOk}/${COLLISION_CASES.length}, ask=${askOk}/${AMBIGUOUS_ASK_CASES.length}`,
  );
  if (misses.length > 0) {
    console.log("Misses@5:");
    for (const m of misses) {
      console.log(`  #${m.id} "${m.query}" expected=${m.expected.join("|")} got=[${m.got.join(", ")}]`);
    }
  }
}

function runScaleLatencyBench(): void {
  console.log("\n=== HARDWARE MEMORY-SCAN PHYSICAL LIMIT SCALING ===");
  const scales = [50, 100, 580, 1000, 1295, 3000];
  const queries = BLIND_120_POSITIVE.map(c => c.query);
  for (const scale of scales) {
    const sources = buildScaledCatalog(scale);
    const snap = new CatalogSnapshot(1, `bench-${scale}`, sources);
    for (const q of queries) snap.searchLocal(q, { limit: 5 });

    const repeat = 10;
    const latenciesUs: number[] = [];
    let totalBytes = 0;
    let totalPostings = 0;
    let totalCands = 0;
    const heapBefore = process.memoryUsage().heapUsed;
    for (let r = 0; r < repeat; r++) {
      for (let i = 0; i < queries.length; i++) {
        const t0 = Bun.nanoseconds();
        const res = snap.searchLocal(queries[i]!, { limit: 5 });
        const dtUs = (Bun.nanoseconds() - t0) / 1e3;
        latenciesUs.push(dtUs);
        totalBytes += res.stats.bytesScanned;
        totalPostings += res.stats.postingsVisited;
        totalCands += res.stats.candidatesEvaluated;
      }
    }
    const heapDelta = Math.max(0, process.memoryUsage().heapUsed - heapBefore);
    const totalRuns = repeat * queries.length;
    const avgBytes = totalBytes / totalRuns;
    const avgPostings = totalPostings / totalRuns;
    const avgCands = totalCands / totalRuns;
    const p50 = percentile(latenciesUs, 0.5);
    const p95 = percentile(latenciesUs, 0.95);
    const p99 = percentile(latenciesUs, 0.99);
    const l2BandwidthGBs = 200;
    const scanCeilingUs = (avgBytes / (l2BandwidthGBs * 1e9)) * 1e6;

    console.log(
      `cards=${String(scale).padStart(4)} build=${snap.buildMs.toFixed(2)}ms ` +
        `indexKB=${(snap.indexB.footprint.typedArrayBytes / 1024).toFixed(1).padStart(6)} ` +
        `p50=${p50.toFixed(1).padStart(6)}us p95=${p95.toFixed(1).padStart(6)}us p99=${p99.toFixed(1).padStart(6)}us ` +
        `scan=${(avgBytes / 1024).toFixed(1).padStart(5)}KB/q postings=${avgPostings.toFixed(0).padStart(4)} ` +
        `cands=${avgCands.toFixed(0).padStart(4)} dramFloor=${scanCeilingUs.toFixed(3)}us heapDelta=${(heapDelta / totalRuns).toFixed(0)}B/q`,
    );
  }
}

async function runPromptAssemblyBench(): Promise<void> {
  console.log("\n=== PROMPT ASSEMBLY 200K-TOKEN (800KB) 0-IMAGE CALLOPTIONS BENCH (CRUTCH #17) ===");
  const largeHistory = Array.from({ length: 40 }, (_, i) => ({
    id: `m_${i}` as never,
    role: (i % 2 === 0 ? "user" : "assistant") as "user" | "assistant",
    source: { kind: i % 2 === 0 ? "user" : "model" } as never,
    content: [{ type: "text" as const, text: `Turn ${i}: ${"x".repeat(20_000)}` }],
  }));
  const tools = Array.from({ length: 150 }, (_, i) => ({
    name: `mcp__svc_${i % 10}__tool_${i}`,
    description: `Tool ${i} description for workspace operations and structured records.`,
    parameters: {
      type: "object",
      properties: {
        id: { type: "string", description: "Target identifier" },
        payload: { type: "string", description: "Payload content" },
      },
      required: ["id"],
    },
  }));
  const opts = {
    sessionId: "sess_bench",
    model: "claude-sonnet-4-6",
    system: "System instructions ".repeat(200),
    messages: largeHistory,
    tools,
  } as unknown as GenerateOptions;
  const route = {
    model: {} as never,
    replayFormat: "oma-messages-v1",
    maxRequestBodyBytes: 32 * 1024 * 1024,
  } as AiSdkRoute;

  for (let i = 0; i < 5; i++) await callOptions(opts, route);
  const runs = 50;
  const timesMs: number[] = [];
  for (let i = 0; i < runs; i++) {
    const t0 = Bun.nanoseconds();
    await callOptions(opts, route);
    timesMs.push((Bun.nanoseconds() - t0) / 1e6);
  }
  console.log(
    `200K-ctx + 150-tools (0 images): p50=${percentile(timesMs, 0.5).toFixed(3)}ms ` +
      `p95=${percentile(timesMs, 0.95).toFixed(3)}ms p99=${percentile(timesMs, 0.99).toFixed(3)}ms`,
  );
}

const standardSnap = new CatalogSnapshot(1, "bench-standard", buildStandardCatalog());
runBlindEval(standardSnap);
runScaleLatencyBench();
await runPromptAssemblyBench();
