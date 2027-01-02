import { afterEach, expect, test } from "bun:test";
import { spawn } from "node:child_process";
import { once } from "node:events";
import { mkdtemp, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { ToolCallId } from "@deepseek-ai/dsh-llm";
import { Context } from "@deepseek-ai/cordis";
import { OmaApi } from "../src/api.ts";
import { mountOma } from "../src/plugin.ts";
import { createOmaSession } from "../src/oma-session.ts";
import { validateCustomTools, type CustomToolDefinition } from "../src/custom-tools/index.ts";
import { prefetchMcpApprovals } from "../src/runtime/tool-approvals.ts";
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
    input_schema: {
      type: "object",
      properties: {},
      additionalProperties: false,
    },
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
          type: "array",
          minItems: 1,
          maxItems: 10,
          items: {
            type: "object",
            properties: {
              headers: { type: "object" },
              body: {},
            },
            required: ["body"],
          },
        },
      },
      required: ["proposalId", "fixtures"],
    },
  },
  {
    name: "webhook_request_activation",
    description: "Request user approval to activate a verified webhook automation.",
    input_schema: {
      type: "object",
      properties: {
        proposalId: { type: "string" },
        summary: { type: "string" },
      },
      required: ["proposalId"],
    },
  },
  {
    name: "webhook_status",
    description: "Check activation and recent delivery status of a webhook automation.",
    input_schema: {
      type: "object",
      properties: {
        webhookId: { type: "string" },
      },
      required: ["webhookId"],
    },
  },
];

