import { expect, test } from "bun:test";
import { Context } from "@deepseek-ai/cordis";
import { OmaApi } from "../src/api.ts";
import { mountOma } from "../src/plugin.ts";
import { createOmaSession } from "../src/oma-session.ts";
import { validateModels, type ModelConfig } from "../src/assignment.ts";
import { Backend, textEvents, toolEvents } from "./backend.ts";
import type { LlmCallConfig } from "@deepseek-ai/dsh-llm";

function trackModelBindings(session: ReturnType<typeof createOmaSession>, bindings: string[]): void {
  const configure = session.config.configureModel!;
  const tracked = (call: LlmCallConfig) => { bindings.push(call.model); return configure(call); };
  session.config.configureModel = tracked;
  session.runtime.config.configureModel = tracked;
}

test.each(["models", "permissions"] as const)("invalid refreshed %s reject the request without partially replacing session context", async invalid => {
  const backend = new Backend(); await backend.ready;
  const initial: Record<string, ModelConfig> = { "test-model": { id: "test-model", api_backend: "messages", context_window: 200000, max_output_tokens: 16000 } };
  backend.a.launch.models = structuredClone(initial);
  backend.onModel = async () => textEvents("done");
  let corrupt = false;
  const api = new OmaApi(backend.url, (async (input, init) => {
    const request = new Request(input, init);
    const response = await backend.route(request);
    if (!corrupt || new URL(request.url).pathname !== `/v2/sessions/${backend.a.session_id}`) return response;
    const body = await response.json();
    body.session_context.models = { "test-model": { id: "test-model", api_backend: "messages", context_window: 300000, max_output_tokens: invalid === "models" ? -1 : 32000 } };
    body.session_context.runtime_tool_permissions = { bash: invalid === "permissions" ? "invalid" : "deny" };
    return Response.json(body);
  }) as typeof fetch);
  const ctx = new Context();
  try {
    await mountOma(ctx, api);
    const session = createOmaSession(ctx, api, backend.a);
    await session.open();
    corrupt = true;
    await session.receive("invalid-context", { content: "hello" });
    expect([...backend.publicLog.values()].some(event => event.type === "result" && event.is_error)).toBe(true);
    expect(backend.requests).toHaveLength(0);
    expect(backend.a.launch.models).toEqual(initial);
    expect(session.runtime.config.toolPermissions).toEqual(backend.a.launch.tool_permissions ?? {});
    corrupt = false;
    await session.receive("valid-context", { content: "try again" });
    expect(backend.requests).toHaveLength(1);
    expect(backend.requests[0]!.max_tokens).toBe(16000);
  } finally { corrupt = false; await ctx.fiber.dispose(); backend.stop(); }
});

test("model budgets bind exactly once after selection for live and restored requests", async () => {
  const backend = new Backend(); await backend.ready;
  backend.a.launch.models = { "test-model": { id: "test-model", api_backend: "messages", context_window: 200000, max_output_tokens: 16000 }, "other-model": { id: "other-model", api_backend: "messages", context_window: 300000, max_output_tokens: 32000 } };
  backend.onModel = async () => textEvents("done");
  const api = new OmaApi(backend.url);
  let ctx = new Context();
  const bindings: string[] = [];
  try {
    await mountOma(ctx, api);
    const session = createOmaSession(ctx, api, backend.a);
    trackModelBindings(session, bindings);
    await session.open();
    await session.receive("first", { content: "hello" });
    await session.control({ type: "control_request", request_id: "select", request: { subtype: "set_model", model: "other-model" } });
    await session.receive("selected", { content: "continue" });
    expect(bindings).toEqual(["test-model", "other-model"]);
    await session.close(); await ctx.fiber.dispose();
    ctx = new Context(); await mountOma(ctx, api);
    const resumed = createOmaSession(ctx, api, backend.a);
    trackModelBindings(resumed, bindings);
    await resumed.open();
    await resumed.receive("restored", { content: "continue after restart" });
    expect(bindings).toEqual(["test-model", "other-model", "other-model"]);
    expect(backend.requests.map(request => [request.model, request.max_tokens])).toEqual([
      ["test-model", 16000], ["other-model", 32000], ["other-model", 32000],
    ]);
  } finally { await ctx.fiber.dispose(); backend.stop(); }
});

