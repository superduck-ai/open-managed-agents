import { recoverMcpOAuth } from "../external-mcp/recovery.ts";
import { externalServers } from "../external-mcp/config.ts";
import { sandboxToolDefinitions } from "../sandbox-tools/definitions.ts";
import { normalizeSandboxResult } from "./output.ts";
import { admitEncodedImages } from "@deepseek-ai/dsh-attachment";
import { withAttachmentSession } from "../attachments/remote.ts";
import type { ContentBlock, ToolCallBlock } from "@deepseek-ai/dsh-llm";
import type { Context } from "@deepseek-ai/cordis";
import { appendPluginRecord, pluginRecordOf, Session, SessionId, SessionSeq, type SessionEvent } from "@deepseek-ai/dsh-session";
import { createToolResultMessage } from "@deepseek-ai/dsh-llm";
import { HttpError } from "../api.ts";
import { CANCELLATION_UNCONFIRMED, type SandboxCalls } from "./client.ts";
import { SessionParkedError, validatedExternalToolResult, type RecoveredQuestionResult, type SandboxRecovery, type ThreadMcpContext } from "../runtime/contracts.ts";
import { toolText } from "../runtime/tools.ts";
import { parseAskUserQuestionArgs, renderQuestionAnswers, resolveQuestionExternalResult } from "../user-questions/index.ts";
import { CUSTOM_TOOL_DEFAULT_ERROR, CUSTOM_TOOL_RECORD, STEP_EXTERNAL_CALLS_RECORD, TOOL_ARGS_ERROR_RECORD } from "../custom-tools/index.ts";
import { object, type Payload } from "../json.ts";

const names = new Set(sandboxToolDefinitions().map(tool => tool.name));

async function settledCall(sandbox: SandboxCalls, callId: string, signal: AbortSignal, threadId?: string, recovery?: SandboxRecovery): Promise<Payload> {
  const waiting = recovery ? AbortSignal.any([signal, recovery.interrupt]) : signal;
  try {
    return await sandbox.wait(callId, waiting, threadId, recovery?.blocking);
  } catch (error) {
    if (signal.aborted || !recovery?.interrupt.aborted || error instanceof HttpError) throw error;
  }
  await sandbox.peek(callId, signal, threadId);
  try {
    return await sandbox.cancel(callId, threadId, signal);
  } catch (error) {
    if (signal.aborted) throw error;
    return { isError: true, errorCode: "TOOL_OUTCOME_UNKNOWN", content: [{ type: "text", text: CANCELLATION_UNCONFIRMED }] };
  }
}

function recoveredQuestionResult(
  event: Extract<SessionEvent, { type: "tool/call" }>,
  response: Exclude<RecoveredQuestionResult, { status: "pending" }>,
): { result: Payload; code?: string; verified: boolean; interrupted: boolean } {
  const isQuestion = event.data.name === "AskUserQuestion";
  const label = isQuestion ? "User question" : "Custom tool call";
  if (response.status === "not_requested") {
    return {
      result: { isError: true, content: [{ type: "text", text: `${label} was not submitted before the previous owner exited.` }] },
      code: "TOOL_NOT_STARTED", verified: false, interrupted: false,
    };
  }
  if (response.status === "interrupted") {
    return {
      result: { isError: true, content: [{ type: "text", text: `${label} was interrupted before completion.` }] },
      code: "TOOL_INTERRUPTED", verified: false, interrupted: true,
    };
  }
  try {
    const external = validatedExternalToolResult({ content: response.content, isError: response.is_error });
    if (external.isError || !isQuestion) {
      const text = toolText(external);
      return {
        result: {
          isError: external.isError,
          content: [{ type: "text", text: external.isError ? (text || (isQuestion ? "User question was cancelled" : CUSTOM_TOOL_DEFAULT_ERROR)) : text }],
        },
        verified: true,
        interrupted: response.interrupted_after,
      };
    }
    const questions = parseAskUserQuestionArgs(event.data.arguments);
    const validated = resolveQuestionExternalResult(questions, external);
    return {
      result: { isError: false, content: renderQuestionAnswers(validated) },
      verified: true,
      interrupted: response.interrupted_after,
    };
  } catch (error) {
    const message = error instanceof Error ? error.message : (isQuestion ? "Invalid user question answers" : "Invalid external tool result");
    return {
      result: { isError: true, content: [{ type: "text", text: message }] },
      code: isQuestion ? "INVALID_QUESTION_ANSWER" : "INVALID_CUSTOM_TOOL_RESULT",
      verified: false,
      interrupted: response.interrupted_after,
    };
  }
}

