import {
  cleanupIncompleteSessionStreamEvents,
  mergeSessionStreamFrame,
  reconcileIncompleteSessionStreamEvents,
  sessionDetailEventCacheKey,
  sessionDetailDeltaFrames,
  sessionDetailScopeEvents,
  sessionIncompleteStreamEventIds,
  SessionStreamError,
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
  type SessionDetailDeltaFrames,
  type SessionDetailEventCache,
  type SessionThreadApiResponse,
} from '../types';
import { errorMessage } from '../utils';
import { sessionEventType } from './sessionTraceModel';
import { type QueryClient, queryOptions, skipToken, useQueries, useQueryClient } from '@tanstack/react-query';
import { createContext, useCallback, useEffect, useMemo, useRef, useState, useSyncExternalStore } from 'react';

export const SessionDetailDeltaFramesContext = createContext<SessionDetailDeltaFrames>({});

const SESSION_IDLE_RECONCILIATION_GRACE_MS = 1500;
const SESSION_STREAM_RECONNECT_JITTER_MAX_MS = 500;

function subscribeDocumentVisibility(callback: () => void) {
  if (typeof document === 'undefined') return () => undefined;
  document.addEventListener('visibilitychange', callback);
  return () => document.removeEventListener('visibilitychange', callback);
}

function getDocumentVisible() {
  return typeof document === 'undefined' || document.visibilityState !== 'hidden';
}

export function useDocumentVisible() {
  return useSyncExternalStore(subscribeDocumentVisibility, getDocumentVisible, () => true);
}

function defaultSessionStreamReconnectJitterMs() {
  return Math.floor(Math.random() * (SESSION_STREAM_RECONNECT_JITTER_MAX_MS + 1));
}

const streamRateLimitByClient = new WeakMap<QueryClient, Map<string, number>>();

function streamRateLimitKey(workspaceId: string, sessionId: string, threadId: string) {
  return `${workspaceId}\0${sessionId}\0${threadId}`;
}

function getStreamRetryNotBefore(queryClient: QueryClient, key: string) {
  return streamRateLimitByClient.get(queryClient)?.get(key) ?? 0;
}

function setStreamRetryNotBefore(queryClient: QueryClient, key: string, timestamp: number) {
  let entries = streamRateLimitByClient.get(queryClient);
  if (!entries) {
    entries = new Map<string, number>();
    streamRateLimitByClient.set(queryClient, entries);
  }
  if (timestamp > 0) entries.set(key, timestamp);
  else entries.delete(key);
}

function hasUsableEventCache(queryClient: QueryClient, workspaceId: string, sessionId: string, threadId: string) {
  const cache = queryClient.getQueryData<SessionDetailEventCache>(
    sessionDetailEventCacheKey(workspaceId, sessionId, threadId),
  );
  return Boolean(cache && (cache.historyComplete || cache.events.length > 0));
}