for (const value of [null, [], { model: null }, ...[
  { max_output_tokens: 0 }, { context_window: -1 }, { api_backend: "invalid" },
  { max_output_tokens: 1.5 }, { max_output_tokens: Number.MAX_SAFE_INTEGER + 1 }, { input_modalities: [] },
  { efforts: [] }, { efforts: ["turbo"] }, { efforts: ["low", "low"] },
].map(config => ({ model: { id: "model", api_backend: "messages", ...config } }))]) {
  test(`reject invalid model configs ${JSON.stringify(value)}`, () => expect(() => validateModels(value)).toThrow());
}

test("session-scoped model configs isolate shared model IDs and follow selection and updates", async () => {
  const firstBackend = new Backend(); const secondBackend = new Backend();
  await Promise.all([firstBackend.ready, secondBackend.ready]);
  firstBackend.a.model_token = "first-model"; secondBackend.a.model_token = "second-model";
  firstBackend.a.ingress_token = "first-ingress"; secondBackend.a.ingress_token = "second-ingress";
  firstBackend.a.launch.models = { "test-model": { id: "test-model", api_backend: "messages", context_window: 200000, max_output_tokens: 16000 }, "other-model": { id: "other-model", api_backend: "messages", context_window: 400000, max_output_tokens: 64000 } };
  secondBackend.a.launch.models = { "test-model": { id: "test-model", api_backend: "messages", context_window: 300000, max_output_tokens: 32000 } };
  firstBackend.onModel = secondBackend.onModel = async () => textEvents("done");
  const api = new OmaApi("http://model-configs.test", (async (input, init) => {
    const request = new Request(input, init);
    const selected = [firstBackend, secondBackend].find(backend => request.url.includes(backend.a.session_id)
      || request.headers.get("Authorization") === `Bearer ${backend.a.model_token}`);
    if (!selected) throw new Error("Request has no session owner");
    return selected.route(request);
  }) as typeof fetch);
  const ctx = new Context();
  try {
    await mountOma(ctx, api);
    const first = createOmaSession(ctx, api, firstBackend.a); const second = createOmaSession(ctx, api, secondBackend.a);
    await Promise.all([first.open(), second.open()]);
    const firstInfo = await ctx.llm.resolveModelInfo(first.config.provider, "test-model");
    const secondInfo = await ctx.llm.resolveModelInfo(second.config.provider, "test-model");
    expect(firstInfo.context?.contextWindow).toBe(200000);
    expect(secondInfo.context?.contextWindow).toBe(300000);
    await Promise.all([first.receive("first", { content: "hello" }), second.receive("second", { content: "hello" })]);
    expect(firstBackend.requests[0]!.max_tokens).toBe(16000);
    expect(secondBackend.requests[0]!.max_tokens).toBe(32000);
    await first.control({ type: "control_request", request_id: "switch", request: { subtype: "set_model", model: "other-model" } });
    await first.receive("switched", { content: "continue" });
    expect(firstBackend.requests.at(-1)).toMatchObject({ model: "other-model", max_tokens: 64000 });
    expect(first.runtime.agent.session.requestHeader()?.config.maxTokens).toBe(64000);
    firstBackend.a.launch.models["other-model"] = { id: "other-model", api_backend: "messages", context_window: 250000, max_output_tokens: 24000 };
    await first.receive("updated", { content: "continue" });
    expect(firstBackend.requests.at(-1)!.max_tokens).toBe(24000);
    expect((await ctx.llm.resolveModelInfo(first.config.provider, "other-model")).context?.contextWindow).toBe(250000);
    firstBackend.a.launch.models["other-model"] = { id: "other-model", api_backend: "messages" };
    await first.receive("removed", { content: "continue" });
    expect(first.runtime.agent.session.requestHeader()?.config.maxTokens).toBe(32768);
    expect((await ctx.llm.resolveModelInfo(first.config.provider, "other-model")).context?.contextWindow).toBe(262144);
    await Promise.all([first.close(), second.close()]);
  } finally { await ctx.fiber.dispose(); firstBackend.stop(); secondBackend.stop(); }
});

