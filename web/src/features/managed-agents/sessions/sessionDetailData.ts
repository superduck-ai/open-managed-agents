import {
  cleanupIncompleteSessionStreamEvents,
  mergeSessionDeltaFramesBatch,
  mergeSessionStreamFrame,
  reconcileIncompleteSessionStreamEvents,
  sessionDetailDeltaFramesKey,
  sessionDetailEventCacheKey,
  sessionDetailScopeEvents,
  sessionIncompleteStreamEventIds,
  sessionStreamBackoff,
  sessionStreamShouldStop,
  SESSION_DETAIL_CHILD_REFETCH_INTERVAL_MS,
  sessionThreadIsArchived,
  sessionThreadShouldFetchEvents,
  sleepWithAbort,
  streamSessionEvents,
  syncSessionEventHistory,
} from '../api';
import {
  type QuickstartSessionEvent,
  type SessionDetailDeltaFrame,
  type SessionDetailDeltaFrames,
  type SessionThreadApiResponse,
} from '../types';
import { errorMessage } from '../utils';
import { sessionEventType } from './sessionTraceModel';
import { type QueryClient, queryOptions, skipToken, useQueries, useQueryClient } from '@tanstack/react-query';
import {
  createContext,
  useCallback,
  useContext,
  useEffect,
  useMemo,
  useRef,
  useState,
  useSyncExternalStore,
} from 'react';

export type SessionDeltaStore = {
  subscribe: (eventId: string, listener: () => void) => () => void;
  getSnapshot: (eventId: string) => SessionDetailDeltaFrame | undefined;
};

export const SessionDetailDeltaFramesContext = createContext<SessionDetailDeltaFrames>({});
export const SessionDetailDeltaStoreContext = createContext<SessionDeltaStore | null>(null);

const SESSION_IDLE_RECONCILIATION_GRACE_MS = 1500;
const DELTA_FALLBACK_FLUSH_MS = 16;
const MAX_DELTA_FLUSH_CHUNK = 256;

function createSessionDeltaStore(readFrame: (eventId: string) => SessionDetailDeltaFrame | undefined) {
  const listenersByEventId = new Map<string, Set<() => void>>();
  const store: SessionDeltaStore = {
    subscribe: (eventId, listener) => {
      let listeners = listenersByEventId.get(eventId);
      if (!listeners) {
        listeners = new Set();
        listenersByEventId.set(eventId, listeners);
      }
      listeners.add(listener);
      return () => {
        const current = listenersByEventId.get(eventId);
        if (!current) return;
        current.delete(listener);
        if (current.size === 0) listenersByEventId.delete(eventId);
      };
    },
    getSnapshot: (eventId) => readFrame(eventId),
  };
  const notify = (eventIds?: Iterable<string>) => {
    if (eventIds) {
      for (const eventId of eventIds) {
        listenersByEventId.get(eventId)?.forEach((listener) => listener());
      }
      return;
    }
    listenersByEventId.forEach((listeners) => listeners.forEach((listener) => listener()));
  };
  return { store, notify };
}

export function useSessionDeltaFrame(eventId: string): SessionDetailDeltaFrame | undefined {
  const store = useContext(SessionDetailDeltaStoreContext);
  const fallbackFrames = useContext(SessionDetailDeltaFramesContext);
  const subscribe = useCallback(
    (listener: () => void) => (store ? store.subscribe(eventId, listener) : () => {}),
    [eventId, store],
  );
  const getSnapshot = useCallback(() => (store ? store.getSnapshot(eventId) : undefined), [eventId, store]);
  const storeFrame = useSyncExternalStore(subscribe, getSnapshot, getSnapshot);
  return store ? storeFrame : fallbackFrames[eventId];
}

function createChildHistoryQueue() {
  const waiting: Array<() => void> = [];
  let active = 0;
  return async (load: () => Promise<void>) => {
    if (active < 2) active++;
    else await new Promise<void>((resolve) => waiting.push(resolve));
    try {
      await load();
      return true;
    } finally {
      const next = waiting.shift();
      if (next) next();
      else active--;
    }
  };
}

function childHistoryOnly(thread: SessionThreadApiResponse) {
  return sessionThreadIsArchived(thread) || thread.status === 'terminated';
}

