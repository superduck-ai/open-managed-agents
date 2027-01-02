import { sessionNullableProcessedAt } from '../api';
import {
  type BaseSessionEventEntry,
  type DisplayEvent,
  type DisplayEventEntry,
  type DisplayEventType,
  type HighlightLanguage,
  type I18nMsg,
  type IdleGapEntry,
  type ModelBracketTargetEntry,
  type ModelRequestBracket,
  type ModelRequestBracketMeta,
  type QuickstartSessionEvent,
  type SessionEventListEntry,
  type SessionEventUsage,
  type SessionThreadHint,
  type SessionTraceBuildOptions,
  type SessionTraceDisplayKind,
  type SessionTraceEntry,
  type SessionTraceFamily,
  type SessionTraceView,
  type ToolBatchEntry,
  type ToolCallEntry,
  type ToolLifecycle,
} from '../types';
import { compactEntityId, optionalNumericValueFromKeys, objectRecord, stringValueFromKeys, toRecord } from '../utils';
import {
  addSessionEventUsage,
  emptySessionEventUsage,
  extractSessionEventUsage,
  sessionEventDurationMs,
  sessionStatusFromEventType,
} from './sessionDetailModel';
import { sessionOutcomeIteration, sessionOutcomeStatus } from './sessionTraceRows';
import { arrangeSessionTranscriptInterrupts } from './sessionTranscriptInterrupts';
import {
  interruptedSessionModelRequestIds,
  sessionEventPresentationState,
  sessionExecutionStateDescription,
  sessionIdlePresentationState,
  sessionToolResultWasInterrupted,
} from './sessionExecutionState';

const canonicalDisplayEventCache = new WeakMap<QuickstartSessionEvent, QuickstartSessionEvent>();
const debugJsonCache = new WeakMap<QuickstartSessionEvent, string>();

export function sessionCanonicalDisplayEvent(event: QuickstartSessionEvent): QuickstartSessionEvent {
  const cached = canonicalDisplayEventCache.get(event);
  if (cached) {
    return cached;
  }
  const currentType = sessionEventType(event);
  if (!sessionIsToolResultEvent(event) && currentType !== 'event' && currentType !== 'system.message') {
    canonicalDisplayEventCache.set(event, event);
    return event;
  }
  const payload = sessionSerializedCanonicalPayload(event);
  if (!payload) {
    canonicalDisplayEventCache.set(event, event);
    return event;
  }
  delete payload.created_at;
  const result = {
    ...payload,
    processed_at: payload.processed_at ?? event.processed_at,
    session_id: payload.session_id ?? event.session_id,
    session_thread_id: payload.session_thread_id ?? event.session_thread_id,
    thread_id: payload.thread_id ?? event.thread_id,
    _wrapped_event_id: event.id,
  };
  canonicalDisplayEventCache.set(event, result);
  return result;
}

function sessionSerializedCanonicalPayload(event: QuickstartSessionEvent) {
  const text = sessionSingleTextPayload(event);
  if (!text || text.length > 200_000) return null;
  const trimmed = text.trim();
  if (!trimmed.startsWith('{') || !trimmed.endsWith('}')) return null;
  try {
    const record = toRecord(JSON.parse(trimmed));
    const type = typeof record?.type === 'string' ? record.type : '';
    return type && sessionSerializedTypeIsCanonical(type) ? (record as QuickstartSessionEvent) : null;
  } catch {
    return null;
  }
}

function sessionSingleTextPayload(event: QuickstartSessionEvent) {
  if (typeof event.content === 'string') return event.content;
  if (Array.isArray(event.content) && event.content.length === 1) {
    const block = toRecord(event.content[0]);
    if (typeof block?.text === 'string') return block.text;
    if (typeof block?.content === 'string') return block.content;
  }
  return typeof event.message === 'string' ? event.message : '';
}

function sessionSerializedTypeIsCanonical(type: string) {
  return (
    type.startsWith('session.') ||
    type.startsWith('span.') ||
    type === 'system.message' ||
    type === 'agent.thread_message_received' ||
    type === 'agent.thread_message_sent' ||
    type === 'agent.thread_context_compacted'
  );
}

export function buildSessionTraceEntries(
  events: QuickstartSessionEvent[],
  view: SessionTraceView,
  traceStartMs = 0,
  msg?: I18nMsg,
  options: SessionTraceBuildOptions = {},
): SessionTraceEntry[] {
  const toolResults = new Map<string, QuickstartSessionEvent[]>();
  const toolConfirmations = new Map<string, QuickstartSessionEvent[]>();
  const displayEvents = events.map(sessionCanonicalDisplayEvent);
  const requiresActionEventIDs = latestRequiresActionEventIDs(displayEvents);
  const threadHints = buildSessionThreadHints(displayEvents);
  // Transcript 使用只读回放模型：result / confirmation 先按 tool use id 建索引，
  // 之后折回对应 tool_call；Debug 仍保留原始事件用于审计。
  displayEvents.forEach((event) => {
    if (sessionIsToolResultEvent(event)) {
      const toolUseId = sessionToolResultToolUseId(event);
      if (toolUseId) {
        addSessionToolCompanionEvent(toolResults, toolUseId, event);
      }
    }

    if (sessionEventType(event) === 'user.tool_confirmation') {
      const toolUseId = sessionToolConfirmationToolUseId(event);
      if (toolUseId) {
        addSessionToolCompanionEvent(toolConfirmations, toolUseId, event);
      }
    }
  });

  const traceEntries = displayEvents.flatMap((event, index) => {
    const type = sessionEventType(event);
    const eventFamily = sessionEventFamily(event);
    if (
      view === 'transcript' &&
      type === 'session.status_idle' &&
      sessionIsResultEvent(event) &&
      sessionIdleResultDuplicatesAgentMessage(displayEvents, index)
    ) {
      return [];
    }
    let enrichedEvent = sessionEventWithThreadHint(event, threadHints.byThreadId);
    if (
      requiresActionEventIDs.has(sessionEventKey(enrichedEvent)) ||
      requiresActionEventIDs.has(sessionToolUseId(enrichedEvent))
    ) {
      enrichedEvent = { ...enrichedEvent, requires_action: true };
    }
    if (view === 'transcript' && !sessionEventAppearsInTranscript(event, options)) {
      return [];
    }

    const contentEntries = sessionContentBlockEntries(
      enrichedEvent,
      index,
      toolResults,
      toolConfirmations,
      view,
      traceStartMs,
      threadHints.byToolUseId,
      msg,
    );
    if (contentEntries.length) {
      return contentEntries;
    }

    const family = eventFamily;
    const toolUseId = sessionToolUseId(enrichedEvent);
    const matchedByPublicEventId = typeof enrichedEvent.id === 'string' && toolUseId === enrichedEvent.id;
    const resultEvent =
      family === 'tool_use' && toolUseId
        ? selectSessionToolCompanionEvent(
            toolResults.get(toolUseId),
            enrichedEvent,
            threadHints.byToolUseId,
            matchedByPublicEventId,
          )
        : undefined;
    const confirmationEvent =
      family === 'tool_use' && toolUseId
        ? selectSessionToolCompanionEvent(
            toolConfirmations.get(toolUseId) ?? toolConfirmations.get(sessionEventKey(enrichedEvent)),
            enrichedEvent,
            threadHints.byToolUseId,
            matchedByPublicEventId,
          )
        : undefined;
    return [
      sessionTraceEntryFromEvent(enrichedEvent, index, family, resultEvent, confirmationEvent, traceStartMs, msg),
    ];
  });
  if (view === 'debug') return traceEntries;
  const interruptedModelIds = options.interruptedModelRequestIds ?? interruptedSessionModelRequestIds(displayEvents);
  return traceEntries.map((entry) => {
    const state = sessionEventPresentationState(entry.event, interruptedModelIds);
    if (!state) return entry;
    const preview = sessionExecutionStateDescription(state, msg) ?? entry.preview;
    return {
      ...entry,
      state,
      preview,
      searchText: `${entry.searchText}\n${preview.toLowerCase()}`,
      isError: state === 'interrupted' || state === 'completed' ? false : entry.isError,
    };
  });
}

function sessionComparableTranscriptText(value: string) {
  return value.trim().replace(/\s+/g, ' ');
}

function sessionIdleResultDuplicatesAgentMessage(events: QuickstartSessionEvent[], index: number) {
  const result = sessionComparableTranscriptText(sessionResultText(events[index]));
  if (!result) return false;
  for (let candidateIndex = index - 1; candidateIndex >= 0; candidateIndex -= 1) {
    const candidate = events[candidateIndex];
    if (sessionEventEndsTranscriptTurn(candidate)) break;
    if (
      sessionEventFamily(candidate) === 'agent' &&
      !sessionEventIsThinking(candidate) &&
      sessionComparableTranscriptText(sessionEventTranscriptText(candidate)) === result
    ) {
      return true;
    }
  }
  for (let candidateIndex = index + 1; candidateIndex < events.length; candidateIndex += 1) {
    const candidate = events[candidateIndex];
    if (sessionEventEndsTranscriptTurn(candidate)) break;
    if (
      sessionEventFamily(candidate) === 'agent' &&
      !sessionEventIsThinking(candidate) &&
      sessionComparableTranscriptText(sessionEventTranscriptText(candidate)) === result
    ) {
      return true;
    }
  }
  return false;
}

export function latestRequiresActionEventIDs(events: QuickstartSessionEvent[]) {
  const pendingByScope = new Map<string, Set<string>>();
  events.forEach((event) => {
    const type = sessionEventType(event);
    const threadStatus = type.startsWith('session.thread_status_');
    const status = sessionStatusFromEventType(type.replace('session.thread_status_', 'session.status_'));
    if (status) {
      if (!threadStatus && (status === 'terminated' || status === 'deleted')) pendingByScope.clear();
      const scope = threadStatus ? normalizedStringValue(event.session_thread_id) : '';
      pendingByScope.set(scope, status === 'idle' ? sessionRequiresActionEventIDs(event) : new Set());
    }
    const handledEventID =
      type === 'user.tool_confirmation'
        ? sessionToolConfirmationToolUseId(event)
        : sessionIsToolResultEvent(event)
          ? sessionToolResultToolUseId(event)
          : '';
    if (handledEventID) pendingByScope.forEach((eventIDs) => eventIDs.delete(handledEventID));
  });
  return new Set([...pendingByScope.values()].flatMap((eventIDs) => [...eventIDs]));
}

function sessionRequiresActionEventIDs(event: QuickstartSessionEvent) {
  const stopReason = toRecord(event.stop_reason);
  if (normalizedStringValue(stopReason?.type) !== 'requires_action' || !Array.isArray(stopReason?.event_ids)) {
    return new Set<string>();
  }
  const eventIds = stopReason.event_ids;
  return new Set(
    eventIds
      .filter((eventID): eventID is string => typeof eventID === 'string' && Boolean(eventID.trim()))
      .map((eventID) => eventID.trim()),
  );
}

function addSessionToolCompanionEvent(
  eventsByToolUseId: Map<string, QuickstartSessionEvent[]>,
  toolUseId: string,
  event: QuickstartSessionEvent,
) {
  const existing = eventsByToolUseId.get(toolUseId);
  if (existing) {
    existing.push(event);
    return;
  }
  eventsByToolUseId.set(toolUseId, [event]);
}