test("child requests and restored sessions use their selected model config", async () => {
  const backend = new Backend(); await backend.ready;
  backend.a.launch.models = { "test-model": { id: "test-model", api_backend: "messages", context_window: 200000, max_output_tokens: 32000 }, "child-model": { id: "child-model", api_backend: "messages", context_window: 128000, max_output_tokens: 8000 } };
  backend.a.launch.subagents = { inlineAgents: false, agents: [{ name: "specialist", description: "Specialist", systemPrompt: "Help", model: "child-model", tools: [] }] };
  let parentCalls = 0;
  backend.onModel = async request => {
    if (request.model === "child-model") return textEvents("child done");
    if (parentCalls++ === 0) return toolEvents().map(event => event.type === "content_block_start"
      ? { ...event, content_block: { ...event.content_block, name: "subagent" } }
      : event.type === "content_block_delta" ? { ...event, delta: { type: "input_json_delta", partial_json: JSON.stringify({ agent_preset: `${backend.a.session_id}/specialist`, description: "specialist", prompt: "help" }) } } : event);
    return textEvents("parent done");
  };
  let ctx = new Context();
  const api = new OmaApi(backend.url);
  const bindings: string[] = [];
  try {
    await mountOma(ctx, api);
    const session = createOmaSession(ctx, api, backend.a);
    trackModelBindings(session, bindings);
    backend.onDelegationApproval = async payload => { await session.control({ type: "control_response", response: {
      subtype: "success", request_id: payload.request_id, response: { behavior: "allow" },
    } }); };
    await session.open(); await session.receive("delegate", { content: "delegate" });
    expect(backend.requests.filter(request => request.model === "test-model").every(request => request.max_tokens === 32000)).toBe(true);
    expect(backend.requests.filter(request => request.model === "child-model").map(request => request.max_tokens)).toEqual([8000]);
    expect(bindings).toEqual(backend.requests.map(request => request.model));
    await session.close(); await ctx.fiber.dispose();
    backend.a.launch.models["test-model"] = { id: "test-model", api_backend: "messages", context_window: 300000, max_output_tokens: 16000 };
    ctx = new Context(); await mountOma(ctx, api);
    const resumed = createOmaSession(ctx, api, backend.a); await resumed.open();
    trackModelBindings(resumed, bindings);
    await resumed.receive("resumed", { content: "continue after restart" });
    expect(backend.requests.at(-1)).toMatchObject({ model: "test-model", max_tokens: 16000 });
    expect(bindings).toEqual(backend.requests.map(request => request.model));
    await resumed.close();
  } finally { await ctx.fiber.dispose(); backend.stop(); }
});

