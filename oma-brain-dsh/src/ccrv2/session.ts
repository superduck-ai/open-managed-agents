import { recordRuntimeDiagnostic, recordRuntimeEvent } from "./runtime-diagnostics.ts";
import { createHash } from "node:crypto";
import type { Context } from "@deepseek-ai/cordis";
import type { AssistantStreamFrame } from "@deepseek-ai/dsh-agent";
import { SessionId, appendPluginRecord, interruptedTurnClosers, pluginRecordOf, type SessionEvent } from "@deepseek-ai/dsh-session";
import { lastAssistantStreamChunk, freezeMessage, MessageId, ACCOUNT_QUOTA_EXCEEDED_CODE, QUOTA_EXCEEDED_CODE } from "@deepseek-ai/dsh-llm";
import { isShutdownCancel, SessionParkedError, SHUTDOWN_CANCEL, ToolNotForwardedError, validatedExternalToolResult, type UnstartedStepCalls } from "../runtime/contracts.ts";
import { selectedModel } from "../model-configs.ts";
import { SessionRuntime } from "../runtime/session.ts";
import { Subagents } from "../runtime/subagents.ts";
import { CcrSubagentBridge, runtimeSubagentConfig } from "./subagents.ts";
import type {
  ToolApproval,
  ApprovalDecision,
} from "../runtime/contracts.ts";
import type { CcrBackend, CcrSessionConfig } from "./contracts.ts";
import { CcrHeartbeat, type CcrHeartbeatConfig } from "./heartbeat.ts";
import { CcrActivity, type CcrActivityOptions } from "./activity.ts";
import { isControlInput, object, type Payload } from "./protocol.ts";
import { startDeliveryProgress } from "./delivery-progress.ts";
import { failureDiagnostic, workerDiagnostic } from "./diagnostics.ts";
import { CcrCompaction } from "./compaction.ts";
import { sessionEventOutput, failedOutput, inputCompletionOf, completionOutput, turnOutcome } from "./session-output.ts";
import { CcrToolResults } from "./tool-results.ts";
import { CcrAssistantStream, type AssistantBlockOutput } from "./assistant.ts";
import { withAttachmentSession } from "../attachments/remote.ts";
import { userInputContent } from "./user-content.ts";
import { appendedSystemContext } from "./system-context.ts";
import { UNSUPPORTED_EFFORT_CODE } from "../llm-ai-sdk/stream.ts";
import { TRACE_TURNS_METADATA, traceHooks, traceTurnsOf, type TurnTrace } from "../observability/trace-context.ts";
import { parseAskUserQuestionArgs, resolveQuestionExternalResult } from "../user-questions/index.ts";
import { CUSTOM_TOOL_RECORD, STEP_EXTERNAL_CALLS_RECORD, customToolCallIds } from "../custom-tools/index.ts";

declare module "@deepseek-ai/dsh-session/types" {
  interface PluginRecordMap {
    "plugin:oma/tool-oauth": {callId: string; invocation?: string; dispatched?: boolean; server?: string; discovery?: boolean};
    "plugin:oma/subagent-runtime": { version: 1; runtime: "oma" | "dsh" };
    "plugin:oma/custom-tool": { callId: string };
    "plugin:oma/tool-args-error": { callId: string; reason: string };
    "plugin:oma/step-external-calls": { turn: number; step: number; callIds: string[] };
  }
}

const PUBLISHED_EVENTS_METADATA = "oma_published_events";
const INTERRUPTED_SUBAGENT_INPUT_METADATA = "oma_interrupted_subagent_input";
const INITIAL_INBOUND_GRACE_MS = 15_000;

function publishedEventsOf(value: unknown): Record<string, number> | undefined {
  if (!value || typeof value !== "object" || Array.isArray(value)) return undefined;
  const counts = Object.entries(value).filter((entry): entry is [string, number] => Number.isSafeInteger(entry[1]) && entry[1] >= 0);
  return Object.fromEntries(counts);
}

