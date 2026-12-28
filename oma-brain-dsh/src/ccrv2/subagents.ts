import type { CcrSubagentConfig } from "./contracts.ts";
import { recordRuntimeDiagnostic, recordRuntimeEvent } from "./runtime-diagnostics.ts";
import type { SubagentBridge, SubagentEvent, SubagentThread, ToolExecutionBridge, RuntimeDiagnostic, SubagentConfig } from "../runtime/contracts.ts";
import { dshThreadConfig } from "../runtime/dsh-subagents.ts";
import { foldSubagentDescriptor } from "@deepseek-ai/dsh-subagent";
import { SessionId, interruptedTurnClosers } from "@deepseek-ai/dsh-session";
import { CcrHttpError } from "./client.ts";
import { assertPersistenceFormat } from "./recovery.ts";
import type { CcrSession } from "./session.ts";
import type { Payload } from "../json.ts";
import type { Session, SessionEvent } from "@deepseek-ai/dsh-session";
import type { AssistantStreamFrame } from "@deepseek-ai/dsh-agent";
import { traceHooks } from "../observability/trace-context.ts";

export function runtimeSubagentConfig(config?: CcrSubagentConfig): SubagentConfig | undefined {
  if (!config) return undefined;
  return {
    inlineAgents: config.inlineAgents,
    agents: config.agents?.map(({ name, description, systemPrompt, model, tools, effort }) => ({
      name, description, systemPrompt, model, tools, ...(effort ? { effort } : {}),
    })),
  };
}