test("messages requests send the selected effort and children keep their own", async () => {
  const backend = new Backend(); await backend.ready;
  backend.a.launch.model = "claude-sonnet-4-6";
  backend.a.launch.model_effort = "low";
  backend.a.launch.models = {
    "claude-sonnet-4-6": { id: "claude-sonnet-4-6", api_backend: "messages", efforts: ["low", "medium", "high", "xhigh", "max"] },
    "claude-opus-4-6": { id: "claude-opus-4-6", api_backend: "messages", efforts: ["low", "medium", "high", "xhigh", "max"] },
  };
  backend.a.launch.subagents = { inlineAgents: false, agents: [{
    name: "specialist", description: "Specialist", systemPrompt: "Help",
    model: "claude-opus-4-6", effort: "high", tools: [],
  }] };
  let parentCalls = 0;
  backend.onModel = async request => {
    if (request.model === "claude-opus-4-6") return textEvents("child done");
    if (parentCalls++ === 0) return toolEvents().map(event => event.type === "content_block_start"
      ? { ...event, content_block: { ...event.content_block, name: "subagent" } }
      : event.type === "content_block_delta" ? { ...event, delta: { type: "input_json_delta", partial_json: JSON.stringify({ agent_preset: `${backend.a.session_id}/specialist`, description: "specialist", prompt: "help" }) } } : event);
    return textEvents("parent done");
  };
  const ctx = new Context();
  const api = new OmaApi(backend.url);
  try {
    await mountOma(ctx, api);
    const session = createOmaSession(ctx, api, backend.a);
    backend.onDelegationApproval = async payload => { await session.control({ type: "control_response", response: {
      subtype: "success", request_id: payload.request_id, response: { behavior: "allow" },
    } }); };
    await session.open();
    await session.receive("delegate", { content: "delegate" });
    const parent = backend.requests.filter(request => request.model === "claude-sonnet-4-6");
    const child = backend.requests.filter(request => request.model === "claude-opus-4-6");
    expect(parent.length).toBeGreaterThan(0);
    expect(child).toHaveLength(1);
    expect(parent.every(request => request.output_config?.effort === "low")).toBe(true);
    expect(child[0]!.output_config?.effort).toBe("high");
    await session.close();
  } finally { await ctx.fiber.dispose(); backend.stop(); }
});

test("a child without its own effort does not send the parent effort", async () => {
  const backend = new Backend(); await backend.ready;
  backend.a.launch.model = "claude-sonnet-4-6";
  backend.a.launch.model_effort = "low";
  backend.a.launch.models = {
    "claude-sonnet-4-6": { id: "claude-sonnet-4-6", api_backend: "messages", efforts: ["low", "high"] },
    "claude-opus-4-6": { id: "claude-opus-4-6", api_backend: "messages", efforts: ["low", "high"] },
  };
  backend.a.launch.subagents = { inlineAgents: false, agents: [{
    name: "specialist", description: "Specialist", systemPrompt: "Help",
    model: "claude-opus-4-6", tools: [],
  }] };
  let parentCalls = 0;
  backend.onModel = async request => {
    if (request.model === "claude-opus-4-6") return textEvents("child done");
    if (parentCalls++ === 0) return toolEvents().map(event => event.type === "content_block_start"
      ? { ...event, content_block: { ...event.content_block, name: "subagent" } }
      : event.type === "content_block_delta" ? { ...event, delta: { type: "input_json_delta", partial_json: JSON.stringify({ agent_preset: `${backend.a.session_id}/specialist`, description: "specialist", prompt: "help" }) } } : event);
    return textEvents("parent done");
  };
  const ctx = new Context();
  const api = new OmaApi(backend.url);
  try {
    await mountOma(ctx, api);
    const session = createOmaSession(ctx, api, backend.a);
    backend.onDelegationApproval = async payload => { await session.control({ type: "control_response", response: {
      subtype: "success", request_id: payload.request_id, response: { behavior: "allow" },
    } }); };
    await session.open();
    await session.receive("delegate", { content: "delegate" });
    const child = backend.requests.filter(request => request.model === "claude-opus-4-6");
    expect(child).toHaveLength(1);
    expect(child[0]!.output_config?.effort).toBeUndefined();
    expect(backend.requests.filter(request => request.model === "claude-sonnet-4-6").every(request => request.output_config?.effort === "low")).toBe(true);
    await session.close();
  } finally { await ctx.fiber.dispose(); backend.stop(); }
});

