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

export function createSessionDeltaStore(
  readFrame: (eventId: string) => SessionDetailDeltaFrame | undefined,
): SessionDeltaStore {
  const listenersById = new Map<string, Set<() => void>>();
  const snapshotsById = new Map<string, { frame: SessionDetailDeltaFrame; count: number }>();
  const dirtyIds = new Set<string>();
  let rafId: number | null = null;
  let timeoutId: ReturnType<typeof setTimeout> | null = null;

  const refreshSnapshot = (eventId: string) => {
    const raw = readFrame(eventId);
    const prev = snapshotsById.get(eventId);
    if (!raw) {
      if (!prev) return false;
      snapshotsById.delete(eventId);
      return true;
    }
    const nextCount = raw.frames.length;
    if (prev && prev.frame.message === raw.message && prev.count === nextCount) {
      return false;
    }
    snapshotsById.set(eventId, { frame: { message: raw.message, frames: raw.frames }, count: nextCount });
    return true;
  };

  const notifyIds = (ids: Iterable<string>) => {
    for (const eventId of ids) {
      const listeners = listenersById.get(eventId);
      if (!listeners?.size) {
        snapshotsById.delete(eventId);
        continue;
      }
      if (!refreshSnapshot(eventId)) continue;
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
          dirtyIds.delete(eventId);
        }
      };
    },
    getSnapshot(eventId: string) {
      if (!eventId) return undefined;
      if (!snapshotsById.has(eventId)) {
        refreshSnapshot(eventId);
      }
      return snapshotsById.get(eventId)?.frame;
    },
    markDirty(eventId: string) {
      if (!eventId) return;
      if (!listenersById.has(eventId)) {
        snapshotsById.delete(eventId);
        return;
      }
      dirtyIds.add(eventId);
      scheduleFlush();
    },
    flush,
    flushAll() {
      cancelScheduled();
      dirtyIds.clear();
      notifyIds([...listenersById.keys()]);
    },
    dispose() {
      cancelScheduled();
      dirtyIds.clear();
      listenersById.clear();
      snapshotsById.clear();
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