function selectSessionToolCompanionEvent(
  events: QuickstartSessionEvent[] | undefined,
  toolEvent: QuickstartSessionEvent,
  threadHintsByToolUseId: Map<string, SessionThreadHint>,
  matchedByPublicEventId = false,
): QuickstartSessionEvent | undefined {
  if (!events?.length) {
    return undefined;
  }
  if (matchedByPublicEventId) {
    return events[events.length - 1];
  }
  const toolThreadId = sessionToolCompanionThreadId(toolEvent, threadHintsByToolUseId);
  if (!toolThreadId) {
    for (let index = events.length - 1; index >= 0; index -= 1) {
      if (!sessionToolCompanionThreadId(events[index], threadHintsByToolUseId)) {
        return events[index];
      }
    }
    return undefined;
  }
  for (let index = events.length - 1; index >= 0; index -= 1) {
    if (sessionSubagentThreadId(events[index]) === toolThreadId) {
      return events[index];
    }
  }
  for (let index = events.length - 1; index >= 0; index -= 1) {
    if (sessionToolCompanionThreadId(events[index], threadHintsByToolUseId) === toolThreadId) {
      return events[index];
    }
  }
  for (let index = events.length - 1; index >= 0; index -= 1) {
    if (!sessionToolCompanionThreadId(events[index], threadHintsByToolUseId)) {
      return events[index];
    }
  }
  return events[events.length - 1];
}

function sessionToolCompanionThreadId(
  event: QuickstartSessionEvent,
  threadHintsByToolUseId: Map<string, SessionThreadHint>,
) {
  const explicitThreadId = sessionSubagentThreadId(event);
  if (explicitThreadId) {
    return explicitThreadId;
  }
  if (sessionIsToolUseEvent(event)) {
    return '';
  }
  const toolUseId = sessionToolCompanionToolUseId(event);
  if (!toolUseId) {
    return '';
  }
  return threadHintsByToolUseId.get(toolUseId)?.id ?? '';
}

function sessionToolCompanionToolUseId(event: QuickstartSessionEvent) {
  return (
    sessionToolConfirmationToolUseId(event) ||
    sessionToolResultToolUseId(event) ||
    (sessionIsToolUseEvent(event) ? sessionToolUseId(event) : '')
  );
}

export function buildSessionEventEntries(
  events: QuickstartSessionEvent[],
  view: SessionTraceView,
  traceStartMs = 0,
  msg?: I18nMsg,
  options: SessionTraceBuildOptions = {},
): SessionEventListEntry[] {
  const rawEvents = events.map(sessionCanonicalDisplayEvent);
  if (view === 'debug') {
    return rawEvents.map((event, index) =>
      displayEntryFromTraceEntry(
        sessionTraceEntryFromEvent(event, index, sessionEventFamily(event), undefined, undefined, traceStartMs, msg),
        'debug',
        traceStartMs,
        msg,
      ),
    );
  }
  if (rawEvents.some((event) => event.type === 'user.interrupt')) {
    rawEvents.sort((left, right) => {
      const leftAt = sessionEventTimestamp(left);
      const rightAt = sessionEventTimestamp(right);
      if (leftAt && rightAt) return leftAt - rightAt;
      return Number(Boolean(rightAt)) - Number(Boolean(leftAt));
    });
  }
  const traceEntries = buildSessionTraceEntries(rawEvents, view, traceStartMs, msg, options);
  const entries: SessionEventListEntry[] = [];
  let lastIdleAt = 0;
  const rawEventKeys = new Set(rawEvents.map(sessionEventKey));
  const traceEntriesByRawKey = new Map<string, SessionTraceEntry[]>();
  traceEntries.forEach((entry) => {
    const rawKey = sessionTraceEntrySourceKey(entry, rawEventKeys);
    const list = traceEntriesByRawKey.get(rawKey) ?? [];
    list.push(entry);
    traceEntriesByRawKey.set(rawKey, list);
  });

  const seenTraceEntryIds = new Set<string>();
  rawEvents.forEach((event) => {
    const type = sessionEventType(event);
    if (type === 'session.status_idle' && !sessionIsResultEvent(event)) {
      lastIdleAt = sessionEventTimestamp(event);
      if (sessionIdleEventIsHidden(event)) return;
    }
    const rawKey = sessionEventKey(event);
    const matchingTraceEntries = traceEntriesByRawKey.get(rawKey) ?? [];
    matchingTraceEntries.forEach((traceEntry) => {
      if (lastIdleAt && traceEntry.createdAtMs - lastIdleAt >= 30_000) {
        entries.push(idleGapEntry(lastIdleAt, traceEntry.createdAtMs, traceStartMs));
        lastIdleAt = 0;
      }
      seenTraceEntryIds.add(traceEntry.id);
      entries.push(transcriptEntryFromTraceEntry(traceEntry, traceStartMs, msg));
    });
  });

  traceEntries.forEach((entry) => {
    if (seenTraceEntryIds.has(entry.id)) {
      return;
    }
    seenTraceEntryIds.add(entry.id);
    entries.push(transcriptEntryFromTraceEntry(entry, traceStartMs, msg));
  });

  const entriesWithModelMetadata = applyModelRequestBrackets(entries, rawEvents);
  return mergeToolCallBatches(arrangeSessionTranscriptInterrupts(entriesWithModelMetadata, rawEvents, msg));
}

function sessionTraceEntrySourceKey(entry: SessionTraceEntry, rawEventKeys: Set<string>) {
  const eventKey = sessionEventKey(entry.event);
  if (rawEventKeys.has(eventKey)) {
    return eventKey;
  }
  const parentEventId = normalizedStringValue(entry.event.parent_event_id);
  return parentEventId && rawEventKeys.has(parentEventId) ? parentEventId : eventKey;
}

export function applyModelRequestBrackets(
  entries: SessionEventListEntry[],
  rawEvents: QuickstartSessionEvent[],
): SessionEventListEntry[] {
  const modelEvents = rawEvents.filter(sessionIsModelEvent);
  if (!modelEvents.length) {
    return entries;
  }

  const rawEventKeys = new Set(rawEvents.map(sessionEventKey));
  const bracketsByStartId = new Map<string, ModelRequestBracket>();
  const interruptedIds = interruptedSessionModelRequestIds(rawEvents);
  const interruptedStarts = new Set(
    rawEvents
      .filter((event) => typeof event.id === 'string' && interruptedIds.has(event.id))
      .map(sessionModelRequestStartRef),
  );
  const entriesByRawEventId = new Map<string, SessionEventListEntry[]>();
  entries.forEach((entry) => {
    if (!('event' in entry)) {
      return;
    }
    const eventId = sessionTraceEntrySourceKey(entry.traceEntry, rawEventKeys);
    const matchingEntries = entriesByRawEventId.get(eventId) ?? [];
    matchingEntries.push(entry);
    entriesByRawEventId.set(eventId, matchingEntries);
  });
  let activeBracket: ModelRequestBracket | null = null;
  let activeTurnId: string | null = null;
  let pendingBracketMeta: ModelRequestBracketMeta | null = null;

  rawEvents.forEach((event) => {
    if (sessionEventType(event) === 'span.model_request_start') {
      const startId = sessionEventKey(event);
      const startMs = sessionEventProcessedTimestamp(event) || sessionEventTimestamp(event);
      if (activeBracket) {
        closeModelRequestBracket(activeBracket, startMs);
      }
      activeBracket = {
        startId,
        startMs,
        entries: [],
      };
      bracketsByStartId.set(startId, activeBracket);
      activeTurnId ??= startId;
      return;
    }

    const matchingEntries = entriesByRawEventId.get(sessionEventKey(event)) ?? [];
    matchingEntries.forEach((entry) => {
      const targetEntry = sessionModelBracketTargetEntry(entry);
      const explicitStartId = sessionModelRequestStartRef(event);
      const targetBracket = (explicitStartId ? bracketsByStartId.get(explicitStartId) : null) ?? activeBracket;
      if (targetBracket && targetEntry) {
        if (targetEntry.kind === 'message') {
          targetBracket.entries.forEach((candidate) => {
            if (candidate.bracketOpen) {
              candidate.bracketOpen = false;
              candidate.bracketEndMs ??= targetEntry.processedAtMs;
            }
          });
          targetEntry.bracketOpen = true;
        }
        if (interruptedStarts.has(targetBracket.startId) || !targetEntry.bracketId) {
          targetEntry.bracketId = targetBracket.startId;
        }
        targetEntry.bracketStartMs ??= targetBracket.startMs;
        targetEntry.turnId ??= targetBracket.entries[0]?.turnId ?? activeTurnId ?? targetBracket.startId;
        if (targetBracket.softEndMs !== undefined) {
          targetEntry.bracketEndMs ??= Math.max(targetBracket.startMs, targetBracket.softEndMs);
          targetEntry.bracketOpen = false;
        }
        targetBracket.entries.push(targetEntry);
        if (targetBracket.endMeta) {
          closeModelRequestBracket(targetBracket, targetBracket.endMeta.startMs + targetBracket.endMeta.inferenceMs);
          if (sessionIsAgentMessageDisplayEntry(targetEntry)) {
            applyModelBracketMetaToDisplayEntry(targetEntry, targetBracket.endMeta);
            if (pendingBracketMeta?.startId === targetBracket.startId) pendingBracketMeta = null;
          }
        }
        return;
      }
      if (pendingBracketMeta && sessionIsSubagentSentDisplayEntry(entry)) {
        applyModelBracketMetaToDisplayEntry(entry, pendingBracketMeta);
        pendingBracketMeta = null;
      }
    });

    if (sessionStatusFromEventType(sessionEventType(event)) === 'idle' && activeBracket) {
      const endMs = sessionEventProcessedTimestamp(event) || sessionEventTimestamp(event) || activeBracket.startMs;
      activeBracket.softEndMs = endMs;
      closeModelRequestBracket(activeBracket, endMs);
      activeTurnId = null;
    }

    if (sessionEventEndsModelBracket(event)) {
      if (activeBracket) {
        closeModelRequestBracket(
          activeBracket,
          sessionEventProcessedTimestamp(event) || sessionEventTimestamp(event) || activeBracket.startMs,
        );
      }
      activeTurnId = null;
      activeBracket = null;
    }

    if (sessionEventType(event) !== 'span.model_request_end') {
      return;
    }

    const startId = sessionModelRequestStartRef(event);
    const bracket = (startId ? bracketsByStartId.get(startId) : null) ?? activeBracket;
    if (!bracket) {
      return;
    }
    const meta = modelRequestBracketMeta(bracket, event);
    bracket.endMeta = meta;
    closeModelRequestBracket(bracket, meta.startMs + meta.inferenceMs);
    const agentMessage = bracket.entries.find(sessionIsAgentMessageDisplayEntry);
    const firstTool = bracket.entries.find((entry): entry is ToolCallEntry => entry.kind === 'tool_call');
    if (agentMessage) {
      applyModelBracketMetaToDisplayEntry(agentMessage, meta);
      bracket.entries.forEach((entry) => {
        if (entry.kind === 'tool_call') {
          entry.usage = emptySessionEventUsage();
          entry.inferenceMs = 0;
        }
      });
    } else if (firstTool) {
      applyModelBracketMetaToToolEntry(firstTool, meta);
    } else {
      pendingBracketMeta = meta;
    }
    if (activeBracket?.startId === bracket.startId) {
      activeBracket = null;
    }
  });

  return entries;
}

function closeModelRequestBracket(bracket: ModelRequestBracket, endMs: number) {
  bracket.entries.forEach((entry) => {
    entry.bracketStartMs ??= bracket.startMs;
    entry.bracketEndMs ??= Math.max(bracket.startMs, endMs);
    entry.bracketOpen = false;
  });
}

function sessionEventEndsTranscriptTurn(event: QuickstartSessionEvent) {
  const type = sessionEventType(event);
  return (
    (type === 'user.interrupt' && typeof event.processed_at === 'string') ||
    sessionEventFamily(event) === 'user' ||
    sessionStatusFromEventType(type) !== null ||
    sessionEventFamily(event) === 'outcome'
  );
}

function sessionEventEndsModelBracket(event: QuickstartSessionEvent) {
  const status = sessionStatusFromEventType(sessionEventType(event));
  return sessionEventEndsTranscriptTurn(event) && status !== 'idle';
}

