import { recoverMcpOAuth } from "../external-mcp/recovery.ts";
import { externalServers } from "../external-mcp/config.ts";
import { sandboxToolDefinitions } from "../sandbox-tools/definitions.ts";
import { normalizeSandboxResult } from "./output.ts";
import { admitEncodedImages } from "@deepseek-ai/dsh-attachment";
import { withAttachmentSession } from "../attachments/remote.ts";
import type { ContentBlock } from "@deepseek-ai/dsh-llm";
import type { Context } from "@deepseek-ai/cordis";
import { appendPluginRecord, pluginRecordOf, Session, SessionId, SessionSeq, type SessionEvent } from "@deepseek-ai/dsh-session";
import { createToolResultMessage, type ToolCallId } from "@deepseek-ai/dsh-llm";
import { HttpError } from "../api.ts";
import { CANCELLATION_UNCONFIRMED, type SandboxCalls } from "./client.ts";
import { SessionParkedError, validatedExternalToolResult, type CustomToolDefinition, type RecoveredQuestionResult, type SandboxRecovery, type ThreadMcpContext } from "../runtime/contracts.ts";
import { toolText } from "../runtime/tools.ts";
import { invalidAskUserQuestionReason, parseAskUserQuestionArgs, renderQuestionAnswers, resolveQuestionExternalResult } from "../user-questions/index.ts";
import { CUSTOM_TOOL_DEFAULT_ERROR, CUSTOM_TOOL_RECORD, validateCustomToolRawArgs } from "../custom-tools/index.ts";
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

