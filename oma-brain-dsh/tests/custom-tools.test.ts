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
import { customToolCallIds, validateCustomTools } from "../src/custom-tools/index.ts";
import type { CustomToolDefinition } from "../src/runtime/contracts.ts";
import { openWorkerSession } from "../src/worker-session.ts";
import { Backend, eventually, modelSystemText, textEvents, toolEvents } from "./backend.ts";
import { subagentScripts } from "./subagent-tools.ts";

const cleanups: (() => Promise<unknown>)[] = [];
afterEach(async () => {
  for (const cleanup of cleanups.splice(0).reverse()) await cleanup();
});

const toolDef = (name: string, input_schema: Record<string, unknown>, description = `Tool ${name}`): CustomToolDefinition => ({
  name, description, input_schema,
});

const DUCK_BOT_WEBHOOK_TOOLS: CustomToolDefinition[] = [
  toolDef("webhook_list", { type: "object", properties: {}, additionalProperties: false }, "List webhook automations configured for the current workspace."),
  toolDef("webhook_propose", {
    type: "object",
    properties: {
      name: { type: "string" },
      subjectFrom: { type: ["string", "null"] },
      filter: { type: ["string", "null"] },
      template: { type: "string" },
    },
    required: ["name", "template"],
    additionalProperties: false,
  }, "Create or update a draft webhook automation proposal."),
  toolDef("webhook_simulate", {
    type: "object",
    properties: {
      proposalId: { type: "string" },
      fixtures: {
        type: "array", minItems: 1, maxItems: 10,
        items: { type: "object", properties: { headers: { type: "object" }, body: {} }, required: ["body"] },
      },
    },
    required: ["proposalId", "fixtures"],
  }, "Simulate a draft webhook automation against sample payloads."),
  toolDef("webhook_request_activation", {
    type: "object",
    properties: { proposalId: { type: "string" }, summary: { type: "string" } },
    required: ["proposalId"],
  }, "Request user approval to activate a verified webhook automation."),
  toolDef("webhook_status", {
    type: "object",
    properties: { webhookId: { type: "string" } },
    required: ["webhookId"],
  }, "Check activation and recent delivery status of a webhook automation."),
];

function newBackend(): Backend {
  const b = new Backend();
  cleanups.push(async () => b.stop());
  return b;
}

const controlRequests = (b: Backend) => [...b.publicLog.values()].filter(event => event.type === "control_request");
const publicResults = (b: Backend) => [...b.publicLog.values()].filter(event => event.type === "result");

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
  if (!block) throw new Error(`Missing tool_result block (${toolUseId ?? "first"}) in next model request`);
  const text = typeof block.content === "string"
    ? block.content
    : (block.content ?? []).map(part => part.text).join("\n");
  return { isError: Boolean(block.is_error), text };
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
  expectedControlCount = calls.length,
) {
  b.modelScript = [customCallEvents(calls)];
  const first = await createMounted(b);
  const turn = first.session.receive(inputId, { content: "run custom tools" }).catch(() => {});
  await eventually(() => b.statuses.includes("requires_action"));
  await eventually(() => controlRequests(b).length === expectedControlCount && first.session.parkedOnApproval);
  const statusCountBeforeStop = b.statuses.length;
  first.session.stop();
  await turn;
  await first.close();
  expect(b.statuses.slice(statusCountBeforeStop).every(status => status === "requires_action")).toBe(true);
  expect(b.statuses.at(-1)).toBe("requires_action");
  expect(publicResults(b)).toHaveLength(0);
  expect(b.processed).not.toContain(inputId);
  b.a.worker_epoch++;
}

