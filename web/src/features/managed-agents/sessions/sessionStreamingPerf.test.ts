import { afterEach, describe, expect, test } from 'bun:test';
import { QueryClient } from '@tanstack/react-query';
import '../../../test/setup';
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
import { type QuickstartSessionEvent, type SessionTimelineLane } from '../types';
import { createSessionDeltaStore } from './sessionDeltaStore';
import { runSessionEventStreamLoop } from './sessionDetailData';
import {
  buildSessionTimelineIdleWindows,
  buildSessionTimelineMessageLinks,
  buildTimelineTicks,
} from './sessionTimeline';
import { buildSessionEventEntries } from './sessionTraceModel';
import { buildSessionTranscriptBlocks } from './sessionTranscriptModel';

const originalFetch = globalThis.fetch;

afterEach(() => {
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

  test('sweep-line buildTimelineTicks matches brute-force geometry across overlapping, zero-duration, and multi-lane intervals', () => {
    const baseMs = Date.parse('2026-10-14T06:00:00Z');
    const lanes: SessionTimelineLane[] = [
      {
        id: '',
        label: 'Orchestrator',
        isMain: true,
        items: [
          {
            id: 'a1',
            rowId: 'r1',
            type: 'user',
            label: 'u1',
            preview: 'u1',
            relativeTime: '0s',
            processedAtMs: baseMs,
            durationMs: 0,
          },
          {
            id: 'a2',
            rowId: 'r2',
            type: 'agent',
            label: 'm1',
            preview: 'm1',
            relativeTime: '1s',
            processedAtMs: baseMs + 1_000,
            durationMs: 4_000,
          },
          {
            id: 'idle1',
            rowId: 'ri1',
            type: 'status_idle',
            label: '',
            preview: '',
            relativeTime: '5s',
            processedAtMs: baseMs + 5_000,
            durationMs: 60_000,
          },
          {
            id: 'a3',
            rowId: 'r3',
            type: 'tool_use',
            label: 't1',
            preview: 't1',
            relativeTime: '65s',
            processedAtMs: baseMs + 65_000,
            durationMs: 2_000,
          },
          {
            id: 'idle2',
            rowId: 'ri2',
            type: 'status_idle',
            label: '',
            preview: '',
            relativeTime: '67s',
            processedAtMs: baseMs + 67_000,
            durationMs: 45_000,
          },
          {
            id: 'open1',
            rowId: 'ro1',
            type: 'agent',
            label: 'open',
            preview: 'open',
            relativeTime: '112s',
            processedAtMs: baseMs + 112_000,
            durationMs: 0,
            open: true,
          },
        ],
      },
      {
        id: 'thread-1',
        label: 'Worker',
        items: [
          {
            id: 'b1',
            rowId: 'rb1',
            type: 'agent',
            label: 'overlap-idle',
            preview: 'overlap-idle',
            relativeTime: '15s',
            processedAtMs: baseMs + 15_000,
            durationMs: 20_000,
            threadMessage: { direction: 'received', laneId: '' },
          },
          {
            id: 'b2',
            rowId: 'rb2',
            type: 'status_idle',
            label: '',
            preview: '',
            relativeTime: '35s',
            processedAtMs: baseMs + 35_000,
            durationMs: 0,
          },
          {
            id: 'b3',
            rowId: 'rb3',
            type: 'status_running',
            label: '',
            preview: '',
            relativeTime: '80s',
            processedAtMs: baseMs + 80_000,
            durationMs: 0,
          },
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
    expect(links).toEqual([]);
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
});
