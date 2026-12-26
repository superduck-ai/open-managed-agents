import { useEffect, useState } from 'react';

export const RUNNING_TOOL_ELAPSED_THRESHOLD_MS = 3000;

export function resolveRunningToolElapsedMs(
  startedAtMs: number | undefined,
  active: boolean,
  nowMs: number,
): number | undefined {
  if (!active || !startedAtMs || !Number.isFinite(startedAtMs)) {
    return undefined;
  }
  const elapsed = Math.max(0, nowMs - startedAtMs);
  return elapsed >= RUNNING_TOOL_ELAPSED_THRESHOLD_MS ? elapsed : undefined;
}

export function useRunningToolElapsedMs(startedAtMs: number | undefined, active: boolean): number | undefined {
  const [nowMs, setNowMs] = useState(() => Date.now());

  useEffect(() => {
    if (!active) {
      return;
    }
    setNowMs(Date.now());
    const timer = window.setInterval(() => {
      setNowMs(Date.now());
    }, 1000);
    return () => {
      window.clearInterval(timer);
    };
  }, [active]);

  return resolveRunningToolElapsedMs(startedAtMs, active, nowMs);
}
