import {
  cleanupIncompleteSessionStreamEvents,
  mergeSessionStreamFrame,
  reconcileIncompleteSessionStreamEvents,
  sessionDetailDeltaFrameById,
  sessionDetailEventCacheKey,
  sessionDetailDeltaFrames,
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
import { type QuickstartSessionEvent, type SessionThreadApiResponse } from '../types';
import { errorMessage } from '../utils';
import { sessionEventType } from './sessionTraceModel';
import { type QueryClient, queryOptions, skipToken, useQueries, useQueryClient } from '@tanstack/react-query';
import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import {
  createSessionDeltaStore,
  SessionDeltaStoreContext,
  SessionDetailDeltaFramesContext,
  type SessionDeltaStore,
  useSessionDeltaFrame,
} from './sessionDeltaStore';

export { SessionDeltaStoreContext, SessionDetailDeltaFramesContext, useSessionDeltaFrame, type SessionDeltaStore };

const SESSION_IDLE_RECONCILIATION_GRACE_MS = 1500;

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
  const previousRefreshKeyRef = useRef(refreshKey);
  const children = useMemo(
    () => threads.filter((thread) => sessionThreadShouldFetchEvents(thread, includeArchivedThreads)),
    [includeArchivedThreads, threads],
  );
  const selected = children.find((thread) => thread.id === selectedThreadId);
  const streamThreadId = live && selected && !childHistoryOnly(selected) ? selected.id : undefined;
  const scopeThreadIds = useMemo(() => ['', ...children.map((thread) => thread.id)], [children]);
  const scopeKey = scopeThreadIds.join('\0');
  // Keep manually populated event caches observed while this page is open.
  useQueries({
    queries: sessionId
      ? scopeThreadIds.map((threadId) => ({
          queryKey: sessionDetailEventCacheKey(workspaceId, sessionId, threadId),
          queryFn: skipToken,
        }))
      : [],
  });
  const scopeThreadIdsRef = useRef(scopeThreadIds);
  scopeThreadIdsRef.current = scopeThreadIds;
  const deltaStore = useMemo(
    () =>
      createSessionDeltaStore((eventId) =>
        sessionId
          ? sessionDetailDeltaFrameById(queryClient, workspaceId, sessionId, scopeThreadIdsRef.current, eventId)
          : undefined,
      ),
    [queryClient, sessionId, workspaceId],
  );
  useEffect(() => () => deltaStore.dispose(), [deltaStore]);
  useEffect(() => {
    deltaStore.flushAll();
  }, [deltaStore, scopeKey]);
  const bump = useCallback(() => {
    deltaStore.flushAll();
    setVersion((value) => value + 1);
  }, [deltaStore]);
  const notifyDelta = useCallback(
    (eventId: string) => {
      deltaStore.markDirty(eventId);
    },
    [deltaStore],
  );
  const appendPrimaryEvents = useCallback(
    (events: QuickstartSessionEvent[]) => {
      if (!sessionId) {
        return;
      }
      let historyChanged = false;
      events.forEach((event) => {
        const result = mergeSessionStreamFrame(queryClient, workspaceId, sessionId, '', event);
        if (result.kind === 'delta') {
          notifyDelta(result.eventId);
        } else if (result.kind === 'history') {
          historyChanged = true;
        }
      });
      if (historyChanged) {
        bump();
      }
    },
    [bump, notifyDelta, queryClient, sessionId, workspaceId],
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
    if (!sessionId || live) return;
    const controller = new AbortController();
    const sync = (mode: 'reset' | 'resume' | 'refresh') =>
      syncSessionEventHistory({ queryClient, sessionId, workspaceId, signal: controller.signal, mode })
        .then(() => {
          if (!controller.signal.aborted) bump();
        })
        .catch((syncError) => {
          if (!controller.signal.aborted) setError(errorMessage(syncError));
        });
    setLoading(true);
    setError(null);
    void sync(refreshKey !== previousRefreshKeyRef.current ? 'reset' : 'resume').finally(() => {
      if (!controller.signal.aborted) setLoading(false);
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
  }, [bump, live, queryClient, refreshKey, sessionId, workspaceId]);

  useEffect(() => {
    if (!sessionId || !live) {
      return;
    }
    let active = true;
    const controller = new AbortController();
    setLoading(true);
    setError(null);
    void runSessionEventStreamLoop({
      queryClient,
      sessionId,
      workspaceId,
      threadId: '',
      signal: controller.signal,
      onCacheChange: bump,
      onDeltaChange: notifyDelta,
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
  }, [bump, live, onPrimaryEvent, queryClient, refreshKey, sessionId, workspaceId]);

  useEffect(() => {
    setChildError(null);
    if (!sessionId || !streamThreadId) {
      setChildLoading(false);
      return;
    }
    const controller = new AbortController();
    setChildLoading(true);
    void runSessionEventStreamLoop({
      queryClient,
      sessionId,
      workspaceId,
      threadId: streamThreadId,
      signal: controller.signal,
      onCacheChange: bump,
      onDeltaChange: notifyDelta,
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
    deltaStore,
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
  onCacheChange: () => void;
  onDeltaChange?: (eventId: string) => void;
  onHistorySynced?: () => void;
  onPrimaryEvent?: (event: QuickstartSessionEvent) => void;
  onConnectionChange?: (connected: boolean) => void;
}) {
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
          const merged = mergeSessionStreamFrame(queryClient, workspaceId, sessionId, threadId, event);
          if (merged.kind === 'delta') {
            if (!threadId) {
              onPrimaryEvent?.(event);
            }
            if (onDeltaChange) {
              onDeltaChange(merged.eventId);
            } else {
              onCacheChange();
            }
            return;
          }
          const incompletePreviewIds = sessionIncompleteStreamEventIds(queryClient, workspaceId, sessionId, threadId);
          if (sessionEventType(event).endsWith('status_idle') && incompletePreviewIds.size) {
            scheduleIdleReconciliation(incompletePreviewIds);
          } else if (!incompletePreviewIds.size) {
            cancelIdleReconciliation();
          }
          if (!threadId) {
            onPrimaryEvent?.(event);
          }
          if (merged.kind === 'history') {
            onCacheChange();
          }
        },
      });
      // Let a completed scan settle, but never hold a closed stream open for a stalled page.
      await Promise.race([historyScan, new Promise<void>((resolve) => window.setTimeout(resolve, 0))]);
      if (historyError) throw historyError;
      throw new Error('Session event stream ended');
    } catch (streamError) {
      attempt.abort(streamError);
      await historyScan;
      cancelIdleReconciliation();
      if (signal.aborted) return;
      cleanupIncompleteSessionStreamEvents(queryClient, workspaceId, sessionId, threadId);
      onCacheChange();
      if (sessionStreamShouldStop(streamError)) throw streamError;
      consecutiveFailures += 1;
      backoff = sessionStreamBackoff(streamError, backoff);
      await sleepWithAbort(Math.max(1000, backoff), signal).catch(() => undefined);
    } finally {
      onConnectionChange?.(false);
      signal.removeEventListener('abort', abortAttempt);
    }
  }
}