export function latestOpenModelRequest(events: QuickstartSessionEvent[]) {
  let open: QuickstartSessionEvent | null = null;
  events.forEach((event) => {
    const type = sessionEventType(event);
    if (type === 'span.model_request_start') {
      open = event;
      return;
    }
    if (type === 'span.model_request_end') {
      const startId = sessionModelRequestStartRef(event);
      if (open && (!startId || startId === sessionEventKey(open))) open = null;
      return;
    }
    if (open && sessionEventEndsTranscriptTurn(event)) open = null;
  });
  return open;
}

export function sessionModelBracketTargetEntry(entry: SessionEventListEntry): ModelBracketTargetEntry | null {
  if (entry.kind === 'message' && (entry.displayEvent.type === 'agent' || entry.displayEvent.type === 'thinking')) {
    return entry;
  }
  if (entry.kind === 'tool_call') {
    return entry;
  }
  return null;
}

export function sessionIsAgentMessageDisplayEntry(entry: ModelBracketTargetEntry): entry is DisplayEventEntry {
  return entry.kind === 'message' && entry.displayEvent.type === 'agent';
}

export function sessionIsSubagentSentDisplayEntry(entry: SessionEventListEntry): entry is DisplayEventEntry {
  return entry.kind === 'passthrough' && sessionEventType(entry.event) === 'agent.thread_message_sent';
}

export function modelRequestBracketMeta(
  bracket: ModelRequestBracket,
  endEvent: QuickstartSessionEvent,
): ModelRequestBracketMeta {
  const endMs = sessionEventProcessedTimestamp(endEvent) || sessionEventTimestamp(endEvent) || bracket.startMs;
  return {
    startId: bracket.startId,
    startMs: bracket.startMs,
    inferenceMs: Math.max(0, endMs - bracket.startMs),
    usage: extractSessionEventUsage(endEvent),
  };
}

export function applyModelBracketMetaToDisplayEntry(entry: DisplayEventEntry, meta: ModelRequestBracketMeta) {
  if (!entry.bracketId) {
    entry.bracketId = meta.startId;
  }
  entry.bracketStartMs = meta.startMs;
  entry.bracketEndMs = meta.startMs + meta.inferenceMs;
  entry.bracketOpen = false;
  entry.usage = meta.usage;
  entry.inferenceMs = meta.inferenceMs;
  entry.processedAtMs = Math.max(entry.processedAtMs, meta.startMs);
}

export function applyModelBracketMetaToToolEntry(entry: ToolCallEntry, meta: ModelRequestBracketMeta) {
  if (!entry.bracketId) {
    entry.bracketId = meta.startId;
  }
  entry.bracketStartMs = meta.startMs;
  entry.bracketEndMs = meta.startMs + meta.inferenceMs;
  entry.bracketOpen = false;
  entry.usage = meta.usage;
  entry.inferenceMs = meta.inferenceMs;
}

export function sessionModelRequestStartRef(event: QuickstartSessionEvent) {
  return stringValueFromKeys(event, ['model_request_start_id', 'start_event_id', 'parent_event_id']);
}

export function h(
  event: QuickstartSessionEvent,
  traceStartMs = 0,
  msg?: I18nMsg,
  traceEntry?: SessionTraceEntry,
): DisplayEvent {
  const canonicalEvent = sessionCanonicalDisplayEvent(event);
  const family = sessionEventFamily(canonicalEvent);
  const type = displayEventType(canonicalEvent, family);
  const createdAtMs = sessionEventTimestamp(canonicalEvent) || traceEntry?.createdAtMs || 0;
  const processedAtMs = sessionEventProcessedTimestamp(canonicalEvent) || createdAtMs;
  const displayText = sessionEventIsThinking(canonicalEvent)
    ? sessionThinkingText(canonicalEvent)
    : sessionEventTranscriptText(canonicalEvent) ||
      sessionEventStructuredContentText(canonicalEvent) ||
      sessionToolResultText(canonicalEvent) ||
      sessionResultText(canonicalEvent);
  return {
    id: sessionEventDisplayId(canonicalEvent, traceEntry?.id ?? sessionEventKey(canonicalEvent)),
    type,
    rawType: sessionEventType(canonicalEvent),
    label: traceEntry?.label ?? sessionEventLabel(canonicalEvent, family, msg),
    content: displayText,
    event: canonicalEvent,
    isStreaming:
      canonicalEvent.is_streaming === true ||
      canonicalEvent.streaming === true ||
      ((sessionEventType(canonicalEvent) === 'agent.message' ||
        sessionEventType(canonicalEvent) === 'agent.thinking') &&
        sessionNullableProcessedAt(canonicalEvent) === null),
    isError:
      traceEntry?.isError ??
      (family === 'error' || canonicalEvent.is_error === true || Boolean(toRecord(canonicalEvent.error))),
    createdAtMs,
    processedAtMs,
    relativeTime: traceEntry?.relativeTime ?? sessionEventElapsedTime(canonicalEvent, traceStartMs),
  };
}

export function displayEventType(event: QuickstartSessionEvent, family = sessionEventFamily(event)): DisplayEventType {
  if (sessionEventIsThinking(event)) {
    return 'thinking';
  }
  switch (family) {
    case 'user':
      return 'user';
    case 'agent':
      return 'agent';
    case 'tool_use':
      return 'tool_use';
    case 'tool_result':
    case 'result':
      return 'result';
    case 'model':
    case 'span':
      return sessionIsModelEvent(event) ? 'model_request' : 'unknown';
    case 'outcome':
      return 'outcome';
    case 'thread':
      return 'thread';
    case 'subagent':
      return 'subagent';
    case 'status':
      return sessionStatusBadgeType(event);
    case 'error':
      return 'error';
    case 'system':
    case 'env':
      return sessionEventType(event) === 'system.message' ? 'system_message' : 'unknown';
    default:
      return 'unknown';
  }
}

export function sessionStatusBadgeType(event: QuickstartSessionEvent): DisplayEventType {
  switch (sessionEventType(event)) {
    case 'session.status_rescheduled':
      return 'status_rescheduled';
    case 'session.status_running':
      return 'status_running';
    case 'session.status_idle':
      return 'status_idle';
    case 'session.status_terminated':
      return 'status_terminated';
    case 'user.interrupt':
      return 'interrupt';
    default:
      return 'root';
  }
}

export function transcriptEntryFromTraceEntry(
  traceEntry: SessionTraceEntry,
  traceStartMs: number,
  msg?: I18nMsg,
): SessionEventListEntry {
  if (traceEntry.family === 'tool_use') {
    return toolCallEntryFromTraceEntry(traceEntry, traceStartMs, msg);
  }
  if (traceEntry.family === 'outcome') {
    return displayEntryFromTraceEntry(traceEntry, 'outcome', traceStartMs, msg);
  }
  if (traceEntry.family === 'status' || traceEntry.family === 'thread' || traceEntry.family === 'error') {
    return displayEntryFromTraceEntry(traceEntry, 'status', traceStartMs, msg);
  }
  if (
    traceEntry.family === 'system' ||
    traceEntry.family === 'env' ||
    traceEntry.family === 'span' ||
    traceEntry.family === 'model'
  ) {
    return displayEntryFromTraceEntry(traceEntry, 'passthrough', traceStartMs, msg);
  }
  return displayEntryFromTraceEntry(traceEntry, 'message', traceStartMs, msg);
}

export function displayEntryFromTraceEntry(
  traceEntry: SessionTraceEntry,
  kind: DisplayEventEntry['kind'],
  traceStartMs: number,
  msg?: I18nMsg,
): DisplayEventEntry {
  const event = traceEntry.event;
  const outcomeStatus = kind === 'outcome' ? sessionOutcomeStatus(event) : undefined;
  const durationMs = sessionEventDurationMs(event);
  return {
    ...baseEventEntry(traceEntry, kind, traceStartMs, msg),
    kind,
    usage: extractSessionEventUsage(event),
    inferenceMs: sessionEventInferenceMs(event) ?? 0,
    executionMs: durationMs,
    inProgress: sessionDisplayEntryInProgress(event, kind),
    outcomeStatus,
    outcomeIteration: kind === 'outcome' ? sessionOutcomeIteration(event) : undefined,
    durationMs,
    bracketId: sessionEventBracketId(event),
  };
}

export function toolCallEntryFromTraceEntry(
  traceEntry: SessionTraceEntry,
  traceStartMs: number,
  msg?: I18nMsg,
): ToolCallEntry {
  const event = traceEntry.event;
  const resultEvent = traceEntry.resultEvent;
  const confirmationEvent = traceEntry.confirmationEvent;
  const lifecycle = sessionToolLifecycle(event, resultEvent, confirmationEvent);
  return {
    ...baseEventEntry(traceEntry, 'tool_call', traceStartMs, msg),
    kind: 'tool_call',
    name: sessionToolDisplayName(event),
    inputPreview: sessionToolDisplayText(event),
    resultEvent,
    confirmationEvent,
    usage: extractSessionEventUsage(event),
    inferenceMs: sessionEventInferenceMs(event) ?? 0,
    executionMs: sessionToolExecutionMs(event, resultEvent, confirmationEvent),
    lifecycle,
    bracketId: sessionEventBracketId(event),
    isError: lifecycle === 'failed',
  };
}

function sessionToolExecutionMs(
  event: QuickstartSessionEvent,
  resultEvent?: QuickstartSessionEvent,
  confirmationEvent?: QuickstartSessionEvent,
) {
  const reportedMs = (resultEvent ? sessionEventDurationMs(resultEvent) : undefined) ?? sessionEventDurationMs(event);
  if (reportedMs !== undefined) return reportedMs;
  if (!resultEvent || sessionToolLifecycle(event, resultEvent, confirmationEvent) === 'denied') return undefined;
  const startEvent = confirmationEvent ?? event;
  const startMs = sessionEventProcessedTimestamp(startEvent);
  const endMs = sessionEventProcessedTimestamp(resultEvent);
  return startMs && endMs >= startMs ? endMs - startMs : undefined;
}

export function baseEventEntry(
  traceEntry: SessionTraceEntry,
  kind: BaseSessionEventEntry['kind'],
  traceStartMs: number,
  msg?: I18nMsg,
): BaseSessionEventEntry {
  const displayEvent = h(traceEntry.event, traceStartMs, msg, traceEntry);
  return {
    id: `${kind}-${traceEntry.id}`,
    kind,
    displayEvent,
    traceEntry,
    event: traceEntry.event,
    type: traceEntry.type,
    rawEventId: traceEntry.rawEventId,
    createdAtMs: traceEntry.createdAtMs,
    processedAtMs: displayEvent.processedAtMs,
    relativeTime: traceEntry.relativeTime,
    searchText: traceEntry.searchText,
    isError: traceEntry.isError,
  };
}

export function sessionDisplayEntryInProgress(event: QuickstartSessionEvent, kind: DisplayEventEntry['kind']) {
  if (event.is_streaming === true || event.streaming === true) {
    return true;
  }
  if (kind !== 'status' && kind !== 'outcome') {
    return false;
  }
  const type = sessionEventType(event);
  if (
    type === 'session.status_running' ||
    type === 'session.status_rescheduled' ||
    type === 'session.thread_status_running' ||
    type === 'session.thread_status_rescheduled' ||
    type === 'span.outcome_evaluation_start' ||
    type === 'span.outcome_evaluation_ongoing'
  ) {
    return true;
  }
  const status = stringValueFromKeys(event, ['status', 'state', 'lifecycle']).toLowerCase();
  return (
    status === 'running' ||
    status === 'queued' ||
    status === 'rescheduled' ||
    status === 'rescheduling' ||
    status === 'evaluating'
  );
}

export function idleGapEntry(idleAtMs: number, nextAtMs: number, traceStartMs: number): IdleGapEntry {
  const durationMs = Math.max(0, nextAtMs - idleAtMs);
  return {
    id: `idle-gap-${idleAtMs}-${nextAtMs}`,
    kind: 'idle_gap',
    durationMs,
    createdAtMs: idleAtMs,
    processedAtMs: nextAtMs,
    relativeTime: sessionEventElapsedTime({ processed_at: new Date(idleAtMs).toISOString() }, traceStartMs),
    searchText: `idle gap ${durationMs}`,
    isError: false,
  };
}

