import { type Dispatch, type SetStateAction, useCallback, useEffect, useEffectEvent, useRef } from 'react';
import {
  listAllSessionThreads,
  refreshAllSessionThreads,
  SESSION_DETAIL_CHILD_REFETCH_INTERVAL_MS,
  sessionThreadListSignature,
} from '../api';
import { type QuickstartSessionEvent, type SessionApiResponse, type SessionThreadApiResponse } from '../types';
import { errorMessage } from '../utils';
import {
  sessionEventThreadId,
  sessionShouldStreamEvents,
  sessionStatusFromEventType,
  sessionStatusIsLive,
} from './sessionDetailModel';
import { SESSION_MAIN_LANE_ID } from './sessionTimeline';
import { sessionEventKey, sessionEventType } from './sessionTraceModel';

function syncSessionThreadsList(
  sessionId: string,
  workspaceId: string,
  setThreads: Dispatch<SetStateAction<SessionThreadApiResponse[]>>,
  isActive: () => boolean,
  onError: (message: string | null) => void,
  fresh = false,
  onSettled?: (succeeded: boolean) => void,
) {
  const load = fresh
    ? refreshAllSessionThreads(sessionId, workspaceId, isActive)
    : listAllSessionThreads(sessionId, workspaceId);
  void load
    .then((threadsPage) => {
      if (!threadsPage || !isActive()) {
        return;
      }
      onError(null);
      const nextThreads = threadsPage.data ?? [];
      setThreads((currentThreads) =>
        sessionThreadListSignature(currentThreads) === sessionThreadListSignature(nextThreads)
          ? currentThreads
          : nextThreads,
      );
      onSettled?.(true);
    })
    .catch((error: unknown) => {
      if (isActive()) {
        onError(errorMessage(error));
        onSettled?.(false);
      }
    });
}

function findThreadHistoryDisagreements(
  events: QuickstartSessionEvent[],
  threads: SessionThreadApiResponse[],
  handled: ReadonlySet<string>,
  pending: ReadonlySet<string>,
) {
  const knownStatusById = new Map(threads.map((thread) => [thread.id, (thread.status ?? '').toLowerCase()]));
  const latestStatusByThreadId = new Map<string, { status: string; eventId: string }>();
  const disagreements = new Set<string>();
  for (const event of events) {
    const type = sessionEventType(event);
    const threadId = sessionEventThreadId(event);
    if (!threadId || threadId === SESSION_MAIN_LANE_ID) continue;
    if (type === 'session.thread_created' && !knownStatusById.has(threadId)) {
      disagreements.add(`${threadId}:missing`);
    } else if (type.startsWith('session.thread_status_')) {
      const status = sessionStatusFromEventType(type.replace('session.thread_status_', 'session.status_'));
      if (status)
        latestStatusByThreadId.set(threadId, { status: status.toLowerCase(), eventId: sessionEventKey(event) });
    }
  }
  for (const [threadId, { status, eventId }] of latestStatusByThreadId) {
    const knownStatus = knownStatusById.get(threadId);
    if (knownStatus === undefined) disagreements.add(`${threadId}:missing`);
    else if (knownStatus !== status) disagreements.add(`${threadId}:status:${eventId}`);
  }
  return [...disagreements].filter((key) => !handled.has(key) && !pending.has(key));
}

