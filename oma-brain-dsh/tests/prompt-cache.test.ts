import { expect, spyOn, test } from "bun:test";
import { AttachmentId, ImageVariantId, type AttachmentStore, type ImageAttachmentRef } from "@deepseek-ai/dsh-attachment";
import { IMAGE_OFFLOAD_REQUIRED_CODE, MessageId, ToolCallId, type AssistantMessage, type ContentBlock, type GenerateOptions, type ToolResultMessage } from "@deepseek-ai/dsh-llm";
import { SessionId } from "@deepseek-ai/dsh-session";
import { OmaApi } from "../src/api.ts";
import { callOptions, estimateJsonBytes, estimateJsonBytesUpperBound } from "../src/llm-ai-sdk/prompt.ts";
import { omaRoute } from "../src/model-provider.ts";
import type { Payload } from "../src/json.ts";
import { assignment } from "./backend.ts";

type Backend = "messages" | "chat_completions" | "responses";

function createRoute(backend: Backend, onBody?: (body: Payload) => void) {
  const api = new OmaApi("http://model.test", (async (_input, init) => {
    onBody?.(JSON.parse(String(init?.body)) as Payload);
    return Response.json({ error: { message: "captured", type: "invalid_request_error" } }, { status: 400 });
  }) as typeof fetch);
  const a = assignment();
  a.launch.models!["test-model"] = { id: "test-model", api_backend: backend };
  api.assignments.set(a.session_id, a);
  const base = { provider: "oma", model: "test-model", sessionId: SessionId(a.session_id) } as const;
  return { base, route: (options: Omit<GenerateOptions, "provider" | "model" | "sessionId">) => omaRoute(api, { ...base, ...options }) };
}

async function captureWireBody(backend: Backend, options: Omit<GenerateOptions, "provider" | "model" | "sessionId">): Promise<Payload> {
  let captured: Payload | undefined;
  const { base, route } = createRoute(backend, body => { captured = body; });
  const resolved = route(options);
  const call = await callOptions({ ...base, ...options }, resolved);
  try { await (await resolved.model.doStream(call)).stream.cancel(); } catch {}
  if (!captured) throw new Error(`${backend} did not post a JSON body`);
  return captured;
}

const countCacheControls = (value: unknown): number =>
  (JSON.stringify(value).match(/"cache(?:_c|C)ontrol":/g) ?? []).length;

const normalizedJson = (value: unknown): string =>
  JSON.stringify(value, (key, nested) => key === "cache_control" || key === "cacheControl" ? undefined : nested);

const sampleTools: NonNullable<GenerateOptions["tools"]> = [
  { name: "zeta", description: "Last tool", parameters: { type: "object", properties: { z: { type: "string" } } } },
  { name: "alpha", description: "First tool", parameters: { type: "object", properties: { a: { type: "string" } } } },
  { name: "beta", description: "Middle tool", parameters: { type: "object", properties: { b: { type: "number" } } } },
];

const userMsg = (text: string) => ({ role: "user" as const, content: [{ type: "text" as const, text }] });

const assistantMsg = (id: string, content: AssistantMessage["content"], blocks?: Record<string, string>[]): AssistantMessage => ({
  id: MessageId(id), role: "assistant", content,
  source: { kind: "model", provider: "oma", model: "test-model", ...(blocks ? { replayState: { response: { format: "oma-messages-v1" }, blocks } } : {}) },
});

const toolMsg = (id: string, callId: string, text: string): ToolResultMessage => ({
  id: MessageId(id), role: "tool", toolCallId: ToolCallId(callId),
  source: { kind: "tool", callId: ToolCallId(callId) }, content: [{ type: "text", text }], isError: false,
});

const imgBlock = (hex: string, bytes = 3) => ({
  type: "image" as const,
  attachment: { attachmentId: AttachmentId(`sha256:${hex.repeat(64)}`), mediaType: "image/png" as const, bytes, width: 1, height: 1 },
});

