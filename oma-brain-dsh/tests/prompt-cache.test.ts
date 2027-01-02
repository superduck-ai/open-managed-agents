import { createHash } from "node:crypto";
import { expect, spyOn, test } from "bun:test";
import { createAnthropic } from "@ai-sdk/anthropic";
import { createOpenAI } from "@ai-sdk/openai";
import { createOpenAICompatible } from "@ai-sdk/openai-compatible";
import { AttachmentId, ImageVariantId, type AttachmentStore, type ImageAttachmentRef } from "@deepseek-ai/dsh-attachment";
import { IMAGE_OFFLOAD_REQUIRED_CODE, MessageId, ToolCallId, type GenerateOptions } from "@deepseek-ai/dsh-llm";
import { callOptions, estimateJsonBytes, estimateJsonBytesUpperBound } from "../src/llm-ai-sdk/prompt.ts";
import type { AiSdkRoute } from "../src/llm-ai-sdk/route.ts";
import { responsesFetch } from "../src/responses-effort.ts";
import type { Payload } from "../src/json.ts";

type Backend = "messages" | "chat_completions" | "responses";

async function captureWireBody(backend: Backend, options: GenerateOptions): Promise<Payload> {
  let captured: Payload | undefined;
  const fetchImpl = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const raw = typeof init?.body === "string" ? init.body : input instanceof Request ? await input.clone().text() : "";
    captured = JSON.parse(raw) as Payload;
    return Response.json({ error: { message: "captured", type: "invalid_request_error" } }, { status: 400 });
  }) as typeof fetch;
  const model = backend === "messages"
    ? createAnthropic({ baseURL: "http://model.test/v1", authToken: "test", fetch: fetchImpl })(options.model)
    : backend === "responses"
      ? createOpenAI({ baseURL: "http://model.test/v1", apiKey: "test", fetch: responsesFetch(fetchImpl, options.reasoningEffort) }).responses(options.model)
      : createOpenAICompatible({
          name: "oma",
          baseURL: "http://model.test/v1",
          apiKey: "test",
          fetch: fetchImpl,
          transformRequestBody: ({ max_tokens: maxTokens, ...rest }) => maxTokens === undefined ? rest : { ...rest, max_completion_tokens: maxTokens },
        })(options.model);
  const route: AiSdkRoute = {
    model,
    replayFormat: backend === "messages" ? "oma-messages-v1" : backend === "responses" ? "oma-responses-v1" : "oma-chat-completions-v1",
    signedReasoning: backend === "messages",
    maxOutputTokens: 32_768,
    ...(backend === "messages" ? { providerOptions: { anthropic: { toolStreaming: false } } } : {}),
    ...(backend === "responses" ? { providerOptions: { openai: { store: false } } } : {}),
  };
  const call = await callOptions(options, route);
  try {
    const result = await model.doStream(call);
    await result.stream.cancel();
  } catch {
  }
  if (!captured) throw new Error(`${backend} did not post a JSON body`);
  return captured;
}

function countCacheControls(value: unknown): number {
  if (!value || typeof value !== "object") return 0;
  if (Array.isArray(value)) return value.reduce((sum, item) => sum + countCacheControls(item), 0);
  let count = 0;
  for (const [key, nested] of Object.entries(value as Record<string, unknown>)) {
    if (key === "cache_control" || key === "cacheControl") count += 1;
    count += countCacheControls(nested);
  }
  return count;
}

function stripCacheControls(value: unknown): unknown {
  if (!value || typeof value !== "object") return value;
  if (Array.isArray(value)) return value.map(stripCacheControls);
  const out: Record<string, unknown> = {};
  for (const [key, nested] of Object.entries(value as Record<string, unknown>)) {
    if (key === "cache_control" || key === "cacheControl") continue;
    out[key] = stripCacheControls(nested);
  }
  return out;
}

function sha256(value: unknown): string {
  return createHash("sha256").update(JSON.stringify(value)).digest("hex");
}

const sampleTools: NonNullable<GenerateOptions["tools"]> = [
  { name: "zeta", description: "Last tool", parameters: { type: "object", properties: { z: { type: "string" } } } },
  { name: "alpha", description: "First tool", parameters: { type: "object", properties: { a: { type: "string" } } } },
  { name: "beta", description: "Middle tool", parameters: { type: "object", properties: { b: { type: "number" } } } },
];