export function mergeToolCallBatches(entries: SessionEventListEntry[]): SessionEventListEntry[] {
  const merged: SessionEventListEntry[] = [];
  for (let index = 0; index < entries.length; index += 1) {
    const entry = entries[index];
    const bracketId = sessionBatchSegmentBracketId(entry);
    if (!bracketId) {
      merged.push(entry);
      continue;
    }
    const segment: SessionEventListEntry[] = [entry];
    let nextIndex = index + 1;
    while (nextIndex < entries.length) {
      const next = entries[nextIndex];
      if (sessionBatchSegmentBracketId(next) !== bracketId) {
        break;
      }
      segment.push(next);
      nextIndex += 1;
    }
    const calls = segment.filter((item): item is ToolCallEntry => item.kind === 'tool_call');
    if (calls.length < 2) {
      merged.push(...segment);
      index = nextIndex - 1;
      continue;
    }
    const batch = toolBatchEntry(calls);
    let batchInserted = false;
    segment.forEach((item) => {
      if (item.kind !== 'tool_call') {
        merged.push(item);
        return;
      }
      if (!batchInserted) {
        merged.push(batch);
        batchInserted = true;
      }
    });
    index = nextIndex - 1;
  }
  return merged;
}

export function sessionBatchSegmentBracketId(entry: SessionEventListEntry) {
  if (entry.kind === 'tool_call') {
    return entry.bracketId;
  }
  if (entry.kind === 'message' && entry.displayEvent.type === 'agent') {
    return entry.bracketId ?? '';
  }
  return '';
}

export function toolBatchEntry(calls: ToolCallEntry[]): ToolBatchEntry {
  const first = calls[0];
  const usage = calls.reduce<SessionEventUsage>(
    (total, call) => addSessionEventUsage(total, call.usage),
    emptySessionEventUsage(),
  );
  const durations = calls.flatMap((call) => (call.executionMs === undefined ? [] : [call.executionMs]));
  const executionMs = durations.length ? Math.max(...durations) : undefined;
  const inferenceMs = calls.reduce((total, call) => total + call.inferenceMs, 0);
  const toolCounts = [
    ...calls.reduce((counts, call) => {
      counts.set(call.name, (counts.get(call.name) ?? 0) + 1);
      return counts;
    }, new Map<string, number>()),
  ].map(([name, count]) => ({ name, count }));
  const lifecyclePriority: Record<ToolLifecycle, number> = {
    awaiting_approval: 0,
    awaiting_result: 0,
    running: 1,
    failed: 2,
    denied: 3,
    interrupted: 3,
    completed: 4,
  };
  const lifecycle = calls
    .map((call) => call.lifecycle)
    .reduce((current, next) => (lifecyclePriority[current] <= lifecyclePriority[next] ? current : next), 'completed');
  return {
    ...first,
    id: `tool-batch-${first.bracketId}-${calls.map((call) => call.rawEventId).join('-')}`,
    kind: 'tool_batch',
    calls,
    toolCounts,
    usage,
    inferenceMs,
    executionMs,
    lifecycle,
    displayEvent: {
      ...first.displayEvent,
      label: 'Tool batch',
      content: calls.map((call) => `${call.name}: ${call.inputPreview}`).join('\n'),
    },
    isError: calls.some((call) => call.isError),
  };
}

export function sessionEventProcessedTimestamp(event: QuickstartSessionEvent) {
  return sessionTimestampMs(event.processed_at);
}

export function sessionEventInferenceMs(event: QuickstartSessionEvent) {
  return optionalNumericValueFromKeys(event, ['inference_ms', 'model_duration_ms', 'model_request_duration_ms']);
}

export function sessionToolLifecycle(
  event: QuickstartSessionEvent,
  resultEvent?: QuickstartSessionEvent,
  confirmationEvent?: QuickstartSessionEvent,
): ToolLifecycle {
  const permission = normalizedToolPermission(event);
  const confirmationResult = normalizedToolConfirmationResult(confirmationEvent);
  const resultIsError = sessionToolResultIsError(resultEvent);

  // Session detail 只回放已经写入事件流的权限状态：策略拒绝或用户拒绝都表示工具不会继续执行。
  if (permission === 'deny' || confirmationResult === 'deny') {
    return 'denied';
  }
  if (resultEvent) {
    if (sessionToolResultWasInterrupted(resultEvent)) return 'interrupted';
    return resultIsError ? 'failed' : 'completed';
  }
  if (event.type === 'agent.custom_tool_use') return 'awaiting_result';
  if (permission === 'ask' && confirmationResult !== 'allow') {
    return 'awaiting_approval';
  }
  return 'running';
}

export function sessionToolResultIsError(event?: QuickstartSessionEvent) {
  return !sessionToolResultWasInterrupted(event) && (event?.is_error === true || Boolean(toRecord(event?.error)));
}

export function normalizedToolPermission(event: QuickstartSessionEvent): 'ask' | 'allow' | 'deny' {
  const data = toRecord(event.data);
  const metadata = toRecord(event.metadata);
  const permissionRecord = toolPermissionRecord(event, data, metadata);
  const requiresActionDetails = nestedEventRecord(event, data, metadata, 'requires_action_details');
  const stopReason = nestedEventRecord(event, data, metadata, 'stop_reason');
  const raw =
    (event.requires_action === true ? 'requires_action' : '') ||
    toolPermissionValue(event, data, metadata, permissionRecord) ||
    firstNormalizedString([
      requiresActionDetails?.type,
      requiresActionDetails?.status,
      stopReason?.type,
      stopReason?.status,
    ]) ||
    firstNormalizedString([
      event.status,
      event.lifecycle,
      data?.status,
      data?.lifecycle,
      metadata?.status,
      metadata?.lifecycle,
    ]);

  switch (raw) {
    case 'ask':
    case 'always_ask':
    case 'await_permission':
    case 'awaiting_permission':
    case 'awaiting_approval':
    case 'needs_permission':
    case 'needs_approval':
    case 'permission_required':
    case 'approval_required':
    case 'requires_action':
      return 'ask';
    case 'deny':
    case 'denied':
      return 'deny';
    case 'allow':
    case 'always_allow':
    case 'allowed':
      return 'allow';
    default:
      return event.requires_action === true ? 'ask' : 'allow';
  }
}

function toolPermissionRecord(
  event: QuickstartSessionEvent,
  data: Record<string, unknown> | null,
  metadata: Record<string, unknown> | null,
) {
  return firstRecord([
    event.evaluated_permission,
    event.permission,
    event.permission_policy,
    event.permission_decision,
    event.confirmation,
    data?.evaluated_permission,
    data?.permission,
    data?.permission_policy,
    metadata?.evaluated_permission,
    metadata?.permission,
    metadata?.permission_policy,
  ]);
}

function nestedEventRecord(
  event: QuickstartSessionEvent,
  data: Record<string, unknown> | null,
  metadata: Record<string, unknown> | null,
  field: string,
) {
  return firstRecord([event[field], data?.[field], metadata?.[field]]);
}

function firstRecord(values: unknown[]) {
  for (const value of values) {
    const record = toRecord(value);
    if (record) {
      return record;
    }
  }
  return null;
}

function toolPermissionValue(
  event: QuickstartSessionEvent,
  data: Record<string, unknown> | null,
  metadata: Record<string, unknown> | null,
  permissionRecord: Record<string, unknown> | null,
) {
  return firstNormalizedString([
    event.evaluated_permission,
    event.permission,
    event.permission_policy,
    event.permission_decision,
    event.confirmation,
    data?.evaluated_permission,
    data?.permission,
    data?.permission_policy,
    data?.permission_decision,
    metadata?.evaluated_permission,
    metadata?.permission,
    metadata?.permission_policy,
    metadata?.permission_decision,
    permissionRecord?.result,
    permissionRecord?.decision,
    permissionRecord?.type,
    permissionRecord?.policy,
    permissionRecord?.state,
    permissionRecord?.status,
  ]);
}

function firstNormalizedString(values: unknown[]) {
  for (const value of values) {
    const normalized = normalizedStringValue(value);
    if (normalized) {
      return normalized;
    }
  }
  return undefined;
}

export function normalizedToolConfirmationResult(event?: QuickstartSessionEvent): 'allow' | 'deny' | undefined {
  if (!event || event.processed_at === null) {
    return undefined;
  }
  const result = normalizedStringValue(event.result);
  if (result === 'deny' || result === 'denied') {
    return 'deny';
  }
  if (result === 'allow' || result === 'allowed') {
    return 'allow';
  }
  return undefined;
}

export function normalizedStringValue(value: unknown) {
  return typeof value === 'string' ? value.trim().toLowerCase() : '';
}

export function sessionEventBracketId(event: QuickstartSessionEvent) {
  const candidates = [
    event.bracket_id,
    event.model_request_id,
    event.span_id,
    event.parent_span_id,
    event.parent_event_id,
    toRecord(event.metadata)?.bracket_id,
    toRecord(event.metadata)?.model_request_id,
  ];
  const bracketId = candidates.find((value): value is string => typeof value === 'string' && value.trim().length > 0);
  return bracketId ? bracketId.trim() : '';
}

export function sessionContentBlockEntries(
  event: QuickstartSessionEvent,
  index: number,
  toolResults: Map<string, QuickstartSessionEvent[]>,
  toolConfirmations: Map<string, QuickstartSessionEvent[]>,
  view: SessionTraceView,
  traceStartMs: number,
  threadHintsByToolUseId: Map<string, { id: string; name: string }>,
  msg?: I18nMsg,
) {
  const content = sessionEventContentBlocks(event);
  if (!content.length) {
    return [];
  }

  const entries: SessionTraceEntry[] = [];
  const textBlocks = content.filter((block) => {
    const type = toRecord(block)?.type;
    return type === 'text';
  });
  const text = contentBlocksText(textBlocks);
  if (text) {
    const textEvent = { ...event, content: textBlocks };
    entries.push(
      sessionTraceEntryFromEvent(textEvent, index, sessionEventFamily(event), undefined, undefined, traceStartMs, msg),
    );
  }

  content.forEach((block, blockIndex) => {
    const record = toRecord(block);
    if (!record) {
      return;
    }
    if (record.type === 'thinking') {
      const thinkingEvent: QuickstartSessionEvent = {
        ...event,
        id: `${sessionEventKey(event)}-thinking-${blockIndex}`,
        type: 'agent.thinking',
        content: [record],
        parent_event_id: sessionEventKey(event),
      };
      entries.push(sessionTraceEntryFromEvent(thinkingEvent, index, 'agent', undefined, undefined, traceStartMs, msg));
      return;
    }
    if (record.type === 'tool_use') {
      const id = typeof record.id === 'string' ? record.id : `${sessionEventKey(event)}-tool-${blockIndex}`;
      const toolEvent: QuickstartSessionEvent = {
        id,
        type: 'agent.tool_use',
        // content block 派生事件需要继承外层 owner，否则子线程工具会回落到主 lane。
        session_id: event.session_id,
        session_thread_id: event.session_thread_id,
        thread_id: event.thread_id,
        processed_at: event.processed_at,
        name: typeof record.name === 'string' ? record.name : 'tool_use',
        input: record.input ?? {},
        parent_event_id: sessionEventKey(event),
      };
      if (view === 'transcript' && sessionIsAgentSubagentToolUse(toolEvent)) {
        return;
      }
      entries.push(
        sessionTraceEntryFromEvent(
          toolEvent,
          index,
          'tool_use',
          selectSessionToolCompanionEvent(toolResults.get(id), toolEvent, threadHintsByToolUseId),
          selectSessionToolCompanionEvent(toolConfirmations.get(id), toolEvent, threadHintsByToolUseId),
          traceStartMs,
          msg,
        ),
      );
      return;
    }
    if (record.type === 'tool_result' && view === 'debug') {
      const resultEvent: QuickstartSessionEvent = {
        id:
          typeof record.tool_use_id === 'string'
            ? `${record.tool_use_id}-result`
            : `${sessionEventKey(event)}-result-${blockIndex}`,
        type: 'agent.tool_result',
        session_id: event.session_id,
        session_thread_id: event.session_thread_id,
        thread_id: event.thread_id,
        processed_at: event.processed_at,
        tool_use_id: record.tool_use_id,
        content: record.content,
        is_error: record.is_error,
        parent_event_id: sessionEventKey(event),
      };
      entries.push(
        sessionTraceEntryFromEvent(resultEvent, index, 'tool_result', undefined, undefined, traceStartMs, msg),
      );
      return;
    }
    if (record.type === 'tool_result' && view === 'transcript') {
      const toolUseId = typeof record.tool_use_id === 'string' ? record.tool_use_id : '';
      const threadHint = toolUseId ? threadHintsByToolUseId.get(toolUseId) : undefined;
      if (!threadHint) {
        return;
      }
      const resultEvent: QuickstartSessionEvent = {
        id: `${toolUseId}-thread-result`,
        type: 'agent.thread_message_received',
        processed_at: event.processed_at,
        tool_use_id: toolUseId,
        from_session_thread_id: threadHint.id,
        from_agent_name: threadHint.name,
        content: sessionVisibleToolResultContent(record),
        parent_event_id: sessionEventKey(event),
      };
      entries.push(sessionTraceEntryFromEvent(resultEvent, index, 'subagent', undefined, undefined, traceStartMs, msg));
    }
  });

  return entries;
}