function imageFixture(bytes: number, onRead?: (ref: ImageAttachmentRef, signal?: AbortSignal) => Promise<void> | void): AttachmentStore {
  return {
    async readImageRequest(ref: ImageAttachmentRef, _target: unknown, signal?: AbortSignal) {
      await onRead?.(ref, signal);
      const data = new Uint8Array(bytes);
      if (bytes > 0) data[0] = ref.attachmentId.charCodeAt(7);
      return {
        attachment: ref, variantId: ImageVariantId(`v_${ref.attachmentId}`), data, mediaType: ref.mediaType,
        bytes, width: 1, height: 1, depth: "uchar" as const, space: "srgb" as const, hasAlpha: false,
      };
    },
  } as unknown as AttachmentStore;
}

test("Anthropic wire JSON places ephemeral cache_control on sorted tools tail, system tail, and penultimate turn with <= 4 breakpoints", async () => {
  const baseSystem = "Stable platform and agent instructions.";
  const turn1Options = { system: baseSystem, tools: sampleTools, messages: [userMsg("Turn 1 user prompt")] };
  const turn1 = await captureWireBody("messages", turn1Options);
  expect(turn1.tools.map((tool: Payload) => tool.name)).toEqual(["alpha", "beta", "zeta"]);
  expect(turn1.tools.map((tool: Payload) => tool.cache_control)).toEqual([undefined, undefined, { type: "ephemeral" }]);
  expect(turn1.system).toEqual([{ type: "text", text: baseSystem, cache_control: { type: "ephemeral" } }]);
  expect(turn1.messages).toEqual([{ role: "user", content: [{ type: "text", text: "Turn 1 user prompt" }] }]);
  expect(countCacheControls(turn1)).toBe(2);

  const reordered = await captureWireBody("messages", { ...turn1Options, tools: [sampleTools[1]!, sampleTools[2]!, sampleTools[0]!] });
  expect(JSON.stringify(reordered.tools)).toBe(JSON.stringify(turn1.tools));

  const turn2 = await captureWireBody("messages", {
    ...turn1Options,
    messages: [
      ...turn1Options.messages,
      assistantMsg("a1", [{ type: "reasoning", text: "step 1 thinking" }, { type: "text", text: "Turn 1 assistant reply" }], [{ signature: "sig-1" }, {}]),
      userMsg("Turn 2 follow-up"),
    ],
  });
  expect(countCacheControls(turn2)).toBe(3);
  expect(turn2.tools[2].cache_control).toEqual({ type: "ephemeral" });
  expect(turn2.system[0].cache_control).toEqual({ type: "ephemeral" });
  expect(turn2.messages[1].content).toEqual([
    { type: "thinking", thinking: "step 1 thinking", signature: "sig-1" },
    { type: "text", text: "Turn 1 assistant reply", cache_control: { type: "ephemeral" } },
  ]);
  expect(turn2.messages[2].content[0].cache_control).toBeUndefined();
  expect(normalizedJson({ tools: turn2.tools, system: turn2.system, messages: turn2.messages.slice(0, 1) }))
    .toBe(normalizedJson({ tools: turn1.tools, system: turn1.system, messages: turn1.messages }));
});

