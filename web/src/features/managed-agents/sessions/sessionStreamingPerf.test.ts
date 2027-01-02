import { afterEach, describe, expect, test } from 'bun:test';
import { createElement, StrictMode } from 'react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { resetTestDom } from '../../../test/setup';
import {
  mergeSessionEventCache,
  mergeSessionStreamFrame,
  sessionDeltaFrameDeltaCount,
  sessionDetailDeltaFrameById,
  sessionDetailDeltaFrames,
  sessionDetailEventCacheKey,
  sessionDetailScopeEvents,
  sessionIncompleteStreamEventIds,
  syncSessionEventHistory,
} from '../api';
import { type QuickstartSessionEvent, type SessionTimelineItem, type SessionTimelineLane } from '../types';
import { createSessionDeltaStore, SessionDeltaStoreContext, useSessionDeltaFrame } from './sessionDeltaStore';
import { runSessionEventStreamLoop, useSessionDetailEventData } from './sessionDetailData';
import {
  registerSessionScrollToEntry,
  scrollSessionEntryIntoView,
  sessionDetailEventCopyPayload,
} from './sessionDetailModel';
import {
  buildSessionTimelineIdleWindows,
  buildSessionTimelineMessageLinks,
  buildTimelineTicks,
  pickTimelineTickAtClientX,
  scrollSessionEntryToOffset,
  visibleSessionEntryIds,
} from './sessionTimeline';
import { SessionTimelineTickCanvas, shouldUseTimelineCanvas } from './sessionTimelineCanvas';
import { buildSessionEventEntries } from './sessionTraceModel';
import { buildSessionTranscriptBlocks } from './sessionTranscriptModel';

const { act, cleanup, render, waitFor } = await import('@testing-library/react');

const originalFetch = globalThis.fetch;

afterEach(() => {
  cleanup();
  globalThis.fetch = originalFetch;
});

function buildHistoryFixture(count: number, baseMs = Date.parse('2026-10-14T06:00:00Z')): QuickstartSessionEvent[] {
  const events: QuickstartSessionEvent[] = [];
  let t = baseMs;
  let turn = 0;
  while (events.length < count) {
    turn += 1;
    const reqStart = `sevt_req_${turn}`;
    const thinkId = `sevt_think_${turn}`;
    const toolId = `sevt_tool_${turn}`;
    const msgId = `sevt_msg_${turn}`;
    events.push(
      {
        id: `sevt_user_${turn}`,
        type: 'user.message',
        processed_at: new Date(t).toISOString(),
        content: [{ type: 'text', text: `Question ${turn}` }],
      },
      { id: reqStart, type: 'span.model_request_start', processed_at: new Date(t + 100).toISOString() },
      {
        id: thinkId,
        type: 'agent.thinking',
        processed_at: new Date(t + 200).toISOString(),
        content: [{ type: 'thinking', thinking: `Reasoning ${turn}` }],
      },
      {
        id: toolId,
        type: 'agent.tool_use',
        name: 'bash',
        processed_at: new Date(t + 300).toISOString(),
        input: { command: `echo ${turn}` },
      },
      {
        id: `sevt_tool_res_${turn}`,
        type: 'agent.tool_result',
        tool_use_id: toolId,
        processed_at: new Date(t + 400).toISOString(),
        content: [{ type: 'text', text: `${turn}` }],
      },
      {
        id: msgId,
        type: 'agent.message',
        processed_at: new Date(t + 500).toISOString(),
        content: [{ type: 'text', text: `Answer ${turn}` }],
      },
      {
        id: `sevt_req_end_${turn}`,
        type: 'span.model_request_end',
        model_request_start_id: reqStart,
        event_ids: [thinkId, toolId, msgId],
        processed_at: new Date(t + 600).toISOString(),
      },
    );
    t += 1_000;
  }
  return events.slice(0, count);
}

function timelineItem(
  id: string,
  type: SessionTimelineItem['type'],
  processedAtMs: number,
  durationMs = 0,
  extra: Partial<SessionTimelineItem> = {},
): SessionTimelineItem {
  return {
    id,
    rowId: `r_${id}`,
    type,
    label: id,
    preview: id,
    relativeTime: '0s',
    processedAtMs,
    durationMs,
    ...extra,
  };
}