export function buildSessionThreadHints(events: QuickstartSessionEvent[]) {
  const byThreadId = new Map<string, SessionThreadHint>();
  events.forEach((event) => {
    const threadId = sessionSubagentThreadId(event);
    if (!threadId) {
      return;
    }
    const name = sessionSubagentName(event);
    if (!name) {
      return;
    }
    const existing = byThreadId.get(threadId);
    if (!existing || (!existing.name && name)) {
      byThreadId.set(threadId, { id: threadId, name });
    }
  });

  const byToolUseId = new Map<string, SessionThreadHint>();
  events.forEach((event) => {
    const toolUseId = sessionThreadHintToolUseId(event);
    if (!toolUseId) {
      return;
    }
    const threadId = sessionSubagentThreadId(event);
    if (!threadId) {
      return;
    }
    const name = sessionSubagentName(event) || byThreadId.get(threadId)?.name || '';
    const existing = byToolUseId.get(toolUseId);
    if (!existing || (!existing.name && name)) {
      byToolUseId.set(toolUseId, { id: threadId, name });
    }
  });
  return { byThreadId, byToolUseId };
}

export function sessionThreadHintToolUseId(event: QuickstartSessionEvent) {
  if (sessionIsToolUseEvent(event)) {
    return sessionToolUseId(event);
  }
  return sessionToolConfirmationToolUseId(event) || sessionToolResultToolUseId(event);
}

export function sessionEventWithThreadHint(
  event: QuickstartSessionEvent,
  threadHintsByThreadId: Map<string, SessionThreadHint>,
) {
  if (sessionSubagentName(event)) {
    return event;
  }
  const threadId = sessionSubagentThreadId(event);
  if (!threadId) {
    return event;
  }
  const hint = threadHintsByThreadId.get(threadId);
  if (!hint?.name) {
    return event;
  }
  const type = sessionEventType(event);
  if (type === 'agent.thread_message_received') {
    return { ...event, from_agent_name: hint.name };
  }
  if (type === 'agent.thread_message_sent') {
    return { ...event, to_agent_name: hint.name };
  }
  if (type === 'session.thread_created' || type.startsWith('session.thread_status_')) {
    return { ...event, agent_name: hint.name };
  }
  return event;
}

export function sessionVisibleToolResultContent(block: Record<string, unknown>) {
  const content = block.content;
  if (!Array.isArray(content)) {
    return content;
  }
  const filtered = content.filter((item) => {
    const record = toRecord(item);
    const text = typeof record?.text === 'string' ? record.text.trim() : '';
    return !text.startsWith('agentId:') && !text.includes('<usage>');
  });
  return filtered.length ? filtered : content;
}

export function sessionTraceEntryFromEvent(
  event: QuickstartSessionEvent,
  index: number,
  family = sessionEventFamily(event),
  resultEvent?: QuickstartSessionEvent,
  confirmationEvent?: QuickstartSessionEvent,
  traceStartMs = 0,
  msg?: I18nMsg,
): SessionTraceEntry {
  const type = sessionEventType(event);
  const createdAtMs = sessionEventTimestamp(event);
  const displayText = sessionEventIsThinking(event)
    ? ''
    : sessionEventTranscriptText(event) ||
      sessionEventStructuredContentText(event) ||
      sessionToolResultText(event) ||
      sessionResultText(event);
  const displayKind = sessionTraceDisplayKind(event, family, displayText);
  const label = sessionEventLabel(event, family, msg);
  const preview = sessionEventPreview(event, displayText, family, msg);
  const id = `${sessionEventKey(event)}-${index}-${family}`;
  const rawEventId = sessionEventDisplayId(event, id);
  const isError = family === 'error' || event.is_error === true || Boolean(toRecord(event.error));
  const searchText = [
    id,
    type,
    label,
    preview,
    displayText,
    typeof event.id === 'string' ? event.id : '',
    resultEvent ? sessionEventDebugJson(resultEvent) : '',
    confirmationEvent ? sessionEventDebugJson(confirmationEvent) : '',
    sessionEventDebugJson(event),
  ]
    .join('\n')
    .toLowerCase();

  return {
    id,
    type,
    family,
    label,
    preview,
    displayText,
    displayKind,
    event,
    resultEvent,
    confirmationEvent,
    createdAtMs,
    relativeTime: sessionEventElapsedTime(event, traceStartMs),
    rawEventId,
    searchText,
    isError,
  };
}

export function sessionTraceDisplayKind(
  event: QuickstartSessionEvent,
  family: SessionTraceFamily,
  displayText: string,
): SessionTraceDisplayKind {
  if (sessionEventIsThinking(event)) {
    return 'thinking';
  }
  if (family === 'tool_use') {
    return 'command';
  }
  if (family === 'model') {
    return 'metric';
  }
  if (sessionTraceTextIsJson(displayText)) {
    return 'json';
  }
  if (family === 'tool_result' || family === 'env') {
    return 'log';
  }
  if (family === 'status' || family === 'system' || family === 'span' || family === 'thread') {
    return 'status';
  }
  return 'prose';
}

export function sessionTraceTextIsJson(value: string) {
  const trimmed = value.trim();
  if (!looksLikeJson(trimmed) || trimmed.length > 100000) {
    return false;
  }
  try {
    JSON.parse(trimmed);
    return true;
  } catch {
    return false;
  }
}

export function sessionTraceDetailTitle(entry: SessionTraceEntry) {
  if (sessionEventIsThinking(entry.event)) {
    return 'Thinking';
  }
  if (entry.family === 'user' || entry.family === 'agent') {
    return 'Message';
  }
  if (entry.family === 'subagent') {
    return entry.label;
  }
  if (entry.family === 'env') {
    return 'Env';
  }
  if (entry.family === 'system') {
    return entry.type === 'system.message' ? 'System message' : 'System';
  }
  if (entry.family === 'status') {
    return sessionStatusDescription(entry.type, entry.event) ?? entry.label;
  }
  if (entry.family === 'model' || entry.family === 'outcome' || entry.family === 'result') {
    return entry.label;
  }
  return entry.label;
}

function sessionIdleEventIsHidden(event: QuickstartSessionEvent) {
  return (
    sessionEventType(event) === 'session.status_idle' &&
    !sessionIsResultEvent(event) &&
    !sessionIdlePresentationState(event)
  );
}

export function sessionEventAppearsInTranscript(event: QuickstartSessionEvent, options: SessionTraceBuildOptions = {}) {
  if (sessionIsClaudeUserEchoEvent(event)) {
    return false;
  }
  if (options.platformTranscriptFiltering) {
    if (sessionIsToolResultEvent(event) || sessionEventType(event) === 'user.tool_confirmation') {
      return false;
    }
    if (sessionIsAgentSubagentToolUse(event)) {
      return false;
    }
    if (sessionEventType(event) === 'system.message' || (sessionIsModelEvent(event) && event.is_error !== true)) {
      return false;
    }
    const filteredFamily = sessionEventFamily(event);
    if (filteredFamily === 'system' || filteredFamily === 'env' || filteredFamily === 'span') {
      return false;
    }
    if (sessionIsThreadStatusEvent(event)) {
      return false;
    }
    if (sessionEventType(event) === 'session.status_running') {
      return false;
    }
    if (sessionIdleEventIsHidden(event) || sessionIdlePresentationState(event) === 'awaiting_action') {
      return false;
    }
  }
  const family = sessionEventFamily(event);
  if (
    family === 'user' ||
    family === 'agent' ||
    family === 'subagent' ||
    family === 'tool_use' ||
    family === 'model' ||
    family === 'outcome' ||
    family === 'result' ||
    family === 'thread' ||
    family === 'status' ||
    family === 'error' ||
    family === 'system' ||
    family === 'env'
  ) {
    return true;
  }
  return sessionEventType(event) === 'user.interrupt';
}

export function sessionIsClaudeUserEchoEvent(event: QuickstartSessionEvent) {
  const type = sessionEventType(event);
  if (type !== 'user' && type !== 'user.message') {
    return false;
  }
  if (sessionIsToolResultEvent(event)) {
    return false;
  }
  const message = toRecord(event.message);
  return message?.role === 'user';
}

export function sessionEventFamily(event: QuickstartSessionEvent): SessionTraceFamily {
  const type = sessionEventType(event);
  if (type === 'env_manager_log' || type.startsWith('environment.')) {
    return 'env';
  }
  if (sessionIsOutcomeEvent(event)) {
    return 'outcome';
  }
  if (sessionIsModelEvent(event)) {
    return 'model';
  }
  if (sessionIsResultEvent(event)) {
    return 'result';
  }
  if (type.startsWith('span.')) {
    return 'span';
  }
  if (type === 'user.interrupt' || type === 'user.tool_confirmation') {
    return 'status';
  }
  if ((type === 'user' || type.startsWith('user.')) && !sessionIsToolResultEvent(event)) {
    return 'user';
  }
  if (type === 'agent.message' || type === 'assistant.message' || type === 'agent' || type === 'agent.thinking') {
    return 'agent';
  }
  if (
    type === 'session.error' ||
    type.endsWith('.error') ||
    event.is_error === true ||
    Boolean(toRecord(event.error))
  ) {
    return 'error';
  }
  if (sessionIsThreadLifecycleEvent(event)) {
    return 'thread';
  }
  if (type.startsWith('session.status_') || type === 'session.deleted' || type === 'session.updated') {
    return 'status';
  }
  if (sessionIsSubagentEvent(event)) {
    return 'subagent';
  }
  if (sessionIsToolUseEvent(event)) {
    return 'tool_use';
  }
  if (sessionIsToolResultEvent(event)) {
    return 'tool_result';
  }
  return 'system';
}

export function sessionIsModelEvent(event: QuickstartSessionEvent) {
  const type = sessionEventType(event);
  return type === 'span.model_request_start' || type === 'span.model_request_end';
}

export function sessionIsOutcomeEvent(event: QuickstartSessionEvent) {
  const type = sessionEventType(event);
  return (
    type === 'span.outcome_evaluation_start' ||
    type === 'span.outcome_evaluation_ongoing' ||
    type === 'span.outcome_evaluation_end' ||
    type === 'user.define_outcome'
  );
}

