import { useEffect, useRef, useState } from 'react';
import type { SessionApiResponse } from '../types';
import { sessionStatusIsLive } from './sessionDetailModel';

const FILE_SETTLE_WINDOW_MS = 30_000;
const RUNNING_FILE_POLL_INTERVAL_MS = 3_000;
export const FILE_SETTLE_BACKOFF_STEPS_MS = [1_500, 4_000, 8_000, 15_000] as const;
const FILE_SETTLE_STEP_BUFFER_MS = 500;

function isTerminalSessionStatus(status: string | undefined) {
  const normalized = status?.toLowerCase();
  return normalized === 'terminated' || normalized === 'deleted';
}

function readDocumentHidden() {
  return typeof document !== 'undefined' && document.hidden;
}

export function useSessionFileRefreshInterval(session: SessionApiResponse | null, workspaceId: string) {
  const scope = `${workspaceId}:${session?.id ?? ''}`;
  const running = Boolean(session && sessionStatusIsLive(session.status) && !session.archived_at);
  const archived = Boolean(session?.archived_at);
  const terminal = isTerminalSessionStatus(session?.status);
  const sessionId = session?.id;
  const updatedAt = session?.updated_at;
  const previousRef = useRef<{ scope: string; running: boolean } | null>(null);
  const [settlingState, setSettlingState] = useState<{ scope: string; step: number } | null>(null);
  const [hidden, setHidden] = useState(readDocumentHidden);

  useEffect(() => {
    if (typeof document === 'undefined') return;
    const handleVisibilityChange = () => setHidden(document.hidden);
    document.addEventListener('visibilitychange', handleVisibilityChange);
    return () => document.removeEventListener('visibilitychange', handleVisibilityChange);
  }, []);

  useEffect(() => {
    const previous = previousRef.current;
    previousRef.current = { scope, running };
    setSettlingState(null);
    if (!sessionId || archived || terminal || running) return;
    const age = Date.now() - Date.parse(updatedAt ?? '');
    const justFinished = previous?.scope === scope && previous.running;
    if (!justFinished && !(age >= 0 && age < FILE_SETTLE_WINDOW_MS)) return;
    setSettlingState({ scope, step: 0 });
    let step = 0;
    let timer: number | null = null;
    const scheduleNext = () => {
      const delay = FILE_SETTLE_BACKOFF_STEPS_MS[step];
      if (delay === undefined) {
        setSettlingState(null);
        return;
      }
      timer = window.setTimeout(() => {
        step += 1;
        if (step >= FILE_SETTLE_BACKOFF_STEPS_MS.length) {
          setSettlingState(null);
          return;
        }
        setSettlingState({ scope, step });
        scheduleNext();
      }, delay + FILE_SETTLE_STEP_BUFFER_MS);
    };
    scheduleNext();
    return () => {
      if (timer !== null) window.clearTimeout(timer);
    };
  }, [scope, sessionId, running, archived, terminal, updatedAt]);

  if (!sessionId || archived || terminal || hidden) return false;
  if (running) return RUNNING_FILE_POLL_INTERVAL_MS;
  if (settlingState?.scope === scope) {
    return FILE_SETTLE_BACKOFF_STEPS_MS[settlingState.step] ?? false;
  }
  return false;
}