function isDocumentHidden() {
  return typeof document !== 'undefined' && document.hidden;
}

function isFrameCompleted(frame: SessionDetailDeltaFrame) {
  const last = frame.frames[frame.frames.length - 1];
  if (!last) return false;
  const type = sessionEventType(last);
  return (
    (type === 'agent.message' || type === 'agent.thinking') &&
    typeof last.processed_at === 'string' &&
    last.processed_at.length > 0
  );
}

function syncInFlightFramesFromCache(
  queryClient: QueryClient,
  workspaceId: string,
  sessionId: string,
  threadId: string,
  inFlightFrames: Map<string, SessionDetailDeltaFrame>,
  eventIds?: Iterable<string>,
) {
  const deltaCache = queryClient.getQueryData<SessionDetailDeltaFrames>(
    sessionDetailDeltaFramesKey(workspaceId, sessionId, threadId),
  );
  if (!deltaCache) {
    const incompleteIds = sessionIncompleteStreamEventIds(queryClient, workspaceId, sessionId, threadId);
    for (const eventId of Array.from(inFlightFrames.keys())) {
      if (!incompleteIds.has(eventId)) {
        inFlightFrames.delete(eventId);
      }
    }
    return;
  }
  const keys = eventIds ? new Set(eventIds) : new Set([...inFlightFrames.keys(), ...Object.keys(deltaCache)]);
  for (const eventId of keys) {
    const frame = deltaCache[eventId];
    if (!frame || isFrameCompleted(frame)) {
      inFlightFrames.delete(eventId);
    } else {
      inFlightFrames.set(eventId, frame);
    }
  }
}

function useSettledLaneTracker() {
  const [settledLaneKeys, setSettledLaneKeys] = useState<ReadonlySet<string>>(() => new Set());
  const markLaneSettled = useCallback((laneKey: string | null) => {
    if (!laneKey) return;
    setSettledLaneKeys((current) => {
      if (current.has(laneKey)) return current;
      const next = new Set(current);
      next.add(laneKey);
      return next;
    });
  }, []);
  const clearLaneSettled = useCallback((laneKey: string | null) => {
    if (!laneKey) return;
    setSettledLaneKeys((current) => {
      if (!current.has(laneKey)) return current;
      const next = new Set(current);
      next.delete(laneKey);
      return next;
    });
  }, []);
  return { settledLaneKeys, markLaneSettled, clearLaneSettled };
}

function computeActiveLaneSettled({
  currentScope,
  activeLaneId,
  settledLaneKeys,
  hasSelectedChild,
  selectedHistory,
}: {
  currentScope: string | null;
  activeLaneId: string;
  settledLaneKeys: ReadonlySet<string>;
  hasSelectedChild: boolean;
  selectedHistory?: { isLoading: boolean; isPending: boolean; isFetched: boolean };
}) {
  if (!currentScope) return false;
  if (activeLaneId === '') return settledLaneKeys.has(`${currentScope}:`);
  if (!hasSelectedChild) return false;
  if (settledLaneKeys.has(`${currentScope}:${activeLaneId}`)) return true;
  return Boolean(
    selectedHistory && !selectedHistory.isLoading && !selectedHistory.isPending && selectedHistory.isFetched,
  );
}