export class CcrSession {
  inputId = "";
  readonly receivedInputIds = new Set<string>();
  pendingEvents: Payload[] = [];
  private opening = true;
  private inputFinished = false;
  private rootTurnReason?: Extract<SessionEvent, { type: "turn/end" }>["data"]["reason"];
  restoredFromRemote = false;
  private closing?: Promise<void>;
  private readonly outcomeConfirmations = new Set<Promise<void>>();
  private readonly activeDispatches = new Map<string, Set<string>>();
  private statuses: Promise<unknown> = Promise.resolve();
  private publications: Promise<unknown> = Promise.resolve();
  private previews: Promise<unknown> = Promise.resolve();
  private previewCheckpoints: Promise<void> = Promise.resolve();
  private readonly controlReceipts = new Set<Promise<void>>();
  private readonly handledControls = new Set<string>();
  private readonly assistantStream: CcrAssistantStream;
  private readonly proxyCompletions = new Map<string, Payload[]>();
  private readonly toolResults = new CcrToolResults();
  private turnErrorMessage?: string;
  private readonly threadErrors = new Map<string, string>();
  private budgetPaused = false;
  private interrupted = false;
  private draining = false;
  private shuttingDown = false;
  private continuingRecovery = false;
  private forceReplicationFlushBeforeModelRequest = false;
  private readonly recoveredQuestionResults = new Map<string, { verified: boolean; interrupted: boolean }>();
  private readonly externalCustomCallIds = new Set<string>();
  private recordedStepExternalKey?: string;
  private readonly dispatchWaiters = new Set<() => void>();
  private waitingOnInterruptedChild = false;
  private readonly interruptedApprovals = new Set<string>();
  private restoredTraceTurns: TurnTrace[] | undefined;
  private reportedCheckpoint: string | undefined;
  private requestModel?: string;
  private hasModelUsage = false;
  private recoveryBlocked?: () => void;
  private suppressRecoveryBlocked = false;
  private restoredInterruptedSubagentInput?: string;
  private recoveryContinuationHandler?: (task: Promise<void>) => void;
  private recoveryContinuation?: Promise<void>;
  private pendingContinuation?: { inputId: string; callSeq: number; prompt: string; kind: "oauth" | "question" | "custom_tool"; unstartedStep?: UnstartedStepCalls };
  private pendingUnstartedStep?: UnstartedStepCalls;
  private recoveryStepAbort?: AbortController;
  private readonly recoveryInterrupts = new Map<string, AbortController>();
  private recoveryInterruptedAll = false;
  private recoveryRootInterrupted = false;
  private readonly recoveryControlsReady = Promise.withResolvers<void>();
  private readonly opened = Promise.withResolvers<void>();
  private ready = false;
  private openedAt = 0;
  private receivedInbound = false;
  private publishedEvents?: Record<string, number>;
  readonly approvals = new Map<
    string,
    { phase: "policy" | "confirmation" | "resolved"; resolve: (decision: Payload) => void; reject: (error: Error) => void; threadId: string; details: import("./wire.ts").RequiresActionDetails }
  >();
  private readonly compactionSequences = new Map<string, number>();
  readonly compaction: CcrCompaction;
  readonly runtime: SessionRuntime;
  readonly subagents: Subagents;
  private readonly heartbeat?: CcrHeartbeat;
  private readonly activity: CcrActivity;
  private readonly defaultModel: string;
  private modelOverride?: string;
  constructor(
    readonly ctx: Context,
    readonly backend: CcrBackend,
    readonly config: CcrSessionConfig,
    heartbeat?: CcrHeartbeatConfig,
    keepAlive?: CcrActivityOptions,
  ) {
    this.compaction = new CcrCompaction(ctx,
      id => this.compactionSequences.get(id),
      (id, tokens, sequence) => this.contextCompacted(tokens, sequence, id === this.id ? undefined : id));
    this.defaultModel = config.model;
    this.assistantStream = new CcrAssistantStream(config.id, config.modelMessageID, config.modelRequestID);
    this.opened.promise.catch(() => {});
    const recoverSandboxCalls = config.recoverSandboxCalls;
    this.runtime = new SessionRuntime(ctx, {
      ...config, subagents: runtimeSubagentConfig(config.subagents), setup: async scope => { await config.setup?.(scope); },
      recoverSandboxCalls: recoverSandboxCalls && ((id, signal, mcp, threadId) => recoverSandboxCalls(
        id,
        signal === this.abort.signal ? signal : AbortSignal.any([this.abort.signal, signal]),
        mcp,
        threadId,
        {
          interrupt: this.recoveryInterrupt(threadId ?? this.id),
          blocking: () => { if (!this.suppressRecoveryBlocked) this.recoveryBlocked?.(); },
          ...(!threadId && this.backend.getQuestionResult ? {
            questionResult: (callId, reqSignal) => this.backend.getQuestionResult!(this.id, callId, reqSignal),
            onQuestionRecovered: (callId, outcome) => {
              this.recoveredQuestionResults.set(callId, outcome);
              if (outcome.interrupted) this.recoveryRootInterrupted = true;
            },
            onUnstartedStepCalls: (pending) => {
              this.pendingUnstartedStep = pending;
            },
          } : {}),
        },
      )),
    }, {
      onDiagnostic: diagnostic => recordRuntimeDiagnostic(this.id, diagnostic),
      onExternalMcpConnectionFailure: (serverName) => this.reportError({
        type: "session.error", uuid: crypto.randomUUID(), processed_at: new Date().toISOString(),
        error: { type: "mcp_connection_failed_error", mcp_server_name: serverName,
          message: "MCP server connection failed during tool discovery.", retry_status: { type: "exhausted" } },
      }),
      onExternalMcpAuthenticationFailure: (serverName, phase) => this.reportError({
        type: "session.error", uuid: phase === "tool_call" ? crypto.randomUUID() : `${this.id}_mcp_auth_${serverName}`,
        processed_at: new Date().toISOString(),
        error: {
          type: "mcp_authentication_failed_error", mcp_server_name: serverName,
          message: phase === "tool_call" ? "MCP server authentication failed during tool execution." : "MCP server authentication failed during tool discovery.",
          retry_status: { type: "exhausted" },
        },
      }),
      setupTools: async scope => {
        scope.on("agent/status", ({ agent }) => {
          if (agent.id === this.id && (agent.status !== "idle" || this.approvals.size > 0) && !this.opening && !this.shuttingDown && !this.abort.signal.aborted)
            void this.updateStatus().catch(() => this.stop());
        });
        await this.subagents.register(scope);
      },
      beforeRequest: async () => { await this.subagents.settleEvents(); await this.beforePrimaryRequest(); },
      waitForChildren: () => this.subagents.wait(),
      onOpen: session => this.compaction.restore(session),
      afterFlushLog: session => this.compaction.flush(session),
      onEvent: (event, session) => { recordRuntimeEvent(session, event); this.compaction.record(session, event); this.record(event); },
      onStream: (frame) => this.stream(frame),
      stop: () => this.stop(),
    }, {
      approve: (request, signal) => this.approve(request, signal),
      runTool: (callId, execute, readOnly) => this.runTool(this.id, callId, execute, readOnly),
      approvalChanged: (name, callId, effective) => this.approvalChanged(this.id, name, callId, effective),
    });
    this.subagents = new Subagents(this.runtime, new CcrSubagentBridge(this));
    this.activity = new CcrActivity(
      (signal) => this.backend.events(this.id, [{ type: "keep_alive" }], signal),
      this.abort.signal, keepAlive,
    );
    if (heartbeat) this.heartbeat = new CcrHeartbeat(heartbeat, this.abort.signal);
  }
  get restoring(): boolean { return this.opening; }
  onRecoveryBlocked(start: () => void): void {
    this.recoveryBlocked = start;
  }
  onRecoveryContinuation(track: (task: Promise<void>) => void): void {
    this.recoveryContinuationHandler = track;
  }
  private recoveryInterrupt(threadId: string): AbortSignal {
    let controller = this.recoveryInterrupts.get(threadId);
    if (!controller) {
      controller = new AbortController();
      this.recoveryInterrupts.set(threadId, controller);
      if (this.recoveryInterruptedAll) controller.abort({ kind: "user" });
    }
    return controller.signal;
  }
  private interruptRecovery(threadId?: string): void {
    if (!threadId) {
      this.recoveryInterruptedAll = true;
      for (const controller of this.recoveryInterrupts.values()) controller.abort({ kind: "user" });
    } else {
      this.recoveryInterrupt(threadId);
      this.recoveryInterrupts.get(threadId)!.abort({ kind: "user" });
    }
    if (!threadId || threadId === this.id) this.recoveryRootInterrupted = true;
  }
  get id() {
    return this.config.id;
  }
  get agent() {
    return this.runtime.agent;
  }
  get handle() {
    return this.runtime.handle;
  }
  get abort() {
    return this.runtime.abort;
  }
  get busy() {
    return this.runtime.busy || this.subagents.busy;
  }
  get parkedOnApproval(): boolean {
    if (this.opening || this.shuttingDown || this.abort.signal.aborted || this.dispatching() || this.activity.hasActiveApiCall()) return false;
    const approvals = [...this.approvals.values()];
    const pending = approvals.filter((approval) => approval.phase === "confirmation");
    if (!pending.length || approvals.some((approval) => approval.phase === "policy")) return false;
    const paused = new Set(pending.map((approval) => approval.threadId));
    const childRunning = this.subagents.threads.some((thread) => thread.status === "running" && !paused.has(thread.id));
    const primaryRunning = this.agent.status !== "idle" && this.runtime.busy && !this.inputFinished && !paused.has(this.id);
    return !childRunning && !primaryRunning;
  }
  get lastIdle() {
    return Math.max(this.subagents.lastIdle, this.openedAt);
  }
  get initializing(): boolean {
    return !this.ready;
  }
  get awaitingInboundUntil(): number {
    return this.ready && !this.receivedInbound ? this.openedAt + INITIAL_INBOUND_GRACE_MS : 0;
  }

  async open(): Promise<void> {
    const startMs = Date.now();
    let stage = "worker_state";
    try {
      const { metadata, durationMs } = await this.backend.getWorkerState(this.id, undefined, this.abort.signal);
      this.abort.signal.throwIfAborted();
      const model = metadata?.model;
      if (typeof model === "string" && model.trim()) this.applyModel(model);
      this.restoredTraceTurns = traceTurnsOf(metadata?.[TRACE_TURNS_METADATA]);
      this.publishedEvents = publishedEventsOf(metadata?.[PUBLISHED_EVENTS_METADATA]);
      this.restoredInterruptedSubagentInput = typeof metadata?.[INTERRUPTED_SUBAGENT_INPUT_METADATA] === "string"
        ? metadata[INTERRUPTED_SUBAGENT_INPUT_METADATA]
        : undefined;
      await this.openState((next) => { stage = next; });
      this.abort.signal.throwIfAborted();
      this.ready = true;
      this.openedAt = Date.now();
      this.opened.resolve();
      workerDiagnostic("info", "ccrv2_worker_lifecycle_initialized", {
        session_id: this.id, duration_ms: Date.now() - startMs,
      });
      workerDiagnostic("info", "ccrv2_worker_state_restored", {
        session_id: this.id, duration_ms: durationMs, had_state: metadata !== null,
        restored_fields: this.modelOverride ? ["model"] : [],
      });
    } catch (error) {
      if (error instanceof SessionParkedError) {
        workerDiagnostic("info", "ccrv2_worker_session_parked", {
          session_id: this.id, duration_ms: Date.now() - startMs, stage,
        });
        this.opened.reject(error);
        this.stop();
        throw error;
      }
      workerDiagnostic("error", "ccrv2_worker_lifecycle_init_failed", {
        session_id: this.id, duration_ms: Date.now() - startMs,
        reason: this.abort.signal.aborted ? "cancelled" : "initialization_failed",
        stage, ...failureDiagnostic(error),
      });
      this.opened.reject(error);
      this.stop();
      throw error;
    }
  }

  private applyModel(model: string): void {
    this.modelOverride = model;
    this.config.model = model;
    this.runtime.config.model = model;
    this.runtime.syncModelSelection();
    this.config.reasoningEffort = this.runtime.config.reasoningEffort;
  }