test("multi-turn tool loop maintains <= 4 breakpoints and byte-identical prefix across consecutive steps", async () => {
  const m1: GenerateOptions["messages"] = [userMsg("Inspect repo and run checks")];
  const m2: GenerateOptions["messages"] = [
    ...m1,
    assistantMsg("a1", [
      { type: "reasoning", text: "plan reads" },
      { type: "tool-call", id: ToolCallId("c1"), name: "alpha", arguments: '{"a":"file1"}' },
      { type: "tool-call", id: ToolCallId("c2"), name: "beta", arguments: '{"b":2}' },
    ], [{ signature: "sig-a1" }, {}, {}]),
    toolMsg("t1", "c1", "alpha output"),
    toolMsg("t2", "c2", "beta output"),
  ];
  const m3: GenerateOptions["messages"] = [
    ...m2,
    assistantMsg("a2", [{ type: "text", text: "Running final tool" }, { type: "tool-call", id: ToolCallId("c3"), name: "zeta", arguments: '{"z":"run"}' }]),
    toolMsg("t3", "c3", "zeta output"),
  ];
  const m4: GenerateOptions["messages"] = [...m3, assistantMsg("a3", [{ type: "text", text: "All checks passed." }]), userMsg("Now summarize the diff")];

  const bodies: Payload[] = [];
  for (const messages of [m1, m2, m3, m4]) {
    bodies.push(await captureWireBody("messages", { system: "Tool loop system prompt.", tools: sampleTools, messages }));
  }
  expect(bodies.map(countCacheControls)).toEqual([2, 3, 3, 3]);
  expect(bodies[1]!.messages[1].content.map((part: Payload) => part.cache_control)).toEqual([undefined, undefined, { type: "ephemeral" }]);
  expect(bodies[1]!.messages[1].content[2]).toMatchObject({ type: "tool_use", id: "c2" });
  expect(bodies[1]!.messages[2].content.every((part: Payload) => part.cache_control === undefined)).toBe(true);
  expect(bodies[2]!.messages[1].content.every((part: Payload) => part.cache_control === undefined)).toBe(true);
  expect(bodies[2]!.messages[3].content[1]).toMatchObject({ type: "tool_use", id: "c3", cache_control: { type: "ephemeral" } });
  expect(bodies[3]!.messages[5].content[0]).toEqual({ type: "text", text: "All checks passed.", cache_control: { type: "ephemeral" } });
  expect(bodies[3]!.messages[6].content[0].cache_control).toBeUndefined();

  for (let i = 1; i < bodies.length; i++) {
    const prev = bodies[i - 1]!;
    const curr = bodies[i]!;
    expect(normalizedJson({ tools: curr.tools, system: curr.system, messages: curr.messages.slice(0, prev.messages.length) }))
      .toBe(normalizedJson({ tools: prev.tools, system: prev.system, messages: prev.messages }));
  }
});

test("Anthropic history breakpoint handles thinking-only, whitespace text, reordered/split assistant turns, and document metadata", async () => {
  const thinkingAndWhitespace = await captureWireBody("messages", {
    system: "   ",
    messages: [
      { role: "user", content: [{ type: "text", text: "First prompt" }, { type: "text", text: "   " }] },
      assistantMsg("think-only", [{ type: "reasoning", text: "silent thought" }], [{ signature: "sig-only" }]),
      userMsg("Second prompt"),
    ],
  });
  expect(thinkingAndWhitespace.system[0].cache_control).toBeUndefined();
  expect(thinkingAndWhitespace.messages[0].content).toEqual([
    { type: "text", text: "First prompt", cache_control: { type: "ephemeral" } },
    { type: "text", text: "   " },
  ]);
  expect(thinkingAndWhitespace.messages[1].content[0]).toEqual({ type: "thinking", thinking: "silent thought", signature: "sig-only" });
  expect(countCacheControls(thinkingAndWhitespace)).toBe(1);

  const reorderedExpected = [
    { type: "text", text: "Trailing text" },
    { type: "tool_use", id: "c1", name: "alpha", input: {}, cache_control: { type: "ephemeral" } },
  ];
  const reorderedSingle = await captureWireBody("messages", {
    messages: [
      userMsg("Start"),
      assistantMsg("mixed", [{ type: "tool-call", id: ToolCallId("c1"), name: "alpha", arguments: "{}" }, { type: "text", text: "Trailing text" }]),
      toolMsg("t1", "c1", "done"),
    ],
  });
  expect(reorderedSingle.messages[1].content).toEqual(reorderedExpected);

  const splitAdjacent = await captureWireBody("messages", {
    messages: [
      userMsg("Start"),
      assistantMsg("split-1", [{ type: "tool-call", id: ToolCallId("c1"), name: "alpha", arguments: "{}" }]),
      assistantMsg("split-2", [{ type: "text", text: "Trailing text" }]),
      toolMsg("t1", "c1", "done"),
    ],
  });
  expect(splitAdjacent.messages[1].content).toEqual(reorderedExpected);

  const splitWithReasoning = await captureWireBody("messages", {
    messages: [
      userMsg("Start"),
      assistantMsg("split-r1", [{ type: "tool-call", id: ToolCallId("c1"), name: "alpha", arguments: "{}" }]),
      assistantMsg("split-r2", [{ type: "reasoning", text: "between" }, { type: "text", text: "After thought" }], [{ signature: "sig-b" }, {}]),
      toolMsg("t1", "c1", "done"),
    ],
  });
  expect(splitWithReasoning.messages[1].content).toEqual([
    { type: "tool_use", id: "c1", name: "alpha", input: {} },
    { type: "thinking", thinking: "between", signature: "sig-b" },
    { type: "text", text: "After thought", cache_control: { type: "ephemeral" } },
  ]);

  const docHistory = await captureWireBody("messages", {
    messages: [
      { role: "user", content: [{ type: "oma-document", document: { source: { type: "text", data: "Doc content" }, title: "Spec", context: "Reference", citations: { enabled: true } } } as unknown as ContentBlock] },
      assistantMsg("a-doc", [{ type: "text", text: "Read it" }]),
    ],
  });
  expect(docHistory.messages[0].content[0]).toMatchObject({
    type: "document", title: "Spec", context: "Reference", citations: { enabled: true }, cache_control: { type: "ephemeral" },
  });
  expect(countCacheControls(docHistory)).toBe(1);
});