export function useSessionDetailEventData({
  sessionId,
  workspaceId,
  threads,
  selectedThreadId,
  includeArchivedThreads,
  live,
  onPrimaryEvent,
  refreshKey,
}: {
  sessionId: string | null;
  workspaceId: string;
  threads: SessionThreadApiResponse[];
  selectedThreadId?: string;
  includeArchivedThreads: boolean;
  live: boolean;
  onPrimaryEvent?: (event: QuickstartSessionEvent) => void;
  refreshKey: number;
}) {
  const queryClient = useQueryClient();
  const [eventsVersion, setEventsVersion] = useState(0);
  const [loading, setLoading] = useState(false);
  const [childLoading, setChildLoading] = useState(false);
  const [childError, setChildError] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [connectedScope, setConnectedScope] = useState<string | null>(null);
  const { settledLaneKeys, markLaneSettled, clearLaneSettled } = useSettledLaneTracker();
  const previousRefreshKeyRef = useRef(refreshKey);
  const currentScope = sessionId ? `${workspaceId}:${sessionId}` : null;
  const children = useMemo(
    () => threads.filter((thread) => sessionThreadShouldFetchEvents(thread, includeArchivedThreads)),
    [includeArchivedThreads, threads],
  );
  const selected = children.find((thread) => thread.id === selectedThreadId);
  const streamThreadId = live && selected && !childHistoryOnly(selected) ? selected.id : undefined;
  const scopeThreadIds = useMemo(() => ['', ...children.map((thread) => thread.id)], [children]);
  const scopeKey = scopeThreadIds.join('\0');
  const scopeRef = useRef({ queryClient, workspaceId, sessionId, scopeThreadIds });
  scopeRef.current = { queryClient, workspaceId, sessionId, scopeThreadIds };
  const inFlightByThreadRef = useRef(new Map<string, Map<string, SessionDetailDeltaFrame>>());

  const [deltaChannel] = useState(() =>
    createSessionDeltaStore((eventId) => {
      const current = scopeRef.current;
      if (!current.sessionId) return undefined;
      for (const threadId of current.scopeThreadIds) {
        const cached = current.queryClient.getQueryData<SessionDetailDeltaFrames>(
          sessionDetailDeltaFramesKey(current.workspaceId, current.sessionId, threadId),
        )?.[eventId];
        if (cached) return cached;
        const retained = inFlightByThreadRef.current.get(threadId)?.get(eventId);
        if (retained) return retained;
      }
      return undefined;
    }),
  );

  useQueries({
    queries: sessionId
      ? scopeThreadIds.flatMap((threadId) => [
          {
            queryKey: sessionDetailEventCacheKey(workspaceId, sessionId, threadId),
            queryFn: skipToken,
            notifyOnChangeProps: [] as const,
          },
          {
            queryKey: sessionDetailDeltaFramesKey(workspaceId, sessionId, threadId),
            queryFn: skipToken,
            notifyOnChangeProps: [] as const,
          },
        ])
      : [],
  });
  const bumpEvents = useCallback(() => setEventsVersion((value) => value + 1), []);
  const notifyDeltas = useCallback(
    (eventIds?: Iterable<string>) => {
      deltaChannel.notify(eventIds);
    },
    [deltaChannel],
  );

  useEffect(() => {
    inFlightByThreadRef.current.clear();
    notifyDeltas();
  }, [notifyDeltas, scopeKey, sessionId, workspaceId]);

  const appendPrimaryEvents = useCallback(
    (events: QuickstartSessionEvent[]) => {
      if (!sessionId) {
        return;
      }
      let eventsChanged = false;
      let deltaChanged = false;
      events.forEach((event) => {
        const kind = mergeSessionStreamFrame(queryClient, workspaceId, sessionId, '', event);
        if (kind === 'events' || kind === 'both') eventsChanged = true;
        if (kind === 'delta' || kind === 'both') deltaChanged = true;
      });
      if (eventsChanged) bumpEvents();
      if (deltaChanged) notifyDeltas();
    },
    [bumpEvents, notifyDeltas, queryClient, sessionId, workspaceId],
  );

  const [queueHistory] = useState(createChildHistoryQueue);
  const background = children.filter((thread) => thread.id !== streamThreadId);
  const histories = useQueries({
    queries: sessionId
      ? background.map((thread) => {
          const threadId = thread.id;
          const readOnly = !live || childHistoryOnly(thread);
          const idle = thread.status === 'idle';
          const cacheKey = sessionDetailEventCacheKey(workspaceId, sessionId, threadId);
          return queryOptions({
            queryKey: [...cacheKey, 'history', refreshKey, readOnly, thread.status, idle && thread.updated_at],
            queryFn: ({ signal, queryKey }) =>
              queueHistory(async () => {
                signal.throwIfAborted();
                const current = queryClient.getQueryData(cacheKey);
                const updated = await syncSessionEventHistory({
                  queryClient,
                  sessionId,
                  workspaceId,
                  threadId,
                  signal,
                  mode: queryClient.getQueryData(queryKey) ? 'poll' : 'refresh',
                });
                if (!signal.aborted && current !== updated) bumpEvents();
                if (!signal.aborted && currentScope) markLaneSettled(`${currentScope}:${threadId}`);
              }),
            refetchInterval: (query) => {
              if (readOnly || isDocumentHidden()) return false;
              if (!idle) return SESSION_DETAIL_CHILD_REFETCH_INTERVAL_MS;
              return query.state.dataUpdateCount <= 1 ? 15_000 : 60_000;
            },
            refetchIntervalInBackground: false,
            refetchOnWindowFocus: true,
            staleTime: 0,
            gcTime: 0,
            retry: 1,
          });
        })
      : [],
  });
  const selectedHistory = histories[background.findIndex((thread) => thread.id === selectedThreadId)];

  useEffect(() => {
    if (!sessionId || live) return;
    const controller = new AbortController();
    const sync = (mode: 'reset' | 'resume' | 'refresh') =>
      syncSessionEventHistory({ queryClient, sessionId, workspaceId, signal: controller.signal, mode })
        .then(() => {
          if (!controller.signal.aborted) {
            bumpEvents();
            notifyDeltas();
          }
        })
        .catch((syncError) => {
          if (!controller.signal.aborted) setError(errorMessage(syncError));
        });
    const mainLaneKey = currentScope ? `${currentScope}:` : null;
    setLoading(true);
    setError(null);
    clearLaneSettled(mainLaneKey);
    void sync(refreshKey !== previousRefreshKeyRef.current ? 'reset' : 'resume').finally(() => {
      if (!controller.signal.aborted) {
        setLoading(false);
        markLaneSettled(mainLaneKey);
      }
    });
    previousRefreshKeyRef.current = refreshKey;
    const handleRefetch = () => {
      if (document.visibilityState === 'visible') void sync('refresh');
    };
    window.addEventListener('online', handleRefetch);
    document.addEventListener('visibilitychange', handleRefetch);
    return () => {
      controller.abort();
      window.removeEventListener('online', handleRefetch);
      document.removeEventListener('visibilitychange', handleRefetch);
    };
  }, [
    bumpEvents,
    clearLaneSettled,
    currentScope,
    live,
    markLaneSettled,
    notifyDeltas,
    queryClient,
    refreshKey,
    sessionId,
    workspaceId,
  ]);

  useEffect(() => {
    if (!sessionId || !live) {
      return;
    }
    let active = true;
    const controller = new AbortController();
    const inFlightFrames = new Map<string, SessionDetailDeltaFrame>();
    inFlightByThreadRef.current.set('', inFlightFrames);
    const mainLaneKey = currentScope ? `${currentScope}:` : null;
    setLoading(true);
    setError(null);
    clearLaneSettled(mainLaneKey);
    void runSessionEventStreamLoop({
      queryClient,
      sessionId,
      workspaceId,
      threadId: '',
      signal: controller.signal,
      inFlightFrames,
      onCacheChange: bumpEvents,
      onDeltaChange: notifyDeltas,
      onHistorySynced: () => {
        bumpEvents();
        notifyDeltas();
        setLoading(false);
        markLaneSettled(mainLaneKey);
      },
      onPrimaryEvent,
      onConnectionChange: (connected) => {
        if (active) setConnectedScope(connected ? `${workspaceId}:${sessionId}` : null);
      },
    })
      .catch((streamError: unknown) => {
        if (!controller.signal.aborted) setError(errorMessage(streamError));
      })
      .finally(() => {
        if (!controller.signal.aborted) {
          setLoading(false);
          markLaneSettled(mainLaneKey);
        }
      });
    return () => {
      active = false;
      inFlightFrames.clear();
      inFlightByThreadRef.current.delete('');
      setConnectedScope(null);
      controller.abort();
    };
  }, [
    bumpEvents,
    clearLaneSettled,
    currentScope,
    live,
    markLaneSettled,
    notifyDeltas,
    onPrimaryEvent,
    queryClient,
    refreshKey,
    sessionId,
    workspaceId,
  ]);

  useEffect(() => {
    setChildError(null);
    if (!sessionId || !streamThreadId) {
      setChildLoading(false);
      return;
    }
    const controller = new AbortController();
    const inFlightFrames = new Map<string, SessionDetailDeltaFrame>();
    inFlightByThreadRef.current.set(streamThreadId, inFlightFrames);
    const childLaneKey = currentScope ? `${currentScope}:${streamThreadId}` : null;
    setChildLoading(true);
    clearLaneSettled(childLaneKey);
    void runSessionEventStreamLoop({
      queryClient,
      sessionId,
      workspaceId,
      threadId: streamThreadId,
      signal: controller.signal,
      inFlightFrames,
      onCacheChange: bumpEvents,
      onDeltaChange: notifyDeltas,
      onHistorySynced: () => {
        setChildLoading(false);
        markLaneSettled(childLaneKey);
      },
    })
      .catch((streamError: unknown) => {
        if (!controller.signal.aborted) setChildError(errorMessage(streamError));
      })
      .finally(() => {
        if (!controller.signal.aborted) {
          setChildLoading(false);
          markLaneSettled(childLaneKey);
        }
      });
    return () => {
      inFlightFrames.clear();
      inFlightByThreadRef.current.delete(streamThreadId);
      controller.abort();
    };
  }, [
    bumpEvents,
    clearLaneSettled,
    currentScope,
    markLaneSettled,
    notifyDeltas,
    streamThreadId,
    queryClient,
    refreshKey,
    sessionId,
    workspaceId,
  ]);

  const events = useMemo(
    () => (sessionId ? sessionDetailScopeEvents(queryClient, workspaceId, sessionId, scopeThreadIds) : []),
    [queryClient, scopeKey, sessionId, eventsVersion, workspaceId],
  );
  const activeLaneId = selectedThreadId ?? '';
  const mainLaneSettled = Boolean(currentScope && settledLaneKeys.has(`${currentScope}:`));
  const activeLaneSettled = computeActiveLaneSettled({
    currentScope,
    activeLaneId,
    settledLaneKeys,
    hasSelectedChild: Boolean(selected),
    selectedHistory,
  });

  return {
    events,
    deltaStore: deltaChannel.store,
    loading,
    eventsSettled: mainLaneSettled,
    activeLaneSettled,
    childLoading: childLoading || Boolean(selectedHistory?.isLoading),
    error: error ?? childError ?? (selectedHistory?.error ? errorMessage(selectedHistory.error) : null),
    appendPrimaryEvents,
    connected: connectedScope === `${workspaceId}:${sessionId}`,
  };
}

