import { createContext, useCallback, useContext, useSyncExternalStore } from 'react';
import type { SessionEventListEntry } from '../types';
import { sessionEventEntryMatchesSelectedId } from './sessionDetailModel';

export type SessionHoverStore = {
  subscribe: (listener: () => void) => () => void;
  getSnapshot: () => string | null;
  setHovered: (eventId: string | null) => void;
};

export const SessionHoverStoreContext = createContext<SessionHoverStore | null>(null);

export function createSessionHoverStore(): SessionHoverStore {
  let current: string | null = null;
  const listeners = new Set<() => void>();
  return {
    subscribe: (listener) => {
      listeners.add(listener);
      return () => {
        listeners.delete(listener);
      };
    },
    getSnapshot: () => current,
    setHovered: (eventId) => {
      if (current === eventId) return;
      current = eventId;
      listeners.forEach((listener) => listener());
    },
  };
}

export function useSessionHoveredEventId(fallback?: string | null): string | null {
  const store = useContext(SessionHoverStoreContext);
  const subscribe = useCallback((listener: () => void) => (store ? store.subscribe(listener) : () => {}), [store]);
  const getSnapshot = useCallback(() => (store ? store.getSnapshot() : null), [store]);
  const storeValue = useSyncExternalStore(subscribe, getSnapshot, getSnapshot);
  return store ? storeValue : (fallback ?? null);
}

export function useSessionHoverSetter(fallback?: (eventId: string | null) => void) {
  const store = useContext(SessionHoverStoreContext);
  return useCallback(
    (eventId: string | null) => {
      if (store) {
        store.setHovered(eventId);
        return;
      }
      fallback?.(eventId);
    },
    [fallback, store],
  );
}

export function useSessionEntryIsHovered(
  entry: SessionEventListEntry,
  fallbackHoveredEventId?: string | null,
): boolean {
  const store = useContext(SessionHoverStoreContext);
  const subscribe = useCallback((listener: () => void) => (store ? store.subscribe(listener) : () => {}), [store]);
  const getSnapshot = useCallback(
    () => (store ? sessionEventEntryMatchesSelectedId(entry, store.getSnapshot()) : false),
    [entry, store],
  );
  const storeHovered = useSyncExternalStore(subscribe, getSnapshot, getSnapshot);
  return store ? storeHovered : sessionEventEntryMatchesSelectedId(entry, fallbackHoveredEventId ?? null);
}
