import { trajectoryPage, type QueryScope, type TrajectoryPage, type TrajectoryTarget } from '../api';

function isDocumentHidden() {
  return typeof document !== 'undefined' && document.visibilityState === 'hidden';
}

export function pollTrajectory(
  scope: QueryScope,
  target: TrajectoryTarget,
  signal: AbortSignal,
  onPage: (page: TrajectoryPage) => void,
  onFailure: (stopped: boolean) => void,
) {
  let after = -1;
  let failures = 0;
  let segment = target.segment;
  let timer: ReturnType<typeof setTimeout> | undefined;
  let inFlight = false;
  let stopped = false;

  const isInactive = () => stopped || signal.aborted;

  const clearTimer = () => {
    if (timer !== undefined) {
      clearTimeout(timer);
      timer = undefined;
    }
  };

  const scheduleNext = () => {
    if (isInactive() || failures >= 3 || isDocumentHidden()) return;
    timer = setTimeout(
      () => {
        timer = undefined;
        void poll();
      },
      failures ? 1000 * 2 ** failures : 1000,
    );
  };

  const poll = async () => {
    if (isInactive() || inFlight || isDocumentHidden()) return;
    inFlight = true;
    try {
      let more = true;
      while (more && !isInactive() && !isDocumentHidden()) {
        const page = await trajectoryPage(scope, { ...target, segment }, after, signal);
        if (isInactive()) return;
        segment ||= page.segment || undefined;
        onPage(page);
        after = page.next_seq;
        more = page.has_more;
        failures = 0;
      }
    } catch {
      if (isInactive()) return;
      failures++;
      onFailure(failures >= 3);
    } finally {
      inFlight = false;
    }
    scheduleNext();
  };

  const onVisibilityChange = () => {
    if (isInactive()) return;
    if (isDocumentHidden()) {
      clearTimer();
      return;
    }
    if (!inFlight && timer === undefined && failures < 3) {
      void poll();
    }
  };

  const cleanup = () => {
    stopped = true;
    clearTimer();
    if (typeof document !== 'undefined') {
      document.removeEventListener('visibilitychange', onVisibilityChange);
    }
    signal.removeEventListener('abort', cleanup);
  };

  if (typeof document !== 'undefined') {
    document.addEventListener('visibilitychange', onVisibilityChange);
  }
  signal.addEventListener('abort', cleanup, { once: true });
  if (!isDocumentHidden()) {
    void poll();
  }
  return cleanup;
}