test("messages requests omit an effort the model catalog does not list", async () => {
  const backend = new Backend(); await backend.ready;
  backend.a.launch.model = "claude-sonnet-4-6";
  backend.a.launch.model_effort = "low";
  backend.a.launch.models = { "claude-sonnet-4-6": { id: "claude-sonnet-4-6", api_backend: "messages", efforts: ["high"] } };
  backend.onModel = async () => textEvents("done");
  const ctx = new Context();
  const api = new OmaApi(backend.url);
  try {
    await mountOma(ctx, api);
    const session = createOmaSession(ctx, api, backend.a);
    await session.open();
    await session.receive("plain", { content: "hello" });
    expect(backend.requests[0]!.output_config?.effort).toBeUndefined();
    await session.close();
  } finally { await ctx.fiber.dispose(); backend.stop(); }
});

test("set_model drops an effort the next model does not list", async () => {
  const backend = new Backend(); await backend.ready;
  backend.a.launch.model = "claude-sonnet-4-6";
  backend.a.launch.model_effort = "low";
  backend.a.launch.models = {
    "claude-sonnet-4-6": { id: "claude-sonnet-4-6", api_backend: "messages", efforts: ["low", "high"] },
    "claude-haiku-4-5": { id: "claude-haiku-4-5", api_backend: "messages", efforts: ["high"] },
  };
  backend.onModel = async () => textEvents("done");
  const ctx = new Context();
  const api = new OmaApi(backend.url);
  try {
    await mountOma(ctx, api);
    const session = createOmaSession(ctx, api, backend.a);
    await session.open();
    await session.receive("first", { content: "hello" });
    await session.control({ type: "control_request", request_id: "switch", request: { subtype: "set_model", model: "claude-haiku-4-5" } });
    await session.receive("switched", { content: "continue" });
    expect(backend.requests.map(request => [request.model, request.output_config?.effort])).toEqual([
      ["claude-sonnet-4-6", "low"],
      ["claude-haiku-4-5", undefined],
    ]);
    await session.close();
  } finally { await ctx.fiber.dispose(); backend.stop(); }
});

test("a prepared step keeps its effort when that step's catalog refresh drops it", async () => {
  const backend = new Backend(); await backend.ready;
  backend.a.launch.model = "claude-sonnet-4-6";
  backend.a.launch.model_effort = "low";
  backend.a.launch.models = { "claude-sonnet-4-6": { id: "claude-sonnet-4-6", api_backend: "messages", efforts: ["low", "high"] } };
  backend.a.launch.tool_permissions = { bash: "allow" };
  let modelCalls = 0;
  backend.onModel = async () => {
    modelCalls += 1;
    return modelCalls === 1 ? toolEvents("echo hi", "call_1") : textEvents("done");
  };
  let reads = 0;
  const api = new OmaApi(backend.url, (async (input, init) => {
    const request = new Request(input, init);
    const response = await backend.route(request);
    if (new URL(request.url).pathname !== `/v2/sessions/${backend.a.session_id}`) return response;
    reads += 1;
    if (reads === 1) return response;
    const body = await response.json();
    body.session_context.models["claude-sonnet-4-6"] = { id: "claude-sonnet-4-6", api_backend: "messages", efforts: ["high"] };
    return Response.json(body);
  }) as typeof fetch);
  const ctx = new Context();
  try {
    await mountOma(ctx, api);
    const session = createOmaSession(ctx, api, backend.a);
    await session.open();
    await session.receive("prepared", { content: "hello" });
    expect(backend.requests.map(request => request.output_config?.effort)).toEqual(["low", undefined]);
    await session.close();
  } finally { await ctx.fiber.dispose(); backend.stop(); }
});

test("a catalog refresh drops an unlisted effort before the next user turn", async () => {
  const backend = new Backend(); await backend.ready;
  backend.a.launch.model = "claude-sonnet-4-6";
  backend.a.launch.model_effort = "low";
  backend.a.launch.models = { "claude-sonnet-4-6": { id: "claude-sonnet-4-6", api_backend: "messages", efforts: ["low", "high"] } };
  backend.onModel = async () => textEvents("done");
  const ctx = new Context();
  const api = new OmaApi(backend.url);
  try {
    await mountOma(ctx, api);
    const session = createOmaSession(ctx, api, backend.a);
    await session.open();
    await session.receive("first", { content: "hello" });
    backend.a.launch.models["claude-sonnet-4-6"] = { id: "claude-sonnet-4-6", api_backend: "messages", efforts: ["high"] };
    await session.receive("refresh", { content: "continue" });
    await session.receive("next", { content: "again" });
    expect(backend.requests.map(request => request.output_config?.effort)).toEqual(["low", undefined, undefined]);
    await session.close();
  } finally { await ctx.fiber.dispose(); backend.stop(); }
});