  private async openState(setStage: (stage: string) => void): Promise<void> {
    setStage("local_history");
    this.restoredFromRemote = await this.ctx.ccrReplication.ensure(this.id);
    setStage("subagent_runtime");
    let recorded = false;
    const record = this.ctx.ccrReplication.acquiredEvents(this.id).find(event => pluginRecordOf(event)?.type === "plugin:oma/subagent-runtime");
    if (record) {
      const data = record.data;
      if (!data || typeof data !== "object" || !("version" in data) || data.version !== 1
        || !("runtime" in data) || (data.runtime !== "oma" && data.runtime !== "dsh"))
        throw new Error("Invalid persisted subagent runtime");
      if (data.runtime !== "dsh") throw new Error("Legacy OMA delegation sessions are unsupported; start a new session using DSH delegation");
      recorded = true;
    }
    setStage("subagents_load");
    await this.subagents.loadThreads();
    const rootAcquiredCount = this.ctx.ccrReplication.acquiredEvents(this.id).length;
    const threadAcquiredCounts = this.subagents.threads.map(thread => [thread.id, this.ctx.ccrReplication.acquiredEvents(thread.id).length] as const);
    setStage("runtime_open");
    try {
      await this.runtime.open();
    } catch (error) {
      if (error instanceof SessionParkedError && this.subagents.threads.some(thread => thread.status === "running")) {
        await this.repairRunningChildrenWhileParked(rootAcquiredCount, threadAcquiredCounts);
      }
      throw error;
    }
    if (this.modelOverride) this.agent.model.select(selectedModel(this.runtime.config));
    if (!recorded) {
      appendPluginRecord(this.agent.session, "plugin:oma/subagent-runtime", { version: 1, runtime: "dsh" });
      if (this.subagents.threads.length > 0) await this.checkpoint();
    }
    setStage("subagents_restore");
    await this.subagents.restore();
    const restoredThreads = [...this.subagents.threads];
    const recoveryEvents = this.pendingEvents.splice(0);
    const hasInterruptedSubagent = recoveryEvents.some(
      event => event.type === "session.thread_status_idle" && object(event.stop_reason).type === "interrupted",
    );
    const rootEvents = this.agent.session.snapshotEvents();
    const published = this.selectPublishedCounts(rootEvents, rootAcquiredCount, threadAcquiredCounts);
    this.pendingContinuation = undefined;
    const inputResults = await this.replay(rootEvents, published[this.id] ?? 0, undefined, hasInterruptedSubagent);
    if (this.shuttingDown || this.abort.signal.aborted) return;
    const replayed: Record<string, number> = { [this.id]: this.agent.session.snapshotEvents().length };
    for (const thread of restoredThreads) {
      const handle = await this.ctx.sessionPersistence.open(SessionId(thread.id), "read");
      try {
        const { events } = await handle.read();
        await this.replay(events, published[thread.id] ?? 0, thread.id);
        replayed[thread.id] = events.length;
      } finally { await handle.close(); }
    }
    for (const thread of this.subagents.threads) {
      const count = this.ctx.ccrReplication.eventCount(thread.id);
      if (count !== undefined) replayed[thread.id] = Math.max(replayed[thread.id] ?? 0, count);
    }
    this.pendingEvents.push(...inputResults, ...recoveryEvents);
    traceHooks.turnsInterrupted(this.id, this.restoredTraceTurns);
    this.restoredTraceTurns = undefined;
    const continuation = this.pendingContinuation;
    this.pendingContinuation = undefined;
    this.opening = false;
    if (this.shuttingDown || this.abort.signal.aborted) return;
    await this.checkpoint();
    const clearInterruptedSubagent = this.restoredInterruptedSubagentInput !== undefined;
    this.restoredInterruptedSubagentInput = undefined;
    const baseMetadata: Record<string, unknown> = {
      task_summary: null,
      pending_action: null,
      model: this.config.model,
      ...(clearInterruptedSubagent ? { [INTERRUPTED_SUBAGENT_INPUT_METADATA]: null } : {}),
    };
    if (this.pendingEvents.length === 0) {
      this.publishedEvents = replayed;
      setStage("report_metadata");
      await this.backend.reportMetadata(this.id, {
        ...baseMetadata,
        [PUBLISHED_EVENTS_METADATA]: replayed,
      });
    } else {
      setStage("report_metadata");
      await this.backend.reportMetadata(this.id, baseMetadata);
      setStage("publish");
      await this.publish();
      this.publishedEvents = replayed;
      await this.backend.reportMetadata(this.id, { [PUBLISHED_EVENTS_METADATA]: replayed });
    }
    if (continuation) {
      this.runtime.busy = true;
      this.continuingRecovery = true;
      this.inputFinished = false;
      setStage("update_status");
      await this.updateStatus();
      this.recoveryControlsReady.resolve();
      this.recoveryBlocked?.();
      const task = this.runRecoveryContinuation(continuation).finally(() => {
        if (this.recoveryContinuation === task) this.recoveryContinuation = undefined;
      });
      this.recoveryContinuation = task;
      if (this.recoveryContinuationHandler) {
        this.recoveryContinuationHandler(task);
        return;
      }
      await task;
      return;
    }
    setStage("update_status");
    await this.updateStatus();
  }

  private selectPublishedCounts(
    rootEvents: readonly SessionEvent[],
    rootAcquiredCount: number,
    threadAcquiredCounts: readonly (readonly [string, number])[],
  ): Record<string, number> {
    if (this.publishedEvents) return this.publishedEvents;
    return Object.fromEntries([
      [this.id, missingWatermarkPublishedCount(rootEvents, rootAcquiredCount)],
      ...threadAcquiredCounts,
    ]);
  }

  private async repairRunningChildrenWhileParked(
    rootAcquiredCount: number,
    threadAcquiredCounts: readonly (readonly [string, number])[],
  ): Promise<void> {
    const runningIds = new Set(this.subagents.threads.filter(thread => thread.status === "running").map(thread => thread.id));
    this.suppressRecoveryBlocked = true;
    try {
      await this.subagents.restore();
    } finally {
      this.suppressRecoveryBlocked = false;
    }
    if (this.shuttingDown || this.abort.signal.aborted) return;
    let rootEvents: readonly SessionEvent[] = this.ctx.ccrReplication.acquiredEvents(this.id);
    if (await this.ctx.sessionPersistence.stat(SessionId(this.id))) {
      const handle = await this.ctx.sessionPersistence.open(SessionId(this.id), "read");
      try { rootEvents = (await handle.read()).events; }
      finally { await handle.close(); }
    }
    const published = this.selectPublishedCounts(rootEvents, rootAcquiredCount, threadAcquiredCounts);
    const updated: Record<string, number> = { ...published };
    const childEvents = this.pendingEvents.splice(0);
    const childInterrupted = childEvents.some(
      event => event.type === "session.thread_status_idle" && object(event.stop_reason).type === "interrupted",
    );
    const interruptedInput = childInterrupted ? latestUnfinishedInputId(rootEvents) : undefined;
    if (interruptedInput) {
      this.restoredInterruptedSubagentInput = interruptedInput;
      await this.backend.reportMetadata(this.id, { [INTERRUPTED_SUBAGENT_INPUT_METADATA]: interruptedInput });
    }
    for (const thread of this.subagents.threads) {
      if (!runningIds.has(thread.id)) continue;
      await this.ctx.ccrReplication.flush(thread.id);
      const handle = await this.ctx.sessionPersistence.open(SessionId(thread.id), "read");
      try {
        const { events } = await handle.read();
        await this.replay(events, published[thread.id] ?? 0, thread.id);
        updated[thread.id] = events.length;
      } finally { await handle.close(); }
      const count = this.ctx.ccrReplication.eventCount(thread.id);
      if (count !== undefined) updated[thread.id] = Math.max(updated[thread.id] ?? 0, count);
    }
    this.pendingEvents.push(...childEvents);
    if (this.pendingEvents.length) {
      const pending = [...new Map(this.pendingEvents.map((event) => [event.uuid, event])).values()];
      await this.backend.events(this.id, pending);
      this.pendingEvents.length = 0;
    }
    if (Object.keys(updated).length) {
      this.publishedEvents = updated;
      await this.backend.reportMetadata(this.id, { [PUBLISHED_EVENTS_METADATA]: updated });
    }
  }

  stream(frame: AssistantStreamFrame, threadId?: string): void {
    if (frame.type === "start") this.activity.start(threadId ?? this.id, "api_call", frame.attemptId);
    else if (frame.type === "end") this.activity.end(threadId ?? this.id, "api_call", frame.attemptId);
    const inputId = threadId ? this.id : this.inputId;
    const payloads = this.assistantStream.record(frame, inputId, threadId);
    const ready: Payload[] = [];
    const attempt = `${threadId ?? this.id}\0${frame.attemptId}`;
    if (inputId) {
      for (const payload of payloads) {
        payload.uuid ??= crypto.randomUUID();
        if (threadId) payload.session_thread_id = threadId;
        if (payload.type === "agent.message" || payload.type === "agent.thinking") {
          const owner = threadId ? this.ctx.sessions.get(SessionId(threadId)) : this.agent.session;
          if (!owner) throw new Error("Missing assistant block journal owner");
          appendPluginRecord(owner, "plugin:oma/assistant-block", { output: payload as AssistantBlockOutput });
        }
        if ((payload.type === "agent.message" || payload.type === "agent.thinking") && payload.model_request_start_id) {
          const pending = this.proxyCompletions.get(attempt) ?? [];
          pending.push(payload);
          this.proxyCompletions.set(attempt, pending);
        } else ready.push(payload);
      }
      if (frame.type === "end") {
        const owner = threadId ? this.ctx.sessions.get(SessionId(threadId)) : this.agent.session;
        const outcome = frame.outcome;
        const settled = outcome.kind === "committed" ? owner?.snapshotEvents().findLast(event => event.seq === outcome.seq) : undefined;
        if (settled?.type === "assistant/message" && !settled.data.interrupted) {
          ready.push(...(this.proxyCompletions.get(attempt) ?? []));
        }
        this.proxyCompletions.delete(attempt);
      }
      if (ready.length) this.previews = Promise.all([this.previews, this.publishPreview(ready)]).then(() => {});
    }
  }