/** Protocol mapping and durable per-thread execution adapters. */
export class CcrSubagentBridge implements SubagentBridge {
  private readonly retained: SubagentThread[] = [];
  private readonly recoveredCompletions = new Map<string, boolean>();
  constructor(readonly session: CcrSession) {}
  async restoreThreads(): Promise<void> {
    const ids = new Set<SessionId>(
      await this.session.ctx.ccrReplication.localSubagents(this.session.id, this.session.abort.signal),
    );
    const payloads = await this.session.backend.privateEvents(this.session.id, { subagents: true, signal: this.session.abort.signal });
    for (const payload of payloads) {
      assertPersistenceFormat(payload, this.session.id);
      if (payload.type === "dsh_log" && payload.data?.origin === "subagent" && payload.data.parentSession === this.session.id) {
        const childId = SessionId(payload.data.id);
        if (!this.session.ctx.ccrReplication.isEvictedOrphan(childId)) ids.add(childId);
      }
    }
    for (const id of ids) {
      this.bindPersistence(id);
      await this.session.ctx.ccrReplication.ensure(id);
      const handle = await this.session.ctx.sessionPersistence.open(SessionId(id), "read");
      let descriptor;
      let dshConfig;
      let interrupted: boolean;
      let hasTurns: boolean;
      try {
        const { events } = await handle.read();
        hasTurns = events.some((event) => event.type === "turn/start");
        descriptor = foldSubagentDescriptor(events);
        dshConfig = dshThreadConfig(events);
        interrupted = interruptedTurnClosers(events).length > 0;
        const lastEnd = events.findLast(event => event.type === "turn/end");
        this.recoveredCompletions.set(id, !interrupted && lastEnd?.type === "turn/end" && lastEnd.data.reason.kind === "completed");
      }
      finally { await handle.close(); }
      if (!this.session.backend.getSubagentThread) throw new Error("Authoritative subagent thread state is unavailable");
      let state;
      try { state = await this.session.backend.getSubagentThread(this.session.id, id, this.session.abort.signal); }
      catch (error) {
        if (!hasTurns && error instanceof CcrHttpError && error.status === 404) {
          this.recoveredCompletions.delete(id);
          if (!dshConfig) this.session.ctx.ccrReplication.evictOrphanSubagent(id);
          else this.session.ctx.ccrReplication.forget(id);
          continue;
        }
        throw error;
      }
      if (state.id !== id) throw new Error("Invalid authoritative subagent thread identity");
      if (!descriptor && !hasTurns && (state.archived || state.status === "terminated")) continue;
      if (!descriptor || descriptor.mode !== "continuable") throw new Error("Subagent is missing its native descriptor");
      if (!dshConfig && !hasTurns && (state.archived || state.status === "terminated")) continue;
      if (!dshConfig) throw new Error("Subagent is missing its OMA DSH configuration; legacy OMA threads require a new session");
      this.retained.push({
        id, name: dshConfig.name ?? descriptor.label,
        inline: dshConfig.inline ?? descriptor.provider === "oma-dsh-inline",
        systemPrompt: dshConfig.systemPrompt, model: dshConfig.model ?? descriptor.agentModel ?? this.session.config.model,
        ...(dshConfig.effort ? { effort: dshConfig.effort } : {}),
        tools: dshConfig.tools,
        status: state.archived || state.status === "terminated" ? "terminated" : state.status === "idle" && !interrupted ? "idle" : "running",
      });
    }
  }
  async validateThread(threadId: string, signal: AbortSignal, allowRunning = false): Promise<void> {
    if (!this.session.backend.getSubagentThread) throw new Error("Authoritative subagent thread state is unavailable");
    const state = await this.session.backend.getSubagentThread(this.session.id, threadId, signal);
    if (state.id !== threadId) throw new Error("Invalid authoritative subagent thread identity");
    if (state.archived || state.status === "terminated") {
      const thread = this.threads().find((entry) => entry.id === threadId);
      if (thread) thread.status = "terminated";
      throw new Error("Subagent thread is archived");
    }
    if (state.status !== "idle" && !(allowRunning && state.status === "running")) throw new Error("Subagent thread is running or archived");
  }
  async archivedThreads(threadIds: string[], signal: AbortSignal): Promise<string[]> {
    if (!this.session.backend.getSubagentThread) throw new Error("Authoritative subagent thread state is unavailable");
    const archived: string[] = [];
    for (const id of threadIds) {
      const state = await this.session.backend.getSubagentThread(this.session.id, id, signal);
      if (state.id !== id) throw new Error("Invalid authoritative subagent thread identity");
      if (state.archived || state.status === "terminated") archived.push(id);
    }
    return archived;
  }
  threads(): SubagentThread[] { return this.retained; }
  consumeThreadError(threadId: string): string | undefined { return this.session.consumeThreadError(threadId); }
  bindPersistence(threadId: string): void {
    this.session.ctx.ccrReplication.bindThread(threadId, this.session.id);
  }
  async emit(event: SubagentEvent): Promise<void> {
    const { thread } = event;
    let fields: Payload;
    switch (event.kind) {
      case "created":
        traceHooks.subagentCreated(thread.id, { name: thread.name, inline: thread.inline === true });
        fields = { type: "session.thread_created", parent_thread_id: this.session.id };
        if (thread.inline) fields.agent = { type: "inline", name: thread.name, system: thread.systemPrompt };
        else {
          const snapshot = this.session.config.subagents?.agents?.find(agent => agent.name === thread.name)?.agentSnapshot;
          if (snapshot) fields.agent = snapshot;
        }
        break;
      case "running":
        this.recoveredCompletions.delete(thread.id);
        this.session.consumeThreadError(thread.id);
        fields = { type: "session.thread_status_running" }; break;
      case "terminated": fields = { type: "session.thread_status_terminated" }; break;
      case "idle": {
        const completed = this.recoveredCompletions.get(thread.id) ?? event.completed;
        this.recoveredCompletions.delete(thread.id);
        if (event.errorText && !completed) {
          this.session.pendingEvents.push({
            type: "system.message",
            session_thread_id: thread.id,
            agent_name: thread.name,
            uuid: crypto.randomUUID(),
            content: [{ type: "text", text: event.errorText }],
          });
        }
        fields = { type: "session.thread_status_idle", stop_reason: { type: this.session.consumeInterruptedApproval(thread.id) || completed ? "end_turn" : "interrupted" } }; break;
      }
      case "message-sent":
        fields = { type: "agent.thread_message_sent", to_session_thread_id: thread.id,
          to_agent_name: thread.name, content: [{ type: "text", text: event.text }] }; break;
      case "report-received":
        this.session.wakeParentFromChildReport();
        fields = { type: "agent.thread_message_received", from_session_thread_id: thread.id,
          from_agent_name: thread.name, content: [{ type: "text", text: event.text }] }; break;
    }
    const owner = event.kind === "message-sent" || event.kind === "report-received"
      ? {} : { session_thread_id: thread.id, agent_name: thread.name };
    this.session.pendingEvents.push({ ...fields, ...owner, uuid: event.kind === "created" ? `${thread.id}_created` : crypto.randomUUID() });
    if (this.session.restoring) return;
    await this.session.flushEvents();
    await this.session.updateStatus();
  }
  onDiagnostic(threadId: string, diagnostic: RuntimeDiagnostic): void { recordRuntimeDiagnostic(threadId, diagnostic); }
  onOpen(session: Session): Promise<void> { return this.session.compaction.restore(session); }
  afterFlushLog(session: Session): Promise<void> { return this.session.compaction.flush(session); }
  beforeRequest(threadId: string): Promise<void> { return this.session.beforeModelRequest(threadId); }
  onEvent(threadId: string, event: SessionEvent, session: Session): void {
    recordRuntimeEvent(session, event);
    this.session.compaction.record(session, event);
    this.session.record(event, threadId);
  }
  onStream(threadId: string, frame: AssistantStreamFrame): void { this.session.stream(frame, threadId); }
  toolExecution(threadId: string): ToolExecutionBridge {
    return {
      approve: (request, signal) => this.session.approve(request, signal, threadId),
      runTool: (callId, execute, readOnly) => this.session.runTool(threadId, callId, execute, readOnly),
      approvalChanged: (name, callId, effective) => this.session.approvalChanged(threadId, name, callId, effective),
    };
  }
}