test("messages requests omit effort when the agent uses the provider default", async () => {
  const backend = new Backend(); await backend.ready;
  backend.a.launch.model = "claude-sonnet-4-6";
  backend.a.launch.models = { "claude-sonnet-4-6": { id: "claude-sonnet-4-6", api_backend: "messages" } };
  backend.onModel = async () => textEvents("done");
  const ctx = new Context();
  const api = new OmaApi(backend.url);
  try {
    await mountOma(ctx, api);
    const session = createOmaSession(ctx, api, backend.a);
    await session.open();
    await session.receive("plain", { content: "hello" });
    expect(backend.requests[0]!.output_config?.effort).toBeUndefined();
    await session.close();
  } finally { await ctx.fiber.dispose(); backend.stop(); }
});

test("upstream 400 effort rejection fails once with safe actionable message and zero retry or downgrade", async () => {
  const backend = new Backend(); await backend.ready;
  backend.a.launch.model = "pro/gpt-6.3-astra-ptu";
  backend.a.launch.model_effort = "high";
  backend.a.launch.models = {
    "pro/gpt-6.3-astra-ptu": {
      id: "gpt-6.3-astra-ptu",
      api_backend: "messages",
      efforts: ["low", "medium", "high", "xhigh", "max"],
    },
  };
  backend.onModel = async () => Response.json(
    { type: "error", error: { type: "invalid_request_error", param: "output_config.effort", message: "output_config.effort is not supported for this model (secret=sk-leak-999)" } },
    { status: 400 },
  );
  const ctx = new Context();
  const api = new OmaApi(backend.url);
  try {
    await mountOma(ctx, api);
    const session = createOmaSession(ctx, api, backend.a);
    await session.open();
    await session.receive("effort-reject", { content: "hello" });
    expect(backend.requests).toHaveLength(1);
    expect(backend.requests[0]!.output_config?.effort).toBe("high");
    const events = [...backend.publicLog.values()];
    const message = events.find((event) => event.type === "system.message");
    const text = message?.content?.[0]?.text as string | undefined;
    expect(text).toContain("pro/gpt-6.3-astra-ptu");
    expect(text).toContain("messages");
    expect(text).toContain("high");
    expect(text).not.toContain("sk-leak-999");
    expect(text).not.toBe("The turn stopped before successful completion.");
    expect(events.some((event) => event.type === "result" && event.is_error)).toBe(true);
    await session.close();
  } finally { await ctx.fiber.dispose(); backend.stop(); }
});

test("unrelated upstream 400 on a turn carrying effort stays a generic failure without effort misclassification", async () => {
  const backend = new Backend(); await backend.ready;
  backend.a.launch.model = "pro/gpt-6.3-astra-ptu";
  backend.a.launch.model_effort = "high";
  backend.a.launch.models = {
    "pro/gpt-6.3-astra-ptu": {
      id: "gpt-6.3-astra-ptu",
      api_backend: "messages",
      efforts: ["low", "medium", "high", "xhigh", "max"],
    },
  };
  backend.onModel = async () => Response.json(
    { type: "error", error: { type: "invalid_request_error", message: "Invalid messages format" } },
    { status: 400 },
  );
  const ctx = new Context();
  const api = new OmaApi(backend.url);
  try {
    await mountOma(ctx, api);
    const session = createOmaSession(ctx, api, backend.a);
    await session.open();
    await session.receive("unrelated-400", { content: "hello" });
    expect(backend.requests).toHaveLength(1);
    const events = [...backend.publicLog.values()];
    const message = events.find((event) => event.type === "system.message");
    expect(message?.content?.[0]?.text).toBe("The turn stopped before successful completion.");
    await session.close();
  } finally { await ctx.fiber.dispose(); backend.stop(); }
});