export async function recoverSandboxCalls(ctx: Context, sandbox: SandboxCalls, id: string, signal: AbortSignal, threadId?: string, recovery?: SandboxRecovery, mcp?: ThreadMcpContext, customTools?: readonly CustomToolDefinition[]): Promise<void> {
  if (!await ctx.get("sessionPersistence")!.stat(SessionId(id))) return;
  const handle = await ctx.get("sessionPersistence")!.open(SessionId(id), "write");
  let appended = false;
  try {
    const { events } = await handle.read();
    const authorizations = new Map<string, Payload>();
    const customCalls = new Set<string>();
    const pending = new Map<string, Extract<SessionEvent, { type: "tool/call" }>>();
    const settledCallIds = new Set<string>();
    let openAssistant: Extract<SessionEvent, { type: "assistant/message" }> | undefined;
    for (const event of events) {
      const record = pluginRecordOf(event);
      if (record?.type === "plugin:oma/tool-oauth") {
        const state = object(record.data);
        authorizations.set(state.callId,state);
      } else if (record?.type === CUSTOM_TOOL_RECORD) {
        const callId = object(record.data).callId;
        if (typeof callId === "string") customCalls.add(callId);
      }
      if (event.type === "turn/start" || event.type === "turn/end" || event.type === "step/end") openAssistant = undefined;
      if (event.type === "assistant/message") openAssistant = event;
      if (event.type === "tool/call") pending.set(event.data.callId, event);
      if (event.type === "tool/result") {
        pending.delete(event.data.message.toolCallId);
        settledCallIds.add(event.data.message.toolCallId);
      }
    }
    const isExternalCustomCall = (callId: string, name: string) =>
      !authorizations.has(callId) && (name === "AskUserQuestion" || customCalls.has(callId));
    const questionCalls = !threadId && recovery?.questionResult
      ? [...pending].filter(([callId, event]) => isExternalCustomCall(callId, event.data.name)
          && (event.data.name !== "AskUserQuestion" || !invalidAskUserQuestionReason(event.data.arguments)))
      : [];
    type SettledEntry = {
      event?: Extract<SessionEvent, { type: "tool/call" }>;
      unstarted?: { turn: number; step: number; callId: ToolCallId; name: string; arguments: string };
      order: number;
      result: Payload;
      code?: string;
      localArgsError?: boolean;
    };
    const questionSettled: SettledEntry[] = [];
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
        recovery!.onQuestionRecovered?.(callId, { verified: recovered.verified, interrupted: recovered.interrupted });
        questionSettled.push({ event, order: event.seq, result: recovered.result, code: recovered.code });
      }
    }
    const localInvalidIds = new Set<string>();
    if (!threadId && openAssistant && questionSettled.length > 0) {
      const customByName = new Map((customTools ?? []).map(tool => [tool.name, tool]));
      const stepBlocks = openAssistant.data.message.content.filter(block => block.type === "tool-call");
      stepBlocks.forEach((block, index) => {
        if (settledCallIds.has(block.id) || authorizations.has(block.id) || customCalls.has(block.id)) return;
        let reason: string | undefined;
        if (block.name === "AskUserQuestion") {
          reason = invalidAskUserQuestionReason(block.arguments);
        } else {
          const def = customByName.get(block.name);
          if (def) reason = validateCustomToolRawArgs(def.input_schema, block.arguments);
        }
        if (!reason) return;
        localInvalidIds.add(block.id);
        const existingCall = pending.get(block.id);
        const text = `Error: ${reason}`;
        questionSettled.push({
          ...(existingCall
            ? { event: existingCall, order: existingCall.seq }
            : { unstarted: { turn: openAssistant!.data.turn, step: openAssistant!.data.step, callId: block.id, name: block.name, arguments: block.arguments }, order: openAssistant!.seq + 1_000_000 + index }),
          result: { isError: true, content: [{ type: "text", text }] },
          code: "INVALID_ARGS",
          localArgsError: true,
        });
      });
    }
    let detached: Session | undefined;
    async function markDispatched(callId: string) {
      detached ??= Session.create(SessionId(id), events, handle.header);
      const seq = appendPluginRecord(detached,"plugin:oma/tool-oauth",{callId,dispatched:true});
      await handle.append([detached.snapshotEvents()[seq]!]);
      await handle.flush();
      await ctx.ccrReplication.flush(id);
    }
    const calls = [...pending].filter(([callId, event]) => {
      const name = event.data.name;
      if (isExternalCustomCall(callId, name) || localInvalidIds.has(callId)) return false;
      if (name.startsWith("mcp__")) return !!mcp && authorizations.has(callId);
      return names.has(name) || authorizations.has(callId);
    });
    const servers = externalServers(mcp?.config);
    const settled: SettledEntry[] = await Promise.all(calls.map(async ([callId, event]) => {
      const state = authorizations.get(callId);
      if (state && event.data.name.startsWith("mcp__") && mcp) {
        const server = servers.find(s => s.name === state.server);
        const result = await recoverMcpOAuth(event.data,state,server,mcp.fetcher,sandbox,signal,markDispatched,threadId,recovery);
        return {event, order: event.seq, result, code:result.errorCode as string | undefined};
      }
      try {
        const result = normalizeSandboxResult(await settledCall(sandbox, callId, signal, threadId, recovery), event.data.name);
        return { event, order: event.seq, result, code: result.errorCode as string | undefined };
      } catch (error) {
        if (!(error instanceof HttpError) || error.status !== 404) throw error;
        const result: Payload = { isError: true, content: [{ type: "text", text: "Tool call was not submitted before the previous owner exited." }] };
        return { event, order: event.seq, result, code: "TOOL_NOT_STARTED" as string | undefined };
      }
    }));
    const allSettled = [...questionSettled, ...settled].sort((a, b) => a.order - b.order);
    const restored: SessionEvent[] = [];
    let nextSeq = detached?.snapshotEvents().length ?? events.length;
    for (const entry of allSettled) {
      let callSeq: SessionSeq;
      let turn: number;
      let step: number;
      let callId: ToolCallId;
      if (entry.event) {
        callSeq = entry.event.seq;
        turn = entry.event.data.turn;
        step = entry.event.data.step;
        callId = entry.event.data.callId;
      } else {
        const u = entry.unstarted!;
        callSeq = SessionSeq(nextSeq++);
        turn = u.turn;
        step = u.step;
        callId = u.callId;
        restored.push({
          type: "tool/call",
          seq: callSeq,
          time: Date.now(),
          data: { turn, step, callId, name: u.name, arguments: u.arguments },
        });
      }
      const { result, code, localArgsError } = entry;
      restored.push({
        type: "tool/result", seq: SessionSeq(nextSeq++), time: Date.now(),
        data: { turn, step,
          message: createToolResultMessage({ callId, content: await recoveredToolContent(ctx,id,result), isError: !!result.isError }),
          ...(code ? { error: { name: localArgsError ? "ToolArgsError" : "ToolRecoveryError", code, reason: toolText(result) } } : {}),
        }, surfaceOp: "append", sourceEventSeqs: [callSeq],
      });
    }
    if (restored.length) {
      await handle.append(restored);
      await handle.flush();
      appended = true;
    }
  } finally { await handle.close(); }
  if (appended) await ctx.ccrReplication.flush(id);
}

async function recoveredToolContent(ctx:Context,id:string,result:Payload):Promise<ContentBlock[]> {
 const images=(result.content ?? []).filter((block:Payload)=>block.type==="image");
 if(!images.length)return [{type:"text",text:toolText(result)}];
 const attachments=ctx.get("attachments");
 if(!attachments)throw new Error("Read image attachment storage is unavailable during recovery");
 const refs=await withAttachmentSession(SessionId(id),()=>admitEncodedImages(attachments,images.map((block:Payload)=>({data:block.data,mediaType:block.mimeType}))));
 let index=0;
 return result.content.map((block:Payload):ContentBlock=>block.type==="image"?{type:"image",attachment:refs[index++]!}:{type:"text",text:block.text});
}
