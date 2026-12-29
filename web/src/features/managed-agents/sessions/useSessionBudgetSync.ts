import { useEffect, type Dispatch, type SetStateAction } from 'react';
import { retrieveSessionDetailSession } from '../api';
import { type QuickstartSessionEvent, type SessionApiResponse } from '../types';
import { isBudgetReachedError, sessionBudgetState } from '../resources/budget';
import { sessionEventProcessedTimestamp } from './sessionTraceModel';

export function useSessionBudgetSync(
  session: SessionApiResponse | null,
  events: QuickstartSessionEvent[],
  workspaceId: string,
  mutationError: string | null,
  setSession: Dispatch<SetStateAction<SessionApiResponse | null>>,
) {
  const sessionId = session?.id;
  const budgetKey = JSON.stringify(session?.budget);
  const latest = events
    .slice()
    .reverse()
    .find((event) =>
      ['session.usage', 'session.status_idle', 'session.updated', 'span.model_request_end'].includes(
        String(event.type),
      ),
    );
  const eventKey = latest ? JSON.stringify(latest) : '';
  const latestProcessedAtMs = latest ? sessionEventProcessedTimestamp(latest) : 0;
  const sessionUpdatedAtMs = session?.updated_at ? Date.parse(session.updated_at) : NaN;
  const alreadyCoveredBySnapshot =
    latestProcessedAtMs > 0 && Number.isFinite(sessionUpdatedAtMs) && latestProcessedAtMs <= sessionUpdatedAtMs;
  const rejected = isBudgetReachedError(mutationError);
  useEffect(() => {
    if (!sessionId || !budgetKey || budgetKey === 'null' || (!rejected && (!eventKey || alreadyCoveredBySnapshot))) {
      return;
    }
    let active = true;
    void retrieveSessionDetailSession(sessionId, workspaceId)
      .then((updated) => {
        if (!active) return;
        setSession((current) =>
          current?.id === sessionId ? { ...current, usage: updated.usage, budget: updated.budget } : current,
        );
      })
      .catch(() => undefined);
    return () => {
      active = false;
    };
  }, [alreadyCoveredBySnapshot, sessionId, workspaceId, budgetKey, eventKey, rejected, setSession]);
  const budget = session ? sessionBudgetState(session) : null;
  return { budget, budgetReached: Boolean(budget?.reached) };
}
