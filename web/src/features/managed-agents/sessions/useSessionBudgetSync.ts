import { useEffect, useRef, type Dispatch, type RefObject, type SetStateAction } from 'react';
import { nextSessionDetailRequestSequence, retrieveSessionDetailSession } from '../api';
import { type QuickstartSessionEvent, type SessionApiResponse } from '../types';
import { isBudgetReachedError, sessionBudgetState } from '../resources/budget';
import { toRecord } from '../utils';
import { sessionEventProcessedTimestamp } from './sessionTraceModel';

export function isBudgetSyncEventType(type: string) {
  return (
    type === 'session.usage' ||
    type === 'session.status_idle' ||
    type === 'session.updated' ||
    type === 'span.model_request_end'
  );
}

function isBudgetReachedIdleEvent(event: QuickstartSessionEvent | undefined) {
  if (!event || String(event.type) !== 'session.status_idle') {
    return false;
  }
  return toRecord(event.stop_reason)?.type === 'budget_reached';
}

export function useSessionBudgetSync(
  session: SessionApiResponse | null,
  events: QuickstartSessionEvent[],
  workspaceId: string,
  mutationError: string | null,
  setSession: Dispatch<SetStateAction<SessionApiResponse | null>>,
  serverSnapshotUpdatedAtMs?: number | null,
  onServerSnapshot?: (updatedAtMs: number) => void,
  eventSequenceByKeyRef?: RefObject<Map<string, number>>,
) {
  const sessionId = session?.id;
  const budgetKey = JSON.stringify(session?.budget);
  const latest = events
    .slice()
    .reverse()
    .find((event) => isBudgetSyncEventType(String(event.type)));
  const eventKey = latest ? JSON.stringify(latest) : '';
  const latestProcessedAtMs = latest ? sessionEventProcessedTimestamp(latest) : 0;
  const budget = session ? sessionBudgetState(session) : null;
  const budgetReached = Boolean(budget?.reached);
  const needsBudgetReachedRefresh = isBudgetReachedIdleEvent(latest) && !budgetReached;
  const snapshotAtMs =
    serverSnapshotUpdatedAtMs !== undefined
      ? serverSnapshotUpdatedAtMs
      : session?.updated_at
        ? Date.parse(session.updated_at)
        : NaN;
  const snapshotAtMsRef = useRef<number | null>(
    typeof snapshotAtMs === 'number' && Number.isFinite(snapshotAtMs) ? snapshotAtMs : null,
  );
  snapshotAtMsRef.current = typeof snapshotAtMs === 'number' && Number.isFinite(snapshotAtMs) ? snapshotAtMs : null;
  const alreadyCoveredBySnapshot =
    !needsBudgetReachedRefresh &&
    latestProcessedAtMs > 0 &&
    typeof snapshotAtMs === 'number' &&
    Number.isFinite(snapshotAtMs) &&
    latestProcessedAtMs <= snapshotAtMs;
  const rejected = isBudgetReachedError(mutationError);
  useEffect(() => {
    if (!sessionId || !budgetKey || budgetKey === 'null' || (!rejected && (!eventKey || alreadyCoveredBySnapshot))) {
      return;
    }
    let active = true;
    const recordedSequence = eventKey ? eventSequenceByKeyRef?.current?.get(eventKey) : undefined;
    const minSequence = rejected
      ? nextSessionDetailRequestSequence()
      : (recordedSequence ?? nextSessionDetailRequestSequence());
    void retrieveSessionDetailSession(sessionId, workspaceId, { minSequence })
      .then((updated) => {
        if (!active) return;
        const updatedMs = updated.updated_at ? Date.parse(updated.updated_at) : NaN;
        const knownSnapshotMs = snapshotAtMsRef.current;
        if (Number.isFinite(updatedMs) && knownSnapshotMs !== null && updatedMs < knownSnapshotMs) {
          return;
        }
        if (Number.isFinite(updatedMs)) {
          onServerSnapshot?.(updatedMs);
        }
        setSession((current) =>
          current?.id === sessionId ? { ...current, usage: updated.usage, budget: updated.budget } : current,
        );
      })
      .catch(() => undefined);
    return () => {
      active = false;
    };
  }, [
    alreadyCoveredBySnapshot,
    sessionId,
    workspaceId,
    budgetKey,
    eventKey,
    eventSequenceByKeyRef,
    onServerSnapshot,
    rejected,
    setSession,
  ]);
  return { budget, budgetReached };
}