  private async reportError(payload: Payload): Promise<void> {
    this.pendingEvents.push(payload);
    if (this.handle) await this.publish();
  }

  private async publishPreview(payloads: Payload[]): Promise<void> {
    const checkpoint = this.previewCheckpoints.then(() => this.checkpoint());
    this.previewCheckpoints = checkpoint.catch(() => {});
    try { await checkpoint; await this.backend.events(this.id, payloads); }
    catch { this.stop(); }
  }

  async checkpoint(): Promise<void> {
    await this.runtime.flushLog();
    await this.ctx.ccrReplication.flush(this.id);
    this.reportCheckpointMetadata();
  }

  private recordContextUsage(event: SessionEvent): void {
    if (event.type === "request/context" && event.data.model !== this.requestModel) {
      this.requestModel = event.data.model;
      this.hasModelUsage = false;
    }
    if (event.type === "assistant/message" && (event.data.usage || lastAssistantStreamChunk(event.data.stream, "usage"))) {
      this.hasModelUsage = true;
    }
  }

  private contextUsage() {
    try {
      const session = this.handle?.agent.session;
      if (!session || !this.hasModelUsage || this.requestModel !== this.config.model) return null;
      const { contextPressure, contextBreakdown } = this.ctx.sessionProjections
        .snapshot(session, ["contextPressure", "contextBreakdown"]).values;
      const used = contextPressure?.projectedTokens ?? contextPressure?.pressureTokens;
      if (used === undefined || !contextPressure?.contextWindow || !contextBreakdown) return null;
      return {
        used,
        capacity: contextPressure.contextWindow,
        system_tokens: contextBreakdown.systemTokens,
        tools_tokens: contextBreakdown.toolsTokens,
        message_tokens: contextBreakdown.messageTokens,
      };
    } catch {
      return null;
    }
  }

  private reportCheckpointMetadata(): void {
    const metadata = {
      [TRACE_TURNS_METADATA]: traceHooks.openTurns(this.id) ?? null,
      oma_context_usage: this.contextUsage(),
    };
    const reported = JSON.stringify(metadata);
    if (reported === this.reportedCheckpoint) return;
    this.reportedCheckpoint = reported;
    this.backend.reportMetadata(this.id, metadata)
      .catch(() => { if (this.reportedCheckpoint === reported) this.reportedCheckpoint = undefined; });
  }

  private async replay(events: readonly SessionEvent[], publishedCount: number, threadId?: string, hasInterruptedSubagent = false): Promise<Payload[]> {
    const completions: Payload[] = [];
    const tools = new CcrToolResults();
    let inputId = "";
    let inputSeen = false;
    const nativeRoot = !threadId;
    const unfinished = new Set<string>();
    const turnReasons = new Map<string, Extract<SessionEvent, { type: "turn/end" }>["data"]["reason"]>();
    for (const [index, event] of events.entries()) {
      const unpublished = index >= publishedCount;
      if (nativeRoot) {
        this.recordContextUsage(event);
        const completion = inputCompletionOf(event);
        if (completion) {
          unfinished.delete(completion.inputId);
          if (unpublished) completions.push(...completionOutput(completion.inputId, completion.outcome));
          continue;
        }
      }
      if (event.type === "turn/start") { inputSeen = false; if (!nativeRoot) inputId = ""; }
      if (!threadId && !inputSeen && event.type === "user/message" && event.data.source.kind === "user") {
        inputSeen = true;
        inputId = event.data.id;
        this.receivedInputIds.add(inputId);
        this.inputId = inputId;
        if (nativeRoot) unfinished.add(inputId);
      }
      if (nativeRoot && event.type === "turn/end") {
        if (inputId) turnReasons.set(inputId, event.data.reason);
        if (turnOutcome(event.data.reason).kind === "budget_paused") unfinished.delete(inputId);
        continue;
      }
      const toolName = tools.record(event, threadId ?? this.id);
      if (unpublished) this.pendingEvents.push(...sessionEventOutput(this.id, inputId, event, toolName, threadId));
    }
    for (const pendingInputId of unfinished) {
      if (this.shuttingDown || this.abort.signal.aborted) return completions;
      const childInterrupted = hasInterruptedSubagent || this.restoredInterruptedSubagentInput === pendingInputId;
      const latestReason = turnReasons.get(pendingInputId);
      const alreadySettled = !childInterrupted && latestReason !== undefined && latestReason.kind !== "interrupted"
        && !(latestReason.kind === "aborted" && isShutdownCancel(latestReason.reason));
      let reason: Parameters<typeof turnOutcome>[0] = this.recoveryRootInterrupted
        ? { kind: "aborted", reason: { kind: "user" } }
        : (alreadySettled ? latestReason : { kind: "interrupted" });
      const last = events.findLast(event => event.type === "assistant/message" || event.type === "tool/result" || event.type === "user/message");
      let outcome = turnOutcome(reason);
      if (!alreadySettled && !childInterrupted && !this.recoveryRootInterrupted && !this.budgetPaused && pendingInputId === this.inputId && last?.type === "tool/result") {
        const oauthFollowup = !last.data.message.isError
          && events.some(event => { const record = pluginRecordOf(event); return record?.type === "plugin:oma/tool-oauth" && object(record.data).callId === last.data.message.toolCallId; });
        const matchingUnstarted = this.pendingUnstartedStep
          && this.pendingUnstartedStep.turn === last.data.turn
          && this.pendingUnstartedStep.step === last.data.step
          ? this.pendingUnstartedStep
          : undefined;
        const unstartedIds = matchingUnstarted ? new Set(matchingUnstarted.calls.map(call => call.id)) : undefined;
        const customFollowup = !oauthFollowup ? await this.canContinueRecoveredCustomTool(events, last, unstartedIds) : undefined;
        if (oauthFollowup || customFollowup) {
          if (matchingUnstarted && customFollowup) this.pendingUnstartedStep = undefined;
          this.pendingContinuation = {
            inputId: pendingInputId,
            callSeq: last.seq,
            prompt: oauthFollowup
              ? "授权后的工具调用已完成，请根据刚才的工具结果继续处理用户的原问题。"
              : customFollowup === "question"
                ? "用户已回复上述提问，请根据提问结果继续处理用户的原问题。"
                : "外部自定义工具调用已完成，请根据刚才的工具结果继续处理用户的原问题。",
            kind: oauthFollowup ? "oauth" : customFollowup!,
            ...(matchingUnstarted && customFollowup ? { unstartedStep: matchingUnstarted } : {}),
          };
          continue;
        } else if (this.recoveryRootInterrupted) {
          outcome = turnOutcome({ kind: "aborted", reason: { kind: "user" } });
        }
      }
      this.closeDeferredOpenTurn();
      appendPluginRecord(this.agent.session, "plugin:oma/input-completion", { version: 1, inputId: pendingInputId, outcome });
      completions.push(...completionOutput(pendingInputId, outcome));
    }
    this.closeDeferredOpenTurn();
    return completions;
  }

  private closeDeferredOpenTurn(): void {
    if (!this.pendingUnstartedStep) return;
    this.pendingUnstartedStep = undefined;
    const closers = interruptedTurnClosers(this.agent.session.snapshotEvents());
    for (const event of closers) {
      if (event.type === "tool/result") {
        const appended = this.agent.session.append("tool/result", event.data, {
          surfaceOp: "append",
          ...(event.sourceEventSeqs ? { sourceEventSeqs: event.sourceEventSeqs } : {}),
        });
        const toolName = this.toolResults.record(appended, this.id);
        this.pendingEvents.push(...sessionEventOutput(this.id, this.inputId, appended, toolName));
      } else if (event.type === "step/end") {
        this.agent.session.append("step/end", event.data);
      } else if (event.type === "turn/end") {
        this.agent.session.append("turn/end", event.data);
      }
    }
  }

