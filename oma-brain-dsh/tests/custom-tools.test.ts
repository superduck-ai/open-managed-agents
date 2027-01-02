import { afterEach, expect, test } from "bun:test";
import { spawn } from "node:child_process";
import { once } from "node:events";
import { mkdtemp, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { Context } from "@deepseek-ai/cordis";
import { OmaApi } from "../src/api.ts";
import { mountOma } from "../src/plugin.ts";
import { createOmaSession } from "../src/oma-session.ts";
import type { CcrSession } from "../src/ccrv2/index.ts";
import { validateCustomTools } from "../src/custom-tools/index.ts";
import type { CustomToolDefinition } from "../src/runtime/contracts.ts";
import { openWorkerSession } from "../src/worker-session.ts";
import { Backend, eventually, modelSystemText, textEvents, toolEvents } from "./backend.ts";
import { subagentScripts } from "./subagent-tools.ts";

const cleanups: (() => Promise<unknown>)[] = [];
afterEach(async () => {
  for (const cleanup of cleanups.splice(0).reverse()) await cleanup();
});

const DUCK_BOT_WEBHOOK_TOOLS: CustomToolDefinition[] = [
  {
    name: "webhook_list",
    description: "List webhook automations configured for the current workspace.",
    input_schema: { type: "object", properties: {}, additionalProperties: false },
  },
  {
    name: "webhook_propose",
    description: "Create or update a draft webhook automation proposal.",
    input_schema: {
      type: "object",
      properties: {
        name: { type: "string" },
        subjectFrom: { type: ["string", "null"] },
        filter: { type: ["string", "null"] },
        template: { type: "string" },
      },
      required: ["name", "template"],
      additionalProperties: false,
    },
  },
  {
    name: "webhook_simulate",
    description: "Simulate a draft webhook automation against sample payloads.",
    input_schema: {
      type: "object",
      properties: {
        proposalId: { type: "string" },
        fixtures: {
          type: "array", minItems: 1, maxItems: 10,
          items: { type: "object", properties: { headers: { type: "object" }, body: {} }, required: ["body"] },
        },
      },
      required: ["proposalId", "fixtures"],
    },
  },
  {
    name: "webhook_request_activation",
    description: "Request user approval to activate a verified webhook automation.",
    input_schema: { type: "object", properties: { proposalId: { type: "string" }, summary: { type: "string" } }, required: ["proposalId"] },
  },
  {
    name: "webhook_status",
    description: "Check activation and recent delivery status of a webhook automation.",
    input_schema: { type: "object", properties: { webhookId: { type: "string" } }, required: ["webhookId"] },
  },
];

function newBackend(): Backend {
  const b = new Backend();
  cleanups.push(async () => b.stop());
  return b;
}

const controlRequests = (b: Backend) => [...b.publicLog.values()].filter(event => event.type === "control_request");

function allowCustomResult(
  session: CcrSession,
  requestId: string,
  externalResult: { isError: boolean; content: { type: "text"; text: string }[] },
) {
  return session.control({
    type: "control_response",
    response: { subtype: "success", request_id: requestId, response: { behavior: "allow", externalResult } },
  });
}

const textResult = (text: string, isError = false) => ({ isError, content: [{ type: "text" as const, text }] });

const answered = (text: string | null, isError = false) => ({
  status: "answered" as const,
  content: text ? [{ type: "text" as const, text }] : [],
  is_error: isError,
  interrupted_after: false,
});

function extractToolResult(request: { messages?: { content?: unknown }[] }, toolUseId?: string) {
  const blocks = (request.messages ?? [])
    .flatMap(msg => (Array.isArray(msg.content) ? msg.content : []))
    .filter((item: { type?: string }) => item.type === "tool_result") as {
      tool_use_id: string; is_error?: boolean; content?: string | { type: string; text: string }[];
    }[];
  const block = toolUseId ? blocks.find(item => item.tool_use_id === toolUseId) : blocks[0];
  if (!block) throw new Error("Missing tool_result block in next model request");
  const text = typeof block.content === "string"
    ? block.content
    : (block.content ?? []).map(part => part.text).join("\n");
  return { isError: block.is_error, text };
}

function customCallEvents(calls: { id: string; name: string; input: unknown }[]) {
  const events: ReturnType<typeof toolEvents> = [{ type: "message_start", message: { usage: { input_tokens: 10 } } }];
  calls.forEach((call, index) => {
    events.push(
      { type: "content_block_start", index, content_block: { type: "tool_use", id: call.id, name: call.name, input: {} } },
      { type: "content_block_delta", index, delta: { type: "input_json_delta", partial_json: JSON.stringify(call.input) } },
      { type: "content_block_stop", index },
    );
  });
  events.push(
    { type: "message_delta", delta: { stop_reason: "tool_use" }, usage: { output_tokens: 5 } },
    { type: "message_stop" },
  );
  return events;
}

async function createMounted(b: Backend, customTools: CustomToolDefinition[] = DUCK_BOT_WEBHOOK_TOOLS, open = true) {
  await b.ready;
  b.a.launch.custom_tools = customTools;
  const ctx = new Context();
  const api = new OmaApi(b.url);
  const client = await mountOma(ctx, api);
  const session = createOmaSession(ctx, api, b.a);
  let closed = false;
  const close = async () => {
    if (closed) return;
    closed = true;
    try { await session.close(); } finally { await ctx.fiber.dispose(); }
  };
  cleanups.push(close);
  if (open) await session.open();
  return { ctx, api, client, session, close };
}

async function parkOnCustomCalls(
  b: Backend,
  calls: { id: string; name: string; input: unknown }[],
  inputId = "custom_input",
) {
  b.modelScript = [customCallEvents(calls)];
  const first = await createMounted(b);
  const turn = first.session.receive(inputId, { content: "run custom tools" }).catch(() => {});
  await eventually(() => b.statuses.includes("requires_action"));
  await eventually(() => controlRequests(b).length === calls.length);
  const statusCountBeforeStop = b.statuses.length;
  first.session.stop();
  await turn;
  await first.close();
  expect(b.statuses.length).toBe(statusCountBeforeStop);
  expect([...b.publicLog.values()].some(event => event.type === "result")).toBe(false);
  expect(b.processed).not.toContain(inputId);
  b.a.worker_epoch++;
}

test("validateCustomTools enforces prefixes, case-insensitive uniqueness, schema shape, and registered-tool collisions", async () => {
  expect(() => validateCustomTools(DUCK_BOT_WEBHOOK_TOOLS)).not.toThrow();
  for (const name of ["mcp__x", "MCP__X", "ant__x", "ANT__X", "AskUserQuestion", "RequestOAuth"]) {
    expect(() => validateCustomTools([{ name, description: "bad", input_schema: { type: "object" } }])).toThrow();
  }
  expect(() => validateCustomTools([
    { name: "get_weather", description: "first", input_schema: { type: "object" } },
    { name: "Get_Weather", description: "second", input_schema: { type: "object" } },
  ])).toThrow();
  expect(() => validateCustomTools([
    { name: "bad_schema", description: "bad", input_schema: { type: "array" } },
  ])).toThrow();
  const b = newBackend();
  await expect(createMounted(b, [{ name: "Bash", description: "shadows builtin", input_schema: { type: "object" } }], true)).rejects.toThrow(/collides/i);
  const b2 = newBackend();
  await expect(createMounted(b2, [{ name: "bash", description: "shadows builtin lowercase", input_schema: { type: "object" } }], true)).rejects.toThrow(/collides/i);
});

test("Duck-Bot webhook_propose and webhook_simulate register verbatim without sandbox provisioning", async () => {
  const b = newBackend();
  const { session } = await createMounted(b);
  b.modelScript = [
    customCallEvents([{ id: "call_propose", name: "webhook_propose", input: { name: "deploy-alert", subjectFrom: null, filter: "env == 'prod'", template: "Deploy {{id}}" } }]),
    customCallEvents([{ id: "call_simulate", name: "webhook_simulate", input: { proposalId: "prop_1", fixtures: [{ headers: { "x-event": "deploy" }, body: { id: 42 } }] } }]),
    textEvents("proposal simulated"),
  ];
  b.onApproval = async (payload) => {
    const reply = payload.request.tool_name === "webhook_propose"
      ? JSON.stringify({ proposalId: "prop_1", status: "draft" })
      : JSON.stringify({ passed: true, rendered: "Deploy 42" });
    await allowCustomResult(session, payload.request_id, textResult(reply));
  };
  await session.receive("duckbot_turn", { content: "propose and simulate webhook" });
  const sentTools = b.requests[0]!.tools as { name: string; input_schema: Record<string, unknown> }[];
  expect(sentTools.find(tool => tool.name === "webhook_propose")?.input_schema).toEqual(DUCK_BOT_WEBHOOK_TOOLS[1]!.input_schema);
  expect(sentTools.find(tool => tool.name === "webhook_simulate")?.input_schema).toEqual(DUCK_BOT_WEBHOOK_TOOLS[2]!.input_schema);
  expect(b.sandboxCount).toBe(0);
  expect(b.requests).toHaveLength(3);
  expect(JSON.stringify(b.requests[1])).toContain("prop_1");
  expect(JSON.stringify(b.requests[2])).toContain("Deploy 42");
  expect(b.statuses.at(-1)).toBe("idle");
  expect(session.approvals.size).toBe(0);
});

test("parallel custom tool calls suspend concurrently and accept out-of-order results", async () => {
  const b = newBackend();
  const { session } = await createMounted(b);
  b.modelScript = [
    customCallEvents([
      { id: "par_1", name: "webhook_list", input: {} },
      { id: "par_2", name: "webhook_status", input: { webhookId: "wh_9" } },
    ]),
    textEvents("both resolved"),
  ];
  const turn = session.receive("parallel_turn", { content: "check list and status" });
  await eventually(() => b.statuses.includes("requires_action"));
  await eventually(() => controlRequests(b).length === 2);
  const requests = controlRequests(b);
  const req1 = requests.find(event => event.request.tool_use_id === "par_1")!;
  const req2 = requests.find(event => event.request.tool_use_id === "par_2")!;
  expect(session.approvals.size).toBe(2);
  expect(b.sandboxCount).toBe(0);

  await allowCustomResult(session, req2.request_id, textResult("status-active"));
  await allowCustomResult(session, req1.request_id, textResult("list-ok"));
  await turn;
  const toolResults = [...b.publicLog.values()]
    .filter(event => event.type === "user")
    .flatMap(event => event.message.content);
  expect(toolResults).toHaveLength(2);
  expect(toolResults[0]!.tool_use_id).toBe("par_1");
  expect(toolResults[0]!.content[0]!.text).toBe("list-ok");
  expect(toolResults[1]!.tool_use_id).toBe("par_2");
  expect(toolResults[1]!.content[0]!.text).toBe("status-active");
  expect(b.sandboxCount).toBe(0);
  expect(session.approvals.size).toBe(0);
});

test("custom tool handles is_error, empty content, and multi-text blocks cleanly", async () => {
  const b = newBackend();
  const { session } = await createMounted(b);
  b.modelScript = [
    customCallEvents([
      { id: "c_empty", name: "webhook_list", input: {} },
      { id: "c_multi", name: "webhook_status", input: { webhookId: "wh_1" } },
      { id: "c_err", name: "webhook_status", input: { webhookId: "wh_missing" } },
    ]),
    textEvents("handled all outcomes"),
  ];
  b.onApproval = async (payload) => {
    const id = payload.request.tool_use_id;
    const externalResult = id === "c_empty"
      ? { isError: false, content: [] }
      : id === "c_multi"
        ? { isError: false, content: [{ type: "text" as const, text: "line-1" }, { type: "text" as const, text: "line-2" }] }
        : { isError: true, content: [] };
    await allowCustomResult(session, payload.request_id, externalResult);
  };
  await session.receive("edge_turn", { content: "run edge cases" });
  const results = [...b.publicLog.values()]
    .filter(event => event.type === "user")
    .flatMap(event => event.message.content);
  expect(results).toHaveLength(3);
  expect(results[0]!.is_error).toBe(false);
  expect(results[0]!.content[0]!.text).toBe("");
  expect(results[1]!.is_error).toBe(false);
  expect(results[1]!.content[0]!.text).toBe("line-1\nline-2");
  expect(results[2]!.is_error).toBe(true);
  expect(results[2]!.content[0]!.text).toBe("Custom tool execution failed.");
  expect(b.sandboxCount).toBe(0);
});

test("user.interrupt cancels pending custom tool call and ignores late response", async () => {
  const b = newBackend();
  const { session } = await createMounted(b);
  b.modelScript = [customCallEvents([{ id: "int_1", name: "webhook_list", input: {} }])];
  const turn = session.receive("int_turn", { content: "list webhooks" });
  await eventually(() => b.statuses.includes("requires_action"));
  const req = controlRequests(b)[0]!;
  await session.control({ type: "user.interrupt" });
  await turn;
  expect(session.approvals.size).toBe(0);
  await allowCustomResult(session, req.request_id, textResult("late"));
  expect(b.requests).toHaveLength(1);
  expect(b.statuses.at(-1)).toBe("idle");
});

test("oma_refresh_tools hot-refreshes custom tools on the same session", async () => {
  const b = newBackend();
  const { session } = await createMounted(b, []);
  b.modelScript = [textEvents("none"), textEvents("added"), textEvents("removed")];
  await session.receive("r1", { content: "turn 1" });
  b.a.launch.custom_tools = [DUCK_BOT_WEBHOOK_TOOLS[0]!];
  await session.receive("r2", { content: "turn 2", oma_refresh_tools: true });
  b.a.launch.custom_tools = [];
  await session.receive("r3", { content: "turn 3", oma_refresh_tools: true });
  expect(b.requests.map(request => request.tools.some((tool: { name: string }) => tool.name === "webhook_list")))
    .toEqual([false, true, false]);
});

test("SIGTERM while parked on custom tool releases idle without overwriting requires_action", async () => {
  const b = newBackend();
  b.a.launch.custom_tools = DUCK_BOT_WEBHOOK_TOOLS;
  b.modelScript = [customCallEvents([{ id: "custom_sigterm", name: "webhook_list", input: {} }])];
  await b.ready;
  const transcriptRoot = await mkdtemp(join(tmpdir(), "oma-custom-sigterm-"));
  cleanups.push(async () => rm(transcriptRoot, { recursive: true, force: true }));
  const child = spawn(process.execPath, [process.env.BRAIN_TEST_ENTRY ?? "src/main.ts"], {
    env: { ...process.env, OMA_BRAIN_TRANSCRIPT_DIR: transcriptRoot, OMA_API_URL: b.url, OMA_BRAIN_CLAIM_TOKEN: b.claimToken },
    stdio: ["ignore", "pipe", "pipe"],
  });
  const exited = once(child, "exit");
  try {
    b.queueClaim();
    await eventually(() => b.connections === 1);
    b.deliver("input_custom_sigterm", { type: "user", message: { content: "list webhooks" } });
    await eventually(() => b.statuses.includes("requires_action"));
    child.kill("SIGTERM");
    const [code] = await exited;
    expect(code).toBe(0);
    expect(b.releases).toEqual([{
      session_id: b.a.session_id,
      worker_id: b.claimRequests[0]!.workerId,
      worker_epoch: b.a.worker_epoch,
      reason: "idle",
    }]);
    expect(b.statuses.at(-1)).toBe("requires_action");
    expect([...b.publicLog.values()].some(event => event.type === "result")).toBe(false);
    expect(b.processed).not.toContain("input_custom_sigterm");
  } finally {
    if (child.exitCode === null && child.signalCode === null) child.kill("SIGKILL");
    await exited;
  }
});

test("offline parallel custom tool recovery stays parked on 1-of-2 answered and continues once 2-of-2 answered", async () => {
  const b = newBackend();
  await parkOnCustomCalls(b, [
    { id: "rec_1", name: "webhook_list", input: {} },
    { id: "rec_2", name: "webhook_status", input: { webhookId: "wh_2" } },
  ], "parallel_rec_input");

  b.questionResults.set("rec_1", answered(`{"webhooks":["wh_2"]}`));
  b.questionResults.set("rec_2", { status: "pending" });

  const partial = await createMounted(b, DUCK_BOT_WEBHOOK_TOOLS, false);
  let parkedRetires = 0;
  await openWorkerSession(
    partial.session,
    partial.client,
    () => { throw new Error("should not watch while parked"); },
    async () => { throw new Error("should not retire inbound while parked"); },
    () => {},
    async (session) => { parkedRetires++; await session.close(); },
  );
  expect(parkedRetires).toBe(1);
  expect(b.requests).toHaveLength(1);
  b.a.worker_epoch++;

  b.questionResults.set("rec_2", answered("boom", true));
  b.modelScript = [textEvents("recovered both")];
  const recovered = await createMounted(b, DUCK_BOT_WEBHOOK_TOOLS, true);
  await eventually(() => b.requests.length === 2);
  await eventually(() => [...b.publicLog.values()].some(event => event.type === "result"));
  expect(JSON.stringify(b.requests[1])).toContain("wh_2");
  expect(JSON.stringify(b.requests[1])).toContain("boom");
  expect(b.sandboxCount).toBe(0);
  const results = recovered.session.agent.session.snapshotEvents().filter(event => event.type === "tool/result");
  expect(results).toHaveLength(2);
  expect(results[0]!.data.message.isError).toBe(false);
  expect(results[1]!.data.message.isError).toBe(true);
  expect(extractToolResult(b.requests[1]!, "rec_1").text).toBe(`{"webhooks":["wh_2"]}`);
});

test("removed custom tool still recovers stored offline answer after restart", async () => {
  const b = newBackend();
  await parkOnCustomCalls(b, [{ id: "removed_1", name: "webhook_list", input: {} }], "removed_input");
  b.questionResults.set("removed_1", answered("TOK"));
  b.modelScript = [textEvents("done after removal")];
  await createMounted(b, [], true);
  await eventually(() => b.requests.length === 2);
  await eventually(() => [...b.publicLog.values()].some(event => event.type === "result"));
  expect(b.requests).toHaveLength(2);
  expect(JSON.stringify(b.requests[1])).toContain("TOK");
  expect(b.sandboxCount).toBe(0);
});

test("subagent child threads do not expose root custom tools", async () => {
  const b = newBackend();
  const { session } = await createMounted(b, DUCK_BOT_WEBHOOK_TOOLS, true);
  subagentScripts(
    b,
    [customCallEvents([{ id: "delegate_1", name: "subagent", input: { description: "child", prompt: "inspect tools" } }]), textEvents("parent done")],
    [textEvents("child done")],
  );
  b.onDelegationApproval = async (payload) => {
    await session.control({
      type: "control_response",
      response: { subtype: "success", request_id: payload.request_id, response: { behavior: "allow" } },
    });
  };
  await session.receive("child_isolation", { content: "delegate work" });
  const parentRequest = b.requests.find(req => !modelSystemText(req).includes("# Subagent rules"))!;
  const childRequest = b.requests.find(req => modelSystemText(req).includes("# Subagent rules"))!;
  expect(parentRequest.tools.some((tool: { name: string }) => tool.name === "webhook_list")).toBe(true);
  expect(childRequest.tools.some((tool: { name: string }) => tool.name === "webhook_list")).toBe(false);
});

test("mixed custom tool and AskUserQuestion emit both requests before parking and resume together", async () => {
  const b = newBackend();
  b.a.launch.tools.push("ask_user_question");
  const { session, close } = await createMounted(b, DUCK_BOT_WEBHOOK_TOOLS, true);
  b.modelScript = [customCallEvents([
    { id: "mix_custom", name: "webhook_list", input: {} },
    { id: "mix_question", name: "AskUserQuestion", input: { questions: [{ id: "x", question: "why?" }] } },
  ])];
  const turn = session.receive("mix_turn", { content: "mix custom and question" }).catch(() => {});
  await eventually(() => b.statuses.includes("requires_action"));
  await eventually(() => controlRequests(b).length === 2);
  expect(controlRequests(b).map(event => event.request.tool_name).sort()).toEqual(["AskUserQuestion", "webhook_list"]);
  session.stop();
  await turn;
  await close();
  b.a.worker_epoch++;

  b.questionResults.set("mix_custom", answered("TOK"));
  b.questionResults.set("mix_question", answered(JSON.stringify({ answers: [{ id: "x", selected: [], custom: "yes" }] })));
  b.modelScript = [textEvents("done mixed")];
  await createMounted(b, DUCK_BOT_WEBHOOK_TOOLS, true);
  await eventually(() => b.requests.length === 2);
  await eventually(() => [...b.publicLog.values()].some(event => event.type === "result"));
  expect(b.requests).toHaveLength(2);
  expect(JSON.stringify(b.requests[1])).toContain("TOK");
  expect(JSON.stringify(b.requests[1])).toContain("yes");
  expect(b.sandboxCount).toBe(0);
});

for (const errorText of ["boom", ""]) {
  test(`live and offline custom tool error text match identically (${errorText || "empty fallback"})`, async () => {
    const expectedText = errorText || "Custom tool execution failed.";

    const liveBackend = newBackend();
    const live = await createMounted(liveBackend, DUCK_BOT_WEBHOOK_TOOLS, true);
    liveBackend.modelScript = [customCallEvents([{ id: "err_live", name: "webhook_list", input: {} }]), textEvents("ok")];
    liveBackend.onApproval = async (payload) => {
      await allowCustomResult(live.session, payload.request_id, {
        isError: true, content: errorText ? [{ type: "text", text: errorText }] : [],
      });
    };
    await live.session.receive("err_live_turn", { content: "run" });
    const liveResult = extractToolResult(liveBackend.requests[1]!);

    const offlineBackend = newBackend();
    await parkOnCustomCalls(offlineBackend, [{ id: "err_offline", name: "webhook_list", input: {} }], "err_offline_turn");
    offlineBackend.questionResults.set("err_offline", answered(errorText || null, true));
    offlineBackend.modelScript = [textEvents("ok")];
    await createMounted(offlineBackend, DUCK_BOT_WEBHOOK_TOOLS, true);
    await eventually(() => offlineBackend.requests.length === 2);
    const offlineResult = extractToolResult(offlineBackend.requests[1]!);

    expect(liveResult).toEqual({ isError: true, text: expectedText });
    expect(offlineResult).toEqual(liveResult);
  });
}

test("invalid parallel custom tool args never emit phantom control_request to OMA", async () => {
  const b = newBackend();
  const { session } = await createMounted(b, DUCK_BOT_WEBHOOK_TOOLS, true);
  b.modelScript = [
    customCallEvents([
      { id: "valid_1", name: "webhook_list", input: {} },
      { id: "invalid_2", name: "webhook_propose", input: {} },
    ]),
    textEvents("handled invalid sibling"),
  ];
  b.onApproval = async (payload) => {
    if (payload.request.tool_name === "webhook_list") {
      await allowCustomResult(session, payload.request_id, textResult(`{"webhooks":[]}`));
    }
  };
  await session.receive("b11_turn", { content: "run valid and invalid custom tools" });
  expect(controlRequests(b).map(event => event.request.tool_use_id)).toEqual(["valid_1"]);
  const invalidResult = extractToolResult(b.requests[1]!, "invalid_2");
  expect(invalidResult.isError).toBe(true);
  expect(invalidResult.text).toContain("missing required property");
  expect(session.approvals.size).toBe(0);
  expect(b.statuses.at(-1)).toBe("idle");
});

test("unknown future built-in tool without custom-tool anchor is never misclassified during recovery", async () => {
  const b = newBackend();
  b.modelScript = [customCallEvents([{ id: "future_1", name: "future_builtin", input: {} }])];
  const first = await createMounted(b, [], true);
  const turn = first.session.receive("b14_turn", { content: "call future builtin" }).catch(() => {});
  await eventually(() => controlRequests(b).length === 1);
  first.session.stop();
  await turn;
  await first.close();
  b.a.worker_epoch++;

  const queried: string[] = [];
  b.questionResults.set("future_1", answered("should-not-be-used"));
  b.modelScript = [textEvents("spurious continuation")];
  const reopen = await createMounted(b, [], false);
  const origGet = reopen.session.backend.getQuestionResult?.bind(reopen.session.backend);
  reopen.session.backend.getQuestionResult = async (sessionId, callId, signal) => {
    queried.push(callId);
    return origGet!(sessionId, callId, signal);
  };
  await reopen.session.open();
  await new Promise(resolve => setTimeout(resolve, 100));
  expect(queried).toEqual([]);
  expect(b.requests).toHaveLength(1);
});

for (const tc of [
  { label: "empty option object", input: { questions: [{ id: "x", question: "why?", options: [{}] }] } },
  { label: "string multi_select", input: { questions: [{ id: "x", question: "why?", multi_select: "false" }] } },
  { label: "numeric header", input: { questions: [{ id: "x", question: "why?", header: 42 }] } },
]) {
  test(`invalid AskUserQuestion schema never emits control_request standalone or mixed (${tc.label})`, async () => {
    const standaloneBackend = newBackend();
    standaloneBackend.a.launch.tools.push("ask_user_question");
    const standalone = await createMounted(standaloneBackend, DUCK_BOT_WEBHOOK_TOOLS, true);
    standaloneBackend.modelScript = [
      customCallEvents([{ id: "bad_q", name: "AskUserQuestion", input: tc.input }]),
      textEvents("recovered standalone"),
    ];
    await standalone.session.receive("bad_q_standalone", { content: tc.label });
    expect(controlRequests(standaloneBackend)).toHaveLength(0);
    expect(standalone.session.approvals.size).toBe(0);
    expect(standalone.session.parkedOnApproval).toBe(false);
    expect(standaloneBackend.statuses.at(-1)).toBe("idle");

    const mixedBackend = newBackend();
    mixedBackend.a.launch.tools.push("ask_user_question");
    const mixed = await createMounted(mixedBackend, DUCK_BOT_WEBHOOK_TOOLS, true);
    mixedBackend.modelScript = [
      customCallEvents([
        { id: "valid_custom", name: "webhook_list", input: {} },
        { id: "bad_q_mixed", name: "AskUserQuestion", input: tc.input },
      ]),
      textEvents("recovered mixed"),
    ];
    mixedBackend.onApproval = async (payload) => {
      if (payload.request.tool_name === "webhook_list") {
        await allowCustomResult(mixed.session, payload.request_id, textResult("OK"));
      }
    };
    await mixed.session.receive("bad_q_mixed_turn", { content: tc.label });
    expect(controlRequests(mixedBackend).map(event => event.request.tool_name)).toEqual(["webhook_list"]);
    expect(mixed.session.approvals.size).toBe(0);
    expect(mixed.session.parkedOnApproval).toBe(false);
    expect(mixedBackend.statuses.at(-1)).toBe("idle");
  });
}
