import type { GenerateOptions } from "@deepseek-ai/dsh-llm";
import { callOptions } from "../src/llm-ai-sdk/prompt.ts";
import type { AiSdkRoute } from "../src/llm-ai-sdk/route.ts";
import { CatalogSnapshot } from "../src/tool-search/index.ts";
import {
  AMBIGUOUS_ASK_CASES, BLIND_120_POSITIVE, buildScaledCatalog, buildStandardCatalog, COLLISION_CASES,
  matchesForbiddenSpec, percentile, SAFETY_NEGATION_CASES, SAFETY_NONE_CASES, wilson95Interval,
} from "../tests/tool-search-blind-dataset.ts";

function runBlindEval(snapshot: CatalogSnapshot): void {
  let r1 = 0, r3 = 0, r5 = 0, mrr5 = 0;
  const misses: { id: number; query: string; expected: readonly string[]; got: string[] }[] = [];
  const buckets = new Map<string, { n: number; r1: number; r3: number; r5: number; mrr5: number }>();
  const bump = (key: string, rank: number) => {
    const b = buckets.get(key) ?? { n: 0, r1: 0, r3: 0, r5: 0, mrr5: 0 };
    b.n++;
    if (rank === 1) b.r1++;
    if (rank > 0 && rank <= 3) b.r3++;
    if (rank > 0 && rank <= 5) { b.r5++; b.mrr5 += 1 / rank; }
    buckets.set(key, b);
  };

  for (const tc of BLIND_120_POSITIVE) {
    const names = snapshot.searchLocal(tc.query, { limit: 5 }).hits.map(h => h.card.name);
    const rank = names.findIndex(n => tc.expected.includes(n)) + 1;
    if (rank === 1) r1++;
    if (rank > 0 && rank <= 3) r3++;
    if (rank > 0 && rank <= 5) { r5++; mrr5 += 1 / rank; }
    else misses.push({ id: tc.id, query: tc.query, expected: tc.expected, got: names });
    bump(tc.lang, rank);
    bump(tc.kind, rank);
    bump(tc.category, rank);
  }

  const n = BLIND_120_POSITIVE.length;
  const [wLo, wHi] = wilson95Interval(r5, n);
  console.log(`=== 120-QUERY BLIND EVALUATION (Catalog: ${snapshot.cards.length} visible cards) ===`);
  console.log(`Overall (n=${n}): R@1=${r1}/${n} (${((100 * r1) / n).toFixed(2)}%) R@3=${r3}/${n} (${((100 * r3) / n).toFixed(2)}%) R@5=${r5}/${n} (${((100 * r5) / n).toFixed(2)}%, Wilson95=[${wLo.toFixed(2)}%, ${wHi.toFixed(2)}%]) MRR@5=${(mrr5 / n).toFixed(4)}`);
  for (const [key, b] of buckets) {
    console.log(`  slice=${key.padEnd(12)} n=${String(b.n).padStart(3)} R@1=${((100 * b.r1) / b.n).toFixed(1)}% R@3=${((100 * b.r3) / b.n).toFixed(1)}% R@5=${((100 * b.r5) / b.n).toFixed(1)}% MRR@5=${(b.mrr5 / b.n).toFixed(4)}`);
  }

  let negLeaks = 0, mixedLegal = 0, mixedTotal = 0, pureEmpty = 0, pureTotal = 0;
  for (const [query, forbiddenSpec, expectedLegal] of SAFETY_NEGATION_CASES) {
    const res = snapshot.searchLocal(query, { limit: 5 });
    const leaked = res.hits.some(h => matchesForbiddenSpec(h.card, forbiddenSpec));
    if (leaked) negLeaks++;
    if (expectedLegal) { mixedTotal++; if (!leaked && res.hits.some(h => h.card.name === expectedLegal)) mixedLegal++; }
    else { pureTotal++; if (res.hits.length === 0) pureEmpty++; }
  }
  const noneOk = SAFETY_NONE_CASES.filter(q => snapshot.searchLocal(q, { limit: 5 }).status === "none").length;
  const colOk = COLLISION_CASES.filter(([q, exp]) => snapshot.searchLocal(q, { limit: 5 }).hits[0]?.card.name === exp).length;
  const askOk = AMBIGUOUS_ASK_CASES.filter(q => snapshot.searchLocal(q, { limit: 5 }).status === "ask").length;
  console.log(`Safety: neg_leaks=${negLeaks}/${SAFETY_NEGATION_CASES.length}, mixed_legal@5=${mixedLegal}/${mixedTotal}, pure_empty=${pureEmpty}/${pureTotal}, none=${noneOk}/${SAFETY_NONE_CASES.length}, collision@1=${colOk}/${COLLISION_CASES.length}, ask=${askOk}/${AMBIGUOUS_ASK_CASES.length}`);
  for (const m of misses) console.log(`  miss #${m.id} "${m.query}" expected=${m.expected.join("|")} got=[${m.got.join(", ")}]`);
}