function createChildHistoryQueue() {
  const waiting: Array<() => void> = [];
  let active = 0;
  return async (signal: AbortSignal, load: () => Promise<void>) => {
    signal.throwIfAborted();
    if (active < 2) {
      active++;
    } else {
      await new Promise<void>((resolve, reject) => {
        const wake = () => {
          signal.removeEventListener('abort', onAbort);
          resolve();
        };
        const onAbort = () => {
          const index = waiting.indexOf(wake);
          if (index !== -1) waiting.splice(index, 1);
          reject(signal.reason);
        };
        signal.addEventListener('abort', onAbort, { once: true });
        waiting.push(wake);
      });
    }
    try {
      signal.throwIfAborted();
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
  const [version, setVersion] = useState(0);
  const [loading, setLoading] = useState(false);
  const [childLoading, setChildLoading] = useState(false);
  const [childError, setChildError] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [connectedScope, setConnectedScope] = useState<string | null>(null);
  const pageVisible = useDocumentVisible();
  const previousRefreshKeyRef = useRef(refreshKey);
  const readOnlyWasVisibleRef = useRef(pageVisible);
  const primaryRefreshKeyRef = useRef(refreshKey);
  const childRefreshKeyRef = useRef(refreshKey);
  const children = useMemo(
    () => threads.filter((thread) => sessionThreadShouldFetchEvents(thread, includeArchivedThreads)),
    [includeArchivedThreads, threads],
  );
  const selected = children.find((thread) => thread.id === selectedThreadId);
  const selectedLiveThreadId = live && selected && !childHistoryOnly(selected) ? selected.id : undefined;
  const streamThreadId = pageVisible ? selectedLiveThreadId : undefined;
  const scopeThreadIds = useMemo(() => ['', ...children.map((thread) => thread.id)], [children]);
  const scopeKey = scopeThreadIds.join('\0');
  useQueries({
    queries: sessionId
      ? scopeThreadIds.map((threadId) => ({
          queryKey: sessionDetailEventCacheKey(workspaceId, sessionId, threadId),
          queryFn: skipToken,
        }))
      : [],
  });
  const bump = useCallback(() => setVersion((value) => value + 1), []);
  const appendPrimaryEvents = useCallback(
    (events: QuickstartSessionEvent[]) => {
      if (!sessionId) {
        return;
      }
      events.forEach((event) => mergeSessionStreamFrame(queryClient, workspaceId, sessionId, '', event));
      bump();
    },
    [bump, queryClient, sessionId, workspaceId],
  );

  const [queueHistory] = useState(createChildHistoryQueue);
  const background = children.filter((thread) => thread.id !== selectedLiveThreadId);
  const histories = useQueries({
    queries: sessionId
      ? background.map((thread) => {
          const threadId = thread.id;
          const readOnly = !live || childHistoryOnly(thread);
          const idle = thread.status === 'idle';
          const cacheKey = sessionDetailEventCacheKey(workspaceId, sessionId, threadId);
          return queryOptions({
            queryKey: [...cacheKey, 'history', refreshKey, readOnly, thread.status, idle && thread.updated_at],
            enabled: pageVisible,
            queryFn: ({ signal, queryKey }) =>
              queueHistory(signal, async () => {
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
                if (!signal.aborted && current !== updated) bump();
              }),
            refetchInterval: (query) => {
              if (readOnly) return false;
              if (!idle) return SESSION_DETAIL_CHILD_REFETCH_INTERVAL_MS;
              return query.state.dataUpdateCount <= 1 ? 15_000 : 60_000;
            },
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
    if (!sessionId || pageVisible) return;
    void queryClient.cancelQueries({
      predicate: (query) =>
        Array.isArray(query.queryKey) &&
        query.queryKey[0] === 'managed-agents' &&
        query.queryKey[1] === 'session-detail-events' &&
        query.queryKey[2] === workspaceId &&
        query.queryKey[3] === sessionId &&
        query.queryKey[5] === 'history',
    });
  }, [pageVisible, queryClient, sessionId, workspaceId]);

  useEffect(() => {
    const wasVisible = readOnlyWasVisibleRef.current;
    readOnlyWasVisibleRef.current = pageVisible;
    if (!sessionId || live) return;
    if (!pageVisible) {
      setLoading(false);
      return;
    }
    const refreshChanged = refreshKey !== previousRefreshKeyRef.current;
    previousRefreshKeyRef.current = refreshKey;
    const hasCache = hasUsableEventCache(queryClient, workspaceId, sessionId, '');
    const controller = new AbortController();
    const sync = (mode: 'reset' | 'resume' | 'refresh') =>
      syncSessionEventHistory({ queryClient, sessionId, workspaceId, signal: controller.signal, mode })
        .then(() => {
          if (!controller.signal.aborted) {
            setError(null);
            bump();
          }
        })
        .catch((syncError) => {
          if (!controller.signal.aborted) setError(errorMessage(syncError));
        });
    setLoading(!hasCache || refreshChanged);
    setError(null);
    const mode = refreshChanged ? 'reset' : wasVisible ? 'resume' : 'refresh';
    void sync(mode).finally(() => {
      if (!controller.signal.aborted) setLoading(false);
    });
    const handleOnline = () => {
      void sync('refresh');
    };
    window.addEventListener('online', handleOnline);
    return () => {
      controller.abort();
      window.removeEventListener('online', handleOnline);
    };
  }, [bump, live, pageVisible, queryClient, refreshKey, sessionId, workspaceId]);

  useEffect(() => {
    if (!sessionId || !live) {
      return;
    }
    if (!pageVisible) {
      setLoading(false);
      return;
    }
    const refreshChanged = refreshKey !== primaryRefreshKeyRef.current;
    primaryRefreshKeyRef.current = refreshKey;
    const hasCache = hasUsableEventCache(queryClient, workspaceId, sessionId, '');
    let active = true;
    const controller = new AbortController();
    setLoading(!hasCache || refreshChanged);
    setError(null);
    void runSessionEventStreamLoop({
      queryClient,
      sessionId,
      workspaceId,
      threadId: '',
      signal: controller.signal,
      onCacheChange: bump,
      onHistorySynced: () => {
        bump();
        setLoading(false);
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
        if (!controller.signal.aborted) setLoading(false);
      });
    return () => {
      active = false;
      setConnectedScope(null);
      controller.abort();
    };
  }, [bump, live, onPrimaryEvent, pageVisible, queryClient, refreshKey, sessionId, workspaceId]);

  useEffect(() => {
    setChildError(null);
    if (!sessionId || !streamThreadId) {
      setChildLoading(false);
      return;
    }
    const refreshChanged = refreshKey !== childRefreshKeyRef.current;
    childRefreshKeyRef.current = refreshKey;
    const hasCache = hasUsableEventCache(queryClient, workspaceId, sessionId, streamThreadId);
    const controller = new AbortController();
    setChildLoading(!hasCache || refreshChanged);
    void runSessionEventStreamLoop({
      queryClient,
      sessionId,
      workspaceId,
      threadId: streamThreadId,
      signal: controller.signal,
      onCacheChange: bump,
      onHistorySynced: () => setChildLoading(false),
    })
      .catch((streamError: unknown) => {
        if (!controller.signal.aborted) setChildError(errorMessage(streamError));
      })
      .finally(() => {
        if (!controller.signal.aborted) setChildLoading(false);
      });
    return () => {
      controller.abort();
    };
  }, [bump, streamThreadId, queryClient, refreshKey, sessionId, workspaceId]);

  const events = useMemo(
    () => (sessionId ? sessionDetailScopeEvents(queryClient, workspaceId, sessionId, scopeThreadIds) : []),
    [queryClient, scopeKey, sessionId, version, workspaceId],
  );
  const deltaFrames = useMemo(
    () => (sessionId ? sessionDetailDeltaFrames(queryClient, workspaceId, sessionId, scopeThreadIds) : {}),
    [queryClient, scopeKey, sessionId, version, workspaceId],
  );

  return {
    events,
    deltaFrames,
    loading,
    childLoading: childLoading || Boolean(selectedHistory?.isLoading),
    error: error ?? childError ?? (selectedHistory?.error ? errorMessage(selectedHistory.error) : null),
    appendPrimaryEvents,
    connected: connectedScope === `${workspaceId}:${sessionId}`,
  };
}

export async function runSessionEventStreamLoop({
  queryClient,
  sessionId,
  workspaceId,
  threadId,
  signal,
  onCacheChange,
  onHistorySynced,
  onPrimaryEvent,
  onConnectionChange,
  reconnectJitterMs = defaultSessionStreamReconnectJitterMs,
  now = Date.now,
}: {
  queryClient: QueryClient;
  sessionId: string;
  workspaceId: string;
  threadId: string;
  signal: AbortSignal;
  onCacheChange: () => void;
  onHistorySynced?: () => void;
  onPrimaryEvent?: (event: QuickstartSessionEvent) => void;
  onConnectionChange?: (connected: boolean) => void;
  reconnectJitterMs?: () => number;
  now?: () => number;
}) {
  const rateLimitKey = streamRateLimitKey(workspaceId, sessionId, threadId);
  let consecutiveFailures = 0;
  let backoff = 0;
  let idleReconciliationTimer: number | null = null;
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
      void reconcileIncompleteSessionStreamEvents(queryClient, workspaceId, sessionId, threadId, signal, eventIds)
        .catch(() => undefined)
        .finally(() => {
          if (!signal.aborted) onCacheChange();
        });
    }, SESSION_IDLE_RECONCILIATION_GRACE_MS);
  };
  while (!signal.aborted) {
    const attempt = new AbortController();
    const abortAttempt = () => {
      attempt.abort(signal.reason);
      cleanupIncompleteSessionStreamEvents(queryClient, workspaceId, sessionId, threadId);
      onCacheChange();
    };
    signal.addEventListener('abort', abortAttempt, { once: true });
    let historyScan: Promise<void> | undefined;
    let historyError: unknown;
    try {
      const remainingRateLimitMs = getStreamRetryNotBefore(queryClient, rateLimitKey) - now();
      if (remainingRateLimitMs > 0) {
        await sleepWithAbort(remainingRateLimitMs, signal).catch(() => undefined);
        if (signal.aborted) return;
      }
      if (consecutiveFailures >= 3) {
        await syncSessionEventHistory({ queryClient, sessionId, workspaceId, threadId, signal, mode: 'refresh' });
        if (signal.aborted) return;
        onCacheChange();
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
          setStreamRetryNotBefore(queryClient, rateLimitKey, 0);
          historyScan = syncSessionEventHistory({
            queryClient,
            sessionId,
            workspaceId,
            threadId,
            signal: attempt.signal,
            mode: 'refresh',
          })
            .then(() => {
              if (!attempt.signal.aborted) {
                onCacheChange();
                onHistorySynced?.();
                onConnectionChange?.(true);
              }
            })
            .catch((error: unknown) => {
              historyError = error;
              attempt.abort(error);
            });
        },
        onEvent: (event) => {
          mergeSessionStreamFrame(queryClient, workspaceId, sessionId, threadId, event);
          const incompletePreviewIds = sessionIncompleteStreamEventIds(queryClient, workspaceId, sessionId, threadId);
          if (sessionEventType(event).endsWith('status_idle') && incompletePreviewIds.size) {
            scheduleIdleReconciliation(incompletePreviewIds);
          } else if (!incompletePreviewIds.size) {
            cancelIdleReconciliation();
          }
          if (!threadId) {
            onPrimaryEvent?.(event);
          }
          onCacheChange();
        },
      });
      onConnectionChange?.(false);
      await Promise.race([historyScan, new Promise<void>((resolve) => window.setTimeout(resolve, 0))]);
      if (historyError) throw historyError;
      throw new Error('Session event stream ended');
    } catch (streamError) {
      onConnectionChange?.(false);
      attempt.abort(streamError);
      await historyScan;
      cancelIdleReconciliation();
      if (signal.aborted) return;
      cleanupIncompleteSessionStreamEvents(queryClient, workspaceId, sessionId, threadId);
      onCacheChange();
      if (sessionStreamShouldStop(streamError)) throw streamError;
      consecutiveFailures += 1;
      backoff = sessionStreamBackoff(streamError, backoff);
      const delay = Math.max(1000, backoff) + Math.max(0, reconnectJitterMs());
      if (streamError instanceof SessionStreamError && streamError.status === 429) {
        setStreamRetryNotBefore(queryClient, rateLimitKey, now() + delay);
      }
      await sleepWithAbort(delay, signal).catch(() => undefined);
    } finally {
      onConnectionChange?.(false);
      signal.removeEventListener('abort', abortAttempt);
    }
  }
}