function isSettledExternalResultClean(event: Extract<SessionEvent, { type: "tool/result" }>): boolean {
  const err = event.data.error;
  if (err && (
    err.name === "ToolRecoveryError"
    || err.name === "ToolOutcomeUnknownError"
    || err.name === "ToolNotStartedError"
    || err.code === "TOOL_OUTCOME_UNKNOWN"
    || err.code === "TOOL_NOT_STARTED"
    || err.code === "TOOL_INTERRUPTED"
    || err.code === "INVALID_QUESTION_ANSWER"
    || err.code === "INVALID_CUSTOM_TOOL_RESULT"
  )) {
    return false;
  }
  const messageId = String(event.data.message.id);
  return !messageId.startsWith("interrupted-tool-result-") && !messageId.startsWith("forked-tool-result-");
}

function canDeferOpenStepForUnstartedCalls(
  stepBlocks: readonly ToolCallBlock[],
  startedStepCalls: ReadonlySet<string>,
  settledStepResults: ReadonlyMap<string, Extract<SessionEvent, { type: "tool/result" }>>,
  recoveredExternal: ReadonlyMap<string, { verified: boolean; interrupted: boolean }>,
  recoveredArgsErrors: ReadonlySet<string>,
  customCalls: ReadonlySet<string>,
): boolean {
  let verifiedExternal = 0;
  for (const block of stepBlocks) {
    if (!startedStepCalls.has(block.id)) continue;
    const recovered = recoveredExternal.get(block.id);
    if (recovered) {
      if (!recovered.verified || recovered.interrupted) return false;
      verifiedExternal++;
      continue;
    }
    if (recoveredArgsErrors.has(block.id)) continue;
    const settled = settledStepResults.get(block.id);
    if (!settled) return false;
    if (settled.data.message.isError && settled.data.error?.code === "INVALID_ARGS") continue;
    if ((block.name === "AskUserQuestion" || customCalls.has(block.id)) && isSettledExternalResultClean(settled)) {
      verifiedExternal++;
      continue;
    }
    return false;
  }
  return verifiedExternal > 0;
}