  private async canContinueRecoveredCustomTool(
    events: readonly SessionEvent[],
    last: Extract<SessionEvent, { type: "tool/result" }>,
    unstartedIds?: ReadonlySet<string>,
  ): Promise<"question" | "custom_tool" | undefined> {
    const lastIndex = events.lastIndexOf(last);
    if (lastIndex < 0 || events.slice(lastIndex + 1).some(event => event.type === "step/start")) return undefined;
    const stepAssistant = events.findLast(
      (event): event is Extract<SessionEvent, { type: "assistant/message" }> =>
        event.type === "assistant/message" && event.data.turn === last.data.turn && event.data.step === last.data.step,
    );
    const stepCalls = stepAssistant
      ? stepAssistant.data.message.content
          .filter(block => block.type === "tool-call")
          .map(block => ({ callId: block.id, name: block.name, arguments: block.arguments }))
      : events
          .filter((event): event is Extract<SessionEvent, { type: "tool/call" }> =>
            event.type === "tool/call" && event.data.turn === last.data.turn && event.data.step === last.data.step)
          .map(event => ({ callId: event.data.callId, name: event.data.name, arguments: event.data.arguments }));
    if (!stepCalls.length) return undefined;
    const startedCallIds = new Set(
      events
        .filter((event): event is Extract<SessionEvent, { type: "tool/call" }> =>
          event.type === "tool/call" && event.data.turn === last.data.turn && event.data.step === last.data.step)
        .map(event => event.data.callId),
    );
    const customCalls = customToolCallIds(events);
    const resultsByCall = new Map<string, Extract<SessionEvent, { type: "tool/result" }>>();
    for (const event of events) {
      if (event.type === "tool/result" && event.data.turn === last.data.turn && event.data.step === last.data.step && event.surfaceOp === "append") {
        resultsByCall.set(event.data.message.toolCallId, event);
      }
    }
    let verifiedExternal = 0;
    let hasCustomTool = false;
    for (const call of stepCalls) {
      const result = resultsByCall.get(call.callId);
      if (!result) {
        if (unstartedIds?.has(call.callId) && !startedCallIds.has(call.callId)) continue;
        return undefined;
      }
      if (isSyntheticToolResult(result)) return undefined;
      if (result.data.message.isError && result.data.error?.code === "INVALID_ARGS") {
        continue;
      }
      if (call.name !== "AskUserQuestion" && !customCalls.has(call.callId)) return undefined;
      if (call.name !== "AskUserQuestion") hasCustomTool = true;
      const recorded = this.recoveredQuestionResults.get(call.callId);
      if (recorded) {
        if (!recorded.verified || recorded.interrupted) return undefined;
        verifiedExternal++;
        continue;
      }
      if (!this.backend.getQuestionResult) return undefined;
      const remote = await this.backend.getQuestionResult(this.id, call.callId, this.abort.signal);
      if (remote.status !== "answered") {
        if (remote.status === "interrupted") this.recoveryRootInterrupted = true;
        return undefined;
      }
      if (remote.interrupted_after) {
        this.recoveryRootInterrupted = true;
        return undefined;
      }
      let external: { content: { type: "text"; text: string }[]; isError: boolean };
      try {
        external = validatedExternalToolResult({ content: remote.content, isError: remote.is_error });
      } catch {
        return undefined;
      }
      if (Boolean(result.data.message.isError) !== external.isError) return undefined;
      if (!external.isError && call.name === "AskUserQuestion") {
        try {
          const questions = parseAskUserQuestionArgs(call.arguments);
          resolveQuestionExternalResult(questions, external);
        } catch {
          return undefined;
        }
      }
      verifiedExternal++;
    }
    if (this.recoveryRootInterrupted || verifiedExternal === 0) return undefined;
    return hasCustomTool ? "custom_tool" : "question";
  }

  private async resumeUnstartedStep(
    pending: UnstartedStepCalls,
  ): Promise<"completed" | "concluded" | "interrupted" | "shutdown"> {
    const controller = new AbortController();
    this.recoveryStepAbort = controller;
    const signal = AbortSignal.any([controller.signal, this.abort.signal]);
    const modelSelection = this.agent.model.current() ?? selectedModel(this.runtime.config);
    let toolSet: Awaited<ReturnType<Context["tools"]["resolve"]>> | undefined;
    try {
      toolSet = await this.ctx.tools.resolve({ agent: this.agent, modelSelection, signal });
      const result = await this.ctx.agents.withInitiator(this.agent, () => this.ctx.tools.execute({
        calls: pending.calls,
        signal,
        agent: this.agent,
        log: { turn: pending.turn, step: pending.step },
        maxParallelToolCalls: this.ctx.agentLoop.config.maxParallelToolCalls.get(),
        toolSet,
      }));
      if (this.shuttingDown || this.abort.signal.aborted || isShutdownCancel(controller.signal.reason)) {
        return "shutdown";
      }
      if (this.interrupted || controller.signal.aborted) {
        this.agent.session.append("step/end", { turn: pending.turn, step: pending.step });
        this.agent.session.append("turn/end", { turn: pending.turn, reason: { kind: "aborted", reason: { kind: "user" } } });
        return "interrupted";
      }
      this.agent.session.append("step/end", { turn: pending.turn, step: pending.step });
      this.agent.session.append("turn/end", { turn: pending.turn, reason: { kind: "interrupted" } });
      for (const context of result.additionalContexts) {
        this.agent.inbox.splice("next-step", this.agent.inbox.nextStep.length, 0, [context]);
      }
      return result.concluded ? "concluded" : "completed";
    } catch (error) {
      if (this.shuttingDown || this.abort.signal.aborted || isShutdownCancel(controller.signal.reason)) {
        return "shutdown";
      }
      if (this.interrupted || controller.signal.aborted) {
        this.agent.session.append("step/end", { turn: pending.turn, step: pending.step });
        this.agent.session.append("turn/end", { turn: pending.turn, reason: { kind: "aborted", reason: { kind: "user" } } });
        return "interrupted";
      }
      throw error;
    } finally {
      toolSet?.dispose();
      if (this.recoveryStepAbort === controller) this.recoveryStepAbort = undefined;
    }
  }

  private async runRecoveryContinuation(
    continuation: { inputId: string; callSeq: number; prompt: string; kind: "oauth" | "question" | "custom_tool"; unstartedStep?: UnstartedStepCalls },
  ): Promise<void> {
    const { inputId, prompt, kind, unstartedStep } = continuation;
    let callSeq = continuation.callSeq;
    this.rootTurnReason = undefined;
    this.turnErrorMessage = undefined;
    this.budgetPaused = false;
    this.interrupted = false;
    this.waitingOnInterruptedChild = false;
    try {
      let skipFollowup = false;
      if (unstartedStep) {
        const resumed = await this.resumeUnstartedStep(unstartedStep);
        if (resumed === "shutdown") {
          await this.runtime.flushLog();
          await this.ctx.ccrReplication.flush(this.id);
          return;
        }
        if (resumed === "interrupted") {
          this.interrupted = true;
          skipFollowup = true;
        } else if (resumed === "concluded") {
          this.rootTurnReason = { kind: "completed" };
          skipFollowup = true;
        } else {
          this.rootTurnReason = undefined;
          callSeq = this.agent.session.snapshotEvents().at(-1)?.seq ?? callSeq;
        }
      }
      if (!skipFollowup) {
        const followupId = MessageId(`oma:${kind}-followup:${inputId}:${callSeq}`);
        this.agent.inbox.remove(followupId);
        this.forceReplicationFlushBeforeModelRequest = true;
        this.agent.followup(freezeMessage({
          id: followupId,
          role: "user",
          source: { kind: "system-prompt" },
          content: [{ type: "text", text: prompt }],
        }));
        do {
          await this.agent.whenIdle();
        } while (!this.shuttingDown && !this.abort.signal.aborted && await this.subagents.wait());
      }
      if (this.shuttingDown || this.abort.signal.aborted) {
        await this.runtime.flushLog();
        await this.ctx.ccrReplication.flush(this.id);
        return;
      }
      const outcome = this.budgetPaused
        ? { kind: "budget_paused" as const }
        : this.turnErrorMessage
          ? { kind: "failed" as const, text: this.turnErrorMessage }
          : (this.interrupted || this.recoveryRootInterrupted)
            ? turnOutcome({ kind: "aborted", reason: { kind: "user" } })
            : turnOutcome(this.rootTurnReason ?? { kind: "interrupted" });
      this.inputFinished = true;
      appendPluginRecord(this.agent.session, "plugin:oma/input-completion", { version: 1, inputId, outcome });
      this.pendingEvents.push(...completionOutput(inputId, outcome));
      await this.publishCompletion();
    } catch (error) {
      this.stop();
      throw error;
    } finally {
      this.continuingRecovery = false;
      this.runtime.busy = false;
      this.inputFinished = true;
    }
    if (!this.shuttingDown && !this.abort.signal.aborted) {
      await this.updateStatus();
    }
  }

