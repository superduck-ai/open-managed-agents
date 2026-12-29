import { afterEach, expect, spyOn, test } from 'bun:test';
import { resetTestDom } from '../../../test/setup';
import type { SessionApiResponse } from '../types';
import { FILE_SETTLE_BACKOFF_STEPS_MS, useSessionFileRefreshInterval } from './useSessionFileRefreshInterval';

const { act, cleanup, renderHook } = await import('@testing-library/react');
let timerSpy: ReturnType<typeof spyOn> | undefined;
let clearSpy: ReturnType<typeof spyOn> | undefined;

afterEach(() => {
  cleanup();
  timerSpy?.mockRestore();
  clearSpy?.mockRestore();
  Object.defineProperty(document, 'hidden', { configurable: true, value: false });
});

function session(status: string, extra: Partial<SessionApiResponse> = {}) {
  return { id: 'session', status, resources: [], ...extra } as SessionApiResponse;
}

test('backs off post-run refresh across stepped intervals and stops without extending on resource updates', () => {
  resetTestDom();
  const callbacks: Array<() => void> = [];
  const original = window.setTimeout;
  timerSpy = spyOn(window, 'setTimeout').mockImplementation((handler, timeout, ...args) => {
    if (typeof timeout === 'number' && timeout >= 2_000) {
      callbacks.push(handler as () => void);
      return 987650 + callbacks.length;
    }
    return original(handler, timeout, ...args);
  });
  const hook = renderHook(({ current }) => useSessionFileRefreshInterval(current, 'workspace'), {
    initialProps: { current: session('running') },
  });
  expect(hook.result.current).toBe(3000);
  hook.rerender({ current: session('idle') });
  expect(hook.result.current).toBe(FILE_SETTLE_BACKOFF_STEPS_MS[0]);
  hook.rerender({ current: session('idle', { resources: [{ type: 'file', file_id: 'late' }] }) });
  expect(callbacks).toHaveLength(1);
  for (let step = 1; step < FILE_SETTLE_BACKOFF_STEPS_MS.length; step += 1) {
    act(() => callbacks[step - 1]?.());
    expect(hook.result.current).toBe(FILE_SETTLE_BACKOFF_STEPS_MS[step]);
  }
  act(() => callbacks[FILE_SETTLE_BACKOFF_STEPS_MS.length - 1]?.());
  expect(hook.result.current).toBe(false);
});

test('does not poll old idle or terminal sessions, catches recently completed sessions, and pauses when hidden', () => {
  resetTestDom();
  const old = renderHook(() =>
    useSessionFileRefreshInterval(session('idle', { updated_at: '2025-01-01T00:00:00Z' }), 'workspace'),
  );
  expect(old.result.current).toBe(false);
  const terminated = renderHook(() =>
    useSessionFileRefreshInterval(session('terminated', { updated_at: new Date().toISOString() }), 'workspace'),
  );
  expect(terminated.result.current).toBe(false);
  const completed = session('idle', { updated_at: new Date().toISOString() });
  const recent = renderHook(() => useSessionFileRefreshInterval(completed, 'workspace'));
  expect(recent.result.current).toBe(FILE_SETTLE_BACKOFF_STEPS_MS[0]);
  Object.defineProperty(document, 'hidden', { configurable: true, value: true });
  act(() => {
    document.dispatchEvent(new window.Event('visibilitychange'));
  });
  expect(recent.result.current).toBe(false);
  Object.defineProperty(document, 'hidden', { configurable: true, value: false });
  act(() => {
    document.dispatchEvent(new window.Event('visibilitychange'));
  });
  expect(recent.result.current).toBe(FILE_SETTLE_BACKOFF_STEPS_MS[0]);
});

test('cleans up the refresh window on scope changes, archival and unmount', () => {
  resetTestDom();
  clearSpy = spyOn(window, 'clearTimeout');
  const hook = renderHook(({ current, workspaceId }) => useSessionFileRefreshInterval(current, workspaceId), {
    initialProps: { current: session('running'), workspaceId: 'first' },
  });
  hook.rerender({ current: session('idle'), workspaceId: 'first' });
  expect(hook.result.current).toBe(FILE_SETTLE_BACKOFF_STEPS_MS[0]);
  hook.rerender({ current: session('idle'), workspaceId: 'second' });
  expect(hook.result.current).toBe(false);
  expect(clearSpy).toHaveBeenCalled();
  hook.rerender({ current: session('running'), workspaceId: 'second' });
  hook.rerender({ current: session('idle'), workspaceId: 'second' });
  expect(hook.result.current).toBe(FILE_SETTLE_BACKOFF_STEPS_MS[0]);
  hook.rerender({ current: session('idle', { archived_at: new Date().toISOString() }), workspaceId: 'second' });
  expect(hook.result.current).toBe(false);
  hook.unmount();
});