test("Anthropic wire JSON places ephemeral cache_control on sorted tools tail, system tail, and penultimate turn with <= 4 breakpoints", async () => {
  const baseSystem = "Stable platform and agent instructions.";
  const turn1Options: GenerateOptions = {
    provider: "oma",
    model: "claude-opus-5-5",
    system: baseSystem,
    tools: sampleTools,
    messages: [{ role: "user", content: [{ type: "text", text: "Turn 1 user prompt" }] }],
  };
  const turn1 = await captureWireBody("messages", turn1Options);
  expect(turn1.tools.map((tool: Payload) => tool.name)).toEqual(["alpha", "beta", "zeta"]);
  expect(turn1.tools[0].cache_control).toBeUndefined();
  expect(turn1.tools[1].cache_control).toBeUndefined();
  expect(turn1.tools[2].cache_control).toEqual({ type: "ephemeral" });
  expect(turn1.system).toEqual([{ type: "text", text: baseSystem, cache_control: { type: "ephemeral" } }]);
  expect(turn1.messages).toEqual([{ role: "user", content: [{ type: "text", text: "Turn 1 user prompt" }] }]);
  expect(countCacheControls(turn1)).toBe(2);

  const reorderedToolsTurn1 = await captureWireBody("messages", {
    ...turn1Options,
    tools: [sampleTools[1]!, sampleTools[2]!, sampleTools[0]!],
  });
  expect(JSON.stringify(reorderedToolsTurn1.tools)).toBe(JSON.stringify(turn1.tools));

  const turn2Options: GenerateOptions = {
    ...turn1Options,
    messages: [
      ...turn1Options.messages,
      {
        id: MessageId("a1"),
        role: "assistant",
        source: {
          kind: "model",
          provider: "oma",
          model: "claude-opus-5-5",
          replayState: { response: { format: "oma-messages-v1" }, blocks: [{ signature: "sig-1" }, {}] },
        },
        content: [
          { type: "reasoning", text: "step 1 thinking" },
          { type: "text", text: "Turn 1 assistant reply" },
        ],
      },
      { role: "user", content: [{ type: "text", text: "Turn 2 follow-up" }] },
    ],
  };
  const turn2 = await captureWireBody("messages", turn2Options);
  expect(countCacheControls(turn2)).toBe(3);
  expect(turn2.tools[2].cache_control).toEqual({ type: "ephemeral" });
  expect(turn2.system[0].cache_control).toEqual({ type: "ephemeral" });
  expect(turn2.messages[1].content[0]).toEqual({ type: "thinking", thinking: "step 1 thinking", signature: "sig-1" });
  expect(turn2.messages[1].content[1]).toEqual({ type: "text", text: "Turn 1 assistant reply", cache_control: { type: "ephemeral" } });
  expect(turn2.messages[2].content[0].cache_control).toBeUndefined();

  expect(sha256(stripCacheControls({ tools: turn2.tools, system: turn2.system, messages: turn2.messages.slice(0, 1) })))
    .toBe(sha256(stripCacheControls({ tools: turn1.tools, system: turn1.system, messages: turn1.messages })));
});