  async contextCompacted(tokens: number | undefined, sequence: number, threadId?: string): Promise<void> {
    const owner = threadId ?? this.id;
    await this.ctx.ccrReplication.flush(owner);
    const sequences = this.compactionSequences;
    if (sequence > (sequences.get(owner) ?? -1)) {
      const uuid = createHash("sha256").update(JSON.stringify([this.id, owner, "context_compacted", sequence])).digest("hex");
      this.pendingEvents.push({ type: "agent.thread_context_compacted", uuid,
        ...(threadId ? { session_thread_id: threadId } : {}),
        ...(tokens !== undefined ? { pre_compaction_tokens: tokens } : {}) });
      sequences.set(owner, sequence);
    }
  }

  record(event: SessionEvent, threadId?: string) {
    if (this.opening || pluginRecordOf(event)) return;
    if (!threadId) this.recordContextUsage(event);
    if (!threadId && event.type === "user/message" && event.data.source.kind === "user" && event.data.id === this.inputId)
      this.receivedInputIds.add(event.data.id);
    if (event.type === "tool/result" && event.surfaceOp !== "append") return;
    const toolName = this.toolResults.record(event, threadId ?? this.id);
    const data = event.data as Payload;
    if (event.type === "turn/end") {
      if (!threadId) {
        this.rootTurnReason = event.data.reason;
        this.externalCustomCallIds.clear();
      }
      this.activity.endThread(threadId ?? this.id);
      const reason = event.data.reason;
      if (reason?.kind === "error" && reason.error.code === "SESSION_BUDGET_REACHED") this.budgetPaused = true;
      if (!threadId && reason?.kind === "error" && reason.error.code === "MODEL_PRICE_UNAVAILABLE")
        this.turnErrorMessage = "Model pricing is unavailable. Retry after pricing recovers.";
      if (reason?.kind === "error" && reason.error.code === UNSUPPORTED_EFFORT_CODE) {
        const message = reason.error.message || "The model rejected the configured thinking effort.";
        if (!threadId) {
          this.turnErrorMessage = message;
          workerDiagnostic("warn", "ccrv2_turn_failed", {
            session_id: this.id, input_id: this.inputId, failure_reason: "unsupported_model_effort",
          });
        } else {
          this.threadErrors.set(threadId, message);
          workerDiagnostic("warn", "ccrv2_subagent_turn_failed", {
            session_id: this.id, session_thread_id: threadId, failure_reason: "unsupported_model_effort",
          });
        }
      }
      if (!threadId && reason?.kind === "error"
        && [QUOTA_EXCEEDED_CODE, ACCOUNT_QUOTA_EXCEEDED_CODE].includes(reason.error.code)) {
        this.turnErrorMessage = "Model provider balance or quota is exhausted. Top up the provider account or switch model credentials.";
        workerDiagnostic("error", "ccrv2_turn_failed", {
          session_id: this.id, input_id: this.inputId, failure_reason: "model_quota_exhausted",
        });
      }
    }
    else if (event.type === "tool/result") {
      const owner = threadId ?? this.id;
      const callId = data.message.toolCallId;
      const wasExternalCustom = !threadId && this.externalCustomCallIds.delete(callId);
      if (!threadId && (toolName === "AskUserQuestion" || wasExternalCustom || (toolName ? this.runtime.hasCustomTool(toolName) : false))) {
        this.forceReplicationFlushBeforeModelRequest = true;
      }
      this.activity.end(owner, "tool_exec", callId);
      const confirmation = Promise.resolve().then(() => this.publish()).catch(() => { this.stop(); }).finally(() => {
        this.outcomeConfirmations.delete(confirmation);
        const calls = this.activeDispatches.get(owner);
        calls?.delete(callId);
        if (!calls?.size) this.activeDispatches.delete(owner);
        for (const done of [...this.dispatchWaiters]) done();
      });
      this.outcomeConfirmations.add(confirmation);
    }
    if (!threadId && event.type === "turn/end") return;
    const output = sessionEventOutput(this.id, this.inputId, event, toolName, threadId);
    this.pendingEvents.push(...(event.type === "assistant/message" ? this.assistantStream.complete(output, threadId) : output));
  }

  async approve(request: ToolApproval, signal: AbortSignal, threadId?: string): Promise<ApprovalDecision> {
    const requestId = crypto.randomUUID();
    const ownerId = threadId ?? this.id;
    const oauthOwner = request.kind === "oauth" ? (threadId ? this.ctx.sessions.get(SessionId(threadId)) : this.agent.session) : undefined;
    const invocation = request.input.kind === "mcp_oauth" ? request.input.invocation_id : undefined;
    if (oauthOwner) appendPluginRecord(oauthOwner, "plugin:oma/tool-oauth", {
      callId:request.input.parent_call_id,
      ...(request.input.kind === "mcp_oauth" && {server:request.input.mcp_server_name, discovery:request.input.reason === "missing"}),
      ...(invocation && {invocation})
    });
    const details = { tool_name: request.toolName, action_description: `Use ${request.toolName}`,
      tool_use_id: request.callId, request_id: requestId, input: request.input,
      ...(threadId ? { session_thread_id: threadId } : {}) };
    const decisionPromise = new Promise<Payload>((resolve, reject) => {
      this.approvals.set(requestId, { phase: "policy", resolve, reject, threadId: ownerId, details });
    });
    decisionPromise.catch(() => {});
    const cancel = () =>
      this.approvals.get(requestId)?.reject(new Error(this.interruptedApprovals.has(ownerId) ? "Tool execution was interrupted before completion. Please retry." : "Approval cancelled"));
    signal.addEventListener("abort", cancel, { once: true });
    let decision: Payload;
    try {
      signal.throwIfAborted();
      if (!threadId && (request.kind === "custom_tool" || request.toolName === "AskUserQuestion")) {
        const stepAssistant = this.agent.session.snapshotEvents().findLast(
          (event): event is Extract<SessionEvent, { type: "assistant/message" }> => event.type === "assistant/message",
        );
        if (stepAssistant) {
          const stepKey = `${stepAssistant.data.turn}:${stepAssistant.data.step}`;
          if (this.recordedStepExternalKey !== stepKey) {
            this.recordedStepExternalKey = stepKey;
            const callIds = stepAssistant.data.message.content
              .filter(block => block.type === "tool-call")
              .filter(block => block.name === "AskUserQuestion" || this.runtime.hasCustomTool(block.name))
              .map(block => block.id);
            if (callIds.length > 0) {
              appendPluginRecord(this.agent.session, STEP_EXTERNAL_CALLS_RECORD, {
                turn: stepAssistant.data.turn,
                step: stepAssistant.data.step,
                callIds,
              });
            }
          }
        }
        if (request.kind === "custom_tool") {
          this.externalCustomCallIds.add(request.callId);
          appendPluginRecord(this.agent.session, CUSTOM_TOOL_RECORD, { callId: request.callId });
        }
        await this.checkpoint();
        signal.throwIfAborted();
      }
      await this.flushEvents();
      signal.throwIfAborted();
      await this.updateStatus();
      signal.throwIfAborted();
      await this.backend.events(this.id, [
        {
          type: "control_request",
          uuid: requestId,
          request_id: requestId,
          ...(threadId ? { session_thread_id: threadId } : {}),
          request: {
            subtype: request.kind === "oauth" ? "request_oauth" : "can_use_tool",
            tool_name: request.toolName,
            tool_use_id: request.callId,
            input: request.input,
            ...(request.available === false ? { tool_available: false } : {}),
          },
        },
      ]);
      if (this.approvals.get(requestId)?.phase === "policy") {
        const lookup = new AbortController();
        let pending: boolean;
        try {
          pending = await Promise.race([
            this.backend.isToolConfirmationPending(this.id, requestId, AbortSignal.any([signal, lookup.signal])),
            decisionPromise.then(() => false, () => false),
          ]);
        } finally {
          lookup.abort();
        }
        const approval = this.approvals.get(requestId);
        if (pending && approval?.phase === "policy") {
          approval.phase = "confirmation";
          traceHooks.approvalPending(ownerId, request.callId);
          await this.updateStatus();
        }
      }
      decision = await decisionPromise;
      signal.throwIfAborted();
      traceHooks.approvalResolved(ownerId, request.callId, decision.externalResult !== undefined ? "external" : decision.behavior === "allow" ? "allowed" : "denied");
    } finally {
      signal.removeEventListener("abort", cancel);
      this.approvals.delete(requestId);
      if (!this.shuttingDown && !this.abort.signal.aborted) await this.updateStatus();
    }
    if (oauthOwner && invocation && !decision.externalResult?.isError && decision.behavior === "allow") {
      appendPluginRecord(oauthOwner,"plugin:oma/tool-oauth",{callId:request.input.parent_call_id,dispatched:true});
      await this.checkpoint();
    }
    return { allowed: decision.behavior === "allow", input: decision.updatedInput,
      ...(decision.externalResult !== undefined ? { externalResult: validatedExternalToolResult(decision.externalResult) } : {}),
      reason: typeof decision.message === "string" ? decision.message :
        typeof decision.denyMessage === "string" ? decision.denyMessage : undefined };
  }