function createDeltaBatchScheduler(flush: () => void, signal: AbortSignal) {
  let handle: { kind: 'raf' | 'timeout'; id: number } | null = null;
  const cancel = () => {
    if (!handle) return;
    if (handle.kind === 'raf' && typeof window !== 'undefined' && typeof window.cancelAnimationFrame === 'function') {
      window.cancelAnimationFrame(handle.id);
    } else if (typeof window !== 'undefined') {
      window.clearTimeout(handle.id);
    }
    handle = null;
  };
  const scheduleTimeout = () => {
    handle = {
      kind: 'timeout',
      id: window.setTimeout(() => {
        handle = null;
        flush();
      }, DELTA_FALLBACK_FLUSH_MS),
    };
  };
  const schedule = () => {
    if (handle || signal.aborted) return;
    if (typeof window !== 'undefined' && typeof window.requestAnimationFrame === 'function' && !isDocumentHidden()) {
      handle = {
        kind: 'raf',
        id: window.requestAnimationFrame(() => {
          handle = null;
          flush();
        }),
      };
      return;
    }
    scheduleTimeout();
  };
  const handleVisibilityChange = () => {
    if (isDocumentHidden() && handle?.kind === 'raf') {
      cancel();
      scheduleTimeout();
    }
  };
  if (typeof document !== 'undefined') {
    document.addEventListener('visibilitychange', handleVisibilityChange);
  }
  const dispose = () => {
    cancel();
    if (typeof document !== 'undefined') {
      document.removeEventListener('visibilitychange', handleVisibilityChange);
    }
  };
  signal.addEventListener('abort', dispose, { once: true });
  return { schedule, cancel, dispose };
}

