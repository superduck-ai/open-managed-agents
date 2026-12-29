import { afterEach, expect, test } from "bun:test";
import { Context } from "@deepseek-ai/cordis";
import { SessionSeq, type SessionEvent } from "@deepseek-ai/dsh-session";
import { createAssistantMessage, createToolResultMessage, ToolCallId } from "@deepseek-ai/dsh-llm";
import { OmaApi } from "../src/api.ts";
import { mountOma } from "../src/plugin.ts";
import { createOmaSession } from "../src/oma-session.ts";
import { startWorkers } from "../src/worker.ts";
import { Backend, eventually, textEvents, toolEvents } from "./backend.ts";
import { completedInputs } from "./session-log.ts";

const cleanups: (() => Promise<unknown>)[] = [];
afterEach(async () => {
  for (const cleanup of cleanups.splice(0).reverse()) await cleanup();
});

const questions = [
  { id: "mode", question: "Which mode?", options: [{ label: "Small" }, { label: "Full" }] },
];

function askEvents(id = "ask_1") {
  const events = toolEvents("unused", id);
  events[1]!.content_block.name = "AskUserQuestion";
  events[2]!.delta.partial_json = JSON.stringify({ questions });
  return events;
}

function validAnswerText(choice = "Small"): string {
  return JSON.stringify({ answers: [{ id: "mode", selected: [choice] }] });
}