test.each(["responses", "chat_completions"] as const)("%s backend receives zero cache_control fields and preserves tool order", async backend => {
  const body = await captureWireBody(backend, {
    system: "System instructions",
    tools: sampleTools,
    messages: [userMsg("Turn 1"), assistantMsg("a1", [{ type: "text", text: "Reply 1" }]), userMsg("Turn 2")],
  });
  expect(countCacheControls(body)).toBe(0);
  expect(JSON.stringify(body)).not.toContain("cache_control");
  expect(JSON.stringify(body)).not.toContain("cacheControl");
  expect(body.tools.map((tool: Payload) => backend === "responses" ? tool.name : tool.function.name)).toEqual(["zeta", "alpha", "beta"]);
});

test("0-image callOptions bypasses JSON.stringify completely", async () => {
  const { base, route } = createRoute("messages");
  const options = {
    system: "x".repeat(10_000),
    tools: sampleTools,
    messages: [userMsg("hello ".repeat(5_000)), assistantMsg("a1", [{ type: "text", text: "reply" }]), userMsg("follow up")],
  };
  const spy = spyOn(JSON, "stringify");
  try {
    await callOptions({ ...base, ...options }, route(options));
    expect(spy).toHaveBeenCalledTimes(0);
  } finally {
    spy.mockRestore();
  }
});