function flushDeltaChunks({
  pendingDeltas,
  queryClient,
  workspaceId,
  sessionId,
  threadId,
  inFlightFrames,
}: {
  pendingDeltas: QuickstartSessionEvent[];
  queryClient: QueryClient;
  workspaceId: string;
  sessionId: string;
  threadId: string;
  inFlightFrames: Map<string, SessionDetailDeltaFrame>;
}) {
  const allTouched = new Set<string>();
  for (let offset = 0; offset < pendingDeltas.length; offset += MAX_DELTA_FLUSH_CHUNK) {
    const chunk = pendingDeltas.slice(offset, offset + MAX_DELTA_FLUSH_CHUNK);
    const touched = mergeSessionDeltaFramesBatch(queryClient, workspaceId, sessionId, threadId, chunk, inFlightFrames);
    touched.forEach((eventId) => allTouched.add(eventId));
    syncInFlightFramesFromCache(queryClient, workspaceId, sessionId, threadId, inFlightFrames, touched);
  }
  return allTouched;
}

export async function runSessionEventStreamLoop({
  queryClient,
  sessionId,
  workspaceId,
  threadId,
  signal,
  inFlightFrames = new Map<string, SessionDetailDeltaFrame>(),
  onCacheChange,
  onDeltaChange,
  onHistorySynced,
  onPrimaryEvent,
  onConnectionChange,
}: {
  queryClient: QueryClient;
  sessionId: string;
  workspaceId: string;
  threadId: string;
  signal: AbortSignal;
  inFlightFrames?: Map<string, SessionDetailDeltaFrame>;
  onCacheChange: () => void;
  onDeltaChange?: (eventIds?: Iterable<string>) => void;
  onHistorySynced?: () => void;
  onPrimaryEvent?: (event: QuickstartSessionEvent) => void;
  onConnectionChange?: (connected: boolean) => void;
}) {
  let consecutiveFailures = 0;
  let backoff = 0;
  let idleReconciliationTimer: number | null = null;
  let pendingDeltas: QuickstartSessionEvent[] = [];
  const emitDeltaChange = (eventIds?: Iterable<string>) => {
    if (onDeltaChange) onDeltaChange(eventIds);
    else onCacheChange();
  };
  const flushPendingDeltas = () => {
    deltaScheduler.cancel();
    if (!pendingDeltas.length) return;
    const batch = pendingDeltas;
    pendingDeltas = [];
    const touched = flushDeltaChunks({
      pendingDeltas: batch,
      queryClient,
      workspaceId,
      sessionId,
      threadId,
      inFlightFrames,
    });
    if (touched.size && !signal.aborted) {
      emitDeltaChange(touched);
    }
  };
  const deltaScheduler = createDeltaBatchScheduler(flushPendingDeltas, signal);
  const cancelIdleReconciliation = () => {
    if (idleReconciliationTimer !== null) {
      window.clearTimeout(idleReconciliationTimer);
      idleReconciliationTimer = null;
    }
    signal.removeEventListener('abort', cancelIdleReconciliation);
  };
  const scheduleIdleReconciliation = (eventIds: ReadonlySet<string>) => {
    cancelIdleReconciliation();
    signal.addEventListener('abort', cancelIdleReconciliation, { once: true });
    idleReconciliationTimer = window.setTimeout(() => {
      idleReconciliationTimer = null;
      signal.removeEventListener('abort', cancelIdleReconciliation);
      flushPendingDeltas();
      void reconcileIncompleteSessionStreamEvents(
        queryClient,
        workspaceId,
        sessionId,
        threadId,
        signal,
        eventIds,
        flushPendingDeltas,
      )
        .catch(() => undefined)
        .finally(() => {
          syncInFlightFramesFromCache(queryClient, workspaceId, sessionId, threadId, inFlightFrames);
          if (!signal.aborted) {
            onCacheChange();
            onDeltaChange?.();
          }
        });
    }, SESSION_IDLE_RECONCILIATION_GRACE_MS);
  };
  const handleStreamEvent = (event: QuickstartSessionEvent) => {
    if (sessionEventType(event) === 'event_delta') {
      pendingDeltas.push(event);
      if (pendingDeltas.length >= MAX_DELTA_FLUSH_CHUNK) {
        flushPendingDeltas();
      } else {
        deltaScheduler.schedule();
      }
      if (!threadId) onPrimaryEvent?.(event);
      return;
    }
    flushPendingDeltas();
    const mergeKind = mergeSessionStreamFrame(queryClient, workspaceId, sessionId, threadId, event);
    syncInFlightFramesFromCache(queryClient, workspaceId, sessionId, threadId, inFlightFrames);
    const incompletePreviewIds = sessionIncompleteStreamEventIds(queryClient, workspaceId, sessionId, threadId);
    if (sessionEventType(event).endsWith('status_idle') && incompletePreviewIds.size) {
      scheduleIdleReconciliation(incompletePreviewIds);
    } else if (!incompletePreviewIds.size) {
      cancelIdleReconciliation();
    }
    if (!threadId) onPrimaryEvent?.(event);
    if (mergeKind === 'events' || mergeKind === 'both') onCacheChange();
    if (mergeKind === 'delta' || mergeKind === 'both') {
      if (onDeltaChange) onDeltaChange();
      else if (mergeKind === 'delta') onCacheChange();
    }
  };
  try {
    while (!signal.aborted) {
      const attempt = new AbortController();
      const abortAttempt = () => {
        deltaScheduler.cancel();
        pendingDeltas = [];
        inFlightFrames.clear();
        attempt.abort(signal.reason);
        cleanupIncompleteSessionStreamEvents(queryClient, workspaceId, sessionId, threadId);
        onCacheChange();
        onDeltaChange?.();
      };
      signal.addEventListener('abort', abortAttempt, { once: true });
      let historyScan: Promise<void> | undefined;
      let historyError: unknown;
      try {
        if (consecutiveFailures >= 3) {
          await syncSessionEventHistory({
            queryClient,
            sessionId,
            workspaceId,
            threadId,
            signal,
            mode: 'refresh',
            onBeforePageMerge: flushPendingDeltas,
          });
          if (signal.aborted) return;
          syncInFlightFramesFromCache(queryClient, workspaceId, sessionId, threadId, inFlightFrames);
          onCacheChange();
          onDeltaChange?.();
          onHistorySynced?.();
          consecutiveFailures = 0;
        }
        await streamSessionEvents({
          sessionId,
          threadId: threadId || undefined,
          workspaceId,
          signal: attempt.signal,
          onOpen: () => {
            consecutiveFailures = 0;
            backoff = 0;
            historyScan = syncSessionEventHistory({
              queryClient,
              sessionId,
              workspaceId,
              threadId,
              signal: attempt.signal,
              mode: 'refresh',
              onBeforePageMerge: flushPendingDeltas,
            })
              .then(() => {
                syncInFlightFramesFromCache(queryClient, workspaceId, sessionId, threadId, inFlightFrames);
                if (!attempt.signal.aborted) {
                  onCacheChange();
                  onDeltaChange?.();
                  onHistorySynced?.();
                  onConnectionChange?.(true);
                }
              })
              .catch((error: unknown) => {
                historyError = error;
                attempt.abort(error);
              });
          },
          onEvent: handleStreamEvent,
        });
        flushPendingDeltas();
        await Promise.race([historyScan, new Promise<void>((resolve) => window.setTimeout(resolve, 0))]);
        if (historyError) throw historyError;
        throw new Error('Session event stream ended');
      } catch (streamError) {
        deltaScheduler.cancel();
        pendingDeltas = [];
        inFlightFrames.clear();
        attempt.abort(streamError);
        await historyScan;
        cancelIdleReconciliation();
        if (signal.aborted) return;
        cleanupIncompleteSessionStreamEvents(queryClient, workspaceId, sessionId, threadId);
        onCacheChange();
        onDeltaChange?.();
        if (sessionStreamShouldStop(streamError)) throw streamError;
        consecutiveFailures += 1;
        backoff = sessionStreamBackoff(streamError, backoff);
        await sleepWithAbort(Math.max(1000, backoff), signal).catch(() => undefined);
      } finally {
        deltaScheduler.cancel();
        onConnectionChange?.(false);
        signal.removeEventListener('abort', abortAttempt);
      }
    }
  } finally {
    deltaScheduler.dispose();
  }
}