  async runTool<T>(threadId: string, callId: string, execute: () => Promise<T>, readOnly = false): Promise<T> {
    if (this.draining && !readOnly) throw new ToolNotForwardedError("Brain worker is shutting down; the tool was not executed.");
    const calls = this.activeDispatches.get(threadId) ?? new Set<string>();
    if (!readOnly) {
      this.activeDispatches.set(threadId, calls);
      calls.add(callId);
    }
    this.activity.start(threadId, "tool_exec", callId);
    try { await this.checkpoint(); return await execute(); }
    finally {
      this.activity.end(threadId, "tool_exec", callId);
      for (const done of [...this.dispatchWaiters]) done();
    }
  }

  async approvalChanged(threadId: string, name: string, callId: string, effective: Payload): Promise<void> {
    this.pendingEvents.push({
      type: "system.message", uuid: `${this.inputId}_${threadId}_approved_${callId}`,
      ...(threadId === this.id ? {} : { session_thread_id: threadId }),
      content: [{ type: "text", text: `Approved ${name} arguments: ${JSON.stringify(effective)}` }],
    });
    await this.publish();
  }

  /** Serialize writes and compute from current activity to avoid stale status overwrites. */
  updateStatus(): Promise<void> {
    const next = this.statuses.then(async () => {
      const approvals = [...this.approvals.values()];
      const pending = approvals.filter((approval) => approval.phase === "confirmation");
      const paused = new Set(pending.map((approval) => approval.threadId));
      const children = this.subagents.threads.filter((thread) => thread.status === "running") ?? [];
      const childRunning = children.some((thread) => !paused.has(thread.id));
      const primaryRunning = (this.agent.status !== "idle" || this.continuingRecovery) && this.runtime.busy && !this.inputFinished && !paused.has(this.id);
      const evaluating = approvals.some((approval) => approval.phase === "policy");
      const status = childRunning || primaryRunning || evaluating ? "running" : pending.length ? "requires_action" : "idle";
      const first = pending[0]?.details;
      await this.backend.setStatus(this.id, status, pending.length && first ? {
        ...first, ...(pending.length > 1 ? { pending_actions: pending.map((approval) => approval.details) } : {}),
      } : undefined);
    });
    this.statuses = next.catch(() => {});
    return next;
  }

  private async beforePrimaryRequest(): Promise<void> {
    await this.beforeModelRequest(this.id);
    if (this.waitingOnInterruptedChild) {
      this.interrupted = true;
      this.agent.cancel({ kind: "user" });
    }
  }

  async beforeModelRequest(owner: string): Promise<void> {
    const forced = owner === this.id && this.forceReplicationFlushBeforeModelRequest;
    if (forced) this.forceReplicationFlushBeforeModelRequest = false;
    if (!forced && !this.pendingEvents.length) return;
    await this.ctx.ccrReplication.flush(owner);
    if (this.pendingEvents.length) await this.publish();
  }

  wakeParentFromChildReport(): void {
    this.waitingOnInterruptedChild = false;
  }

  consumeInterruptedApproval(threadId: string): boolean {
    return this.interruptedApprovals.delete(threadId);
  }

  consumeThreadError(threadId: string): string | undefined {
    const message = this.threadErrors.get(threadId);
    if (message !== undefined) this.threadErrors.delete(threadId);
    return message;
  }

  private interrupt(threadId?: string): void {
    if (threadId && threadId !== this.id && this.subagents.threads.some((thread) => thread.id === threadId && thread.status === "running")) this.waitingOnInterruptedChild = true;
    for (const approval of this.approvals.values()) {
      if (approval.phase === "confirmation" && (!threadId || approval.threadId === threadId)) this.interruptedApprovals.add(approval.threadId);
    }
    if (threadId !== this.id) this.subagents.interrupt(threadId);
    if (!threadId || threadId === this.id) {
      this.interrupted = true;
      this.recoveryStepAbort?.abort({ kind: "user" });
      this.agent.cancel({ kind: "user" });
    }
  }

  async control(payload: Payload, interruptConsumed = false): Promise<boolean> {
    if (payload.type === "control_response") {
      const response = object(payload.response);
      const approval = this.approvals.get(response.request_id);
      if (approval) {
        approval.phase = "resolved";
        if (response.subtype === "success") approval.resolve(object(response.response));
        else approval.reject(new Error("Approval response failed"));
      }
      return true;
    }
    if (payload.type !== "control_request" && isInterruptInput(payload)) {
      if (!interruptConsumed) this.interrupt(payload.session_thread_id);
      return true;
    }
    if (payload.type === "control_request") {
      const subtype = payload.request?.subtype;
      let controlError: string | undefined;
      if (subtype === "set_model") {
        const requested = payload.request.model;
        const model = requested == null || requested === "default" ? this.defaultModel : requested;
        if (typeof model !== "string" || !model.trim()) controlError = "Invalid model";
        else {
          // Confirm the configuration before acknowledging its control request.
          await this.backend.reportMetadata(this.id, { model });
          this.applyModel(model);
        }
      }
      if (isInterruptInput(payload) && !interruptConsumed) this.interrupt(payload.session_thread_id);
      const supported = !controlError && ["initialize", "interrupt", "set_model"].includes(subtype);
      await this.checkpoint();
      await this.backend.events(this.id, [
        {
          type: "control_response",
          uuid: crypto.randomUUID(),
          response: {
            subtype: supported ? "success" : "error",
            request_id: payload.request_id,
            ...(supported
              ? { response: {} }
              : { error: controlError ?? "Unsupported Brain control request" }),
          },
        },
      ]);
      return true;
    }
    if (payload.type === "keep_alive") return true;
    return false;
  }

  async receive(inputId: string, input: unknown): Promise<void> {
    const payload = object(input);
    const interruptConsumed = this.opening && !this.ready && isInterruptInput(payload);
    if (!this.ready) {
      if (interruptConsumed) this.interruptRecovery(payload.session_thread_id);
      if (isControlInput(payload.type)) await Promise.race([this.opened.promise, this.recoveryControlsReady.promise]);
      else await this.opened.promise;
    }
    const repeatedControl = isControlInput(payload.type) && this.handledControls.has(inputId);
    if (!repeatedControl && payload.type === "control_response") {
      await this.backend.reportDelivery(this.id, inputId, "processing", this.abort.signal);
    }
    const isControlResponse = payload.type === "control_response";
    const matchedApproval = isControlResponse && !repeatedControl && this.approvals.has(object(payload.response).request_id);
    if (repeatedControl || await this.control(payload, interruptConsumed)) {
      this.rememberControl(inputId);
      const prepare = isControlResponse && !matchedApproval ? Promise.resolve() : this.updateStatus();
      const receipt = prepare.then(() => this.checkpoint())
        .then(() => this.backend.acknowledge(this.id, inputId, this.abort.signal))
        .catch(() => { if (!this.abort.signal.aborted) this.stop(); })
        .finally(() => { this.controlReceipts.delete(receipt); });
      this.controlReceipts.add(receipt);
      return;
    }
    if (this.recoveryContinuation) {
      await this.recoveryContinuation;
    }
    if (this.shuttingDown || this.abort.signal.aborted) {
      this.abort.signal.throwIfAborted();
      throw new Error("Session stopped");
    }
    if (this.receivedInputIds.has(inputId)) {
      if (this.busy && inputId === this.inputId) return;
      await this.publish();
      await this.checkpoint();
      await this.backend.acknowledge(this.id, inputId, this.abort.signal);
      this.receivedInbound = true;
      return;
    }
    if (this.busy || this.abort.signal.aborted)
      throw new Error("Session is busy or stopped");
    this.receivedInbound = true;
    const traceContext = payload.trace_context;
    traceHooks.inputReceived(this.id, traceContext && typeof traceContext === "object" && !Array.isArray(traceContext) ? traceContext as Payload : undefined);
    let stopProgress = () => {};
    try {
      await this.runtime.run(() => {
        const system = appendedSystemContext(payload);
        if (system !== undefined) this.runtime.appendedSystem = system;
        return withAttachmentSession(this.id, () => userInputContent(payload, this.ctx.attachments));
      }, {
        messageId: inputId,
        beforeRun: async () => {
          this.inputFinished = false;
          this.rootTurnReason = undefined;
          this.turnErrorMessage = undefined;
          this.budgetPaused = false;
          this.interrupted = false;
          this.waitingOnInterruptedChild = false;
          this.inputId = inputId;
          await this.backend.reportDelivery(this.id, inputId, "processing", this.abort.signal);
          stopProgress = startDeliveryProgress(
            () => this.backend.reportDelivery(this.id, inputId, "processing", this.abort.signal),
            this.abort.signal, () => this.stop(), undefined, false,
          );
          await this.updateStatus();
          if (!this.interrupted && payload.oma_refresh_tools === true) await this.runtime.refreshTools();
          return !this.interrupted;
        },
        afterRun: async () => {
          if (this.shuttingDown || this.abort.signal.aborted) {
            await this.runtime.flushLog();
            await this.ctx.ccrReplication.flush(this.id);
            this.abort.signal.throwIfAborted();
            throw new Error("Session stopped");
          }
          this.inputFinished = true;
          if (this.budgetPaused) {
            appendPluginRecord(this.agent.session, "plugin:oma/input-completion", { version: 1, inputId, outcome: { kind: "budget_paused" } });
          } else {
            if (!this.receivedInputIds.has(inputId)) {
              if (this.interrupted) this.pendingEvents.push({ type: "result", uuid: `${inputId}_result`, subtype: "success", is_error: false });
              else this.addError(this.turnErrorMessage ?? "The turn stopped before successful completion.", "failed");
            }
            else {
              const outcome = this.turnErrorMessage ? { kind: "failed" as const, text: this.turnErrorMessage }
                : this.interrupted ? turnOutcome({ kind: "aborted", reason: { kind: "user" } })
                : this.rootTurnReason ? turnOutcome(this.rootTurnReason) : turnOutcome({ kind: "interrupted" });
              appendPluginRecord(this.agent.session, "plugin:oma/input-completion", { version: 1, inputId, outcome });
              this.pendingEvents.push(...completionOutput(inputId, outcome));
            }
          }
          this.receivedInputIds.add(inputId);
          await this.publishCompletion();
          await this.updateStatus();
          stopProgress();
          await this.checkpoint();
          await this.backend.acknowledge(this.id, inputId, this.abort.signal);
        },
      });
    } finally { stopProgress(); }
  }