function bruteForceTimelineTicks(lanes: SessionTimelineLane[], nowMs: number, trackWidthPx: number) {
  const flattened = lanes
    .flatMap((lane) => lane.items.map((item) => ({ ...item, lane })))
    .filter((item) => Number.isFinite(item.processedAtMs) && item.processedAtMs > 0);
  if (!flattened.length) return [];
  const durations = flattened.map((item) =>
    Math.max(0, item.durationMs ?? 0, item.open ? nowMs - item.processedAtMs : 0),
  );
  const domainStart = Math.min(...flattened.map((item) => item.processedAtMs));
  const domainEnd = Math.max(
    domainStart + 10_000,
    ...flattened.map((item, index) => item.processedAtMs + durations[index]),
  );
  const points = [
    ...new Set([
      domainStart,
      domainEnd,
      ...flattened.flatMap((item, index) => [item.processedAtMs, item.processedAtMs + durations[index]]),
    ]),
  ].sort((a, b) => a - b);
  const spans = points.slice(1).map((point, index) => point - points[index]);
  const idleRanges = flattened.flatMap((item, index) =>
    item.type === 'status_idle' && durations[index] > 0
      ? [[item.processedAtMs, item.processedAtMs + durations[index]] as const]
      : [],
  );
  const activeRanges = flattened.flatMap((item, index) =>
    item.type !== 'status_idle' && durations[index] > 0
      ? [[item.processedAtMs, item.processedAtMs + durations[index]] as const]
      : [],
  );
  const idleSpans = spans.map((span, index) => {
    const midpoint = points[index] + span / 2;
    const insideIdle = idleRanges.some(([start, end]) => start < midpoint && midpoint < end);
    const insideActive = activeRanges.some(([start, end]) => start < midpoint && midpoint < end);
    return insideIdle && !insideActive;
  });
  const fixedIdleWidth = 11;
  const activeDuration = spans.reduce((total, span, index) => total + (idleSpans[index] ? 0 : span), 0);
  const innerWidth = Math.max(1, trackWidthPx * 0.98);
  const activeWidth = Math.max(1, innerWidth - idleSpans.filter(Boolean).length * fixedIdleWidth);
  const activePxPerMs = activeWidth / Math.max(1, activeDuration);
  const offsetByMs = new Map<number, number>([[points[0], 0]]);
  let total = 0;
  spans.forEach((span, index) => {
    total += idleSpans[index] ? fixedIdleWidth : span * activePxPerMs;
    offsetByMs.set(points[index + 1], total);
  });
  const resolvedTotal = Math.max(1, total);
  const minWidthPct = (3 / trackWidthPx) * 100;
  return flattened.map((item, index) => {
    const startOffset = offsetByMs.get(item.processedAtMs) ?? 0;
    const endOffset = offsetByMs.get(item.processedAtMs + durations[index]) ?? startOffset;
    let leftPct = 1 + (startOffset / resolvedTotal) * 98;
    let widthPct = Math.min(98, Math.max(minWidthPct, ((endOffset - startOffset) / resolvedTotal) * 98));
    const overflow = leftPct + widthPct - 99;
    if (overflow > 0) {
      const shrink = Math.min(widthPct - minWidthPct, overflow);
      widthPct -= shrink;
      leftPct -= overflow - shrink;
    }
    return {
      id: item.id,
      leftPct: Math.max(1, Math.min(99 - widthPct, leftPct)),
      widthPct,
    };
  });
}

