import { execFileSync } from "node:child_process";
import { unlinkSync, writeFileSync } from "node:fs";
import { join, resolve } from "node:path";
import { heapStats } from "bun:jsc";
import { createAnthropic } from "@ai-sdk/anthropic";
import { AttachmentId, ImageVariantId, type AttachmentStore, type ImageAttachmentRef } from "@deepseek-ai/dsh-attachment";
import { MessageId, ToolCallId, type ContentBlock, type GenerateOptions } from "@deepseek-ai/dsh-llm";
import { callOptions as optimizedCallOptions } from "../src/llm-ai-sdk/prompt.ts";
import type { AiSdkRoute } from "../src/llm-ai-sdk/route.ts";

const baseRef = process.argv[2] ?? "origin/main";
const baselineSrc = execFileSync("git", ["show", `${baseRef}:oma-brain-dsh/src/llm-ai-sdk/prompt.ts`], { encoding: "utf8" });
const baselinePath = join(resolve(import.meta.dir, "../src/llm-ai-sdk"), `.baseline-prompt-${process.pid}.tmp.ts`);
writeFileSync(baselinePath, baselineSrc);

try {
  const baselineModule = await import(baselinePath) as { callOptions: typeof optimizedCallOptions };
  const baselineCallOptions = baselineModule.callOptions;

  const model = createAnthropic({ baseURL: "http://model.test/v1", authToken: "test" })("claude-opus-5-5");
  const baseRoute: AiSdkRoute = {
    model,
    replayFormat: "oma-messages-v1",
    maxRequestBodyBytes: 32 * 1024 * 1024,
    signedReasoning: true,
    maxOutputTokens: 32_768,
    providerOptions: { anthropic: { toolStreaming: false } },
  };

  const tools: NonNullable<GenerateOptions["tools"]> = Array.from({ length: 30 }, (_, i) => ({
    name: `tool_${String(i).padStart(2, "0")}`,
    description: `Deterministic benchmark tool ${i} for prompt assembly evaluation. `.repeat(3),
    parameters: {
      type: "object",
      properties: {
        path: { type: "string", description: "Absolute target path inside sandbox" },
        limit: { type: "integer", description: "Maximum number of lines" },
        pattern: { type: "string", description: "Regex pattern to match" },
      },
      required: ["path"],
    },
  }));

  function buildPayload(targetBytes: number, imageCount: number): GenerateOptions {
    const system = "Platform and agent rules for long-horizon coding tasks. ".repeat(120);
    const messages: GenerateOptions["messages"] = [];
    const chunkText = 'const entry = { path: "/workspace/src/module.ts", ok: true, note: "line\\nwith\\tquotes" };\n'.repeat(40);
    const turns = Math.max(2, Math.floor((targetBytes - system.length) / (chunkText.length * 2)));
    for (let i = 0; i < turns; i++) {
      messages.push({ role: "user", content: [{ type: "text", text: `Turn ${i}: ${chunkText}` }] });
      const callId = ToolCallId(`call_${i}`);
      messages.push({
        id: MessageId(`a_${i}`),
        role: "assistant",
        source: { kind: "model", provider: "oma", model: "claude-opus-5-5" },
        content: [{ type: "tool-call", id: callId, name: "tool_00", arguments: '{"path":"/workspace/src/module.ts"}' }],
      });
      const content: ContentBlock[] = [{ type: "text", text: chunkText }];
      if (i === turns - 1 && imageCount > 0) {
        for (let k = 0; k < imageCount; k++) {
          const hex = k.toString(16);
          content.push({
            type: "image",
            attachment: {
              attachmentId: AttachmentId(`sha256:${hex.repeat(64)}`),
              mediaType: "image/png",
              bytes: 256 * 1024,
              width: 1024,
              height: 1024,
            },
          });
        }
      }
      messages.push({
        id: MessageId(`t_${i}`),
        role: "tool",
        toolCallId: callId,
        source: { kind: "tool", callId },
        content,
        isError: false,
      });
    }
    return { provider: "oma", model: "claude-opus-5-5", system, tools, messages };
  }

  const imageBuffers = new Map<string, Uint8Array>();
  for (let k = 0; k < 8; k++) {
    const buf = new Uint8Array(256 * 1024);
    buf.fill(k + 1);
    imageBuffers.set(`sha256:${k.toString(16).repeat(64)}`, buf);
  }

  function makeAttachments(readDelayMs: number): AttachmentStore {
    return {
      async readImageRequest(ref: ImageAttachmentRef) {
        if (readDelayMs > 0) await Bun.sleep(readDelayMs);
        const data = imageBuffers.get(ref.attachmentId) ?? new Uint8Array(256 * 1024);
        return {
          attachment: ref,
          variantId: ImageVariantId(`v_${ref.attachmentId}`),
          data,
          mediaType: ref.mediaType,
          bytes: data.byteLength,
          width: ref.width,
          height: ref.height,
          depth: "uchar" as const,
          space: "srgb" as const,
          hasAlpha: false,
        };
      },
    } as unknown as AttachmentStore;
  }

  function percentile(sorted: number[], p: number): number {
    const idx = Math.min(sorted.length - 1, Math.floor(sorted.length * p));
    return sorted[idx]!;
  }

  async function measureBlock(
    fn: typeof optimizedCallOptions,
    opts: GenerateOptions,
    route: AiSdkRoute,
    attachments: AttachmentStore | undefined,
    iters: number,
  ): Promise<{ samples: number[]; peakHeapDeltaKB: number }> {
    Bun.gc(true);
    const beforeHeap = heapStats().heapSize;
    let peakHeap = beforeHeap;
    const samples: number[] = [];
    for (let i = 0; i < iters; i++) {
      const t0 = performance.now();
      await fn(opts, route, attachments);
      samples.push(performance.now() - t0);
      const cur = heapStats().heapSize;
      if (cur > peakHeap) peakHeap = cur;
    }
    return {
      samples,
      peakHeapDeltaKB: (peakHeap - beforeHeap) / 1024,
    };
  }

  interface Scenario {
    name: string;
    targetBytes: number;
    images: number;
    readDelayMs: number;
    maxRequestBodyBytes?: number;
    itersPerBlock: number;
    warmup: number;
  }

  const scenarios: Scenario[] = [
    { name: "50K-tok (~200KB) | 0 images", targetBytes: 200_000, images: 0, readDelayMs: 0, itersPerBlock: 50, warmup: 25 },
    { name: "200K-tok (~800KB) | 0 images", targetBytes: 800_000, images: 0, readDelayMs: 0, itersPerBlock: 30, warmup: 20 },
    { name: "50K-tok (~200KB) | 4x256KB images (0ms I/O)", targetBytes: 200_000, images: 4, readDelayMs: 0, itersPerBlock: 25, warmup: 10 },
    { name: "200K-tok (~800KB) | 4x256KB images (0ms I/O)", targetBytes: 800_000, images: 4, readDelayMs: 0, itersPerBlock: 20, warmup: 10 },
    { name: "200K-tok (~800KB) | 4x256KB images (tight 2.6MB cap, exact fallback)", targetBytes: 800_000, images: 4, readDelayMs: 0, maxRequestBodyBytes: 2_600_000, itersPerBlock: 15, warmup: 8 },
    { name: "200K-tok (~800KB) | 4x256KB images (2ms/img I/O)", targetBytes: 800_000, images: 4, readDelayMs: 2, itersPerBlock: 10, warmup: 4 },
  ];

  console.log(`ABBA Benchmark: baseline (${baseRef}) vs optimized (HEAD) on Bun ${Bun.version}`);
  console.log("| Scenario | Baseline p50 (ms) | Optimized p50 (ms) | Speedup (p50) | Baseline p95 (ms) | Optimized p95 (ms) | Peak Heap Δ Base (KB) | Peak Heap Δ Opt (KB) |");
  console.log("|---|---:|---:|---:|---:|---:|---:|---:|");

  for (const s of scenarios) {
    const opts = buildPayload(s.targetBytes, s.images);
    const route = s.maxRequestBodyBytes ? { ...baseRoute, maxRequestBodyBytes: s.maxRequestBodyBytes } : baseRoute;
    const attachments = s.images > 0 ? makeAttachments(s.readDelayMs) : undefined;
    for (let i = 0; i < s.warmup; i++) {
      await baselineCallOptions(opts, route, attachments);
      await optimizedCallOptions(opts, route, attachments);
    }
    const a1 = await measureBlock(baselineCallOptions, opts, route, attachments, s.itersPerBlock);
    const b1 = await measureBlock(optimizedCallOptions, opts, route, attachments, s.itersPerBlock);
    const b2 = await measureBlock(optimizedCallOptions, opts, route, attachments, s.itersPerBlock);
    const a2 = await measureBlock(baselineCallOptions, opts, route, attachments, s.itersPerBlock);

    const aSamples = [...a1.samples, ...a2.samples].sort((x, y) => x - y);
    const bSamples = [...b1.samples, ...b2.samples].sort((x, y) => x - y);
    const aP50 = percentile(aSamples, 0.5);
    const bP50 = percentile(bSamples, 0.5);
    const aP95 = percentile(aSamples, 0.95);
    const bP95 = percentile(bSamples, 0.95);
    const peakA = Math.max(a1.peakHeapDeltaKB, a2.peakHeapDeltaKB);
    const peakB = Math.max(b1.peakHeapDeltaKB, b2.peakHeapDeltaKB);
    const speedup = aP50 / Math.max(bP50, 0.0001);
    console.log(
      `| ${s.name} | ${aP50.toFixed(3)} | ${bP50.toFixed(3)} | ${speedup.toFixed(1)}x | ${aP95.toFixed(3)} | ${bP95.toFixed(3)} | ${peakA.toFixed(0)} | ${peakB.toFixed(0)} |`,
    );
  }
} finally {
  try { unlinkSync(baselinePath); } catch {}
}