export function sessionIsThreadLifecycleEvent(event: QuickstartSessionEvent) {
  const type = sessionEventType(event);
  return (
    type === 'session.thread_created' ||
    type === 'session_thread.created' ||
    type === 'agent.thread_context_compacted' ||
    sessionIsThreadStatusEvent(event)
  );
}

export function sessionIsThreadStatusEvent(event: QuickstartSessionEvent) {
  const type = sessionEventType(event);
  return (
    type.startsWith('session.thread_status_') ||
    type === 'session.thread_idle' ||
    type === 'session.thread_idled' ||
    type === 'session.thread_terminated'
  );
}

export function sessionIsResultEvent(event: QuickstartSessionEvent) {
  const type = sessionEventType(event);
  if (type === 'result') {
    return true;
  }
  if (type !== 'session.status_idle') {
    return false;
  }
  return typeof event.result === 'string' || Boolean(toRecord(event.result)) || typeof event.message_link === 'string';
}

export function sessionIsToolUseEvent(event: QuickstartSessionEvent) {
  const type = sessionEventType(event);
  return (
    type === 'agent.tool_use' ||
    type === 'agent.mcp_tool_use' ||
    type === 'agent.custom_tool_use' ||
    type === 'tool_use' ||
    type.endsWith('.tool_use') ||
    type.endsWith('_tool_use') ||
    (typeof event.name === 'string' && 'input' in event)
  );
}

export function sessionIsAgentSubagentToolUse(event: QuickstartSessionEvent) {
  if (!sessionIsToolUseEvent(event)) {
    return false;
  }
  const name = sessionToolDisplayName(event).toLowerCase();
  if (name === 'agent') {
    return true;
  }
  if (name !== 'task') {
    return false;
  }
  const input = objectRecord(sessionToolUseInput(event));
  return typeof input.prompt === 'string' && input.prompt.trim().length > 0;
}

export function sessionIsToolResultEvent(event: QuickstartSessionEvent) {
  const type = sessionEventType(event);
  return (
    sessionIsLegacyToolResultThreadMessage(event) ||
    type === 'agent.tool_result' ||
    type === 'agent.mcp_tool_result' ||
    type === 'agent.custom_tool_result' ||
    type === 'user.tool_result' ||
    type === 'user.custom_tool_result' ||
    type === 'tool_result' ||
    type.endsWith('.tool_result') ||
    type.endsWith('_tool_result') ||
    sessionEventContentBlocks(event).some((block) => toRecord(block)?.type === 'tool_result')
  );
}

export function sessionIsSubagentEvent(event: QuickstartSessionEvent) {
  if (sessionIsLegacyToolResultThreadMessage(event)) {
    return false;
  }
  const type = sessionEventType(event);
  return (
    type === 'agent.subagent_spawned' ||
    type === 'subagent.spawned' ||
    type === 'agent.thread_message_received' ||
    type === 'agent.thread_message_sent'
  );
}

export function sessionIsLegacyToolResultThreadMessage(event: QuickstartSessionEvent) {
  const type = sessionEventType(event);
  if (type !== 'agent.thread_message_received' && type !== 'agent.thread_message_sent') {
    return false;
  }
  if (sessionThreadMessageHasCanonicalPeerRef(event)) {
    return false;
  }
  return Boolean(sessionRawToolResult(event));
}

export function sessionThreadMessageHasCanonicalPeerRef(event: QuickstartSessionEvent) {
  const type = sessionEventType(event);
  const data = toRecord(event.data);
  const metadata = toRecord(event.metadata);
  const toolUseResult = toRecord(event.tool_use_result);
  const candidates =
    type === 'agent.thread_message_received'
      ? [event.from_agent_name, data?.from_agent_name, metadata?.from_agent_name]
      : [event.to_agent_name, data?.to_agent_name, metadata?.to_agent_name];
  return candidates.some((value) => typeof value === 'string' && value.trim().length > 0) || Boolean(toolUseResult);
}

export function sessionRawToolResult(event: QuickstartSessionEvent) {
  const data = toRecord(event.data);
  const metadata = toRecord(event.metadata);
  return toRecord(event.raw_tool_result) ?? toRecord(data?.raw_tool_result) ?? toRecord(metadata?.raw_tool_result);
}

export function sessionToolUseId(event: QuickstartSessionEvent) {
  const id = stringValueFromKeys(event, ['tool_use_id', 'mcp_tool_use_id', 'custom_tool_use_id', 'id']);
  if (id) {
    return id;
  }
  const message = toRecord(event.message);
  return message ? stringValueFromKeys(message, ['tool_use_id', 'mcp_tool_use_id', 'custom_tool_use_id', 'id']) : '';
}

export function sessionToolConfirmationToolUseId(event: QuickstartSessionEvent) {
  return stringValueFromKeys(event, ['tool_use_id', 'mcp_tool_use_id', 'custom_tool_use_id']);
}

export function sessionToolResultToolUseId(event: QuickstartSessionEvent) {
  const direct = stringValueFromKeys(event, ['tool_use_id', 'mcp_tool_use_id', 'custom_tool_use_id']);
  if (direct) {
    return direct;
  }
  const rawToolResult = sessionRawToolResult(event);
  const raw = rawToolResult
    ? stringValueFromKeys(rawToolResult, ['tool_use_id', 'mcp_tool_use_id', 'custom_tool_use_id'])
    : '';
  if (raw) {
    return raw;
  }
  const content = event.content;
  if (Array.isArray(content)) {
    for (const block of content) {
      const blockRecord = toRecord(block);
      const blockId = blockRecord
        ? stringValueFromKeys(blockRecord, ['tool_use_id', 'mcp_tool_use_id', 'custom_tool_use_id'])
        : '';
      if (blockId) {
        return blockId;
      }
    }
  }
  return '';
}

export function sessionSubagentThreadId(event: QuickstartSessionEvent) {
  const data = toRecord(event.data);
  const metadata = toRecord(event.metadata);
  const sessionThread = toRecord(event.session_thread);
  const subagent = toRecord(event.subagent);
  const type = sessionEventType(event);
  const peerCandidates =
    type === 'agent.thread_message_sent'
      ? [event.to_session_thread_id, data?.to_session_thread_id, metadata?.to_session_thread_id]
      : type === 'agent.thread_message_received'
        ? [event.from_session_thread_id, data?.from_session_thread_id, metadata?.from_session_thread_id]
        : [];
  const candidates = [
    ...peerCandidates,
    event.session_thread_id,
    event.from_session_thread_id,
    event.to_session_thread_id,
    event.thread_id,
    sessionThread?.id,
    data?.session_thread_id,
    data?.from_session_thread_id,
    data?.to_session_thread_id,
    data?.thread_id,
    metadata?.session_thread_id,
    metadata?.from_session_thread_id,
    metadata?.to_session_thread_id,
    metadata?.thread_id,
    event.subagent_id,
    event.subagent,
    subagent?.id,
    data?.subagent_id,
    metadata?.subagent_id,
  ];
  const threadId = candidates.find((value): value is string => typeof value === 'string' && value.trim().length > 0);
  return threadId ? threadId.trim() : '';
}

export function sessionSubagentName(event: QuickstartSessionEvent) {
  const data = toRecord(event.data);
  const metadata = toRecord(event.metadata);
  const sessionThread = toRecord(event.session_thread);
  const subagent = toRecord(event.subagent);
  const agent = toRecord(event.agent);
  const type = sessionEventType(event);
  const peerCandidates =
    type === 'agent.thread_message_sent'
      ? [event.to_agent_name, data?.to_agent_name, metadata?.to_agent_name]
      : type === 'agent.thread_message_received'
        ? [event.from_agent_name, data?.from_agent_name, metadata?.from_agent_name]
        : [];
  const candidates = [
    ...peerCandidates,
    event.agent_name,
    event.from_agent_name,
    event.to_agent_name,
    event.thread_name,
    event.subagent_name,
    data?.agent_name,
    data?.from_agent_name,
    data?.to_agent_name,
    data?.thread_name,
    data?.subagent_name,
    metadata?.agent_name,
    metadata?.from_agent_name,
    metadata?.to_agent_name,
    metadata?.thread_name,
    metadata?.subagent_name,
    subagent?.name,
    agent?.name,
    sessionThread?.name,
    sessionThread?.role,
  ];
  const name = candidates.find((value): value is string => typeof value === 'string' && value.trim().length > 0);
  return name ? name.trim() : '';
}

export function sessionSubagentPreview(event: QuickstartSessionEvent) {
  const type = sessionEventType(event);
  const threadId = sessionSubagentThreadId(event);
  const name = sessionSubagentName(event) || (threadId ? compactEntityId(threadId) : '');
  const text = sessionEventTranscriptText(event);
  if (type === 'agent.thread_context_compacted') {
    return text || 'Thread context compacted';
  }
  if (type === 'agent.thread_message_received') {
    const prefix = name ? `← ${name}` : '← subagent';
    return text ? `${prefix}: ${text}` : threadId ? `${prefix} (${compactEntityId(threadId)})` : prefix;
  }
  if (type === 'agent.thread_message_sent') {
    const prefix = name ? `→ ${name}` : '→ subagent';
    return text ? `${prefix}: ${text}` : threadId ? `${prefix} (${compactEntityId(threadId)})` : prefix;
  }
  if (name && threadId) {
    return `→ ${name} (${compactEntityId(threadId)})`;
  }
  if (name) {
    return `→ ${name}`;
  }
  return threadId ? `→ ${compactEntityId(threadId)}` : '';
}

export function sessionToolUseInput(event: QuickstartSessionEvent) {
  if ('input' in event) {
    return event.input;
  }
  const message = toRecord(event.message);
  if (message && 'input' in message) {
    return message.input;
  }
  return {};
}

export function sessionToolDisplayName(event: QuickstartSessionEvent) {
  const message = toRecord(event.message);
  const tool = toRecord(event.tool);
  const input = toRecord(event.input);
  const rawName =
    typeof event.name === 'string' && event.name.trim()
      ? event.name.trim()
      : typeof event.tool_name === 'string' && event.tool_name.trim()
        ? event.tool_name.trim()
        : typeof event.mcp_tool_name === 'string' && event.mcp_tool_name.trim()
          ? event.mcp_tool_name.trim()
          : typeof event.custom_tool_name === 'string' && event.custom_tool_name.trim()
            ? event.custom_tool_name.trim()
            : typeof tool?.name === 'string' && tool.name.trim()
              ? tool.name.trim()
              : typeof input?.tool_name === 'string' && input.tool_name.trim()
                ? input.tool_name.trim()
                : typeof message?.name === 'string' && message.name.trim()
                  ? message.name.trim()
                  : '';
  if (!rawName) {
    return 'Tool';
  }
  return rawName
    .replace(/^(agent_|mcp_|computer_)/, '')
    .split('_')
    .map((part) => part.charAt(0).toUpperCase() + part.slice(1))
    .join(' ');
}