test("multi-turn tool loop maintains <= 4 breakpoints and byte-identical prefix across consecutive steps", async () => {
  const baseSystem = "Tool loop system prompt.";
  const steps: GenerateOptions["messages"][] = [];

  const m1: GenerateOptions["messages"] = [
    { role: "user", content: [{ type: "text", text: "Inspect repo and run checks" }] },
  ];
  steps.push(m1);

  const m2: GenerateOptions["messages"] = [
    ...m1,
    {
      id: MessageId("a1"),
      role: "assistant",
      source: {
        kind: "model",
        provider: "oma",
        model: "claude-opus-5-5",
        replayState: { response: { format: "oma-messages-v1" }, blocks: [{ signature: "sig-a1" }, {}, {}] },
      },
      content: [
        { type: "reasoning", text: "plan reads" },
        { type: "tool-call", id: ToolCallId("c1"), name: "alpha", arguments: '{"a":"file1"}' },
        { type: "tool-call", id: ToolCallId("c2"), name: "beta", arguments: '{"b":2}' },
      ],
    },
    { id: MessageId("t1"), role: "tool", toolCallId: ToolCallId("c1"), source: { kind: "tool", callId: ToolCallId("c1") }, content: [{ type: "text", text: "alpha output" }], isError: false },
    { id: MessageId("t2"), role: "tool", toolCallId: ToolCallId("c2"), source: { kind: "tool", callId: ToolCallId("c2") }, content: [{ type: "text", text: "beta output" }], isError: false },
  ];
  steps.push(m2);

  const m3: GenerateOptions["messages"] = [
    ...m2,
    {
      id: MessageId("a2"),
      role: "assistant",
      source: { kind: "model", provider: "oma", model: "claude-opus-5-5" },
      content: [
        { type: "text", text: "Running final tool" },
        { type: "tool-call", id: ToolCallId("c3"), name: "zeta", arguments: '{"z":"run"}' },
      ],
    },
    { id: MessageId("t3"), role: "tool", toolCallId: ToolCallId("c3"), source: { kind: "tool", callId: ToolCallId("c3") }, content: [{ type: "text", text: "zeta output" }], isError: false },
  ];
  steps.push(m3);

  const m4: GenerateOptions["messages"] = [
    ...m3,
    {
      id: MessageId("a3"),
      role: "assistant",
      source: { kind: "model", provider: "oma", model: "claude-opus-5-5" },
      content: [{ type: "text", text: "All checks passed." }],
    },
    { role: "user", content: [{ type: "text", text: "Now summarize the diff" }] },
  ];
  steps.push(m4);

  const bodies: Payload[] = [];
  for (const messages of steps) {
    bodies.push(await captureWireBody("messages", {
      provider: "oma",
      model: "claude-opus-5-5",
      system: baseSystem,
      tools: sampleTools,
      messages,
    }));
  }

  expect(countCacheControls(bodies[0])).toBe(2);
  expect(countCacheControls(bodies[1])).toBe(3);
  expect(countCacheControls(bodies[2])).toBe(3);
  expect(countCacheControls(bodies[3])).toBe(3);

  expect(bodies[1]!.messages[1].content[0].cache_control).toBeUndefined();
  expect(bodies[1]!.messages[1].content[1].cache_control).toBeUndefined();
  expect(bodies[1]!.messages[1].content[2]).toMatchObject({ type: "tool_use", id: "c2", cache_control: { type: "ephemeral" } });
  expect(bodies[1]!.messages[2].content.every((part: Payload) => part.cache_control === undefined)).toBe(true);

  expect(bodies[2]!.messages[1].content.every((part: Payload) => part.cache_control === undefined)).toBe(true);
  expect(bodies[2]!.messages[3].content[1]).toMatchObject({ type: "tool_use", id: "c3", cache_control: { type: "ephemeral" } });

  expect(bodies[3]!.messages[5].content[0]).toEqual({ type: "text", text: "All checks passed.", cache_control: { type: "ephemeral" } });
  expect(bodies[3]!.messages[6].content[0].cache_control).toBeUndefined();

  for (let i = 1; i < bodies.length; i++) {
    const prev = bodies[i - 1]!;
    const curr = bodies[i]!;
    const prevNormalized = stripCacheControls({ tools: prev.tools, system: prev.system, messages: prev.messages });
    const currPrefixNormalized = stripCacheControls({
      tools: curr.tools,
      system: curr.system,
      messages: curr.messages.slice(0, prev.messages.length),
    });
    expect(sha256(currPrefixNormalized)).toBe(sha256(prevNormalized));
  }
});

test("Anthropic history breakpoint handles thinking-only assistant turns, reordered tool_use blocks, empty system, and document metadata", async () => {
  const thinkingOnly = await captureWireBody("messages", {
    provider: "oma",
    model: "claude-opus-5-5",
    system: "   ",
    messages: [
      { role: "user", content: [{ type: "text", text: "First prompt" }] },
      {
        id: MessageId("think-only"),
        role: "assistant",
        source: {
          kind: "model",
          provider: "oma",
          model: "claude-opus-5-5",
          replayState: { response: { format: "oma-messages-v1" }, blocks: [{ signature: "sig-only" }] },
        },
        content: [{ type: "reasoning", text: "silent thought" }],
      },
      { role: "user", content: [{ type: "text", text: "Second prompt" }] },
    ],
  });
  expect(thinkingOnly.system[0].cache_control).toBeUndefined();
  expect(thinkingOnly.messages[1].content[0]).toEqual({ type: "thinking", thinking: "silent thought", signature: "sig-only" });
  expect(thinkingOnly.messages[0].content[0]).toEqual({ type: "text", text: "First prompt", cache_control: { type: "ephemeral" } });
  expect(countCacheControls(thinkingOnly)).toBe(1);

  const reorderedAssistant = await captureWireBody("messages", {
    provider: "oma",
    model: "claude-opus-5-5",
    messages: [
      { role: "user", content: [{ type: "text", text: "Start" }] },
      {
        id: MessageId("mixed"),
        role: "assistant",
        source: { kind: "model", provider: "oma", model: "claude-opus-5-5" },
        content: [
          { type: "tool-call", id: ToolCallId("c1"), name: "alpha", arguments: "{}" },
          { type: "text", text: "Trailing text" },
        ],
      },
      { id: MessageId("t1"), role: "tool", toolCallId: ToolCallId("c1"), source: { kind: "tool", callId: ToolCallId("c1") }, content: [{ type: "text", text: "done" }], isError: false },
    ],
  });
  expect(reorderedAssistant.messages[1].content).toEqual([
    { type: "text", text: "Trailing text" },
    { type: "tool_use", id: "c1", name: "alpha", input: {}, cache_control: { type: "ephemeral" } },
  ]);

  const docHistory = await captureWireBody("messages", {
    provider: "oma",
    model: "claude-opus-5-5",
    messages: [
      {
        role: "user",
        content: [{
          type: "oma-document",
          document: {
            source: { type: "text", data: "Doc content" },
            title: "Spec",
            context: "Reference",
            citations: { enabled: true },
          },
        } as unknown as GenerateOptions["messages"][number]["content"][number]],
      },
      {
        id: MessageId("a-doc"),
        role: "assistant",
        source: { kind: "model", provider: "oma", model: "claude-opus-5-5" },
        content: [{ type: "text", text: "Read it" }],
      },
    ],
  });
  expect(docHistory.messages[0].content[0]).toMatchObject({
    type: "document",
    title: "Spec",
    context: "Reference",
    citations: { enabled: true },
    cache_control: { type: "ephemeral" },
  });
  expect(countCacheControls(docHistory)).toBe(1);
});