function customCallEvents(calls: { id: string; name: string; input: unknown }[]) {
  const events: ReturnType<typeof toolEvents> = [
    { type: "message_start", message: { usage: { input_tokens: 10 } } },
  ];
  calls.forEach((call, index) => {
    events.push(
      {
        type: "content_block_start",
        index,
        content_block: { type: "tool_use", id: call.id, name: call.name, input: {} },
      },
      {
        type: "content_block_delta",
        index,
        delta: { type: "input_json_delta", partial_json: JSON.stringify(call.input) },
      },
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
  await eventually(() => [...b.publicLog.values()].filter(event => event.type === "control_request").length === calls.length);
  const statusCountBeforeStop = b.statuses.length;
  first.session.stop();
  await turn;
  await first.close();
  expect(b.statuses.length).toBe(statusCountBeforeStop);
  expect([...b.publicLog.values()].some(event => event.type === "result")).toBe(false);
  expect(b.processed).not.toContain(inputId);
  b.a.worker_epoch++;
}

test("validateCustomTools enforces reserved prefixes, collisions, duplicates, and schema shape", () => {
  expect(() => validateCustomTools(DUCK_BOT_WEBHOOK_TOOLS)).not.toThrow();
  for (const name of [
    "mcp__x", "MCP__X", "ant__x", "ANT__X",
    "Bash", "bash", "Read", "Write", "Edit", "MultiEdit", "Glob", "Grep",
    "WebSearch", "web_search", "WebFetch", "web_fetch",
    "AskUserQuestion", "ask_user_question", "get_port_url",
    "RequestOAuth", "request_oauth",
    "run_code", "skill", "subagent", "list_agents", "send_message", "interrupt_agent", "list_subagent_models", "todo_write",
  ]) {
    expect(() => validateCustomTools([{ name, description: "bad", input_schema: { type: "object" } }])).toThrow();
  }
  expect(() => validateCustomTools([
    { name: "dup", description: "first", input_schema: { type: "object" } },
    { name: "dup", description: "second", input_schema: { type: "object" } },
  ])).toThrow();
  expect(() => validateCustomTools([
    { name: "bad_schema", description: "bad", input_schema: { type: "array" } },
  ])).toThrow();
});

test("Duck-Bot webhook_propose and webhook_simulate register verbatim without sandbox provisioning", async () => {
  const b = new Backend();
  cleanups.push(async () => b.stop());
  const { session } = await createMounted(b);
  b.modelScript = [
    customCallEvents([{
      id: "call_propose",
      name: "webhook_propose",
      input: { name: "deploy-alert", subjectFrom: null, filter: "env == 'prod'", template: "Deploy {{id}}" },
    }]),
    customCallEvents([{
      id: "call_simulate",
      name: "webhook_simulate",
      input: { proposalId: "prop_1", fixtures: [{ headers: { "x-event": "deploy" }, body: { id: 42 } }] },
    }]),
    textEvents("proposal simulated"),
  ];
  b.onApproval = async (payload) => {
    const toolName = payload.request.tool_name;
    const reply = toolName === "webhook_propose"
      ? JSON.stringify({ proposalId: "prop_1", status: "draft" })
      : JSON.stringify({ passed: true, rendered: "Deploy 42" });
    await session.control({
      type: "control_response",
      response: {
        subtype: "success",
        request_id: payload.request_id,
        response: { behavior: "allow", externalResult: { isError: false, content: [{ type: "text", text: reply }] } },
      },
    });
  };
  await session.receive("duckbot_turn", { content: "propose and simulate webhook" });
  const sentTools = b.requests[0]!.tools as { name: string; input_schema: Record<string, unknown> }[];
  const proposeTool = sentTools.find((tool) => tool.name === "webhook_propose");
  const simulateTool = sentTools.find((tool) => tool.name === "webhook_simulate");
  expect(proposeTool?.input_schema).toEqual(DUCK_BOT_WEBHOOK_TOOLS[1]!.input_schema);
  expect(simulateTool?.input_schema).toEqual(DUCK_BOT_WEBHOOK_TOOLS[2]!.input_schema);
  expect(b.sandboxCount).toBe(0);
  expect(b.requests).toHaveLength(3);
  expect(JSON.stringify(b.requests[1])).toContain("prop_1");
  expect(JSON.stringify(b.requests[2])).toContain("Deploy 42");
  expect(b.statuses.at(-1)).toBe("idle");
  expect(session.approvals.size).toBe(0);
});

test("parallel custom tool calls suspend concurrently and accept out-of-order results", async () => {
  const b = new Backend();
  cleanups.push(async () => b.stop());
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
  await eventually(() => [...b.publicLog.values()].filter(event => event.type === "control_request").length === 2);
  const requests = [...b.publicLog.values()].filter(event => event.type === "control_request");
  const req1 = requests.find(event => event.request.tool_use_id === "par_1")!;
  const req2 = requests.find(event => event.request.tool_use_id === "par_2")!;
  expect(session.approvals.size).toBe(2);
  expect(b.sandboxCount).toBe(0);

  await session.control({
    type: "control_response",
    response: {
      subtype: "success",
      request_id: req2.request_id,
      response: { behavior: "allow", externalResult: { isError: false, content: [{ type: "text", text: "status-active" }] } },
    },
  });
  await session.control({
    type: "control_response",
    response: {
      subtype: "success",
      request_id: req1.request_id,
      response: { behavior: "allow", externalResult: { isError: false, content: [{ type: "text", text: "list-ok" }] } },
    },
  });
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
  const b = new Backend();
  cleanups.push(async () => b.stop());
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
        ? { isError: false, content: [{ type: "text", text: "line-1" }, { type: "text", text: "line-2" }] }
        : { isError: true, content: [] };
    await session.control({
      type: "control_response",
      response: {
        subtype: "success",
        request_id: payload.request_id,
        response: { behavior: "allow", externalResult },
      },
    });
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
  const b = new Backend();
  cleanups.push(async () => b.stop());
  const { session } = await createMounted(b);
  b.modelScript = [customCallEvents([{ id: "int_1", name: "webhook_list", input: {} }])];
  const turn = session.receive("int_turn", { content: "list webhooks" });
  await eventually(() => b.statuses.includes("requires_action"));
  const req = [...b.publicLog.values()].find(event => event.type === "control_request")!;
  await session.control({ type: "user.interrupt" });
  await turn;
  expect(session.approvals.size).toBe(0);
  await session.control({
    type: "control_response",
    response: {
      subtype: "success",
      request_id: req.request_id,
      response: { behavior: "allow", externalResult: { isError: false, content: [{ type: "text", text: "late" }] } },
    },
  });
  expect(b.requests).toHaveLength(1);
  expect(b.statuses.at(-1)).toBe("idle");
});

test("oma_refresh_tools hot-refreshes custom tools on the same session", async () => {
  const b = new Backend();
  cleanups.push(async () => b.stop());
  const { session } = await createMounted(b, []);
  b.modelScript = [textEvents("none"), textEvents("added"), textEvents("removed")];
  await session.receive("r1", { content: "turn 1" });
  b.a.launch.custom_tools = [DUCK_BOT_WEBHOOK_TOOLS[0]!];
  await session.receive("r2", { content: "turn 2", oma_refresh_tools: true });
  b.a.launch.custom_tools = [];
  await session.receive("r3", { content: "turn 3", oma_refresh_tools: true });
  expect(b.requests.map((request) => request.tools.some((tool: { name: string }) => tool.name === "webhook_list")))
    .toEqual([false, true, false]);
});

test("SIGTERM while parked on custom tool releases idle without overwriting requires_action", async () => {
  const b = new Backend();
  b.a.launch.custom_tools = DUCK_BOT_WEBHOOK_TOOLS;
  b.modelScript = [customCallEvents([{ id: "custom_sigterm", name: "webhook_list", input: {} }])];
  await b.ready;
  const transcriptRoot = await mkdtemp(join(tmpdir(), "oma-custom-sigterm-"));
  cleanups.push(async () => rm(transcriptRoot, { recursive: true, force: true }));
  cleanups.push(async () => b.stop());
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
  const b = new Backend();
  cleanups.push(async () => b.stop());
  await parkOnCustomCalls(b, [
    { id: "rec_1", name: "webhook_list", input: {} },
    { id: "rec_2", name: "webhook_status", input: { webhookId: "wh_2" } },
  ], "parallel_rec_input");

  b.questionResults.set("rec_1", {
    status: "answered",
    content: [{ type: "text", text: `{"webhooks":["wh_2"]}` }],
    is_error: false,
    interrupted_after: false,
  });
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

  b.questionResults.set("rec_2", {
    status: "answered",
    content: [{ type: "text", text: "boom" }],
    is_error: true,
    interrupted_after: false,
  });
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
  const nextToolResults = (b.requests[1]!.messages as { content?: unknown }[])
    .flatMap((msg) => (Array.isArray(msg.content) ? msg.content : []))
    .filter((block: { type?: string }) => block.type === "tool_result") as { tool_use_id: string; content: string | { text: string }[] }[];
  const rec1Block = nextToolResults.find((block) => block.tool_use_id === "rec_1");
  const rec1Text = typeof rec1Block?.content === "string"
    ? rec1Block.content
    : (rec1Block?.content ?? []).map((part) => part.text).join("\n");
  expect(rec1Text).toBe(`{"webhooks":["wh_2"]}`);
});

test("removed custom tool still recovers stored offline answer after restart", async () => {
  const b = new Backend();
  cleanups.push(async () => b.stop());
  await parkOnCustomCalls(b, [{ id: "removed_1", name: "webhook_list", input: {} }], "removed_input");
  b.questionResults.set("removed_1", {
    status: "answered",
    content: [{ type: "text", text: "TOK" }],
    is_error: false,
    interrupted_after: false,
  });
  b.modelScript = [textEvents("done after removal")];
  await createMounted(b, [], true);
  await eventually(() => b.requests.length === 2);
  await eventually(() => [...b.publicLog.values()].some(event => event.type === "result"));
  expect(b.requests).toHaveLength(2);
  expect(JSON.stringify(b.requests[1])).toContain("TOK");
  expect(b.sandboxCount).toBe(0);
});

test("subagent child threads do not expose root custom tools", async () => {
  const b = new Backend();
  cleanups.push(async () => b.stop());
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
  const b = new Backend();
  cleanups.push(async () => b.stop());
  b.a.launch.tools.push("ask_user_question");
  const { session, close } = await createMounted(b, DUCK_BOT_WEBHOOK_TOOLS, true);
  b.modelScript = [customCallEvents([
    { id: "mix_custom", name: "webhook_list", input: {} },
    { id: "mix_question", name: "AskUserQuestion", input: { questions: [{ id: "x", question: "why?" }] } },
  ])];
  const turn = session.receive("mix_turn", { content: "mix custom and question" }).catch(() => {});
  await eventually(() => b.statuses.includes("requires_action"));
  await eventually(() => [...b.publicLog.values()].filter(event => event.type === "control_request").length === 2);
  const emittedNames = [...b.publicLog.values()]
    .filter(event => event.type === "control_request")
    .map(event => event.request.tool_name);
  expect(emittedNames).toEqual(["webhook_list", "AskUserQuestion"]);
  session.stop();
  await turn;
  await close();
  b.a.worker_epoch++;

  b.questionResults.set("mix_custom", {
    status: "answered",
    content: [{ type: "text", text: "TOK" }],
    is_error: false,
    interrupted_after: false,
  });
  b.questionResults.set("mix_question", {
    status: "answered",
    content: [{ type: "text", text: JSON.stringify({ answers: [{ id: "x", selected: [], custom: "yes" }] }) }],
    is_error: false,
    interrupted_after: false,
  });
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
    const extractToolResult = (request: { messages?: { content: unknown }[] }) => {
      for (const msg of request.messages ?? []) {
        if (!Array.isArray(msg.content)) continue;
        const block = msg.content.find((item: { type?: string }) => item.type === "tool_result") as
          | { is_error?: boolean; content?: string | { type: string; text: string }[] }
          | undefined;
        if (block) {
          const text = typeof block.content === "string"
            ? block.content
            : (block.content ?? []).map((part) => part.text).join("\n");
          return { isError: block.is_error, text };
        }
      }
      throw new Error("Missing tool_result block in next model request");
    };

    const liveBackend = new Backend();
    cleanups.push(async () => liveBackend.stop());
    const live = await createMounted(liveBackend, DUCK_BOT_WEBHOOK_TOOLS, true);
    liveBackend.modelScript = [customCallEvents([{ id: "err_live", name: "webhook_list", input: {} }]), textEvents("ok")];
    liveBackend.onApproval = async (payload) => {
      await live.session.control({
        type: "control_response",
        response: {
          subtype: "success",
          request_id: payload.request_id,
          response: {
            behavior: "allow",
            externalResult: { isError: true, content: errorText ? [{ type: "text", text: errorText }] : [] },
          },
        },
      });
    };
    await live.session.receive("err_live_turn", { content: "run" });
    const liveResult = extractToolResult(liveBackend.requests[1]!);

    const offlineBackend = new Backend();
    cleanups.push(async () => offlineBackend.stop());
    await parkOnCustomCalls(offlineBackend, [{ id: "err_offline", name: "webhook_list", input: {} }], "err_offline_turn");
    offlineBackend.questionResults.set("err_offline", {
      status: "answered",
      content: errorText ? [{ type: "text", text: errorText }] : [],
      is_error: true,
      interrupted_after: false,
    });
    offlineBackend.modelScript = [textEvents("ok")];
    await createMounted(offlineBackend, DUCK_BOT_WEBHOOK_TOOLS, true);
    await eventually(() => offlineBackend.requests.length === 2);
    const offlineResult = extractToolResult(offlineBackend.requests[1]!);

    expect(liveResult).toEqual({ isError: true, text: expectedText });
    expect(offlineResult).toEqual(liveResult);
  });
}

test("prefetchMcpApprovals scans a 25-call parallel batch in O(N) while preserving boundaries", () => {
  const calls = Array.from({ length: 25 }, (_, i) => ({
    type: "tool-call" as const,
    id: ToolCallId(`c_${i}`),
    name: "webhook_list",
    arguments: "{}",
  }));
  let checks = 0;
  let approvals = 0;
  const bridge = {
    approve: async () => { approvals++; return { allowed: true }; },
    runTool: async <T>(_id: string, fn: () => Promise<T>) => fn(),
    approvalChanged: () => {},
  };
  const signal = new AbortController().signal;
  for (const call of calls) {
    prefetchMcpApprovals(bridge, calls, call.id, () => { checks++; return true; }, signal);
  }
  expect(checks).toBe(25);
  expect(approvals).toBe(25);

  const bounded = [
    { type: "tool-call" as const, id: ToolCallId("b_0"), name: "webhook_list", arguments: "{}" },
    { type: "tool-call" as const, id: ToolCallId("b_1"), name: "Bash", arguments: "{}" },
    { type: "tool-call" as const, id: ToolCallId("b_2"), name: "webhook_list", arguments: "not-json" },
    { type: "tool-call" as const, id: ToolCallId("b_3"), name: "webhook_list", arguments: "{}" },
  ];
  const approvedIds: string[] = [];
  const boundedBridge = {
    approve: async (req: { callId: string }) => { approvedIds.push(req.callId); return { allowed: true }; },
    runTool: async <T>(_id: string, fn: () => Promise<T>) => fn(),
    approvalChanged: () => {},
  };
  prefetchMcpApprovals(boundedBridge, bounded, "b_0", (name) => name === "webhook_list", signal);
  expect(approvedIds).toEqual(["b_0"]);
  prefetchMcpApprovals(boundedBridge, bounded, "b_2", (name) => name === "webhook_list", signal);
  expect(approvedIds).toEqual(["b_0"]);
  prefetchMcpApprovals(boundedBridge, bounded, "b_3", (name) => name === "webhook_list", signal);
  expect(approvedIds).toEqual(["b_0", "b_3"]);
});

test("invalid AskUserQuestion schema never prefetches control_request standalone or mixed after custom tool", async () => {
  const invalidCases: { label: string; input: Record<string, unknown> }[] = [
    { label: "empty option object", input: { questions: [{ id: "x", question: "why?", options: [{}] }] } },
    { label: "string multi_select", input: { questions: [{ id: "x", question: "why?", multi_select: "false" }] } },
    { label: "numeric header", input: { questions: [{ id: "x", question: "why?", header: 42 }] } },
  ];

  for (const tc of invalidCases) {
    const standaloneBackend = new Backend();
    cleanups.push(async () => standaloneBackend.stop());
    standaloneBackend.a.launch.tools.push("ask_user_question");
    const standalone = await createMounted(standaloneBackend, DUCK_BOT_WEBHOOK_TOOLS, true);
    standaloneBackend.modelScript = [
      customCallEvents([{ id: "bad_q", name: "AskUserQuestion", input: tc.input }]),
      textEvents("recovered standalone"),
    ];
    await standalone.session.receive("bad_q_standalone", { content: tc.label });
    const standaloneRequests = [...standaloneBackend.publicLog.values()].filter(event => event.type === "control_request");
    expect(standaloneRequests).toHaveLength(0);
    expect(standalone.session.approvals.size).toBe(0);
    expect(standalone.session.parkedOnApproval).toBe(false);
    expect(standaloneBackend.statuses.at(-1)).toBe("idle");

    const mixedBackend = new Backend();
    cleanups.push(async () => mixedBackend.stop());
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
      if (payload.request.tool_name !== "webhook_list") return;
      await mixed.session.control({
        type: "control_response",
        response: {
          subtype: "success",
          request_id: payload.request_id,
          response: { behavior: "allow", externalResult: { isError: false, content: [{ type: "text", text: "OK" }] } },
        },
      });
    };
    await mixed.session.receive("bad_q_mixed_turn", { content: tc.label });
    const mixedRequests = [...mixedBackend.publicLog.values()].filter(event => event.type === "control_request");
    expect(mixedRequests.map(event => event.request.tool_name)).toEqual(["webhook_list"]);
    expect(mixed.session.approvals.size).toBe(0);
    expect(mixed.session.parkedOnApproval).toBe(false);
    expect(mixedBackend.statuses.at(-1)).toBe("idle");
  }
});

test("prefetchMcpApprovals stays O(N) on alternating tool batches", () => {
  const rawCalls = Array.from({ length: 30 }, (_, i) => ({
    type: "tool-call" as const,
    id: ToolCallId(`alt_${i}`),
    name: i % 2 === 0 ? "webhook_list" : "Bash",
    arguments: "{}",
  }));
  let indexReads = 0;
  const trackedCalls = new Proxy(rawCalls, {
    get(target, prop, receiver) {
      if (typeof prop === "string" && /^\d+$/.test(prop)) indexReads++;
      return Reflect.get(target, prop, receiver);
    },
  });
  let approvals = 0;
  const bridge = {
    approve: async () => { approvals++; return { allowed: true }; },
    runTool: async <T>(_id: string, fn: () => Promise<T>) => fn(),
    approvalChanged: () => {},
  };
  const signal = new AbortController().signal;
  for (let i = 0; i < rawCalls.length; i += 2) {
    prefetchMcpApprovals(bridge, trackedCalls, rawCalls[i]!.id, (name) => name === "webhook_list", signal);
  }
  expect(approvals).toBe(15);
  expect(indexReads).toBeLessThanOrEqual(rawCalls.length * 2);
});