test("subagent upstream 400 effort rejection surfaces to parent and thread events while keeping root outcome independent", async () => {
  const backend = new Backend(); await backend.ready;
  backend.a.launch.model = "claude-sonnet-4-6";
  backend.a.launch.models = {
    "claude-sonnet-4-6": { id: "claude-sonnet-4-6", api_backend: "messages", efforts: ["low", "high"] },
    "pro/gpt-6.3-astra-ptu": {
      id: "gpt-6.3-astra-ptu",
      api_backend: "messages",
      efforts: ["low", "medium", "high", "xhigh", "max"],
    },
  };
  backend.a.launch.subagents = {
    inlineAgents: false,
    agents: [{
      name: "specialist",
      description: "Specialist",
      systemPrompt: "Help",
      model: "pro/gpt-6.3-astra-ptu",
      effort: "high",
      tools: [],
    }],
  };
  let parentCalls = 0;
  backend.onModel = async (request) => {
    if (request.model === "pro/gpt-6.3-astra-ptu") {
      return Response.json(
        { type: "error", error: { type: "invalid_request_error", param: "output_config.effort", message: "This model does not support effort. secret=sk-subagent-999" } },
        { status: 400 },
      );
    }
    if (parentCalls++ === 0) {
      return toolEvents().map((event) => event.type === "content_block_start"
        ? { ...event, content_block: { ...event.content_block, name: "subagent" } }
        : event.type === "content_block_delta"
          ? { ...event, delta: { type: "input_json_delta", partial_json: JSON.stringify({ agent_preset: `${backend.a.session_id}/specialist`, description: "specialist", prompt: "help" }) } }
          : event);
    }
    return textEvents("parent handled child effort error");
  };
  const ctx = new Context();
  const api = new OmaApi(backend.url);
  try {
    await mountOma(ctx, api);
    const session = createOmaSession(ctx, api, backend.a);
    backend.onDelegationApproval = async (payload) => {
      await session.control({
        type: "control_response",
        response: { subtype: "success", request_id: payload.request_id, response: { behavior: "allow" } },
      });
    };
    await session.open();
    await session.receive("subagent-effort-reject", { content: "delegate" });
    const childRequests = backend.requests.filter((request) => request.model === "pro/gpt-6.3-astra-ptu");
    const parentRequests = backend.requests.filter((request) => request.model === "claude-sonnet-4-6");
    expect(childRequests).toHaveLength(1);
    expect(childRequests[0]!.output_config?.effort).toBe("high");
    expect(parentRequests.length).toBeGreaterThanOrEqual(2);
    const parentFollowup = JSON.stringify(parentRequests.at(-1)!.messages);
    expect(parentFollowup).toContain("pro/gpt-6.3-astra-ptu");
    expect(parentFollowup).toContain("messages");
    expect(parentFollowup).toContain("high");
    expect(parentFollowup).not.toContain("sk-subagent-999");

    const events = [...backend.publicLog.values()];
    const threadError = events.find((event) => event.type === "system.message" && typeof event.session_thread_id === "string");
    expect(threadError).toBeDefined();
    expect(Object.keys(threadError!).sort()).toEqual(["content", "session_thread_id", "type", "uuid"]);
    const threadErrorText = threadError?.content?.[0]?.text as string | undefined;
    expect(threadErrorText).toContain("pro/gpt-6.3-astra-ptu");
    expect(threadErrorText).toContain("messages");
    expect(threadErrorText).toContain("high");
    expect(threadErrorText).not.toContain("sk-subagent-999");
    expect(events.some((event) => event.type === "result" && event.is_error === false)).toBe(true);
    await session.close();
  } finally { await ctx.fiber.dispose(); backend.stop(); }
});