  private async publishCompletion(): Promise<void> {
    await this.checkpoint();
    await this.previews;
    const published = this.publishedCounts();
    await this.publish();
    this.publishedEvents = published;
    await this.backend.reportMetadata(this.id, {
      [PUBLISHED_EVENTS_METADATA]: published,
      oma_context_usage: this.contextUsage(),
    });
  }

  private rememberControl(inputId: string): void {
    this.handledControls.delete(inputId);
    this.handledControls.add(inputId);
    if (this.handledControls.size > 256) this.handledControls.delete(this.handledControls.values().next().value!);
  }

  addError(text: string, suffix = "failed", inputId = this.inputId) {
    this.pendingEvents.push(...failedOutput(inputId, text, suffix));
  }
  async flushEvents() {
    await this.subagents.flush();
    await this.runtime.flushLog();
    await this.checkpoint();
    await this.previews;
    await this.publish();
  }
  publish(): Promise<void> {
    const next = this.publications.then(async () => {
      if (!this.pendingEvents.length) return;
      const through = this.pendingEvents.length;
      const pending = [...new Map(this.pendingEvents.slice(0, through).map((event) => [event.uuid, event])).values()];
      if (!pending.length) return;
      const previews = this.previews;
      await this.checkpoint();
      await previews;
      await this.backend.events(this.id, pending);
      this.pendingEvents.splice(0, through);
    });
    this.publications = next.catch(() => {});
    return next;
  }
  private publishedCounts(): Record<string, number> {
    const counts = { ...this.publishedEvents, [this.id]: this.agent.session.snapshotEvents().length };
    for (const thread of this.subagents.threads) {
      const count = this.ctx.ccrReplication.eventCount(thread.id);
      if (count !== undefined) counts[thread.id] = Math.max(counts[thread.id] ?? 0, count);
    }
    return counts;
  }
  dispatching(): boolean { return this.activeDispatches.size > 0 || this.outcomeConfirmations.size > 0; }

  async drain(timeoutMs: number): Promise<boolean> {
    this.draining = true;
    const deadline = Date.now() + timeoutMs;
    while (this.dispatching() && !this.abort.signal.aborted) {
      const remaining = deadline - Date.now();
      if (remaining <= 0) return false;
      await new Promise<void>((resolve) => {
        const done = () => {
          clearTimeout(timer);
          this.dispatchWaiters.delete(done);
          this.abort.signal.removeEventListener("abort", done);
          resolve();
        };
        const timer = setTimeout(done, remaining);
        this.dispatchWaiters.add(done);
        this.abort.signal.addEventListener("abort", done, { once: true });
      });
    }
    return !this.dispatching();
  }

  async interruptForShutdown(settleMs: number): Promise<void> {
    if (!this.busy) return;
    this.turnErrorMessage = "The Brain worker shut down during this turn. Unfinished tool calls were interrupted and their outcomes are unknown.";
    this.subagents.cancelForShutdown();
    this.recoveryStepAbort?.abort(SHUTDOWN_CANCEL);
    this.runtime.cancelForShutdown();
    const deadline = Date.now() + settleMs;
    while (this.busy && !this.abort.signal.aborted && Date.now() < deadline)
      await new Promise((resolve) => setTimeout(resolve, 50));
  }

  stop() {
    this.shuttingDown = true;
    this.recoveryStepAbort?.abort(SHUTDOWN_CANCEL);
    try { this.subagents.stop(); }
    finally {
      try { this.runtime.stop(); }
      finally {
        for (const pending of this.approvals.values())
          pending.reject(new Error("Session stopped"));
      }
    }
  }
  close(): Promise<void> { return this.closing ??= this.closeSession(); }

  private async closeSession(): Promise<void> {
    this.stop();
    // Drain children before disposing the root agent and its shared providers.
    const results = await Promise.allSettled([this.subagents.close(), this.heartbeat?.close(), this.activity.close()]);
    results.push(...await Promise.allSettled([this.ctx.ccrReplication.flush(this.id)]));
    results.push(...await Promise.allSettled([this.runtime.close()]));
    results.push(...await Promise.allSettled([this.ctx.ccrReplication.flush(this.id)]));
    await this.ctx.ccrReplication.drain(this.id);
    await Promise.allSettled([this.statuses, this.publications, this.previews, ...this.controlReceipts, ...this.outcomeConfirmations]);
    const failed = results.find((result) => result.status === "rejected");
    if (failed?.status === "rejected") throw failed.reason;
  }
}

function isInterruptInput(payload: Payload): boolean {
  return ["interrupt", "user.interrupt"].includes(payload.type)
    || payload.type === "control_request" && object(payload.request).subtype === "interrupt";
}

function isSyntheticToolResult(event: Extract<SessionEvent, { type: "tool/result" }>): boolean {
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
    return true;
  }
  const messageId = String(event.data.message.id);
  return messageId.startsWith("interrupted-tool-result-") || messageId.startsWith("forked-tool-result-");
}

function missingWatermarkPublishedCount(events: readonly SessionEvent[], limit = events.length): number {
  const bound = Math.min(limit, events.length);
  const unfinished = new Map<string, number>();
  let inputSeen = false;
  for (let index = 0; index < bound; index++) {
    const event = events[index]!;
    const completion = inputCompletionOf(event);
    if (completion) {
      unfinished.delete(completion.inputId);
      continue;
    }
    if (event.type === "turn/start") inputSeen = false;
    if (!inputSeen && event.type === "user/message" && event.data.source.kind === "user") {
      inputSeen = true;
      unfinished.set(event.data.id, index);
    }
    if (event.type === "turn/end" && turnOutcome(event.data.reason).kind === "budget_paused") {
      const lastKey = [...unfinished.keys()].at(-1);
      if (lastKey) unfinished.delete(lastKey);
    }
  }
  if (!unfinished.size) return bound;
  return Math.min(...unfinished.values());
}

function latestUnfinishedInputId(events: readonly SessionEvent[]): string | undefined {
  const completed = new Set<string>();
  let latest: string | undefined;
  let inputSeen = false;
  for (const event of events) {
    const completion = inputCompletionOf(event);
    if (completion) {
      completed.add(completion.inputId);
      continue;
    }
    if (event.type === "turn/start") inputSeen = false;
    if (!inputSeen && event.type === "user/message" && event.data.source.kind === "user") {
      inputSeen = true;
      latest = event.data.id;
    }
  }
  return latest && !completed.has(latest) ? latest : undefined;
}