test("multi-image callOptions bounds parallel unique reads, preserves order, cancels slow siblings on failure, and enforces request byte budget", async () => {
  const { base, route } = createRoute("messages");
  const hexes = ["a", "b", "c", "d", "e", "f"];
  let inFlight = 0;
  let maxInFlight = 0;
  const started: string[] = [];
  const gate = Promise.withResolvers<void>();
  const boundedStore = imageFixture(3, async ref => {
    started.push(ref.attachmentId);
    maxInFlight = Math.max(maxInFlight, ++inFlight);
    if (started.length === 4) gate.resolve();
    await gate.promise;
    inFlight -= 1;
  });

  const blocks = [imgBlock("a"), imgBlock("b"), imgBlock("a"), imgBlock("c"), imgBlock("d"), imgBlock("e"), imgBlock("f")];
  const resolved = route({ messages: [] });
  const call = await callOptions({ ...base, messages: [{ role: "user", content: blocks }] }, resolved, boundedStore);
  expect(maxInFlight).toBe(4);
  expect(started).toEqual(hexes.map(hex => imgBlock(hex).attachment.attachmentId));
  const userMessage = call.prompt[0];
  if (!userMessage || userMessage.role !== "user") throw new Error("Expected user message");
  expect(userMessage.content.map(part => {
    if (part.type !== "file" || part.data.type !== "data" || !(part.data.data instanceof Uint8Array)) throw new Error("Expected Uint8Array file part");
    return part.data.data[0];
  })).toEqual(["a", "b", "a", "c", "d", "e", "f"].map(hex => hex.charCodeAt(0)));

  let siblingAborted = false;
  const fastFailStarted: string[] = [];
  const abortingStore = imageFixture(3, async (ref, signal) => {
    fastFailStarted.push(ref.attachmentId);
    if (ref.attachmentId.startsWith("sha256:bbbb")) throw new Error("fast failure B");
    await new Promise<void>((_, reject) => {
      const onAbort = () => { siblingAborted = true; reject(signal!.reason); };
      if (signal?.aborted) onAbort();
      else signal?.addEventListener("abort", onAbort, { once: true });
    });
  });
  await expect(callOptions(
    { ...base, messages: [{ role: "user", content: [imgBlock("a"), imgBlock("b"), imgBlock("c"), imgBlock("d"), imgBlock("e")] }] },
    resolved, abortingStore,
  )).rejects.toThrow("fast failure B");
  expect(siblingAborted).toBe(true);
  expect(fastFailStarted).not.toContain(imgBlock("e").attachment.attachmentId);

  const deterministicStore = imageFixture(3, async ref => {
    if (ref.attachmentId.startsWith("sha256:bbbb")) throw new Error("fast failure B");
    await Bun.sleep(15);
    throw new Error("slow failure A");
  });
  await expect(callOptions({ ...base, messages: [{ role: "user", content: [imgBlock("a"), imgBlock("b")] }] }, resolved, deterministicStore))
    .rejects.toThrow("slow failure A");

  await expect(callOptions(
    { ...base, messages: [{ role: "user", content: [{ type: "text", text: "y".repeat(500) }, imgBlock("a", 600)] }] },
    { ...resolved, maxRequestBodyBytes: 128 * 1024 + 100 }, imageFixture(600),
  )).rejects.toMatchObject({ code: IMAGE_OFFLOAD_REQUIRED_CODE, failure: { offloadImages: 1 } });
});

test("estimateJsonBytes matches Buffer.byteLength(JSON.stringify(..., base64Replacer)) on JSON, URL, and plain Uint8Array inputs", () => {
  const replacer = (_key: string, value: unknown) => value instanceof Uint8Array ? Buffer.from(value).toString("base64") : value;
  const cases: unknown[] = [
    null, true, false, 0, -0, 42, -3.1415926535, NaN, Infinity, "",
    "plain ascii 1234567890", "quotes \" and backslash \\ and controls \b\f\n\r\t\x00\x07\x1f",
    "utf8 2-byte: café ñ Ω; 3-byte: 中文 日本語 한국어 €",
    "4-byte emoji: 🚀🔥👨‍👩‍👧‍👦 and lone surrogates: \ud800 \udfff \ud83d",
    new Uint8Array(0), new Uint8Array(1), new Uint8Array(2), new Uint8Array(3), new Uint8Array(4), new Uint8Array(17), new Uint8Array(1024),
    new URL("https://example.com/path?a=1&b=%E4%B8%AD"),
    [1, undefined, "two", null, () => {}, Symbol("x"), { nested: true }],
    {
      prompt: [
        { role: "system", content: "System with \"quotes\"\n中文 🚀" },
        {
          role: "user", ignored: undefined, fn: () => {},
          content: [
            { type: "text", text: "look at this image" },
            { type: "file", mediaType: "image/png", data: { type: "data", data: new Uint8Array(1337) } },
            { type: "file", mediaType: "application/pdf", data: { type: "url", url: new URL("https://files.example.test/doc.pdf") } },
          ],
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