export function sessionToolDisplayText(event: QuickstartSessionEvent) {
  const input = objectRecord(sessionToolUseInput(event));
  const description = input.description;
  if (typeof description === 'string' && description.trim()) {
    return truncateSessionToolPreview(description.trim());
  }
  const command = input.command;
  if (typeof command === 'string' && command.trim()) {
    return truncateSessionToolPreview(command.trim().replace(/\s+/g, ' '));
  }
  const filePath = input.file_path;
  if (typeof filePath === 'string' && filePath.trim()) {
    return filePath;
  }
  const path = input.path;
  if (typeof path === 'string' && path.trim()) {
    return path;
  }
  const query = input.query;
  if (typeof query === 'string' && query.trim()) {
    return truncateSessionToolPreview(query.trim());
  }
  const url = input.url;
  if (typeof url === 'string' && url.trim()) {
    return truncateSessionToolPreview(url.trim().replace(/^https?:\/\//, ''));
  }
  const pattern = input.pattern;
  if (typeof pattern === 'string' && pattern.trim()) {
    return truncateSessionToolPreview(pattern.trim());
  }
  const prompt = input.prompt;
  if (typeof prompt === 'string' && prompt.trim()) {
    return truncateSessionToolPreview(prompt.trim().replace(/\s+/g, ' '));
  }
  const text = input.text;
  if (typeof text === 'string' && text.trim()) {
    return truncateSessionToolPreview(text.trim().replace(/\s+/g, ' '));
  }
  for (const value of Object.values(input)) {
    if (typeof value === 'string' && value.trim() && value.length <= 200) {
      return truncateSessionToolPreview(value.trim());
    }
  }
  return '';
}

export function truncateSessionToolPreview(value: string, maxLength = 60) {
  return value.length > maxLength ? `${value.slice(0, maxLength)}…` : value;
}

export function sessionToolUseCodeLanguage(event: QuickstartSessionEvent): HighlightLanguage {
  const name = sessionToolDisplayName(event).toLowerCase();
  if (name === 'bash' || name === 'shell' || name.includes('terminal')) {
    return 'bash';
  }
  return 'plaintext';
}

export function sessionToolResultText(event: QuickstartSessionEvent) {
  const content = event.content;
  if (typeof content === 'string') {
    return content;
  }
  if (Array.isArray(content)) {
    const texts = content
      .map((block) => {
        const record = toRecord(block);
        if (!record) {
          return '';
        }
        if (typeof record.text === 'string') {
          return record.text;
        }
        if (typeof record.content === 'string') {
          return record.content;
        }
        if (Array.isArray(record.content)) {
          return contentBlocksText(record.content);
        }
        return '';
      })
      .filter(Boolean);
    if (texts.length) {
      return texts.join('\n');
    }
  }
  if (typeof event.result === 'string') {
    return event.result;
  }
  const rawToolResult = sessionRawToolResult(event);
  if (typeof rawToolResult?.content === 'string') {
    return rawToolResult.content;
  }
  if (Array.isArray(rawToolResult?.content)) {
    return contentBlocksText(rawToolResult.content);
  }
  return '';
}

export function sessionResultText(event: QuickstartSessionEvent) {
  if (typeof event.result === 'string' && event.result.trim()) {
    return event.result.trim();
  }
  if (event.result !== undefined) {
    return JSON.stringify(event.result);
  }
  if (typeof event.message_link === 'string' && event.message_link.trim()) {
    return JSON.stringify({ message_link: event.message_link.trim() });
  }
  return '';
}

export function sessionEventContentBlocks(event: QuickstartSessionEvent) {
  if (Array.isArray(event.content)) {
    return event.content;
  }
  const message = toRecord(event.message);
  if (Array.isArray(message?.content)) {
    return message.content;
  }
  return [];
}

export function sessionEventStructuredContentText(event: QuickstartSessionEvent) {
  const content = sessionEventContentBlocks(event);
  if (!content.length) {
    return '';
  }
  const structuredBlocks = content
    .map(toRecord)
    .filter(
      (block): block is Record<string, unknown> =>
        block !== null && block.type !== 'text' && block.type !== 'tool_use' && block.type !== 'tool_result',
    );
  if (!structuredBlocks.length) {
    return '';
  }
  const value = structuredBlocks.length === 1 ? structuredBlocks[0] : structuredBlocks;
  return JSON.stringify(value, null, 2);
}

export function sessionEventHasThinkingContent(event: QuickstartSessionEvent) {
  return sessionEventContentBlocks(event).some((block) => toRecord(block)?.type === 'thinking');
}

export function sessionEventIsThinking(event: QuickstartSessionEvent) {
  return (
    sessionEventType(event) === 'agent.thinking' ||
    sessionEventHasThinkingContent(event) ||
    typeof event.thinking === 'string'
  );
}

export function sessionThinkingText(event: QuickstartSessionEvent) {
  if (typeof event.thinking === 'string' && event.thinking.trim()) {
    return event.thinking.trim();
  }
  const texts = sessionEventContentBlocks(event)
    .map(toRecord)
    .filter((block): block is Record<string, unknown> => block !== null && block.type === 'thinking')
    .map((block) => {
      if (typeof block.thinking === 'string') {
        return block.thinking.trim();
      }
      if (typeof block.text === 'string') {
        return block.text.trim();
      }
      if (typeof block.content === 'string') {
        return block.content.trim();
      }
      if (Array.isArray(block.content)) {
        return contentBlocksText(block.content).trim();
      }
      return '';
    })
    .filter(Boolean);
  return texts.join('\n\n');
}

export function sessionThinkingLabel(msg?: I18nMsg) {
  return msg ? msg('managedAgents.sessions.trace.thinking', 'Thinking') : 'Thinking';
}

export function sessionThinkingPreview(msg?: I18nMsg) {
  return msg ? msg('managedAgents.sessions.trace.thinkingInProgress', 'Thinking…') : 'Thinking…';
}

export function sessionEventLabel(event: QuickstartSessionEvent, family: SessionTraceFamily, msg?: I18nMsg) {
  if (family === 'tool_use' || family === 'tool_result') {
    return family === 'tool_use'
      ? sessionToolDisplayName(event)
      : msg
        ? msg('managedAgents.sessions.trace.result', 'Result')
        : 'Result';
  }
  if (family === 'model') {
    return msg ? msg('managedAgents.sessions.trace.model', 'Model') : 'Model';
  }
  if (family === 'outcome') {
    return msg ? msg('managedAgents.sessions.trace.outcome', 'Outcome') : 'Outcome';
  }
  if (family === 'thread') {
    return msg ? msg('managedAgents.sessions.trace.thread', 'Thread') : 'Thread';
  }
  if (family === 'result') {
    return msg ? msg('managedAgents.sessions.trace.result', 'Result') : 'Result';
  }
  if (family === 'user') {
    return msg ? msg('managedAgents.sessions.trace.user', 'User') : 'User';
  }
  if (family === 'agent') {
    return sessionEventIsThinking(event)
      ? sessionThinkingLabel(msg)
      : msg
        ? msg('managedAgents.sessions.trace.agent', 'Agent')
        : 'Agent';
  }
  if (family === 'subagent') {
    return msg ? msg('managedAgents.sessions.trace.subagent', 'Subagent') : 'Subagent';
  }
  if (family === 'env') {
    return msg ? msg('managedAgents.sessions.trace.environmentShort', 'Env') : 'Env';
  }
  if (family === 'system') {
    return msg ? msg('managedAgents.sessions.trace.system', 'System') : 'System';
  }
  if (family === 'status') {
    return sessionStatusLabel(sessionEventType(event), msg);
  }
  if (family === 'error') {
    return msg ? msg('managedAgents.sessions.trace.error', 'Error') : 'Error';
  }
  if (family === 'span') {
    return msg ? msg('managedAgents.sessions.trace.span', 'Span') : 'Span';
  }
  return sessionEventType(event);
}

export function sessionEventPreview(
  event: QuickstartSessionEvent,
  displayText: string,
  family: SessionTraceFamily,
  msg?: I18nMsg,
) {
  if (family === 'agent' && sessionEventIsThinking(event)) {
    return sessionThinkingPreview(msg);
  }
  if (family === 'system' && sessionEventType(event) === 'system.message') {
    return 'System message';
  }
  if (family === 'status') {
    return sessionStatusDescription(sessionEventType(event), event) ?? '';
  }
  if (family === 'subagent') {
    return sessionSubagentPreview(event);
  }
  if (family === 'model') {
    return sessionSpanDescription(event, msg);
  }
  if (family === 'outcome') {
    return sessionOutcomeDescription(event, msg);
  }
  if (family === 'thread') {
    return sessionStatusDescription(sessionEventType(event), event) ?? '';
  }
  if (family === 'result') {
    return displayText || sessionResultText(event) || sessionEventSummary(event);
  }
  if (displayText) {
    return displayText.replace(/\s+/g, ' ').trim();
  }
  if (family === 'tool_use') {
    const primaryText = sessionToolDisplayText(event);
    if (primaryText) {
      return primaryText;
    }
    const input = sessionToolUseInput(event);
    const json = JSON.stringify(input);
    return json === '{}' ? '' : json;
  }
  if (family === 'error') {
    return sessionEventErrorMessage(event);
  }
  if (family === 'span') {
    return sessionSpanDescription(event, msg);
  }
  return sessionEventSummary(event);
}

const sessionStatusLabels: Record<string, [string, string]> = {
  'session.status_idle': ['managedAgents.sessions.trace.idle', 'Idle'],
  'session.status_running': ['managedAgents.sessions.trace.running', 'Running'],
  'session.status_rescheduled': ['managedAgents.sessions.state.queued', 'Queued'],
  'session.status_terminated': ['managedAgents.sessions.trace.terminated', 'Terminated'],
  'session.thread_status_running': ['managedAgents.sessions.trace.threadRunning', 'Thread running'],
  'session.thread_status_idle': ['managedAgents.sessions.trace.threadIdle', 'Thread idle'],
  'session.thread_idled': ['managedAgents.sessions.trace.threadIdle', 'Thread idle'],
  'session.thread_status_rescheduled': ['managedAgents.sessions.trace.threadQueued', 'Thread queued'],
  'session.thread_status_terminated': ['managedAgents.sessions.trace.threadTerminated', 'Thread terminated'],
  'session.thread_terminated': ['managedAgents.sessions.trace.threadTerminated', 'Thread terminated'],
  'session.deleted': ['managedAgents.sessions.trace.deleted', 'Deleted'],
  'session.updated': ['common.updated', 'Updated'],
  'user.interrupt': ['managedAgents.sessions.state.interrupted', 'Interrupted'],
  'user.tool_confirmation': ['managedAgents.sessions.trace.toolConfirmation', 'Tool confirmation'],
};

export function sessionStatusLabel(type: string, msg?: I18nMsg) {
  const label = sessionStatusLabels[type];
  return label ? (msg ? msg(label[0], label[1]) : label[1]) : type;
}

export function sessionStatusDescription(type: string, event?: QuickstartSessionEvent) {
  const thread = sessionThreadStatusReference(event);
  switch (type) {
    case 'user.interrupt':
      return 'Run interrupted by the user.';
    case 'user.tool_confirmation':
      return 'Tool confirmation submitted.';
    case 'session.status_rescheduled':
      return 'Session queued - waiting to start.';
    case 'session.status_running':
      return 'Session is processing.';
    case 'session.status_terminated':
      return 'Session terminated.';
    case 'session.status_idle':
      return 'Session idle';
    case 'session.thread_created':
    case 'session_thread.created':
      return thread ? `Thread spawned ${thread}` : 'Thread spawned.';
    case 'session.thread_status_running':
      return thread ? `Thread running ${thread}` : 'Thread is processing.';
    case 'session.thread_status_idle':
    case 'session.thread_idled':
      return thread ? `Thread idle ${thread}` : 'Thread idle';
    case 'session.thread_status_rescheduled':
      return thread ? `Thread queued ${thread}` : 'Thread queued.';
    case 'session.thread_status_terminated':
    case 'session.thread_terminated':
      return thread ? `Thread terminated ${thread}` : 'Thread terminated.';
    case 'agent.thread_context_compacted':
      return thread ? `Thread context compacted ${thread}` : 'Thread context compacted.';
    case 'session.deleted':
      return 'Session deleted.';
    case 'session.updated':
      return 'Session updated.';
    default:
      return null;
  }
}

export function sessionThreadStatusReference(event?: QuickstartSessionEvent) {
  if (!event) {
    return '';
  }
  const name = sessionSubagentName(event);
  const threadId = sessionSubagentThreadId(event);
  if (name && threadId) {
    return `${name} (${compactEntityId(threadId)})`;
  }
  if (name) {
    return name;
  }
  return threadId ? compactEntityId(threadId) : '';
}

export function sessionOutcomeDescription(event: QuickstartSessionEvent, msg?: I18nMsg) {
  const type = sessionEventType(event);
  const iteration = typeof event.iteration === 'number' ? event.iteration : 0;
  switch (type) {
    case 'span.outcome_evaluation_start':
      return msg
        ? msg('managedAgents.sessions.trace.outcomeEvaluationStarted', 'Grading started (iteration {iteration})', {
            iteration,
          })
        : `Grading started (iteration ${iteration})`;
    case 'span.outcome_evaluation_ongoing':
      return msg
        ? msg('managedAgents.sessions.trace.outcomeEvaluationOngoing', 'Grading in progress (iteration {iteration})', {
            iteration,
          })
        : `Grading in progress (iteration ${iteration})`;
    case 'span.outcome_evaluation_end': {
      const result = typeof event.result === 'string' && event.result ? ` ${event.result}` : '';
      return msg
        ? msg(
            'managedAgents.sessions.trace.outcomeEvaluationCompleted',
            'Grading result (iteration {iteration}){result}',
            { iteration, result },
          )
        : `Grading result (iteration ${iteration})${result}`;
    }
    case 'user.define_outcome':
      return typeof event.description === 'string' && event.description
        ? event.description
        : msg
          ? msg('managedAgents.sessions.trace.outcomeDefined', 'Outcome defined')
          : 'Outcome defined';
    default:
      return type;
  }
}

export function sessionSpanDescription(event: QuickstartSessionEvent, msg?: I18nMsg) {
  const type = sessionEventType(event);
  const usage = extractSessionEventUsage(event);
  const usageText =
    usage.input || usage.output
      ? msg
        ? msg('managedAgents.sessions.trace.modelUsage', '{input} input → {output} output', {
            input: String(usage.input),
            output: String(usage.output),
          })
        : `${usage.input} input → ${usage.output} output`
      : '';
  switch (type) {
    case 'span.model_request_start':
      return msg ? msg('managedAgents.sessions.trace.modelRequestStart', 'Model request start') : 'Model request start';
    case 'span.model_request_end':
      return (
        usageText ||
        (msg
          ? msg('managedAgents.sessions.trace.modelRequestComplete', 'Model request complete')
          : 'Model request complete')
      );
    case 'span.outcome_evaluation_start':
      return 'Outcome evaluation started';
    case 'span.outcome_evaluation_ongoing':
      return 'Outcome evaluation ongoing';
    case 'span.outcome_evaluation_end':
      return 'Outcome evaluation completed';
    default:
      return type;
  }
}

export function sessionEventErrorMessage(event: QuickstartSessionEvent) {
  const error = toRecord(event.error);
  if (typeof error?.message === 'string') {
    return error.message;
  }
  if (typeof event.error === 'string') {
    return event.error;
  }
  if (typeof event.message === 'string') {
    return event.message;
  }
  return sessionEventDebugJson(event);
}

export function prettyCode(value: string) {
  if (value.length > 100000) {
    return value;
  }
  const trimmed = value.trim();
  if (!trimmed.startsWith('{') && !trimmed.startsWith('[')) {
    return value;
  }
  try {
    return JSON.stringify(JSON.parse(trimmed), null, 2);
  } catch {
    return value;
  }
}

export function parseTranscriptCode(value: string): { value: string; language?: string } | null {
  const trimmed = value.trim();
  const fenced = trimmed.match(/^```([a-zA-Z0-9_-]+)?\s*\n([\s\S]*?)\n?```$/);
  if (fenced) {
    const language = fenced[1]?.toLowerCase();
    const body = fenced[2].trim();
    return {
      value: language === 'json' && !body.includes('\n') ? prettyCode(body) : body,
      language,
    };
  }
  if (looksLikeJson(trimmed)) {
    return { value: trimmed.includes('\n') ? trimmed : prettyCode(trimmed), language: 'json' };
  }
  return null;
}

export function looksLikeJson(value: string) {
  const trimmed = value.trim();
  return (trimmed.startsWith('{') && trimmed.endsWith('}')) || (trimmed.startsWith('[') && trimmed.endsWith(']'));
}

export function mergeSessionEvents(current: QuickstartSessionEvent[], incoming: QuickstartSessionEvent[]) {
  const merged: QuickstartSessionEvent[] = [];
  const indexByKey = new Map<string, number>();
  const indexByCanonicalKey = new Map<string, number>();
  const putAt = (index: number, event: QuickstartSessionEvent) => {
    const previous = merged[index];
    if (previous) {
      indexByKey.delete(sessionEventKey(previous));
      const previousCanonicalKey = sessionEventCanonicalKey(previous);
      if (previousCanonicalKey && indexByCanonicalKey.get(previousCanonicalKey) === index) {
        indexByCanonicalKey.delete(previousCanonicalKey);
      }
    }
    merged[index] = event;
    indexByKey.set(sessionEventKey(event), index);
    const canonicalKey = sessionEventCanonicalKey(event);
    if (canonicalKey) {
      indexByCanonicalKey.set(canonicalKey, index);
    }
  };

  [...current, ...incoming].forEach((event) => {
    const key = sessionEventKey(event);
    const canonicalKey = sessionEventCanonicalKey(event);
    const existingIndex = indexByKey.get(key);
    if (existingIndex !== undefined) {
      putAt(existingIndex, preferSessionEvent(merged[existingIndex], event));
      return;
    }

    if (canonicalKey) {
      const canonicalIndex = indexByCanonicalKey.get(canonicalKey);
      if (canonicalIndex !== undefined && sessionEventsShouldCoalesce(merged[canonicalIndex], event)) {
        putAt(canonicalIndex, preferSessionEvent(merged[canonicalIndex], event));
        return;
      }
    }

    putAt(merged.length, event);
  });
  return merged;
}

// Latest status implied by the event cache: the newest status event wins, unless
// a user.message is newer (message just sent, agent status not yet broadcast) —
// then null, so the caller keeps its current status and the optimistic "running"
// survives until the reply or a terminal status lands.
export function sessionStatusFromEvents(events: QuickstartSessionEvent[]): {
  status: string;
  event: QuickstartSessionEvent;
} | null {
  for (let index = events.length - 1; index >= 0; index -= 1) {
    const type = sessionEventType(events[index]);
    if (type === 'user.message') {
      return null;
    }
    const status = sessionStatusFromEventType(type);
    if (status) {
      return { status, event: events[index] };
    }
  }
  return null;
}

export function sessionEventCanonicalKey(event: QuickstartSessionEvent) {
  const type = sessionEventType(event);
  if (
    type !== 'user.message' &&
    type !== 'agent.message' &&
    type !== 'assistant.message' &&
    !type.startsWith('session.status_')
  ) {
    return null;
  }
  const text =
    sessionEventTranscriptText(event) || sessionToolResultText(event) || sessionStatusDescription(type, event) || '';
  return `${type}:${text}`;
}

export function sessionEventsShouldCoalesce(left: QuickstartSessionEvent, right: QuickstartSessionEvent) {
  if (typeof left.id === 'string' && left.id && typeof right.id === 'string' && right.id && left.id !== right.id) {
    return false;
  }
  return !sessionEventTimestamp(left) || !sessionEventTimestamp(right);
}

export function preferSessionEvent(left: QuickstartSessionEvent, right: QuickstartSessionEvent) {
  const leftScore = sessionEventCompletenessScore(left);
  const rightScore = sessionEventCompletenessScore(right);
  if (rightScore >= leftScore) {
    return { ...left, ...right };
  }
  return { ...right, ...left };
}

export function sessionEventCompletenessScore(event: QuickstartSessionEvent) {
  return (
    (sessionEventTimestamp(event) ? 4 : 0) +
    (typeof event.id === 'string' && event.id ? 2 : 0) +
    Object.keys(event).length
  );
}

export function sessionEventKey(event: QuickstartSessionEvent) {
  if (typeof event.id === 'string' && event.id) {
    return event.id;
  }
  return JSON.stringify(event);
}

export function sessionEventType(event: QuickstartSessionEvent) {
  return typeof event.type === 'string' && event.type ? event.type : 'event';
}

export function sessionEventTimestamp(event: QuickstartSessionEvent) {
  return sessionTimestampMs(event.processed_at);
}

export function sessionTimestampMs(value: unknown) {
  if (typeof value !== 'string') return 0;
  const parsed = Date.parse(value);
  if (!Number.isFinite(parsed)) return 0;
  const subMillisecond = /\.\d{3}(\d+)/.exec(value)?.[1];
  return subMillisecond ? parsed + Number(`0.${subMillisecond}`) : parsed;
}

export function hasWallClockMs(value: number | undefined): value is number {
  return typeof value === 'number' && Number.isFinite(value) && value > 0;
}

export function sessionEventElapsedTime(event: QuickstartSessionEvent, traceStartMs: number) {
  const timestamp = sessionEventTimestamp(event);
  if (!timestamp) {
    return 'now';
  }
  if (!traceStartMs) {
    return '0:00:00';
  }
  const elapsedSeconds = Math.max(0, Math.floor((timestamp - traceStartMs) / 1000));
  const hours = Math.floor(elapsedSeconds / 3600);
  const minutes = Math.floor((elapsedSeconds % 3600) / 60);
  const seconds = elapsedSeconds % 60;
  return `${hours}:${String(minutes).padStart(2, '0')}:${String(seconds).padStart(2, '0')}`;
}

export function sessionEventDisplayId(event: QuickstartSessionEvent, fallback: string) {
  if (typeof event.id === 'string' && event.id) {
    return event.id;
  }
  if (typeof event.uuid === 'string' && event.uuid) {
    return event.uuid;
  }
  return fallback;
}

export function compactSessionEventId(value: string) {
  if (value.length <= 18) {
    return value;
  }
  return `${value.slice(0, 5)}…${value.slice(-7)}`;
}

export function sessionEventSummary(event: QuickstartSessionEvent) {
  if (sessionEventIsThinking(event)) {
    return 'Thinking…';
  }
  const text = sessionEventTranscriptText(event);
  if (text) {
    return text;
  }
  const data = toRecord(event.data);
  if (typeof data?.content === 'string' && data.content.trim()) {
    return data.content;
  }
  const content = event.content;
  if (Array.isArray(content)) {
    if (content.some((block) => toRecord(block)?.type === 'thinking')) {
      return 'Agent';
    }
  }
  const message = event.message;
  if (typeof message === 'string' && message.trim()) {
    return message;
  }
  const error = event.error;
  if (typeof error === 'string' && error.trim()) {
    return error;
  }
  return JSON.stringify(event).slice(0, 120);
}

export function sessionEventTranscriptText(event: QuickstartSessionEvent) {
  if (typeof event.content === 'string' && event.content.trim()) {
    return event.content.trim();
  }
  const contentText = contentBlocksText(event.content);
  if (contentText) {
    return contentText;
  }
  if (typeof event.message === 'string' && event.message.trim()) {
    return event.message.trim();
  }
  const message = toRecord(event.message);
  if (typeof message?.content === 'string' && message.content.trim()) {
    return message.content.trim();
  }
  const messageText = contentBlocksText(message?.content);
  return messageText;
}

export function contentBlocksText(content: unknown) {
  if (!Array.isArray(content)) {
    return '';
  }
  return content.map(contentBlockText).filter(Boolean).join('\n');
}

export function contentBlockText(block: unknown): string {
  const record = toRecord(block);
  if (!record) {
    return '';
  }
  if (typeof record.text === 'string') {
    return record.text;
  }
  if (typeof record.thinking === 'string') {
    return record.thinking;
  }
  if (typeof record.content === 'string') {
    return record.content;
  }
  if (Array.isArray(record.content)) {
    return contentBlocksText(record.content);
  }
  return '';
}

export function sessionEventDebugJson(event: QuickstartSessionEvent) {
  const cached = debugJsonCache.get(event);
  if (cached !== undefined) {
    return cached;
  }
  const json = JSON.stringify(event, null, 2);
  const formatted = json.length <= 5000 ? json : `${json.slice(0, 5000)}\n... truncated`;
  debugJsonCache.set(event, formatted);
  return formatted;
}