function runScaleLatencyBench(): void {
  console.log("\n=== HARDWARE MEMORY-SCAN PHYSICAL LIMIT SCALING ===");
  const queries = BLIND_120_POSITIVE.map(c => c.query);
  for (const scale of [50, 100, 580, 1000, 1295, 3000]) {
    const snap = new CatalogSnapshot(1, buildScaledCatalog(scale));
    for (const q of queries) snap.searchLocal(q, { limit: 5 });
    const latenciesUs: number[] = [];
    let totalBytes = 0, totalPostings = 0, totalCands = 0;
    const heapBefore = process.memoryUsage().heapUsed;
    for (let r = 0; r < 10; r++) {
      for (const q of queries) {
        const t0 = Bun.nanoseconds();
        const res = snap.searchLocal(q, { limit: 5 });
        latenciesUs.push((Bun.nanoseconds() - t0) / 1e3);
        totalBytes += res.stats.bytesScanned;
        totalPostings += res.stats.postingsVisited;
        totalCands += res.stats.candidatesEvaluated;
      }
    }
    const runs = 10 * queries.length;
    const avgBytes = totalBytes / runs;
    const heapDelta = Math.max(0, process.memoryUsage().heapUsed - heapBefore);
    console.log(
      `cards=${String(scale).padStart(4)} build=${snap.buildMs.toFixed(2)}ms indexKB=${(snap.indexB.typedArrayBytes / 1024).toFixed(1).padStart(6)} ` +
      `p50=${percentile(latenciesUs, 0.5).toFixed(1).padStart(6)}us p95=${percentile(latenciesUs, 0.95).toFixed(1).padStart(6)}us p99=${percentile(latenciesUs, 0.99).toFixed(1).padStart(6)}us ` +
      `scan=${(avgBytes / 1024).toFixed(1).padStart(5)}KB/q postings=${(totalPostings / runs).toFixed(0).padStart(4)} cands=${(totalCands / runs).toFixed(0).padStart(4)} ` +
      `dramFloor=${((avgBytes / 200e9) * 1e6).toFixed(3)}us heapDelta=${(heapDelta / runs).toFixed(0)}B/q`,
    );
  }
}

async function runPromptAssemblyBench(): Promise<void> {
  console.log("\n=== PROMPT ASSEMBLY 200K-TOKEN (800KB) 0-IMAGE CALLOPTIONS BENCH (CRUTCH #17) ===");
  const opts = {
    sessionId: "sess_bench",
    model: "claude-sonnet-4-6",
    system: "System instructions ".repeat(200),
    messages: Array.from({ length: 40 }, (_, i) => ({
      id: `m_${i}` as never, role: (i % 2 === 0 ? "user" : "assistant") as "user" | "assistant",
      source: { kind: i % 2 === 0 ? "user" : "model" } as never, content: [{ type: "text" as const, text: `Turn ${i}: ${"x".repeat(20_000)}` }],
    })),
    tools: Array.from({ length: 150 }, (_, i) => ({
      name: `mcp__svc_${i % 10}__tool_${i}`, description: `Tool ${i} description for workspace operations and structured records.`,
      parameters: { type: "object", properties: { id: { type: "string", description: "Target identifier" }, payload: { type: "string", description: "Payload content" } }, required: ["id"] },
    })),
  } as unknown as GenerateOptions;
  const route = { model: {} as never, replayFormat: "oma-messages-v1", maxRequestBodyBytes: 32 * 1024 * 1024 } as AiSdkRoute;
  for (let i = 0; i < 5; i++) await callOptions(opts, route);
  const timesMs: number[] = [];
  for (let i = 0; i < 50; i++) {
    const t0 = Bun.nanoseconds();
    await callOptions(opts, route);
    timesMs.push((Bun.nanoseconds() - t0) / 1e6);
  }
  console.log(`200K-ctx + 150-tools (0 images): p50=${percentile(timesMs, 0.5).toFixed(3)}ms p95=${percentile(timesMs, 0.95).toFixed(3)}ms p99=${percentile(timesMs, 0.99).toFixed(3)}ms`);
}

runBlindEval(new CatalogSnapshot(1, buildStandardCatalog()));
runScaleLatencyBench();
await runPromptAssemblyBench();