test.each(["responses", "chat_completions"] as const)("%s backend receives zero Anthropic cache_control fields", async (backend) => {
  const body = await captureWireBody(backend, {
    provider: "oma",
    model: backend === "responses" ? "gpt-5.4" : "glm-5.3-flash",
    system: "System instructions",
    tools: sampleTools,
    messages: [
      { role: "user", content: [{ type: "text", text: "Turn 1" }] },
      {
        id: MessageId("a1"),
        role: "assistant",
        source: { kind: "model", provider: "oma", model: "other" },
        content: [{ type: "text", text: "Reply 1" }],
      },
      { role: "user", content: [{ type: "text", text: "Turn 2" }] },
    ],
  });
  expect(countCacheControls(body)).toBe(0);
  expect(JSON.stringify(body)).not.toContain("cache_control");
  expect(JSON.stringify(body)).not.toContain("cacheControl");
});

test("0-image callOptions bypasses JSON.stringify completely", async () => {
  const model = createAnthropic({ baseURL: "http://model.test/v1", authToken: "test" })("claude-opus-5-5");
  const route: AiSdkRoute = {
    model,
    replayFormat: "oma-messages-v1",
    maxRequestBodyBytes: 32 * 1024 * 1024,
  };
  const spy = spyOn(JSON, "stringify");
  try {
    await callOptions({
      provider: "oma",
      model: "claude-opus-5-5",
      system: "x".repeat(10_000),
      tools: sampleTools,
      messages: [
        { role: "user", content: [{ type: "text", text: "hello ".repeat(5_000) }] },
        { id: MessageId("a1"), role: "assistant", source: { kind: "model", provider: "oma", model: "claude-opus-5-5" }, content: [{ type: "text", text: "reply" }] },
        { role: "user", content: [{ type: "text", text: "follow up" }] },
      ],
    }, route);
    expect(spy).toHaveBeenCalledTimes(0);
  } finally {
    spy.mockRestore();
  }
});

