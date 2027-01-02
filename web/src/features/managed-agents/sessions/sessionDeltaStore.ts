import { createContext, useCallback, useContext, useSyncExternalStore } from 'react';
import { type SessionDetailDeltaFrame, type SessionDetailDeltaFrames } from '../types';

export type SessionDeltaStore = {
  subscribe: (eventId: string, listener: () => void) => () => void;
  getSnapshot: (eventId: string) => SessionDetailDeltaFrame | undefined;
  markDirty: (eventId: string) => void;
  flush: () => void;
  flushAll: () => void;
  dispose: () => void;
};

export const SessionDetailDeltaFramesContext = createContext<SessionDetailDeltaFrames>({});
export const SessionDeltaStoreContext = createContext<SessionDeltaStore | null>(null);

function deltaFrameVersion(frame: SessionDetailDeltaFrame | undefined) {
  if (!frame) return '';
  return `${frame.frames.length}`;
}

export function createSessionDeltaStore(
  readFrame: (eventId: string) => SessionDetailDeltaFrame | undefined,
): SessionDeltaStore {
  const listenersById = new Map<string, Set<() => void>>();
  const snapshotsById = new Map<string, SessionDetailDeltaFrame | undefined>();
  const snapshotSignatureById = new Map<string, { message: unknown; count: number }>();
  const dirtyIds = new Set<string>();
  let rafId: number | null = null;
  let timeoutId: ReturnType<typeof setTimeout> | null = null;

  const refreshSnapshot = (eventId: string) => {
    const raw = readFrame(eventId);
    const prevSig = snapshotSignatureById.get(eventId);
    if (!raw) {
      if (prevSig === undefined) return false;
      snapshotSignatureById.delete(eventId);
      snapshotsById.set(eventId, undefined);
      return true;
    }
    const nextCount = raw.frames.length;
    if (prevSig && prevSig.message === raw.message && prevSig.count === nextCount) {
      return false;
    }
    snapshotSignatureById.set(eventId, { message: raw.message, count: nextCount });
    snapshotsById.set(eventId, { message: raw.message, frames: raw.frames });
    return true;
  };

  const notifyIds = (ids: Iterable<string>) => {
    for (const eventId of ids) {
      const changed = refreshSnapshot(eventId);
      if (!changed) continue;
      const listeners = listenersById.get(eventId);
      if (!listeners?.size) continue;
      listeners.forEach((listener) => listener());
    }
  };

  const cancelScheduled = () => {
    if (rafId !== null && typeof window !== 'undefined' && typeof window.cancelAnimationFrame === 'function') {
      window.cancelAnimationFrame(rafId);
      rafId = null;
    }
    if (timeoutId !== null) {
      clearTimeout(timeoutId);
      timeoutId = null;
    }
  };

  const flush = () => {
    cancelScheduled();
    if (!dirtyIds.size) return;
    const ids = [...dirtyIds];
    dirtyIds.clear();
    notifyIds(ids);
  };

  const scheduleFlush = () => {
    if (rafId !== null || timeoutId !== null) return;
    if (typeof window !== 'undefined' && typeof window.requestAnimationFrame === 'function') {
      rafId = window.requestAnimationFrame(() => {
        rafId = null;
        flush();
      });
    } else {
      timeoutId = setTimeout(() => {
        timeoutId = null;
        flush();
      }, 0);
    }
  };

  return {
    subscribe(eventId: string, listener: () => void) {
      let listeners = listenersById.get(eventId);
      if (!listeners) {
        listeners = new Set();
        listenersById.set(eventId, listeners);
      }
      listeners.add(listener);
      return () => {
        const current = listenersById.get(eventId);
        if (!current) return;
        current.delete(listener);
        if (!current.size) {
          listenersById.delete(eventId);
          snapshotsById.delete(eventId);
          snapshotSignatureById.delete(eventId);
        }
      };
    },
    getSnapshot(eventId: string) {
      if (!eventId) return undefined;
      if (!snapshotsById.has(eventId)) {
        refreshSnapshot(eventId);
      }
      return snapshotsById.get(eventId);
    },
    markDirty(eventId: string) {
      if (!eventId) return;
      dirtyIds.add(eventId);
      scheduleFlush();
    },
    flush,
    flushAll() {
      cancelScheduled();
      const ids = new Set<string>(dirtyIds);
      dirtyIds.clear();
      listenersById.forEach((_listeners, eventId) => ids.add(eventId));
      notifyIds(ids);
    },
    dispose() {
      cancelScheduled();
      dirtyIds.clear();
      listenersById.clear();
      snapshotsById.clear();
      snapshotSignatureById.clear();
    },
  };
}

const noopSubscribe = () => () => {};
const noopSnapshot = () => undefined;

export function useSessionDeltaFrame(eventId: string): SessionDetailDeltaFrame | undefined {
  const store = useContext(SessionDeltaStoreContext);
  const fallbackFrames = useContext(SessionDetailDeltaFramesContext);
  const subscribe = useCallback(
    (listener: () => void) => (store && eventId ? store.subscribe(eventId, listener) : noopSubscribe()),
    [eventId, store],
  );
  const getSnapshot = useCallback(
    () => (store && eventId ? store.getSnapshot(eventId) : noopSnapshot()),
    [eventId, store],
  );
  const subscribedFrame = useSyncExternalStore(subscribe, getSnapshot, getSnapshot);
  if (store) {
    return subscribedFrame;
  }
  return eventId ? fallbackFrames[eventId] : undefined;
}

export function sessionDeltaFrameSignature(frame: SessionDetailDeltaFrame | undefined) {
  return deltaFrameVersion(frame);
}