export function useTimedSessionThreadRefresh({
  sessionId,
  workspaceId,
  pageVisible,
  setThreads,
  onError,
}: {
  sessionId: string | null;
  workspaceId: string;
  pageVisible: boolean;
  setThreads: Dispatch<SetStateAction<SessionThreadApiResponse[]>>;
  onError: (message: string | null) => void;
}) {
  const timerRef = useRef<number | null>(null);
  const generationRef = useRef(0);
  const pendingKeysRef = useRef(new Set<string>());
  const handledKeysRef = useRef(new Set<string>());

  const clearTimer = useCallback(() => {
    if (timerRef.current !== null) {
      window.clearTimeout(timerRef.current);
      timerRef.current = null;
    }
    pendingKeysRef.current.clear();
  }, []);

  useEffect(() => {
    return () => {
      generationRef.current += 1;
      clearTimer();
    };
  }, [clearTimer, pageVisible, sessionId, workspaceId]);

  const scheduleRefresh = useCallback(
    (keys?: string[]) => {
      if (!sessionId || !pageVisible) {
        return;
      }
      keys?.forEach((key) => pendingKeysRef.current.add(key));
      if (timerRef.current !== null) {
        return;
      }
      const generation = generationRef.current;
      timerRef.current = window.setTimeout(() => {
        timerRef.current = null;
        const batchKeys = [...pendingKeysRef.current];
        syncSessionThreadsList(
          sessionId,
          workspaceId,
          setThreads,
          () => generationRef.current === generation,
          onError,
          true,
          (succeeded) => {
            batchKeys.forEach((key) => {
              if (succeeded) handledKeysRef.current.add(key);
              pendingKeysRef.current.delete(key);
            });
          },
        );
      }, 600);
    },
    [onError, pageVisible, sessionId, setThreads, workspaceId],
  );

  return { clearTimer, handledKeysRef, pendingKeysRef, scheduleRefresh };
}

export function useHistoryThreadReconcile({
  metadataLoaded,
  sessionId,
  pageVisible,
  workspaceId,
  refreshKey,
  events,
  threads,
  handledKeysRef,
  pendingKeysRef,
  scheduleRefresh,
}: {
  metadataLoaded: boolean;
  sessionId: string | null;
  pageVisible: boolean;
  workspaceId: string;
  refreshKey: number;
  events: QuickstartSessionEvent[];
  threads: SessionThreadApiResponse[];
  handledKeysRef: { current: Set<string> };
  pendingKeysRef: { current: Set<string> };
  scheduleRefresh: (keys?: string[]) => void;
}) {
  const scopeKey = `${workspaceId}:${sessionId ?? ''}:${refreshKey}`;
  const scopeRef = useRef(scopeKey);
  useEffect(() => {
    if (scopeRef.current !== scopeKey) {
      scopeRef.current = scopeKey;
      handledKeysRef.current.clear();
      pendingKeysRef.current.clear();
    }
    if (!metadataLoaded || !sessionId || !pageVisible) return;
    const disagreements = findThreadHistoryDisagreements(
      events,
      threads,
      handledKeysRef.current,
      pendingKeysRef.current,
    );
    if (!disagreements.length) return;
    scheduleRefresh(disagreements);
  }, [
    events,
    handledKeysRef,
    metadataLoaded,
    pageVisible,
    pendingKeysRef,
    scheduleRefresh,
    scopeKey,
    sessionId,
    threads,
  ]);
}

export function useSessionThreadSync({
  session,
  workspaceId,
  pageVisible,
  setThreads,
  onError,
}: {
  session: SessionApiResponse | null;
  workspaceId: string;
  pageVisible: boolean;
  setThreads: Dispatch<SetStateAction<SessionThreadApiResponse[]>>;
  onError: (message: string | null) => void;
}) {
  const sessionId = session?.id ?? null;
  const live = Boolean(session && !session.archived_at && sessionStatusIsLive(session.status));
  const shouldStreamEvents = useEffectEvent(() => sessionShouldStreamEvents(session));
  const wasVisibleRef = useRef(pageVisible);

  useEffect(() => {
    const wasVisible = wasVisibleRef.current;
    wasVisibleRef.current = pageVisible;
    if (!sessionId || !shouldStreamEvents() || !pageVisible || wasVisible) {
      return;
    }
    let active = true;
    syncSessionThreadsList(sessionId, workspaceId, setThreads, () => active, onError, true);
    return () => {
      active = false;
    };
  }, [onError, pageVisible, sessionId, setThreads, workspaceId]);

  useEffect(() => {
    if (!sessionId || !live || !pageVisible) {
      return;
    }
    let active = true;
    const interval = window.setInterval(
      () => syncSessionThreadsList(sessionId, workspaceId, setThreads, () => active, onError),
      SESSION_DETAIL_CHILD_REFETCH_INTERVAL_MS,
    );
    return () => {
      active = false;
      window.clearInterval(interval);
    };
  }, [live, onError, pageVisible, sessionId, setThreads, workspaceId]);
}