test("multi-image callOptions reads unique attachments in parallel while preserving order and enforcing request byte budget", async () => {
  const model = createAnthropic({ baseURL: "http://model.test/v1", authToken: "test" })("claude-opus-5-5");
  const route: AiSdkRoute = {
    model,
    replayFormat: "oma-messages-v1",
    maxRequestBodyBytes: 32 * 1024 * 1024,
  };
  const ids = ["a", "b", "c", "d"].map((hex) => AttachmentId(`sha256:${hex.repeat(64)}`));
  let inFlight = 0;
  let maxInFlight = 0;
  const started: string[] = [];
  const gate = Promise.withResolvers<void>();
  const attachments = {
    async readImageRequest(ref: ImageAttachmentRef) {
      started.push(ref.attachmentId);
      inFlight += 1;
      maxInFlight = Math.max(maxInFlight, inFlight);
      if (started.length === ids.length) gate.resolve();
      await gate.promise;
      inFlight -= 1;
      const byteVal = ref.attachmentId.charCodeAt(7);
      return {
        attachment: ref,
        variantId: ImageVariantId(`v_${ref.attachmentId}`),
        data: new Uint8Array([byteVal, byteVal + 1, byteVal + 2]),
        mediaType: ref.mediaType,
        bytes: 3,
        width: 1,
        height: 1,
        depth: "uchar" as const,
        space: "srgb" as const,
        hasAlpha: false,
      };
    },
  } as unknown as AttachmentStore;

  const imgBlock = (attachmentId: ReturnType<typeof AttachmentId>) => ({
    type: "image" as const,
    attachment: { attachmentId, mediaType: "image/png" as const, bytes: 3, width: 1, height: 1 },
  });

  const call = await callOptions({
    provider: "oma",
    model: "claude-opus-5-5",
    messages: [{
      role: "user",
      content: [imgBlock(ids[0]!), imgBlock(ids[1]!), imgBlock(ids[0]!), imgBlock(ids[2]!), imgBlock(ids[3]!)],
    }],
  }, route, attachments);

  expect(maxInFlight).toBe(4);
  expect(started).toEqual(ids);
  const userMessage = call.prompt[0];
  if (!userMessage || userMessage.role !== "user") throw new Error("Expected user message");
  const firstBytes = userMessage.content.map((part) => {
    if (part.type !== "file" || part.data.type !== "data" || !(part.data.data instanceof Uint8Array)) throw new Error("Expected Uint8Array file part");
    return part.data.data[0];
  });
  expect(firstBytes).toEqual([
    ids[0]!.charCodeAt(7),
    ids[1]!.charCodeAt(7),
    ids[0]!.charCodeAt(7),
    ids[2]!.charCodeAt(7),
    ids[3]!.charCodeAt(7),
  ]);

  const tightRoute: AiSdkRoute = { ...route, maxRequestBodyBytes: 128 * 1024 + 100 };
  const immediateAttachments = {
    async readImageRequest(ref: ImageAttachmentRef) {
      return {
        attachment: ref,
        variantId: ImageVariantId(`v_${ref.attachmentId}`),
        data: new Uint8Array(600),
        mediaType: ref.mediaType,
        bytes: 600,
        width: 1,
        height: 1,
        depth: "uchar" as const,
        space: "srgb" as const,
        hasAlpha: false,
      };
    },
  } as unknown as AttachmentStore;
  await expect(callOptions({
    provider: "oma",
    model: "claude-opus-5-5",
    messages: [{ role: "user", content: [{ type: "text", text: "y".repeat(500) }, imgBlock(ids[0]!)] }],
  }, tightRoute, immediateAttachments)).rejects.toMatchObject({ code: IMAGE_OFFLOAD_REQUIRED_CODE, failure: { offloadImages: 1 } });
});

test("estimateJsonBytes matches Buffer.byteLength(JSON.stringify(..., base64Replacer)) bit-for-bit", () => {
  const replacer = (_key: string, value: unknown) => value instanceof Uint8Array ? Buffer.from(value).toString("base64") : value;
  const cases: unknown[] = [
    null,
    true,
    false,
    0,
    -0,
    42,
    -3.1415926535,
    NaN,
    Infinity,
    "",
    "plain ascii 1234567890",
    "quotes \" and backslash \\ and controls \b\f\n\r\t\x00\x07\x1f",
    "utf8 2-byte: café ñ Ω; 3-byte: 中文 日本語 한국어 €",
    "4-byte emoji: 🚀🔥👨‍👩‍👧‍👦 and lone surrogates: \ud800 \udfff \ud83d",
    new Uint8Array(0),
    new Uint8Array(1),
    new Uint8Array(2),
    new Uint8Array(3),
    new Uint8Array(4),
    new Uint8Array(17),
    new Uint8Array(1024),
    new URL("https://example.com/path?a=1&b=%E4%B8%AD"),
    [1, undefined, "two", null, () => {}, Symbol("x"), { nested: true }],
    {
      prompt: [
        { role: "system", content: "System with \"quotes\"\n中文 🚀" },
        {
          role: "user",
          content: [
            { type: "text", text: "look at this image" },
            { type: "file", mediaType: "image/png", data: { type: "data", data: new Uint8Array(1337) } },
            { type: "file", mediaType: "application/pdf", data: { type: "url", url: new URL("https://files.example.test/doc.pdf") } },
          ],
          ignored: undefined,
          fn: () => {},
        },
      ],
      tools: sampleTools,
    },
  ];
  for (const sample of cases) {
    const expected = Buffer.byteLength(JSON.stringify(sample, replacer));
    expect(estimateJsonBytes(sample)).toBe(expected);
    expect(estimateJsonBytesUpperBound(sample)).toBeGreaterThanOrEqual(expected);
  }
});