describe('session streaming performance and algorithmic invariants', () => {
  test('pure event_delta frames isolate history bumps and notify only subscribed event listeners', async () => {
    const queryClient = new QueryClient();
    const workspaceId = 'ws_perf';
    const sessionId = 'sesn_perf_1';
    const history = buildHistoryFixture(1000);
    const controller = new AbortController();
    const deltaIds: string[] = [];
    let historyBumps = 0;
    let historyBumpsDuringDeltas = 0;
    let inDeltaBurst = false;

    const deltaStore = createSessionDeltaStore((eventId) =>
      sessionDetailDeltaFrameById(queryClient, workspaceId, sessionId, [''], eventId),
    );
    let activeNotifications = 0;
    let unrelatedNotifications = 0;
    const unsubActive = deltaStore.subscribe('sevt_live_msg', () => {
      activeNotifications += 1;
    });
    const unsubUnrelated = deltaStore.subscribe('sevt_msg_1', () => {
      unrelatedNotifications += 1;
    });

    const frame = (event: object) => `data: ${JSON.stringify(event)}\n\n`;
    const encoder = new TextEncoder();
    let streamCtrl: ReadableStreamDefaultController<Uint8Array> | undefined;

    globalThis.fetch = async (input, init) => {
      const url = String(input);
      if (url.includes('/stream?')) {
        return new Response(
          new ReadableStream<Uint8Array>({
            start(current) {
              streamCtrl = current;
              current.enqueue(encoder.encode(': connected\n\n'));
              init?.signal?.addEventListener('abort', () => current.close(), { once: true });
            },
          }),
          { headers: { 'Content-Type': 'text/event-stream' } },
        );
      }
      return new Response(JSON.stringify({ data: history, next_page: null }));
    };

    const loopPromise = runSessionEventStreamLoop({
      queryClient,
      workspaceId,
      sessionId,
      threadId: '',
      signal: controller.signal,
      onCacheChange: () => {
        historyBumps += 1;
        if (inDeltaBurst) historyBumpsDuringDeltas += 1;
        deltaStore.flushAll();
        const events = sessionDetailScopeEvents(queryClient, workspaceId, sessionId, ['']);
        if (!inDeltaBurst && events.some((event) => event.id === 'sevt_live_msg' && event.is_streaming === true)) {
          inDeltaBurst = true;
          const chunks: string[] = [];
          for (let i = 0; i < 500; i += 1) {
            chunks.push(
              frame({
                type: 'event_delta',
                event_id: 'sevt_live_msg',
                delta: { index: 0, content: { type: 'text', text: `t${i} ` } },
              }),
            );
          }
          streamCtrl?.enqueue(encoder.encode(chunks.join('')));
          setTimeout(() => {
            inDeltaBurst = false;
            deltaStore.flush();
            streamCtrl?.enqueue(
              encoder.encode(
                frame({
                  id: 'sevt_live_msg',
                  type: 'agent.message',
                  processed_at: '2026-10-14T07:00:00Z',
                  content: [{ type: 'text', text: 'final complete text' }],
                }),
              ),
            );
            setTimeout(() => controller.abort(), 10);
          }, 20);
        }
      },
      onDeltaChange: (eventId) => {
        deltaIds.push(eventId);
        deltaStore.markDirty(eventId);
      },
      onHistorySynced: () => {
        streamCtrl?.enqueue(
          encoder.encode(
            frame({ type: 'event_start', event: { id: 'sevt_live_msg', type: 'agent.message', content: [] } }),
          ),
        );
      },
    });

    await loopPromise;
    unsubActive();
    unsubUnrelated();
    deltaStore.dispose();

    expect(deltaIds.length).toBe(500);
    expect(historyBumpsDuringDeltas).toBe(0);
    expect(historyBumps).toBeGreaterThanOrEqual(2);
    expect(activeNotifications).toBeGreaterThan(0);
    expect(activeNotifications).toBeLessThan(10);
    expect(unrelatedNotifications).toBe(0);

    const storedFrame = sessionDetailDeltaFrames(queryClient, workspaceId, sessionId, ['']).sevt_live_msg;
    expect(storedFrame).toBeDefined();
    expect(sessionDeltaFrameDeltaCount(storedFrame!)).toBe(500);
    expect(storedFrame!.frames.length).toBe(502);
    expect(storedFrame!.message.content).toEqual([{ type: 'text', text: 'final complete text' }]);
  });

  test('late event_delta after final is ignored and incomplete preview set stays exact', () => {
    const queryClient = new QueryClient();
    const workspaceId = 'ws_perf';
    const sessionId = 'sesn_late';
    queryClient.setQueryData(
      sessionDetailEventCacheKey(workspaceId, sessionId, ''),
      mergeSessionEventCache(undefined, buildHistoryFixture(200), { historyComplete: true }),
    );
    expect(sessionIncompleteStreamEventIds(queryClient, workspaceId, sessionId, '').size).toBe(0);

    const startRes = mergeSessionStreamFrame(queryClient, workspaceId, sessionId, '', {
      type: 'event_start',
      event: { id: 'sevt_stream', type: 'agent.thinking', content: [] },
    });
    expect(startRes).toEqual({ kind: 'history', eventId: 'sevt_stream' });
    expect([...sessionIncompleteStreamEventIds(queryClient, workspaceId, sessionId, '')]).toEqual(['sevt_stream']);

    for (let i = 0; i < 100; i += 1) {
      const res = mergeSessionStreamFrame(queryClient, workspaceId, sessionId, '', {
        type: 'event_delta',
        event_id: 'sevt_stream',
        delta: { index: 0, content: { type: 'thinking', thinking: `${i},` } },
      });
      expect(res).toEqual({ kind: 'delta', eventId: 'sevt_stream' });
    }

    mergeSessionStreamFrame(queryClient, workspaceId, sessionId, '', {
      id: 'sevt_stream',
      type: 'agent.thinking',
      processed_at: '2026-10-14T07:05:00Z',
      content: [{ type: 'thinking', thinking: 'done thinking' }],
    });
    expect(sessionIncompleteStreamEventIds(queryClient, workspaceId, sessionId, '').size).toBe(0);

    const lateRes = mergeSessionStreamFrame(queryClient, workspaceId, sessionId, '', {
      type: 'event_delta',
      event_id: 'sevt_stream',
      delta: { index: 0, content: { type: 'thinking', thinking: 'late!' } },
    });
    expect(lateRes).toEqual({ kind: 'none' });
    const frame = sessionDetailDeltaFrames(queryClient, workspaceId, sessionId, ['']).sevt_stream;
    expect(sessionDeltaFrameDeltaCount(frame!)).toBe(100);
    expect(frame!.frames.length).toBe(102);
  });

  test('sweep-line buildTimelineTicks matches brute-force geometry across edge cases and message links', () => {
    const baseMs = Date.parse('2026-10-14T06:00:00Z');
    expect(buildTimelineTicks([], baseMs, 1_000)).toEqual([]);

    const singleZero: SessionTimelineLane[] = [
      { id: '', label: 'Main', isMain: true, items: [timelineItem('z1', 'user', baseMs, 0)] },
    ];
    const singleActual = buildTimelineTicks(singleZero, baseMs, 1_000);
    const singleExpected = bruteForceTimelineTicks(singleZero, baseMs, 1_000);
    expect(singleActual.length).toBe(1);
    expect(singleActual[0].leftPct).toBeCloseTo(singleExpected[0].leftPct, 9);
    expect(singleActual[0].widthPct).toBeCloseTo(singleExpected[0].widthPct, 9);

    const lanes: SessionTimelineLane[] = [
      {
        id: '',
        label: 'Orchestrator',
        isMain: true,
        items: [
          timelineItem('open1', 'agent', baseMs + 112_000, 0, { open: true }),
          timelineItem('idle2', 'status_idle', baseMs + 67_000, 45_000),
          timelineItem('a3', 'tool_use', baseMs + 65_000, 2_000),
          timelineItem('a3_same', 'agent', baseMs + 65_000, 0),
          timelineItem('idle1', 'status_idle', baseMs + 5_000, 60_000),
          timelineItem('a2', 'agent', baseMs + 1_000, 4_000, {
            threadMessage: { direction: 'sent', laneId: 'thread-1' },
          }),
          timelineItem('a2_same', 'agent', baseMs + 1_000, 0, {
            threadMessage: { direction: 'sent', laneId: 'thread-1' },
          }),
          timelineItem('a1', 'user', baseMs, 0),
        ],
      },
      {
        id: 'thread-1',
        label: 'Worker',
        items: [
          timelineItem('b3', 'status_running', baseMs + 80_000, 0),
          timelineItem('b2', 'status_idle', baseMs + 35_000, 0),
          timelineItem('b1_b', 'agent', baseMs + 15_000, 0, {
            threadMessage: { direction: 'received', laneId: '' },
          }),
          timelineItem('b1', 'agent', baseMs + 15_000, 20_000, {
            threadMessage: { direction: 'received', laneId: '' },
          }),
        ],
      },
    ];
    const nowMs = baseMs + 118_000;
    const expected = bruteForceTimelineTicks(lanes, nowMs, 1_000);
    const actual = buildTimelineTicks(lanes, nowMs, 1_000);

    expect(actual.length).toBe(expected.length);
    for (let i = 0; i < expected.length; i += 1) {
      expect(actual[i].id).toBe(expected[i].id);
      expect(actual[i].leftPct).toBeCloseTo(expected[i].leftPct, 9);
      expect(actual[i].widthPct).toBeCloseTo(expected[i].widthPct, 9);
    }

    const idleWindows = buildSessionTimelineIdleWindows(actual);
    expect(idleWindows.map((w) => w.id)).toEqual(['idle1', 'idle2', 'b2:b3']);
    const links = buildSessionTimelineMessageLinks(actual, lanes, 0);
    expect(links.map((link) => link.id)).toEqual(['b1_b:a2', 'b1:a2_same']);
  });

  test('O(N) buildSessionTranscriptBlocks assigns thinking brackets identically across boundaries', () => {
    const baseMs = Date.parse('2026-10-14T06:00:00Z');
    const events: QuickstartSessionEvent[] = [
      {
        id: 'u1',
        type: 'user.message',
        processed_at: new Date(baseMs).toISOString(),
        content: [{ type: 'text', text: 'hi' }],
      },
      { id: 'req1', type: 'span.model_request_start', processed_at: new Date(baseMs + 100).toISOString() },
      {
        id: 't1',
        type: 'agent.thinking',
        processed_at: new Date(baseMs + 200).toISOString(),
        content: [{ type: 'thinking', thinking: 'step 1' }],
      },
      {
        id: 't2',
        type: 'agent.thinking',
        processed_at: new Date(baseMs + 250).toISOString(),
        content: [{ type: 'thinking', thinking: 'step 2' }],
      },
      {
        id: 'm1',
        type: 'agent.message',
        processed_at: new Date(baseMs + 300).toISOString(),
        content: [{ type: 'text', text: 'hello' }],
      },
      {
        id: 'req1_end',
        type: 'span.model_request_end',
        model_request_start_id: 'req1',
        event_ids: ['t1', 't2', 'm1'],
        processed_at: new Date(baseMs + 400).toISOString(),
      },
    ];
    const entries = buildSessionEventEntries(events, 'transcript', baseMs, undefined, {
      platformTranscriptFiltering: true,
    });
    const stripped = entries.map((entry) =>
      'displayEvent' in entry && entry.displayEvent.type === 'thinking' ? { ...entry, bracketId: undefined } : entry,
    );
    const blocks = buildSessionTranscriptBlocks(stripped);
    expect(blocks.map((b) => b.kind)).toEqual(['user', 'agent']);
    const agentBlock = blocks[1];
    expect(agentBlock.kind).toBe('agent');
    if (agentBlock.kind === 'agent') {
      expect(agentBlock.iterations.length).toBe(1);
      expect(agentBlock.iterations[0].entries.length).toBe(3);
    }
  });

  test('multi-page syncSessionEventHistory preserves server order with concurrent live final event', async () => {
    const all = buildHistoryFixture(500);
    const pageSize = 50;
    const queryClient = new QueryClient();
    const workspaceId = 'ws_sync';
    const sessionId = 'sesn_sync_10pages';

    mergeSessionStreamFrame(queryClient, workspaceId, sessionId, '', {
      type: 'event_start',
      event: { id: 'sevt_live_tail', type: 'agent.message', content: [] },
    });
    mergeSessionStreamFrame(queryClient, workspaceId, sessionId, '', {
      type: 'event_delta',
      event_id: 'sevt_live_tail',
      delta: { index: 0, content: { type: 'text', text: 'live tail' } },
    });

    globalThis.fetch = async (input) => {
      const url = new URL(String(input), 'https://oma.duck.ai');
      const page = Number(url.searchParams.get('page') ?? '0');
      const start = page * pageSize;
      const slice = all.slice(start, start + pageSize);
      const nextPage = start + pageSize < all.length ? String(page + 1) : null;
      return new Response(JSON.stringify({ data: slice, next_page: nextPage }));
    };

    await syncSessionEventHistory({ queryClient, workspaceId, sessionId, mode: 'refresh' });
    const merged = sessionDetailScopeEvents(queryClient, workspaceId, sessionId, ['']);
    expect(merged.length).toBe(501);
    expect(merged.slice(0, 500).map((event) => event.id)).toEqual(all.map((event) => event.id));
    expect(merged[500].id).toBe('sevt_live_tail');
  });

  test('SessionDeltaStore isolates rapid session switches, StrictMode remounts, and offscreen unsubscribed deltas', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_a');
    globalThis.fetch = async () => new Promise<Response>(() => undefined);
    const queryClient = new QueryClient();
    const workspaceId = 'ws_switch';

    mergeSessionStreamFrame(queryClient, workspaceId, 'sesn_a', '', {
      type: 'event_start',
      event: { id: 'shared_evt', type: 'agent.message', content: [] },
    });
    mergeSessionStreamFrame(queryClient, workspaceId, 'sesn_a', '', {
      type: 'event_delta',
      event_id: 'shared_evt',
      delta: { index: 0, content: { type: 'text', text: 'from A' } },
    });
    mergeSessionStreamFrame(queryClient, workspaceId, 'sesn_b', '', {
      type: 'event_start',
      event: { id: 'shared_evt', type: 'agent.message', content: [] },
    });
    mergeSessionStreamFrame(queryClient, workspaceId, 'sesn_b', '', {
      type: 'event_delta',
      event_id: 'shared_evt',
      delta: { index: 0, content: { type: 'text', text: 'from B' } },
    });

    function Leaf({ eventId }: { eventId: string }) {
      const frame = useSessionDeltaFrame(eventId);
      const text =
        Array.isArray(frame?.message.content) && frame.message.content[0] && 'text' in frame.message.content[0]
          ? String(frame.message.content[0].text)
          : '';
      return createElement('span', { 'data-testid': 'leaf-text' }, text);
    }

    function Harness({ sessionId }: { sessionId: string }) {
      const data = useSessionDetailEventData({
        sessionId,
        workspaceId,
        threads: [],
        includeArchivedThreads: false,
        live: false,
        refreshKey: 0,
      });
      return createElement(
        SessionDeltaStoreContext.Provider,
        { value: data.deltaStore },
        createElement(Leaf, { eventId: 'shared_evt' }),
      );
    }

    const view = render(
      createElement(
        StrictMode,
        null,
        createElement(QueryClientProvider, { client: queryClient }, createElement(Harness, { sessionId: 'sesn_a' })),
      ),
    );
    expect(view.getByTestId('leaf-text').textContent).toBe('from A');

    view.rerender(
      createElement(
        StrictMode,
        null,
        createElement(QueryClientProvider, { client: queryClient }, createElement(Harness, { sessionId: 'sesn_b' })),
      ),
    );
    expect(view.getByTestId('leaf-text').textContent).toBe('from B');

    view.rerender(
      createElement(
        StrictMode,
        null,
        createElement(QueryClientProvider, { client: queryClient }, createElement(Harness, { sessionId: 'sesn_a' })),
      ),
    );
    expect(view.getByTestId('leaf-text').textContent).toBe('from A');
    view.unmount();

    let rafRequests = 0;
    let rafCancels = 0;
    const origRaf = window.requestAnimationFrame;
    const origCancel = window.cancelAnimationFrame;
    window.requestAnimationFrame = () => {
      rafRequests += 1;
      return rafRequests;
    };
    window.cancelAnimationFrame = () => {
      rafCancels += 1;
    };
    try {
      const store = createSessionDeltaStore((eventId) =>
        sessionDetailDeltaFrameById(queryClient, workspaceId, 'sesn_a', [''], eventId),
      );
      store.markDirty('unsubscribed_evt');
      expect(rafRequests).toBe(0);
      const unsub = store.subscribe('shared_evt', () => {});
      const snapBefore = store.getSnapshot('shared_evt');
      expect(sessionDeltaFrameDeltaCount(snapBefore!)).toBe(1);
      mergeSessionStreamFrame(queryClient, workspaceId, 'sesn_a', '', {
        type: 'event_delta',
        event_id: 'shared_evt',
        delta: { index: 0, content: { type: 'text', text: ' more' } },
      });
      store.markDirty('shared_evt');
      expect(rafRequests).toBe(1);
      store.dispose();
      expect(rafCancels).toBe(1);
      unsub();
    } finally {
      window.requestAnimationFrame = origRaf;
      window.cancelAnimationFrame = origCancel;
    }
  });

  test('sessionDeltaFrameDeltaCount tracks snapshots, deduplicates repeat finals, and detects external mutation', () => {
    const queryClient = new QueryClient();
    const workspaceId = 'ws_delta';
    const sessionId = 'sesn_delta';
    const store = createSessionDeltaStore((eventId) =>
      sessionDetailDeltaFrameById(queryClient, workspaceId, sessionId, [''], eventId),
    );
    const unsub = store.subscribe('sevt_1', () => {});
    mergeSessionStreamFrame(queryClient, workspaceId, sessionId, '', {
      type: 'event_start',
      event: { id: 'sevt_1', type: 'agent.message', content: [] },
    });
    for (let i = 0; i < 3; i += 1) {
      mergeSessionStreamFrame(queryClient, workspaceId, sessionId, '', {
        type: 'event_delta',
        event_id: 'sevt_1',
        delta: { index: 0, content: { type: 'text', text: `p${i}` } },
      });
    }
    store.flushAll();
    const snap = store.getSnapshot('sevt_1')!;
    expect(sessionDeltaFrameDeltaCount(snap)).toBe(3);

    const finalEvent: QuickstartSessionEvent = {
      id: 'sevt_1',
      type: 'agent.message',
      processed_at: '2026-10-14T07:00:00Z',
      content: [{ type: 'text', text: 'committed final' }],
    };
    mergeSessionStreamFrame(queryClient, workspaceId, sessionId, '', finalEvent);
    mergeSessionStreamFrame(queryClient, workspaceId, sessionId, '', finalEvent);
    expect(
      mergeSessionStreamFrame(queryClient, workspaceId, sessionId, '', {
        type: 'event_start',
        event: { id: 'sevt_1', type: 'agent.message', content: [] },
      }),
    ).toEqual({ kind: 'none' });
    store.flushAll();
    const finalSnap = store.getSnapshot('sevt_1')!;
    expect(finalSnap.frames.length).toBe(5);
    expect(sessionDeltaFrameDeltaCount(finalSnap)).toBe(3);
    expect(finalSnap.message.content).toEqual([{ type: 'text', text: 'committed final' }]);

    const externalFrame = {
      message: finalEvent,
      frames: [{ type: 'event_delta', event_id: 'sevt_ext' }] as QuickstartSessionEvent[],
    };
    expect(sessionDeltaFrameDeltaCount(externalFrame)).toBe(1);
    externalFrame.frames.push({ type: 'event_delta', event_id: 'sevt_ext' });
    expect(sessionDeltaFrameDeltaCount(externalFrame)).toBe(2);
    unsub();
    store.dispose();
  });

  test('canvas minimap thresholds, DPR sizing, ResizeObserver redraw, and hit-testing parity', () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_canvas');
    expect(shouldUseTimelineCanvas(0)).toBe(false);
    expect(shouldUseTimelineCanvas(1)).toBe(false);
    expect(shouldUseTimelineCanvas(120)).toBe(false);
    expect(shouldUseTimelineCanvas(121)).toBe(true);

    const baseMs = Date.parse('2026-10-14T06:00:00Z');
    const items = Array.from({ length: 121 }, (_, idx) => timelineItem(`t_${idx}`, 'agent', baseMs + idx * 1_000, 400));
    const ticks = buildTimelineTicks([{ id: '', label: 'Main', isMain: true, items }], baseMs + 130_000, 1_000);
    const track = document.createElement('div');
    track.getBoundingClientRect = () =>
      ({
        left: 100,
        right: 1100,
        top: 0,
        bottom: 28,
        width: 1000,
        height: 28,
        x: 100,
        y: 0,
        toJSON: () => ({}),
      }) as DOMRect;
    const midTick = ticks[60];
    const hitX = 100 + ((midTick.leftPct + midTick.widthPct / 2) / 100) * 1000;
    expect(pickTimelineTickAtClientX(hitX, track, ticks, { laneId: '' })?.id).toBe(midTick.id);

    let fillCalls = 0;
    let resizeCallback: ResizeObserverCallback | null = null;
    const OrigRO = globalThis.ResizeObserver;
    const canvasProto = Object.getPrototypeOf(document.createElement('canvas')) as HTMLCanvasElement;
    const origGetContext = canvasProto.getContext;
    const origDpr = window.devicePixelRatio;
    globalThis.ResizeObserver = class {
      constructor(cb: ResizeObserverCallback) {
        resizeCallback = cb;
      }
      observe() {}
      unobserve() {}
      disconnect() {}
    };
    canvasProto.getContext = (() => ({
      setTransform() {},
      clearRect() {},
      fillRect() {
        fillCalls += 1;
      },
      globalAlpha: 1,
      fillStyle: '',
    })) as unknown as typeof canvasProto.getContext;
    try {
      Object.defineProperty(window, 'devicePixelRatio', { configurable: true, value: 2 });
      const view = render(
        createElement(SessionTimelineTickCanvas, {
          ticks,
          selectedEntryId: null,
          pointedTickId: null,
          trackWidthPx: 500,
        }),
      );
      const canvas = view.getByTestId('session-timeline-canvas') as HTMLCanvasElement;
      expect(canvas.width).toBe(1000);
      expect(canvas.height).toBe(56);
      expect(fillCalls).toBe(121);

      Object.defineProperty(canvas, 'clientWidth', { configurable: true, value: 600 });
      Object.defineProperty(canvas, 'clientHeight', { configurable: true, value: 20 });
      Object.defineProperty(window, 'devicePixelRatio', { configurable: true, value: 1 });
      act(() => {
        resizeCallback?.([], {} as ResizeObserver);
      });
      expect(canvas.width).toBe(600);
      expect(canvas.height).toBe(20);
      expect(fillCalls).toBe(242);
      view.unmount();
    } finally {
      globalThis.ResizeObserver = OrigRO;
      canvasProto.getContext = origGetContext;
      Object.defineProperty(window, 'devicePixelRatio', { configurable: true, value: origDpr });
    }
  });

  test('virtualized scroll offset accounts for CSS transforms and cleans up offscreen scroll handlers', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_virt');
    const scroller = document.createElement('div');
    Object.defineProperties(scroller, {
      clientHeight: { configurable: true, value: 600 },
      scrollHeight: { configurable: true, value: 30000 },
    });
    scroller.scrollTop = 15000;
    scroller.getBoundingClientRect = () =>
      ({
        top: 100,
        bottom: 700,
        left: 0,
        right: 800,
        width: 800,
        height: 600,
        x: 0,
        y: 100,
        toJSON: () => ({}),
      }) as DOMRect;

    const makeVirtualRow = (id: string, virtualY: number) => {
      const row = document.createElement('div');
      row.setAttribute('data-event-id', id);
      Object.defineProperties(row, {
        offsetTop: { configurable: true, value: 0 },
        offsetHeight: { configurable: true, value: 80 },
      });
      row.getBoundingClientRect = () => {
        const top = 100 + (virtualY - scroller.scrollTop);
        return {
          top,
          bottom: top + 80,
          left: 0,
          right: 800,
          width: 800,
          height: 80,
          x: 0,
          y: top,
          toJSON: () => ({}),
        } as DOMRect;
      };
      return row;
    };

    const visibleRow = makeVirtualRow('row_500', 15200);
    const offscreenRow = makeVirtualRow('row_900', 22000);
    scroller.appendChild(visibleRow);
    expect([...visibleSessionEntryIds(scroller)]).toEqual(['row_500']);

    scrollSessionEntryToOffset(scroller, 'row_500');
    expect(scroller.scrollTop).toBe(15184);

    let virtualJumpCount = 0;
    registerSessionScrollToEntry(scroller, (entryId) => {
      if (entryId !== 'row_900') return false;
      virtualJumpCount += 1;
      scroller.scrollTop = 21900;
      scroller.appendChild(offscreenRow);
      return true;
    });
    scrollSessionEntryToOffset(scroller, 'row_900');
    expect(virtualJumpCount).toBe(1);
    await waitFor(() => expect(scroller.scrollTop).toBe(21984));

    registerSessionScrollToEntry(scroller, null);
    let scrolledIntoView = false;
    offscreenRow.scrollIntoView = () => {
      scrolledIntoView = true;
    };
    scrollSessionEntryIntoView(scroller, 'row_900');
    expect(scrolledIntoView).toBe(true);
    scrollSessionEntryIntoView(scroller, 'row_missing');
    expect(virtualJumpCount).toBe(1);

    const history = buildHistoryFixture(21);
    const entries = buildSessionEventEntries(history, 'transcript', Date.parse('2026-10-14T06:00:00Z'));
    expect(sessionDetailEventCopyPayload(entries)).toBe(sessionDetailEventCopyPayload([...entries]));
  });
});