export async function recoverSandboxCalls(ctx: Context, sandbox: SandboxCalls, id: string, signal: AbortSignal, threadId?: string, recovery?: SandboxRecovery, mcp?: ThreadMcpContext): Promise<boolean> {
  if (!await ctx.get("sessionPersistence")!.stat(SessionId(id))) return false;
  const handle = await ctx.get("sessionPersistence")!.open(SessionId(id), "write");
  let appended = false;
  let deferOpenTurnClosers = false;
  try {
    const { events } = await handle.read();
    const authorizations = new Map<string, Payload>();
    const customCalls = new Set<string>();
    const argsErrors = new Map<string, string>();
    const stepExternalCalls = new Map<string, Set<string>>();
    const pending = new Map<string, Extract<SessionEvent, { type: "tool/call" }>>();
    const startedStepCalls = new Set<string>();
    const settledStepResults = new Map<string, Extract<SessionEvent, { type: "tool/result" }>>();
    let openAssistant: Extract<SessionEvent, { type: "assistant/message" }> | undefined;
    for (const event of events) {
      const record = pluginRecordOf(event);
      if (record?.type === "plugin:oma/tool-oauth") {
        const state = object(record.data);
        authorizations.set(state.callId, state);
      } else if (record?.type === CUSTOM_TOOL_RECORD) {
        const callId = object(record.data).callId;
        if (typeof callId === "string") customCalls.add(callId);
      } else if (record?.type === TOOL_ARGS_ERROR_RECORD) {
        const data = object(record.data);
        if (typeof data.callId === "string" && typeof data.reason === "string") argsErrors.set(data.callId, data.reason);
      } else if (record?.type === STEP_EXTERNAL_CALLS_RECORD) {
        const data = object(record.data);
        if (typeof data.turn === "number" && typeof data.step === "number" && Array.isArray(data.callIds)) {
          const ids = data.callIds.filter((value: unknown): value is string => typeof value === "string");
          stepExternalCalls.set(`${data.turn}:${data.step}`, new Set(ids));
        }
      }
      if (event.type === "turn/start" || event.type === "turn/end" || event.type === "step/end") {
        openAssistant = undefined;
        startedStepCalls.clear();
        settledStepResults.clear();
      }
      if (event.type === "assistant/message") {
        openAssistant = event;
        startedStepCalls.clear();
        settledStepResults.clear();
      }
      if (event.type === "tool/call") {
        pending.set(event.data.callId, event);
        if (openAssistant && event.data.turn === openAssistant.data.turn && event.data.step === openAssistant.data.step) {
          startedStepCalls.add(event.data.callId);
        }
      }
      if (event.type === "tool/result") {
        pending.delete(event.data.message.toolCallId);
        if (openAssistant && event.surfaceOp === "append" && event.data.turn === openAssistant.data.turn && event.data.step === openAssistant.data.step) {
          settledStepResults.set(event.data.message.toolCallId, event);
        }
      }
    }
    const isExternalCustomCall = (callId: string, name: string) =>
      !authorizations.has(callId) && !argsErrors.has(callId) && (name === "AskUserQuestion" || customCalls.has(callId));
    const questionCalls = !threadId && recovery?.questionResult
      ? [...pending].filter(([callId, event]) => isExternalCustomCall(callId, event.data.name))
      : [];
    type SettledEntry = {
      event: Extract<SessionEvent, { type: "tool/call" }>;
      result: Payload;
      code?: string;
      localArgsError?: boolean;
    };
    const questionSettled: SettledEntry[] = [];
    const recoveredExternal = new Map<string, { verified: boolean; interrupted: boolean }>();
    if (questionCalls.length) {
      const queried = await Promise.all(questionCalls.map(async ([callId, event]) => ({
        callId,
        event,
        response: await recovery!.questionResult!(callId, signal),
      })));
      if (queried.some(entry => entry.response.status === "pending")) {
        throw new SessionParkedError();
      }
      for (const { callId, event, response } of queried) {
        if (response.status === "pending") continue;
        const recovered = recoveredQuestionResult(event, response);
        const outcome = { verified: recovered.verified, interrupted: recovered.interrupted };
        recoveredExternal.set(callId, outcome);
        recovery!.onQuestionRecovered?.(callId, outcome);
        questionSettled.push({ event, result: recovered.result, code: recovered.code });
      }
    }
    const recoveredArgsErrors = new Set<string>();
    if (!threadId) {
      for (const [callId, event] of pending) {
        const reason = argsErrors.get(callId);
        if (reason === undefined) continue;
        recoveredArgsErrors.add(callId);
        questionSettled.push({
          event,
          result: { isError: true, content: [{ type: "text", text: `Error: ${reason}` }] },
          code: "INVALID_ARGS",
          localArgsError: true,
        });
      }
    }
    let detached: Session | undefined;
    async function markDispatched(callId: string) {
      detached ??= Session.create(SessionId(id), events, handle.header);
      const seq = appendPluginRecord(detached, "plugin:oma/tool-oauth", { callId, dispatched: true });
      await handle.append([detached.snapshotEvents()[seq]!]);
      await handle.flush();
      await ctx.ccrReplication.flush(id);
    }
    const calls = [...pending].filter(([callId, event]) => {
      const name = event.data.name;
      if (isExternalCustomCall(callId, name) || recoveredArgsErrors.has(callId)) return false;
      if (name.startsWith("mcp__")) return !!mcp && authorizations.has(callId);
      return names.has(name) || authorizations.has(callId);
    });
    const servers = externalServers(mcp?.config);
    const settled: SettledEntry[] = await Promise.all(calls.map(async ([callId, event]) => {
      const state = authorizations.get(callId);
      if (state && event.data.name.startsWith("mcp__") && mcp) {
        const server = servers.find(s => s.name === state.server);
        const result = await recoverMcpOAuth(event.data, state, server, mcp.fetcher, sandbox, signal, markDispatched, threadId, recovery);
        return { event, result, code: result.errorCode as string | undefined };
      }
      try {
        const result = normalizeSandboxResult(await settledCall(sandbox, callId, signal, threadId, recovery), event.data.name);
        return { event, result, code: result.errorCode as string | undefined };
      } catch (error) {
        if (!(error instanceof HttpError) || error.status !== 404) throw error;
        const result: Payload = { isError: true, content: [{ type: "text", text: "Tool call was not submitted before the previous owner exited." }] };
        return { event, result, code: "TOOL_NOT_STARTED" as string | undefined };
      }
    }));
    const allSettled = [...questionSettled, ...settled].sort((a, b) => a.event.seq - b.event.seq);
    const restored: SessionEvent[] = [];
    let nextSeq = detached?.snapshotEvents().length ?? events.length;
    for (const { event, result, code, localArgsError } of allSettled) {
      restored.push({
        type: "tool/result", seq: SessionSeq(nextSeq++), time: Date.now(),
        data: {
          turn: event.data.turn, step: event.data.step,
          message: createToolResultMessage({ callId: event.data.callId, content: await recoveredToolContent(ctx, id, result), isError: !!result.isError }),
          ...(code ? { error: { name: localArgsError ? "ToolArgsError" : "ToolRecoveryError", code, reason: toolText(result) } } : {}),
        }, surfaceOp: "append", sourceEventSeqs: [event.seq],
      });
    }
    if (restored.length) {
      await handle.append(restored);
      await handle.flush();
      appended = true;
    }
    if (!threadId && openAssistant && recovery?.onUnstartedStepCalls && !recovery.interrupt.aborted) {
      const stepBlocks = openAssistant.data.message.content.filter((block): block is ToolCallBlock => block.type === "tool-call");
      const unstarted = stepBlocks.filter(block => !startedStepCalls.has(block.id) && !settledStepResults.has(block.id));
      const allowedExternal = stepExternalCalls.get(`${openAssistant.data.turn}:${openAssistant.data.step}`);
      if (unstarted.length > 0
        && allowedExternal
        && unstarted.every(block => allowedExternal.has(block.id))
        && canDeferOpenStepForUnstartedCalls(stepBlocks, startedStepCalls, settledStepResults, recoveredExternal, recoveredArgsErrors, customCalls)) {
        recovery.onUnstartedStepCalls({ turn: openAssistant.data.turn, step: openAssistant.data.step, calls: unstarted });
        deferOpenTurnClosers = true;
      }
    }
  } finally { await handle.close(); }
  if (appended) await ctx.ccrReplication.flush(id);
  return deferOpenTurnClosers;
}

async function recoveredToolContent(ctx: Context, id: string, result: Payload): Promise<ContentBlock[]> {
  const images = (result.content ?? []).filter((block: Payload) => block.type === "image");
  if (!images.length) return [{ type: "text", text: toolText(result) }];
  const attachments = ctx.get("attachments");
  if (!attachments) throw new Error("Read image attachment storage is unavailable during recovery");
  const refs = await withAttachmentSession(SessionId(id), () => admitEncodedImages(attachments, images.map((block: Payload) => ({ data: block.data, mediaType: block.mimeType }))));
  let index = 0;
  return result.content.map((block: Payload): ContentBlock => block.type === "image" ? { type: "image", attachment: refs[index++]! } : { type: "text", text: block.text });
}