test("validateCustomTools enforces prefixes, reserved aliases, uniqueness, compileable schemas, and collisions", async () => {
  expect(() => validateCustomTools(DUCK_BOT_WEBHOOK_TOOLS)).not.toThrow();
  for (const name of ["mcp__x", "MCP__X", "ant__x", "ANT__X", "AskUserQuestion", "ask_user_question", "RequestOAuth", "request_oauth", "Request_OAuth"]) {
    expect(() => validateCustomTools([toolDef(name, { type: "object" })])).toThrow();
  }
  expect(() => validateCustomTools([toolDef("get_weather", { type: "object" }), toolDef("Get_Weather", { type: "object" })])).toThrow();
  for (const count of [512, 513, 1024]) {
    expect(() => validateCustomTools([toolDef("emoji_ok", { type: "object" }, "🌊".repeat(count))])).not.toThrow();
  }
  expect(() => validateCustomTools([toolDef("emoji_over", { type: "object" }, "🌊".repeat(1025))])).toThrow();
  for (const badSchema of [
    { type: "array" },
    { type: "object", Properties: { mode: { type: "string" } } },
    { type: "object", PROPERTIES: { mode: { type: "string" } } },
    { type: "object", properties: { x: { $ref: "#/$defs/missing" } } },
    { type: "object", properties: { x: { type: "number", minimum: "five" } } },
    { $schema: "https://example.com/unknown-dialect", type: "object" },
    { type: "object", patternProperties: { "[unclosed": { type: "string" } } },
  ] as Record<string, unknown>[]) {
    expect(() => validateCustomTools([toolDef("bad_schema", badSchema)])).toThrow();
  }
  expect(() => validateCustomTools([
    toolDef("user_prop_case", { type: "object", properties: { Properties: { type: "string" } } }),
    toolDef("extra_type_key", { type: "object", TYPE: 42, properties: { body: {} } }),
    toolDef("draft_2020", { $schema: "https://json-schema.org/draft/2020-12/schema", type: "object", $defs: { id: { type: "string", minLength: 1 } }, properties: { id: { $ref: "#/$defs/id" } } }),
    toolDef("draft_07", { $schema: "http://json-schema.org/draft-07/schema#", type: "object", definitions: { tag: { type: "string" } }, properties: { tag: { $ref: "#/definitions/tag" } } }),
  ])).not.toThrow();

  for (const name of ["Bash", "bash"]) {
    const b = newBackend();
    await expect(createMounted(b, [toolDef(name, { type: "object" })], true)).rejects.toThrow(/collides/i);
  }
  const b3 = newBackend();
  await expect(createMounted(b3, [toolDef("case_probe", { type: "object", Properties: { mode: { type: "string" } } })], true)).rejects.toThrow(/input_schema/i);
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
  await eventually(() => b.statuses.includes("requires_action") && controlRequests(b).length === 2);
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
    expect(publicResults(b)).toHaveLength(0);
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
  await eventually(() => b.requests.length === 2 && publicResults(b).length === 1);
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
  await eventually(() => b.requests.length === 2 && publicResults(b).length === 1);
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
  await parkOnCustomCalls(b, [
    { id: "mix_custom", name: "webhook_list", input: {} },
    { id: "mix_question", name: "AskUserQuestion", input: { questions: [{ id: "x", question: "why?" }] } },
  ], "mix_turn");
  expect(controlRequests(b).map(event => event.request.tool_name).sort()).toEqual(["AskUserQuestion", "webhook_list"]);

  b.questionResults.set("mix_custom", answered("TOK"));
  b.questionResults.set("mix_question", answered(JSON.stringify({ answers: [{ id: "x", selected: [], custom: "yes" }] })));
  b.modelScript = [textEvents("done mixed")];
  await createMounted(b, DUCK_BOT_WEBHOOK_TOOLS, true);
  await eventually(() => b.requests.length === 2 && publicResults(b).length === 1);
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

test("standard JSON Schema validation rejects minimum, minLength, $ref, additionalProperties schema, enum, and missing required before control_request", async () => {
  const b = newBackend();
  const { session } = await createMounted(b, [
    toolDef("strict_tool", {
      type: "object",
      $defs: {
        item: {
          type: "object",
          properties: { id: { type: "string", minLength: 2 } },
          required: ["id"],
        },
      },
      required: ["count", "label", "item"],
      properties: {
        count: { type: "number", minimum: 5 },
        label: { type: "string", minLength: 3 },
        item: { $ref: "#/$defs/item" },
        mode: { type: "string", enum: ["draft"] },
        target: { type: ["string", "null"], enum: ["staging", null] },
        tags: { type: "array", minItems: 1, maxItems: 2, items: { type: "string", enum: ["alpha", "beta"] } },
      },
      additionalProperties: { type: "boolean" },
    }),
  ]);
  const validBase = { count: 5, label: "abc", item: { id: "ok" } };
  b.modelScript = [
    customCallEvents([
      { id: "ok", name: "strict_tool", input: { ...validBase, mode: "draft", target: null, tags: ["alpha"], extraFlag: true } },
      { id: "bad_min", name: "strict_tool", input: { ...validBase, count: 4 } },
      { id: "bad_minlen", name: "strict_tool", input: { ...validBase, label: "ab" } },
      { id: "bad_ref", name: "strict_tool", input: { ...validBase, item: { id: "x" } } },
      { id: "bad_addprop", name: "strict_tool", input: { ...validBase, extraFlag: "not-a-bool" } },
      { id: "bad_enum", name: "strict_tool", input: { ...validBase, mode: "publish" } },
      { id: "bad_nullable_enum", name: "strict_tool", input: { ...validBase, target: "prod" } },
      { id: "bad_array_item", name: "strict_tool", input: { ...validBase, tags: ["gamma"] } },
      { id: "bad_array_bounds", name: "strict_tool", input: { ...validBase, tags: [] } },
      { id: "bad_missing", name: "strict_tool", input: {} },
    ]),
    textEvents("done"),
  ];
  b.onApproval = async (payload) => {
    await allowCustomResult(session, payload.request_id, textResult("OK"));
  };
  await session.receive("schema_constraints_turn", { content: "probe schema constraints" });
  expect(controlRequests(b).map(payload => payload.request.tool_use_id)).toEqual(["ok"]);
  for (const id of ["bad_min", "bad_minlen", "bad_ref", "bad_addprop", "bad_enum", "bad_nullable_enum", "bad_array_item", "bad_array_bounds", "bad_missing"]) {
    expect(extractToolResult(b.requests[1]!, id).isError).toBe(true);
  }
  expect(extractToolResult(b.requests[1]!, "bad_min").text).toContain(">= 5");
  expect(extractToolResult(b.requests[1]!, "bad_minlen").text).toContain("3");
  expect(extractToolResult(b.requests[1]!, "bad_ref").text).toContain("item.id");
  expect(extractToolResult(b.requests[1]!, "bad_addprop").text).toContain("boolean");
  expect(extractToolResult(b.requests[1]!, "bad_missing").text).toContain("required property");
  expect(session.approvals.size).toBe(0);
  expect(b.statuses.at(-1)).toBe("idle");
});

test("open-world custom tool validator accepts patternProperties, prefixItems, and draft-07 schemas", async () => {
  const customTools: CustomToolDefinition[] = [
    toolDef("pattern_tool", { type: "object", patternProperties: { "^x-": { type: "string" } }, additionalProperties: false }),
    toolDef("tuple_tool", { type: "object", properties: { a: { type: "array", prefixItems: [{ type: "integer" }], items: { type: "string" } } } }),
    toolDef("draft7_tool", { $schema: "http://json-schema.org/draft-07/schema#", type: "object", properties: { pair: { type: "array", items: [{ type: "integer" }], additionalItems: { type: "string" } } } }),
  ];
  const b = newBackend();
  const { session } = await createMounted(b, customTools, true);
  b.modelScript = [
    customCallEvents([
      { id: "pat_1", name: "pattern_tool", input: { "x-valid": "ok" } },
      { id: "tup_1", name: "tuple_tool", input: { a: [1, "tail"] } },
      { id: "d7_1", name: "draft7_tool", input: { pair: [1, "tail"] } },
      { id: "d7_bad", name: "draft7_tool", input: { pair: [1, 2] } },
    ]),
    textEvents("schemas validated"),
  ];
  b.onApproval = async (payload) => {
    await allowCustomResult(session, payload.request_id, textResult(`ok-${payload.request.tool_use_id}`));
  };
  await session.receive("schema_2020_turn", { content: "run pattern, tuple, and draft7 tools" });
  expect(controlRequests(b).map(event => event.request.tool_use_id).sort()).toEqual(["d7_1", "pat_1", "tup_1"]);
  expect(extractToolResult(b.requests[1]!, "d7_bad").isError).toBe(true);
});

test("unknown future built-in tool without custom-tool anchor is never misclassified even if same-name custom tool is added later", async () => {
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
  const reopen = await createMounted(b, [toolDef("future_builtin", { type: "object" }, "Added after shutdown")], false);
  const origGet = reopen.session.backend.getQuestionResult?.bind(reopen.session.backend);
  reopen.session.backend.getQuestionResult = async (sessionId, callId, signal) => {
    queried.push(callId);
    return origGet!(sessionId, callId, signal);
  };
  await reopen.session.open();
  await new Promise(resolve => setTimeout(resolve, 100));
  expect(queried).toEqual([]);
  expect(b.requests).toHaveLength(1);
  const recoveredResult = reopen.session.agent.session.snapshotEvents().find(
    event => event.type === "tool/result" && event.data.message.toolCallId === "future_1",
  );
  expect(recoveredResult?.type === "tool/result" ? recoveredResult.data.error?.code : undefined).toBe("TOOL_OUTCOME_UNKNOWN");
});

test("P1-2 Path A: exclusive invalid AskUserQuestion barrier before legal sibling resumes unstarted sibling after restart", async () => {
  const b = newBackend();
  b.a.launch.tools.push("ask_user_question");
  await parkOnCustomCalls(b, [
    { id: "v1", name: "webhook_list", input: {} },
    { id: "q1", name: "AskUserQuestion", input: { questions: [{ id: "x", question: "why?", header: 42 }] } },
    { id: "v2", name: "webhook_list", input: {} },
  ], "path_a_input", 1);
  expect(controlRequests(b).map(event => event.request.tool_use_id)).toEqual(["v1"]);

  b.questionResults.set("v1", answered("ACTUAL-v1"));
  b.modelScript = [textEvents("all 3 handled")];
  const reopened = await createMounted(b, DUCK_BOT_WEBHOOK_TOOLS, false);
  b.onApproval = async (payload) => {
    if (payload.request.tool_use_id === "v2") {
      await allowCustomResult(reopened.session, payload.request_id, textResult("ACTUAL-v2"));
    }
  };
  await reopened.session.open();
  await eventually(() => b.requests.length === 2 && publicResults(b).length === 1);
  expect(publicResults(b)[0]!.subtype).toBe("success");
  expect(controlRequests(b).map(event => event.request.tool_use_id)).toEqual(["v1", "v2"]);
  expect(extractToolResult(b.requests[1]!, "v1")).toEqual({ isError: false, text: "ACTUAL-v1" });
  expect(extractToolResult(b.requests[1]!, "q1").isError).toBe(true);
  expect(extractToolResult(b.requests[1]!, "q1").text).not.toContain("TOOL_OUTCOME_UNKNOWN");
  expect(extractToolResult(b.requests[1]!, "v2")).toEqual({ isError: false, text: "ACTUAL-v2" });
});

test("P1-2 Path B: 30 legal custom calls with default maxParallelToolCalls=25 park in waves and recover all 30 results", async () => {
  const b = newBackend();
  const calls = Array.from({ length: 30 }, (_, i) => ({ id: `id${i}`, name: "webhook_list", input: {} }));
  await parkOnCustomCalls(b, calls, "batch_30_input", 25);
  expect(controlRequests(b)).toHaveLength(25);

  for (let i = 0; i < 25; i++) b.questionResults.set(`id${i}`, answered(`res-id${i}`));
  const wave2 = await createMounted(b, DUCK_BOT_WEBHOOK_TOOLS, false);
  const openWave2 = wave2.session.open().catch(() => {});
  await eventually(() => controlRequests(b).length === 30 && wave2.session.parkedOnApproval);
  expect(b.requests).toHaveLength(1);
  expect(publicResults(b)).toHaveLength(0);
  wave2.session.stop();
  await openWave2;
  await wave2.close();
  b.a.worker_epoch++;

  for (let i = 25; i < 30; i++) b.questionResults.set(`id${i}`, answered(`res-id${i}`));
  b.modelScript = [textEvents("all 30 done")];
  const wave3 = await createMounted(b, DUCK_BOT_WEBHOOK_TOOLS, true);
  await eventually(() => b.requests.length === 2 && publicResults(b).length === 1);
  expect(publicResults(b)[0]!.subtype).toBe("success");
  const nativeResults = wave3.session.agent.session.snapshotEvents().filter(event => event.type === "tool/result");
  expect(nativeResults).toHaveLength(30);
  expect(nativeResults.every(event => !event.data.message.isError)).toBe(true);
  expect(extractToolResult(b.requests[1]!, "id0").text).toBe("res-id0");
  expect(extractToolResult(b.requests[1]!, "id24").text).toBe("res-id24");
  expect(extractToolResult(b.requests[1]!, "id25").text).toBe("res-id25");
  expect(extractToolResult(b.requests[1]!, "id29").text).toBe("res-id29");
});

test("P1-2 cancellation: user.interrupt during resumed unstarted wave aborts cleanly without replaying wave 1", async () => {
  const b = newBackend();
  const calls = Array.from({ length: 27 }, (_, i) => ({ id: `c${i}`, name: "webhook_list", input: {} }));
  await parkOnCustomCalls(b, calls, "batch_27_interrupt", 25);
  for (let i = 0; i < 25; i++) b.questionResults.set(`c${i}`, answered(`res-c${i}`));

  const wave2 = await createMounted(b, DUCK_BOT_WEBHOOK_TOOLS, false);
  const opening = wave2.session.open();
  await eventually(() => controlRequests(b).length === 27 && wave2.session.parkedOnApproval);
  await wave2.session.control({ type: "user.interrupt" });
  await opening;
  await eventually(() => publicResults(b).length === 1);
  expect(publicResults(b)[0]!.subtype).toBe("success");
  expect(b.requests).toHaveLength(1);
  expect(controlRequests(b)).toHaveLength(27);
  expect(b.statuses.at(-1)).toBe("idle");
});

test("P1-3: idle update removing custom_tools: [] does not break restart recovery of previously parked invalid sibling", async () => {
  const b = newBackend();
  await parkOnCustomCalls(b, [
    { id: "v1", name: "webhook_list", input: {} },
    { id: "z1", name: "webhook_propose", input: {} },
  ], "p1_3_idle_remove", 1);

  b.questionResults.set("v1", answered("ACTUAL-v1"));
  b.modelScript = [textEvents("recovered after custom_tools cleared")];
  const reopened = await createMounted(b, [], true);
  await eventually(() => b.requests.length === 2 && publicResults(b).length === 1);
  expect(publicResults(b)[0]!.subtype).toBe("success");
  expect(extractToolResult(b.requests[1]!, "v1")).toEqual({ isError: false, text: "ACTUAL-v1" });
  const z1Result = extractToolResult(b.requests[1]!, "z1");
  expect(z1Result.isError).toBe(true);
  expect(z1Result.text).toContain("required property");
  const z1Event = reopened.session.agent.session.snapshotEvents().find(
    event => event.type === "tool/result" && event.data.message.toolCallId === "z1",
  );
  expect(z1Event?.type === "tool/result" ? z1Event.data.error?.code : undefined).toBe("INVALID_ARGS");
});

for (const tc of [
  { label: "V,Z", calls: [{ id: "v1", name: "webhook_list", input: {} }, { id: "z1", name: "webhook_propose", input: {} }], expectedRequests: ["v1"], invalidId: "z1" },
  { label: "Z,V", calls: [{ id: "z1", name: "webhook_propose", input: {} }, { id: "v1", name: "webhook_list", input: {} }], expectedRequests: ["v1"], invalidId: "z1" },
  { label: "V,Z,W", calls: [{ id: "v1", name: "webhook_list", input: {} }, { id: "z1", name: "webhook_propose", input: {} }, { id: "w1", name: "webhook_status", input: { webhookId: "W" } }], expectedRequests: ["v1", "w1"], invalidId: "z1" },
  { label: "V,Q", calls: [{ id: "v1", name: "webhook_list", input: {} }, { id: "q1", name: "AskUserQuestion", input: { questions: [{ id: "x", question: "why?", header: 42 }] } }], expectedRequests: ["v1"], invalidId: "q1", enableQuestion: true },
]) {
  test(`mixed valid and invalid sibling batch (${tc.label}) recovers cleanly after restart`, async () => {
    const b = newBackend();
    if (tc.enableQuestion) b.a.launch.tools.push("ask_user_question");
    await parkOnCustomCalls(b, tc.calls, `mix_inv_${tc.label}`, tc.expectedRequests.length);
    expect(controlRequests(b).map(event => event.request.tool_use_id).sort()).toEqual([...tc.expectedRequests].sort());

    for (const id of tc.expectedRequests) b.questionResults.set(id, answered(`ACTUAL-${id}`));
    b.modelScript = [textEvents(`recovered ${tc.label}`)];
    await createMounted(b, DUCK_BOT_WEBHOOK_TOOLS, true);
    await eventually(() => b.requests.length === 2 && publicResults(b).length === 1);
    expect(publicResults(b)[0]!.subtype).toBe("success");
    for (const id of tc.expectedRequests) {
      expect(extractToolResult(b.requests[1]!, id)).toEqual({ isError: false, text: `ACTUAL-${id}` });
    }
    const invalidOutcome = extractToolResult(b.requests[1]!, tc.invalidId);
    expect(invalidOutcome.isError).toBe(true);
    expect(invalidOutcome.text).not.toContain("TOOL_NOT_STARTED");
  });
}

for (const tc of [
  { label: "empty option object", input: { questions: [{ id: "x", question: "why?", options: [{}] }] } },
  { label: "string multi_select", input: { questions: [{ id: "x", question: "why?", multi_select: "false" }] } },
  { label: "numeric header", input: { questions: [{ id: "x", question: "why?", header: 42 }] } },
]) {
  test(`invalid AskUserQuestion schema never emits control_request standalone or mixed (${tc.label})`, async () => {
    const standaloneBackend = newBackend();
    standaloneBackend.a.launch.tools.push("ask_user_question");
    const standalone = await createMounted(standaloneBackend, DUCK_BOT_WEBHOOK_TOOLS, true);
    standaloneBackend.modelScript = [customCallEvents([{ id: "bad_q", name: "AskUserQuestion", input: tc.input }]), textEvents("recovered standalone")];
    await standalone.session.receive("bad_q_standalone", { content: tc.label });
    expect(controlRequests(standaloneBackend)).toHaveLength(0);
    expect(standalone.session.approvals.size).toBe(0);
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
    expect(mixedBackend.statuses.at(-1)).toBe("idle");
  });
}

test("completed custom tool call IDs are evicted from externalCustomCallIds while retaining durable plugin records", async () => {
  const b = newBackend();
  const { session } = await createMounted(b);
  const pendingIds = (session as unknown as { externalCustomCallIds: Set<string> }).externalCustomCallIds;
  b.modelScript = [
    customCallEvents([{ id: "evict_1", name: "webhook_list", input: {} }]),
    customCallEvents([{ id: "evict_2", name: "webhook_list", input: {} }]),
    textEvents("done"),
  ];
  const seenWhilePending: number[] = [];
  b.onApproval = async (payload) => {
    seenWhilePending.push(pendingIds.size);
    await allowCustomResult(session, payload.request_id, textResult("ok"));
  };
  await session.receive("evict_turn", { content: "run two sequential calls" });
  expect(seenWhilePending).toEqual([1, 1]);
  expect(pendingIds.size).toBe(0);
  expect(customToolCallIds(session.agent.session.snapshotEvents())).toEqual(new Set(["evict_1", "evict_2"]));

  b.onApproval = undefined;
  b.modelScript = [customCallEvents([{ id: "evict_interrupt", name: "webhook_list", input: {} }])];
  const interruptedTurn = session.receive("evict_interrupt_turn", { content: "interrupt call" });
  await eventually(() => controlRequests(b).length === 3);
  expect(pendingIds.has("evict_interrupt")).toBe(true);
  await session.control({ type: "user.interrupt" });
  await interruptedTurn;
  expect(pendingIds.size).toBe(0);
});