async function createMounted(b: Backend, open = true) {
  await b.ready;
  if (!b.a.launch.tools.includes("ask_user_question")) b.a.launch.tools.push("ask_user_question");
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

async function parkOnQuestion(b: Backend, inputId = "ask_input", callId = "ask_1") {
  b.modelScript = [askEvents(callId)];
  const first = await createMounted(b);
  const turn = first.session.receive(inputId, { content: "Ask me" }).catch(() => {});
  await eventually(() => b.statuses.includes("requires_action"));
  const statusCountBeforeStop = b.statuses.length;
  first.session.stop();
  await turn;
  await first.close();
  expect(b.statuses.length).toBe(statusCountBeforeStop);
  expect([...b.publicLog.values()].some(event => event.type === "result")).toBe(false);
  expect(b.processed).not.toContain(inputId);
  b.a.worker_epoch++;
}

test("failed question-result GET fails admission instead of falling back", async () => {
  const b = new Backend();
  cleanups.push(async () => b.stop());
  await parkOnQuestion(b);
  b.questionResultStatus = 503;
  const next = await createMounted(b, false);
  await expect(next.session.open()).rejects.toThrow("OMA HTTP 503");
  expect(b.requests).toHaveLength(1);
});

test("pending question falls through without parking before server wake is enabled", async () => {
  const b = new Backend();
  cleanups.push(async () => b.stop());
  await parkOnQuestion(b, "pending_input", "ask_pending");
  const next = await createMounted(b);
  expect(b.requests).toHaveLength(1);
  expect(b.publicLog.get("pending_input_recovery_result")?.is_error).toBe(true);
  expect(completedInputs(next.session)).toContain("pending_input");
});

test("offline AskUserQuestion answer recovers, continues once, ignores redelivered control_response, and accepts next user message", async () => {
  const b = new Backend();
  cleanups.push(async () => b.stop());
  await parkOnQuestion(b, "ask_input", "ask_1");
  b.questionResults.set("ask_1", {
    status: "answered",
    content: [{ type: "text", text: validAnswerText("Full") }],
    is_error: false,
    interrupted_after: false,
  });
  let receivedDuringRecovery = false;
  b.onModel = async (request) => {
    if (!receivedDuringRecovery && b.requests.length === 2) {
      receivedDuringRecovery = true;
      await recovered.session.receive("ctrl_redelivered", {
        type: "control_response",
        response: { subtype: "success", request_id: "stale_req", response: { behavior: "allow" } },
      });
    }
    return textEvents(b.requests.length === 2 ? "continued after answer" : "next turn answer");
  };
  const recoveryStart = b.timeline.length;
  const recovered = await createMounted(b, false);
  await recovered.session.open();
  const recovery = b.timeline.slice(recoveryStart);
  const resultIndex = recovery.findIndex(event => event.type === "result" && event.is_error === false);
  const idleIndex = recovery.findIndex(event => event.type === "worker.status" && event.status === "idle");
  expect(resultIndex).toBeGreaterThan(-1);
  expect(idleIndex).toBeGreaterThan(resultIndex);
  expect(b.requests).toHaveLength(2);
  expect(JSON.stringify(b.requests[1]!.messages)).toContain("Full");
  expect(b.sandboxCount).toBe(0);
  expect(completedInputs(recovered.session)).toContain("ask_input");
  await eventually(() => b.processed.includes("ctrl_redelivered"));
  await recovered.session.receive("next_input", { content: "follow up question" });
  expect(b.requests).toHaveLength(3);
  expect(b.publicLog.get("next_input_result")?.is_error).toBe(false);
});

test.each([
  { label: "explicit decline text", content: [{ type: "text", text: "User declined to answer." }], want: "User declined to answer." },
  { label: "empty decline fallback", content: [{ type: "text", text: "" }], want: "User question was cancelled" },
])("offline AskUserQuestion decline ($label) recovers error text and continues once", async ({ content, want }) => {
  const b = new Backend();
  cleanups.push(async () => b.stop());
  await parkOnQuestion(b, "decline_input", "ask_decline");
  b.questionResults.set("ask_decline", {
    status: "answered",
    content,
    is_error: true,
    interrupted_after: false,
  });
  b.modelScript = [textEvents("handled decline")];
  const recovered = await createMounted(b);
  expect(b.requests).toHaveLength(2);
  expect(JSON.stringify(b.requests[1]!.messages)).toContain(want);
  const toolResult = [...b.publicLog.values()].find(event => event.type === "user")?.message?.content?.[0];
  expect(toolResult?.is_error).toBe(true);
  expect(b.publicLog.get("decline_input_result")?.is_error).toBe(false);
  expect(completedInputs(recovered.session)).toContain("decline_input");
});

test("malformed answer and not_requested yield visible tool errors without auto-continuing", async () => {
  for (const mode of ["malformed", "not_requested"] as const) {
    const b = new Backend();
    cleanups.push(async () => b.stop());
    await parkOnQuestion(b, `input_${mode}`, `ask_${mode}`);
    if (mode === "malformed") {
      b.questionResults.set(`ask_${mode}`, {
        status: "answered",
        content: [{ type: "text", text: "{not-json" }],
        is_error: false,
        interrupted_after: false,
      });
    } else {
      b.questionResults.set(`ask_${mode}`, { status: "not_requested" });
    }
    const recovered = await createMounted(b);
    expect(b.requests).toHaveLength(1);
    const toolResult = [...b.publicLog.values()].find(event => event.type === "user")?.message?.content?.[0];
    expect(toolResult?.is_error).toBe(true);
    expect(b.publicLog.get(`input_${mode}_recovery_result`)?.is_error).toBe(true);
    expect(completedInputs(recovered.session)).toContain(`input_${mode}`);
  }
});

test("scoped interrupt suppression prevents auto-continuation for answered+interrupted_after and interrupted", async () => {
  for (const mode of ["interrupted_after", "interrupted"] as const) {
    const b = new Backend();
    cleanups.push(async () => b.stop());
    await parkOnQuestion(b, `int_${mode}`, `ask_${mode}`);
    if (mode === "interrupted_after") {
      b.questionResults.set(`ask_${mode}`, {
        status: "answered",
        content: [{ type: "text", text: validAnswerText("Small") }],
        is_error: false,
        interrupted_after: true,
      });
    } else {
      b.questionResults.set(`ask_${mode}`, { status: "interrupted" });
    }
    const recovered = await createMounted(b);
    expect(b.requests).toHaveLength(1);
    expect(b.publicLog.get(`int_${mode}_result`)?.is_error).toBe(false);
    expect(completedInputs(recovered.session)).toContain(`int_${mode}`);
  }
});

test("batched AskUserQuestion continues once when all calls are answered", async () => {
  const b = new Backend();
  cleanups.push(async () => b.stop());
  const firstAsk = askEvents("ask_a");
  const secondAsk = askEvents("ask_b").slice(1, 4).map(event => ({ ...event, index: 1 }));
  b.modelScript = [[...firstAsk.slice(0, 4), ...secondAsk, ...firstAsk.slice(4)], textEvents("batch continued")];
  const first = await createMounted(b);
  const turn = first.session.receive("batch_input", { content: "ask two" }).catch(() => {});
  await eventually(() => first.session.approvals.size >= 1 && b.statuses.includes("requires_action"));
  first.session.stop();
  await turn;
  await first.close();
  b.a.worker_epoch++;

  b.questionResults.set("ask_a", {
    status: "answered",
    content: [{ type: "text", text: validAnswerText("Small") }],
    is_error: false,
    interrupted_after: false,
  });
  b.questionResults.set("ask_b", {
    status: "answered",
    content: [{ type: "text", text: validAnswerText("Full") }],
    is_error: false,
    interrupted_after: false,
  });
  const resumed = await createMounted(b);
  expect(b.requests).toHaveLength(2);
  expect(b.publicLog.get("batch_input_result")?.is_error).toBe(false);
  expect(completedInputs(resumed.session)).toContain("batch_input");
});

test("mixed sibling tool step with AskUserQuestion and Bash does not auto-continue", async () => {
  const b = new Backend();
  cleanups.push(async () => b.stop());
  const ask = askEvents("ask_mix");
  const bash = toolEvents("echo hi", "bash_mix").slice(1, 4).map(event => ({ ...event, index: 1 }));
  b.modelScript = [[...ask.slice(0, 4), ...bash, ...ask.slice(4)]];
  const first = await createMounted(b);
  const turn = first.session.receive("mix_input", { content: "ask and bash" }).catch(() => {});
  await eventually(() => b.statuses.includes("requires_action"));
  first.session.stop();
  await turn;
  await first.close();
  b.a.worker_epoch++;

  b.questionResults.set("ask_mix", {
    status: "answered",
    content: [{ type: "text", text: validAnswerText("Small") }],
    is_error: false,
    interrupted_after: false,
  });
  const resumed = await createMounted(b);
  expect(b.requests).toHaveLength(1);
  expect(b.publicLog.get("mix_input_recovery_result")?.is_error).toBe(true);
  expect(completedInputs(resumed.session)).toContain("mix_input");
});

test("crash boundaries: before step/start continues once, after step/start does not replay, after completed turn/end recovers completed", async () => {
  const buildBase = async (mode: "before_step_start" | "after_step_start" | "after_completed_turn_end") => {
    const b = new Backend();
    cleanups.push(async () => b.stop());
    await parkOnQuestion(b, "boundary_input", "ask_boundary");
    const callEntry = [...b.privateLog.values()].find(entry => entry.type === "dsh_log" && entry.data?.type === "tool/call" && entry.data.data.callId === "ask_boundary");
    expect(callEntry).toBeDefined();
    const callEvent = callEntry!.data as Extract<SessionEvent, { type: "tool/call" }>;
    const seqs = [...b.privateLog.values()].filter(entry => entry.type === "dsh_log" && "seq" in entry.data).map(entry => entry.data.seq as number);
    let nextSeq = Math.max(...seqs) + 1;
    const appendRemote = (data: Record<string, unknown>) => {
      const event = { ...data, seq: SessionSeq(nextSeq++), time: Date.now() };
      b.privateLog.set(`dsh_log:${encodeURIComponent(b.a.session_id)}:${encodeURIComponent(b.a.session_id)}:${event.seq}`, {
        type: "dsh_log",
        uuid: `dsh_log:${encodeURIComponent(b.a.session_id)}:${encodeURIComponent(b.a.session_id)}:${event.seq}`,
        data: event,
      });
    };
    appendRemote({
      type: "tool/result",
      data: {
        turn: callEvent.data.turn,
        step: callEvent.data.step,
        message: createToolResultMessage({
          callId: ToolCallId("ask_boundary"),
          content: [{ type: "text", text: validAnswerText("Small") }],
          isError: false,
        }),
      },
      surfaceOp: "append",
      sourceEventSeqs: [callEvent.seq],
    });
    appendRemote({ type: "step/end", data: { turn: callEvent.data.turn, step: callEvent.data.step } });
    appendRemote({ type: "turn/end", data: { turn: callEvent.data.turn, reason: { kind: "interrupted" } } });
    if (mode === "after_step_start" || mode === "after_completed_turn_end") {
      appendRemote({ type: "turn/start", data: { turn: callEvent.data.turn + 1 } });
      appendRemote({ type: "step/start", data: { turn: callEvent.data.turn + 1, step: 1 } });
    }
    if (mode === "after_completed_turn_end") {
      appendRemote({
        type: "assistant/message",
        data: {
          turn: callEvent.data.turn + 1,
          step: 1,
          stream: [],
          message: createAssistantMessage({
            content: [{ type: "text", text: "already finished followup" }],
            source: { provider: `oma:${b.a.session_id}`, model: b.a.launch.model },
          }),
        },
        surfaceOp: "append",
      });
      appendRemote({ type: "step/end", data: { turn: callEvent.data.turn + 1, step: 1 } });
      appendRemote({ type: "turn/end", data: { turn: callEvent.data.turn + 1, reason: { kind: "completed" } } });
    }
    b.questionResults.set("ask_boundary", {
      status: "answered",
      content: [{ type: "text", text: validAnswerText("Small") }],
      is_error: false,
      interrupted_after: false,
    });
    return b;
  };

  {
    const b = await buildBase("before_step_start");
    b.modelScript = [textEvents("recovered after resume")];
    const resumed = await createMounted(b);
    expect(b.requests).toHaveLength(2);
    expect(b.publicLog.get("boundary_input_result")?.is_error).toBe(false);
    expect(completedInputs(resumed.session)).toContain("boundary_input");
  }
  {
    const b = await buildBase("after_step_start");
    const resumed = await createMounted(b);
    expect(b.requests).toHaveLength(1);
    expect(b.publicLog.get("boundary_input_recovery_result")?.is_error).toBe(true);
    expect(completedInputs(resumed.session)).toContain("boundary_input");
  }
  {
    const b = await buildBase("after_completed_turn_end");
    const resumed = await createMounted(b);
    expect(b.requests).toHaveLength(1);
    expect(b.publicLog.get("boundary_input_result")?.is_error).toBe(false);
    expect(completedInputs(resumed.session)).toContain("boundary_input");
  }
});

test("live AskUserQuestion answer flushes step/start replication before next model request even when pendingEvents is empty", async () => {
  const b = new Backend();
  cleanups.push(async () => b.stop());
  const { session } = await createMounted(b);
  let sawStepStartInPrivateLogBeforeSecondModelRequest = false;
  b.onModel = async () => {
    if (b.requests.length === 1) return askEvents("ask_live_flush");
    const events = [...b.privateLog.values()].filter(entry => entry.type === "dsh_log" && "seq" in entry.data).map(entry => entry.data as SessionEvent);
    const resultIdx = events.findLastIndex(event => event.type === "tool/result" && event.data.message.toolCallId === "ask_live_flush");
    sawStepStartInPrivateLogBeforeSecondModelRequest = resultIdx >= 0 && events.slice(resultIdx + 1).some(event => event.type === "step/start");
    return textEvents("live done");
  };
  b.onApproval = async (call) => {
    await session.control({
      type: "control_response",
      response: {
        subtype: "success",
        request_id: call.request_id,
        response: {
          behavior: "allow",
          externalResult: { isError: false, content: [{ type: "text", text: validAnswerText("Small") }] },
        },
      },
    });
  };
  await session.receive("live_flush_input", { content: "ask live" });
  expect(b.requests).toHaveLength(2);
  expect(sawStepStartInPrivateLogBeforeSecondModelRequest).toBe(true);
});

test("live-journaled malformed AskUserQuestion answer crashing before step/start does not auto-continue", async () => {
  const b = new Backend();
  cleanups.push(async () => b.stop());
  await parkOnQuestion(b, "malformed_live_input", "ask_malformed_live");
  const callEntry = [...b.privateLog.values()].find(entry => entry.type === "dsh_log" && entry.data?.type === "tool/call" && entry.data.data.callId === "ask_malformed_live");
  expect(callEntry).toBeDefined();
  const callEvent = callEntry!.data as Extract<SessionEvent, { type: "tool/call" }>;
  const seqs = [...b.privateLog.values()].filter(entry => entry.type === "dsh_log" && "seq" in entry.data).map(entry => entry.data.seq as number);
  let nextSeq = Math.max(...seqs) + 1;
  const appendRemote = (data: Record<string, unknown>) => {
    const event = { ...data, seq: SessionSeq(nextSeq++), time: Date.now() };
    b.privateLog.set(`dsh_log:${encodeURIComponent(b.a.session_id)}:${encodeURIComponent(b.a.session_id)}:${event.seq}`, {
      type: "dsh_log",
      uuid: `dsh_log:${encodeURIComponent(b.a.session_id)}:${encodeURIComponent(b.a.session_id)}:${event.seq}`,
      data: event,
    });
  };
  appendRemote({
    type: "tool/result",
    data: {
      turn: callEvent.data.turn,
      step: callEvent.data.step,
      message: createToolResultMessage({
        callId: ToolCallId("ask_malformed_live"),
        content: [{ type: "text", text: "Invalid user question answers" }],
        isError: true,
      }),
    },
    surfaceOp: "append",
    sourceEventSeqs: [callEvent.seq],
  });
  appendRemote({ type: "step/end", data: { turn: callEvent.data.turn, step: callEvent.data.step } });
  appendRemote({ type: "turn/end", data: { turn: callEvent.data.turn, reason: { kind: "interrupted" } } });
  b.questionResults.set("ask_malformed_live", {
    status: "answered",
    content: [{ type: "text", text: "{not valid json" }],
    is_error: false,
    interrupted_after: false,
  });
  const resumed = await createMounted(b);
  expect(b.requests).toHaveLength(1);
  expect(b.publicLog.get("malformed_live_input_recovery_result")?.is_error).toBe(true);
  expect(completedInputs(resumed.session)).toContain("malformed_live_input");
});

test("interrupted child subagent alongside verified root AskUserQuestion does not trigger root continuation", async () => {
  const b = new Backend();
  cleanups.push(async () => b.stop());
  await parkOnQuestion(b, "subagent_int_input", "ask_with_child");
  b.questionResults.set("ask_with_child", {
    status: "answered",
    content: [{ type: "text", text: validAnswerText("Small") }],
    is_error: false,
    interrupted_after: false,
  });
  const next = await createMounted(b, false);
  const restoreOriginal = next.session.subagents.restore.bind(next.session.subagents);
  next.session.subagents.restore = async () => {
    await restoreOriginal();
    next.session.pendingEvents.push({
      type: "session.thread_status_idle",
      uuid: "child_interrupted_status",
      session_thread_id: "sthr_child_1",
      stop_reason: { type: "interrupted" },
    });
  };
  await next.session.open();
  expect(b.requests).toHaveLength(1);
  expect(b.publicLog.get("subagent_int_input_recovery_result")?.is_error).toBe(true);
  expect(completedInputs(next.session)).toContain("subagent_int_input");
});

test("mixed content blocks (text + search_result) fail identically on live and recovery paths", async () => {
  const mixedContent = [{ type: "text", text: validAnswerText("Small") }, { type: "search_result" }];
  const liveBackend = new Backend();
  cleanups.push(async () => liveBackend.stop());
  liveBackend.modelScript = [askEvents("ask_mixed_live"), textEvents("after live rejection")];
  const live = await createMounted(liveBackend);
  liveBackend.onApproval = async (call) => {
    await live.session.control({
      type: "control_response",
      response: {
        subtype: "success",
        request_id: call.request_id,
        response: { behavior: "allow", externalResult: { isError: false, content: mixedContent } },
      },
    });
  };
  await live.session.receive("mixed_live", { content: "ask" });
  const liveResult = live.session.agent.session.snapshotEvents().find(
    event => event.type === "tool/result" && event.data.message.toolCallId === "ask_mixed_live",
  );
  expect(liveResult?.type === "tool/result" && liveResult.data.message.isError).toBe(true);
  expect(liveResult?.type === "tool/result" && liveResult.data.message.content[0]?.type === "text" && liveResult.data.message.content[0].text).toContain("Invalid external tool result");

  const recoveryBackend = new Backend();
  cleanups.push(async () => recoveryBackend.stop());
  await parkOnQuestion(recoveryBackend, "mixed_rec", "ask_mixed_rec");
  recoveryBackend.questionResults.set("ask_mixed_rec", {
    status: "answered",
    content: mixedContent,
    is_error: false,
    interrupted_after: false,
  });
  const recovered = await createMounted(recoveryBackend);
  const recResult = recovered.session.agent.session.snapshotEvents().find(
    event => event.type === "tool/result" && event.data.message.toolCallId === "ask_mixed_rec",
  );
  expect(recResult?.type === "tool/result" && recResult.data.message.isError).toBe(true);
  expect(recResult?.type === "tool/result" && recResult.data.message.content[0]?.type === "text" && recResult.data.message.content[0].text).toContain("Invalid external tool result");
  expect(recoveryBackend.requests).toHaveLength(1);
});

test("recovered follow-up asking a second question frees openWorkerSession immediately and releases once on shutdown", async () => {
  const b = new Backend();
  cleanups.push(async () => b.stop());
  await parkOnQuestion(b, "chained_input", "ask_first");
  b.questionResults.set("ask_first", {
    status: "answered",
    content: [{ type: "text", text: validAnswerText("Small") }],
    is_error: false,
    interrupted_after: false,
  });
  b.modelScript = [askEvents("ask_second")];
  const ctx = new Context();
  const api = new OmaApi(b.url);
  const client = await mountOma(ctx, api);
  let claimCalls = 0;
  let wakeClaim: (() => void) | undefined;
  const claims = {
    claim: async (blockMs: number, signal: AbortSignal) => {
      claimCalls++;
      if (blockMs === 0 || b.claimQueue.length) return b.claimQueue.shift();
      await new Promise<void>((resolve) => {
        const done = () => { wakeClaim = undefined; resolve(); };
        wakeClaim = done;
        signal.addEventListener("abort", done, { once: true });
      });
      return b.claimQueue.shift();
    },
    release: async (task: { session_id: string; worker_epoch: number }, reason: string) => {
      b.releases.push({ session_id: task.session_id, worker_epoch: task.worker_epoch, reason });
    },
  };
  await startWorkers(ctx, api, client, claims, { maxSessions: 4, claimConcurrency: 1 });
  b.queueClaim();
  wakeClaim?.();
  await eventually(() => b.requests.length === 2 && b.statuses.filter(s => s === "requires_action").length >= 2 && claimCalls >= 3);
  expect(claimCalls).toBeGreaterThanOrEqual(3);
  await ctx.fiber.dispose();
  expect(b.releases).toHaveLength(1);
});

test("redelivered input A waits for background recovery continuation before ACK and input B runs afterward", async () => {
  const b = new Backend();
  cleanups.push(async () => b.stop());
  await parkOnQuestion(b, "input_a", "ask_first");
  b.questionResults.set("ask_first", {
    status: "answered",
    content: [{ type: "text", text: validAnswerText("Small") }],
    is_error: false,
    interrupted_after: false,
  });
  b.modelScript = [askEvents("ask_second"), textEvents("finished second question"), textEvents("answered input B")];
  let secondRequestId = "";
  b.onApproval = async (call) => {
    if (call.request?.tool_use_id === "ask_second") secondRequestId = call.request_id;
  };
  const ctx = new Context();
  const api = new OmaApi(b.url);
  const client = await mountOma(ctx, api);
  cleanups.push(() => ctx.fiber.dispose());
  let wakeClaim: (() => void) | undefined;
  const claims = {
    claim: async (blockMs: number, signal: AbortSignal) => {
      if (blockMs === 0 || b.claimQueue.length) return b.claimQueue.shift();
      await new Promise<void>((resolve) => {
        const done = () => { wakeClaim = undefined; resolve(); };
        wakeClaim = done;
        signal.addEventListener("abort", done, { once: true });
      });
      return b.claimQueue.shift();
    },
    release: async (task: { session_id: string; worker_epoch: number }, reason: string) => {
      b.releases.push({ session_id: task.session_id, worker_epoch: task.worker_epoch, reason });
    },
  };
  await startWorkers(ctx, api, client, claims, { maxSessions: 4, claimConcurrency: 1 });
  b.queueClaim();
  wakeClaim?.();
  await eventually(() => secondRequestId !== "" && b.connections >= 1);
  b.deliver("input_a", { type: "user", message: { role: "user", content: "Ask me" } });
  b.deliver("input_b", { type: "user", message: { role: "user", content: "Follow up B" } });
  await eventually(() => b.timeline.some(event => event.type === "input.delivery" && event.inputId === "input_a" && event.status === "received"));
  expect(b.processed).not.toContain("input_a");
  b.deliver("ctrl_second_answer", {
    type: "control_response",
    response: {
      subtype: "success",
      request_id: secondRequestId,
      response: { behavior: "allow", externalResult: { isError: false, content: [{ type: "text", text: validAnswerText("Full") }] } },
    },
  });
  await eventually(() => b.processed.includes("input_a") && b.processed.includes("input_b"));
  expect(b.processed.indexOf("input_a")).toBeLessThan(b.processed.indexOf("input_b"));
  expect(b.requests).toHaveLength(4);
  expect(b.publicLog.get("input_a_result")?.is_error).toBe(false);
  expect(b.publicLog.get("input_b_result")?.is_error).toBe(false);
});

test("disposing worker while initial running status write during open is held pending emits one release", async () => {
  const b = new Backend();
  cleanups.push(async () => b.stop());
  await parkOnQuestion(b, "init_race_input", "ask_init_race");
  b.questionResults.set("ask_init_race", {
    status: "answered",
    content: [{ type: "text", text: validAnswerText("Small") }],
    is_error: false,
    interrupted_after: false,
  });
  b.modelScript = [textEvents("should not run")];
  const origRoute = b.route.bind(b);
  const statusStarted = Promise.withResolvers<void>();
  b.route = async (request) => {
    const url = new URL(request.url);
    if (request.method === "PUT" && url.pathname.endsWith("/worker")) {
      const cloned = request.clone();
      const body = await cloned.json() as { worker_status?: string };
      if (body.worker_status === "running") {
        statusStarted.resolve();
        await new Promise<void>((resolve) => {
          if (request.signal.aborted) resolve();
          else request.signal.addEventListener("abort", () => resolve(), { once: true });
        });
        return new Response(null, { status: 499 });
      }
    }
    return origRoute(request);
  };
  const ctx = new Context();
  const api = new OmaApi(b.url);
  const client = await mountOma(ctx, api);
  let wakeClaim: (() => void) | undefined;
  const claims = {
    claim: async (blockMs: number, signal: AbortSignal) => {
      if (blockMs === 0 || b.claimQueue.length) return b.claimQueue.shift();
      await new Promise<void>((resolve) => {
        const done = () => { wakeClaim = undefined; resolve(); };
        wakeClaim = done;
        signal.addEventListener("abort", done, { once: true });
      });
      return b.claimQueue.shift();
    },
    release: async (task: { session_id: string; worker_epoch: number }, reason: string) => {
      b.releases.push({ session_id: task.session_id, worker_epoch: task.worker_epoch, reason });
    },
  };
  await startWorkers(ctx, api, client, claims, { maxSessions: 4, claimConcurrency: 1 });
  b.queueClaim();
  wakeClaim?.();
  await statusStarted.promise;
  await ctx.fiber.dispose();
  expect(b.releases).toHaveLength(1);
  expect(b.releases[0]!.reason).toBe("shutdown");
});
