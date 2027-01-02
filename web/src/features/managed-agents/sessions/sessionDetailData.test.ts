import { afterEach, expect, test } from 'bun:test';
import { QueryClient } from '@tanstack/react-query';
import '../../../test/setup';
import {
  sessionDetailDeltaFrames,
  sessionDetailEventCacheKey,
  sessionDetailScopeEvents,
  sessionLinkedAbortSignal,
} from '../api';
import type { SessionDetailEventCache } from '../types';
import { runSessionEventStreamLoop } from './sessionDetailData';

const originalFetch = globalThis.fetch;

afterEach(() => {
  globalThis.fetch = originalFetch;
});

for (const threadId of ['', 'sthr_child']) {
  test(`${threadId || 'session'} reconnects after EOF and rescans history after subscribing`, async () => {
    const queryClient = new QueryClient();
    const controller = new AbortController();
    const calls: string[] = [];
    let listCount = 0;
    globalThis.fetch = async (input) => {
      const url = String(input);
      if (url.includes('/stream?')) {
        calls.push('stream');
        return new Response(
          new ReadableStream({
            start(stream) {
              stream.enqueue(new TextEncoder().encode(': connected\n\n'));
              stream.close();
            },
          }),
          { headers: { 'Content-Type': 'text/event-stream' } },
        );
      }
      listCount += 1;
      const page = new URL(url, 'https://oma.duck.ai').searchParams.get('page');
      calls.push(`list:${page ?? ''}`);
      if (listCount === 2) {
        setTimeout(() => controller.abort(), 0);
      }
      return new Response(
        JSON.stringify({
          data: Array.from({ length: listCount }, (_, index) => ({
            id: `sevt_${index + 1}`,
            type: 'user.message',
            processed_at: '2026-08-26T13:13:00Z',
          })),
          next_page: null,
        }),
      );
    };

    await runSessionEventStreamLoop({
      queryClient,
      sessionId: 'sesn_123',
      workspaceId: 'workspace_123',
      threadId,
      signal: controller.signal,
      onCacheChange: () => undefined,
    });

    expect(calls).toEqual(['stream', 'list:', 'stream', 'list:']);
    expect(
      sessionDetailScopeEvents(queryClient, 'workspace_123', 'sesn_123', [threadId]).map((event) => event.id),
    ).toEqual(['sevt_1', 'sevt_2']);
  });
}

test('reconnects when an EOF interrupts a pending history request', async () => {
  const queryClient = new QueryClient();
  const controller = new AbortController();
  const calls: string[] = [];
  let streamCount = 0;
  globalThis.fetch = async (input, init) => {
    if (String(input).includes('/stream?')) {
      streamCount += 1;
      calls.push('stream');
      return new Response(': connected\n\n', { headers: { 'Content-Type': 'text/event-stream' } });
    }
    calls.push('list');
    if (streamCount === 1) {
      return new Promise<Response>((_resolve, reject) => {
        init?.signal?.addEventListener('abort', () => reject(init.signal?.reason), { once: true });
      });
    }
    return new Response(JSON.stringify({ data: [{ id: 'sevt_final', type: 'agent.message' }], next_page: null }));
  };

  const loop = runSessionEventStreamLoop({
    queryClient,
    sessionId: 'sesn_123',
    workspaceId: 'workspace_123',
    threadId: '',
    signal: controller.signal,
    onCacheChange: () => undefined,
    onHistorySynced: () => controller.abort(),
  });
  let timeout: ReturnType<typeof setTimeout>;
  try {
    await Promise.race([
      loop,
      new Promise((_, reject) => {
        timeout = setTimeout(() => reject(new Error('reconnect stalled')), 2500);
      }),
    ]);
  } finally {
    clearTimeout(timeout!);
    controller.abort();
  }

  expect(calls).toEqual(['stream', 'list', 'stream', 'list']);
});

test('reconnects after a connection error and scans history once subscribed', async () => {
  const queryClient = new QueryClient();
  const controller = new AbortController();
  const calls: string[] = [];
  globalThis.fetch = async (input) => {
    const url = String(input);
    if (url.includes('/stream?')) {
      calls.push('stream');
      if (calls.length === 1) throw new Error('connection lost');
      return new Response(': connected\n\n', { headers: { 'Content-Type': 'text/event-stream' } });
    }
    calls.push('list');
    return new Response(JSON.stringify({ data: [], next_page: null }));
  };

  await runSessionEventStreamLoop({
    queryClient,
    sessionId: 'sesn_123',
    workspaceId: 'workspace_123',
    threadId: '',
    signal: controller.signal,
    onCacheChange: () => undefined,
    onHistorySynced: () => controller.abort(),
  });

  expect(calls).toEqual(['stream', 'stream', 'list']);
});

test('reconnects when the history scan fails after subscribing', async () => {
  const queryClient = new QueryClient();
  const controller = new AbortController();
  const calls: string[] = [];
  let listCount = 0;
  globalThis.fetch = async (input, init) => {
    const url = String(input);
    if (url.includes('/stream?')) {
      calls.push('stream');
      return new Response(
        new ReadableStream<Uint8Array>({
          start(stream) {
            stream.enqueue(new TextEncoder().encode(': connected\n\n'));
            if (init?.signal?.aborted) stream.close();
            else init?.signal?.addEventListener('abort', () => stream.close(), { once: true });
          },
        }),
        { headers: { 'Content-Type': 'text/event-stream' } },
      );
    }
    calls.push('list');
    listCount += 1;
    return listCount === 1
      ? new Response('temporary failure', { status: 500 })
      : new Response(JSON.stringify({ data: [{ id: 'sevt_recovered', type: 'user.message' }], next_page: null }));
  };

  await runSessionEventStreamLoop({
    queryClient,
    sessionId: 'sesn_123',
    workspaceId: 'workspace_123',
    threadId: '',
    signal: controller.signal,
    onCacheChange: () => undefined,
    onHistorySynced: () => controller.abort(),
  });

  expect(calls).toEqual(['stream', 'list', 'stream', 'list']);
  expect(sessionDetailScopeEvents(queryClient, 'workspace_123', 'sesn_123', ['']).map((event) => event.id)).toEqual([
    'sevt_recovered',
  ]);
});

test('rescans history after a previous SSE connection is followed by failed reconnects', async () => {
  const queryClient = new QueryClient();
  const controller = new AbortController();
  const originalSetTimeout = window.setTimeout;
  window.setTimeout = ((callback: TimerHandler, delay?: number) =>
    originalSetTimeout(callback, delay && delay <= 10_000 ? 0 : delay)) as typeof window.setTimeout;
  let streamCount = 0;
  let listCount = 0;
  globalThis.fetch = async (input, init) => {
    if (init?.signal?.aborted) throw init.signal.reason;
    if (String(input).includes('/stream?')) {
      streamCount += 1;
      if (streamCount === 1) {
        return new Response(': connected\n\n', { headers: { 'Content-Type': 'text/event-stream' } });
      }
      if (streamCount >= 5) controller.abort();
      return new Response('Unavailable', { status: 503 });
    }
    listCount += 1;
    return new Response(
      JSON.stringify({
        data: [
          { id: 'sevt_old', type: 'user.message' },
          ...(listCount > 1 ? [{ id: 'sevt_new', type: 'agent.message', processed_at: '2026-08-26T13:13:01Z' }] : []),
        ],
        next_page: null,
      }),
    );
  };

  try {
    await runSessionEventStreamLoop({
      queryClient,
      sessionId: 'sesn_123',
      workspaceId: 'workspace_123',
      threadId: '',
      signal: controller.signal,
      onCacheChange: () => undefined,
      onHistorySynced: () => {
        if (listCount > 1) controller.abort();
      },
    });
  } finally {
    window.setTimeout = originalSetTimeout;
    controller.abort();
  }

  expect(listCount).toBe(2);
  expect(sessionDetailScopeEvents(queryClient, 'workspace_123', 'sesn_123', ['']).map((event) => event.id)).toEqual([
    'sevt_old',
    'sevt_new',
  ]);
});

test('retries a failed fallback history scan after repeated stream errors', async () => {
  const queryClient = new QueryClient();
  const controller = new AbortController();
  const originalSetTimeout = window.setTimeout;
  window.setTimeout = ((callback: TimerHandler, delay?: number) =>
    originalSetTimeout(callback, delay && delay <= 10_000 ? 0 : delay)) as typeof window.setTimeout;
  let streamCount = 0;
  let listCount = 0;
  globalThis.fetch = async (input) => {
    if (String(input).includes('/stream?')) {
      streamCount += 1;
      return new Response('Unavailable', { status: 503 });
    }
    listCount += 1;
    return listCount === 1
      ? new Response('temporary failure', { status: 500 })
      : new Response(JSON.stringify({ data: [{ id: 'sevt_recovered', type: 'user.message' }], next_page: null }));
  };

  try {
    await runSessionEventStreamLoop({
      queryClient,
      sessionId: 'sesn_123',
      workspaceId: 'workspace_123',
      threadId: '',
      signal: controller.signal,
      onCacheChange: () => undefined,
      onHistorySynced: () => controller.abort(),
    });
  } finally {
    window.setTimeout = originalSetTimeout;
    controller.abort();
  }

  expect(streamCount).toBe(4);
  expect(listCount).toBe(2);
  expect(sessionDetailScopeEvents(queryClient, 'workspace_123', 'sesn_123', ['']).map((event) => event.id)).toEqual([
    'sevt_recovered',
  ]);
});

test('ends an idle stream after its timeout', async () => {
  const controller = new AbortController();
  const linked = sessionLinkedAbortSignal(controller.signal, 5);
  linked.touch();
  await new Promise((resolve) => setTimeout(resolve, 20));
  expect(linked.signal.aborted).toBe(true);
  expect(linked.signal.reason).toEqual(new Error('Session event stream timed out'));
  linked.dispose();
});

test('times out while waiting for an SSE connection to open', async () => {
  const controller = new AbortController();
  const linked = sessionLinkedAbortSignal(controller.signal, 5);
  await new Promise((resolve) => setTimeout(resolve, 20));
  expect(linked.signal.aborted).toBe(true);
  expect(linked.signal.reason).toEqual(new Error('Session event stream timed out'));
  linked.dispose();
});

test('keeps history ahead of a live final while a later page is pending and removes an unfinished preview', async () => {
  const queryClient = new QueryClient();
  const controller = new AbortController();
  const calls: string[] = [];
  const final = {
    id: 'sevt_answer',
    type: 'agent.message',
    processed_at: '2026-08-26T13:13:01Z',
    content: [{ type: 'text', text: 'Complete answer' }],
  };
  let stream: ReadableStreamDefaultController<Uint8Array> | undefined;
  let finishSecondPage: ((response: Response) => void) | undefined;
  const frame = (event: object) => `data: ${JSON.stringify(event)}\n\n`;
  globalThis.fetch = async (input, init) => {
    const url = String(input);
    if (url.includes('/stream?')) {
      calls.push('stream');
      return new Response(
        new ReadableStream<Uint8Array>({
          start(current) {
            stream = current;
            init?.signal?.addEventListener('abort', () => current.close(), { once: true });
          },
        }),
        { headers: { 'Content-Type': 'text/event-stream' } },
      );
    }
    const page = new URL(url, 'https://oma.duck.ai').searchParams.get('page');
    calls.push(`list:${page ?? ''}`);
    if (!page) {
      return new Response(
        JSON.stringify({
          data: [{ id: 'sevt_first', type: 'user.message', processed_at: '2026-08-26T13:13:00Z' }],
          next_page: 'next',
        }),
      );
    }
    stream?.enqueue(
      new TextEncoder().encode(
        [
          frame({ type: 'event_start', event: { id: 'sevt_answer', type: 'agent.message' } }),
          frame({
            type: 'event_delta',
            event_id: 'sevt_answer',
            delta: { index: 0, content: { type: 'text', text: 'Part' } },
          }),
          frame({ type: 'event_start', event: { id: 'sevt_unfinished', type: 'agent.message' } }),
          frame(final),
        ].join(''),
      ),
    );
    return new Promise<Response>((resolve) => {
      finishSecondPage = resolve;
    });
  };

  await runSessionEventStreamLoop({
    queryClient,
    sessionId: 'sesn_123',
    workspaceId: 'workspace_123',
    threadId: '',
    signal: controller.signal,
    onCacheChange: () => {
      const events = sessionDetailScopeEvents(queryClient, 'workspace_123', 'sesn_123', ['']);
      if (events.some((event) => event.id === final.id && event.processed_at) && finishSecondPage) {
        finishSecondPage(
          new Response(
            JSON.stringify({
              data: [{ id: 'sevt_second', type: 'system.message', processed_at: '2026-08-26T13:13:00.5Z' }],
              next_page: null,
            }),
          ),
        );
        finishSecondPage = undefined;
      }
    },
    onHistorySynced: () => controller.abort(),
  });

  expect(calls).toEqual(['stream', 'list:', 'list:next']);
  const events = sessionDetailScopeEvents(queryClient, 'workspace_123', 'sesn_123', ['']);
  expect(events.map((event) => event.id)).toEqual(['sevt_first', 'sevt_second', 'sevt_answer']);
  expect(events[2]).toEqual(final);
  expect(
    sessionDetailDeltaFrames(queryClient, 'workspace_123', 'sesn_123', [''])[final.id]?.frames.map(
      (frame) => frame.type,
    ),
  ).toEqual(['event_start', 'event_delta', 'agent.message']);
});

test('adds non-negative reconnect backoff jitter and clamps negative jitter to zero', async () => {
  for (const [jitterValue, expectedDelay] of [
    [275, 1275],
    [-50, 1000],
  ] as const) {
    const queryClient = new QueryClient();
    const controller = new AbortController();
    const observedDelays: number[] = [];
    const originalSetTimeout = window.setTimeout;
    window.setTimeout = ((callback: TimerHandler, delay?: number) => {
      if (typeof delay === 'number' && delay >= 1000 && delay < 90_000) {
        observedDelays.push(delay);
        return originalSetTimeout(callback, 0);
      }
      return originalSetTimeout(callback, delay);
    }) as typeof window.setTimeout;
    let streamCount = 0;
    globalThis.fetch = async (input) => {
      if (String(input).includes('/stream?')) {
        streamCount += 1;
        return new Response(': connected\n\n', { headers: { 'Content-Type': 'text/event-stream' } });
      }
      if (streamCount >= 2) controller.abort();
      return Response.json({ data: [], next_page: null });
    };

    try {
      await runSessionEventStreamLoop({
        queryClient,
        sessionId: 'sesn_123',
        workspaceId: 'workspace_123',
        threadId: '',
        signal: controller.signal,
        onCacheChange: () => undefined,
        reconnectJitterMs: () => jitterValue,
      });
    } finally {
      window.setTimeout = originalSetTimeout;
      controller.abort();
    }

    expect(observedDelays).toEqual([expectedDelay]);
  }
});

test('aborting during jittered reconnect backoff exits immediately without reopening the stream', async () => {
  const queryClient = new QueryClient();
  const controller = new AbortController();
  let streamCount = 0;
  globalThis.fetch = async (input) => {
    if (String(input).includes('/stream?')) {
      streamCount += 1;
      return new Response(': connected\n\n', { headers: { 'Content-Type': 'text/event-stream' } });
    }
    return Response.json({ data: [], next_page: null });
  };

  const startedAt = Date.now();
  const loop = runSessionEventStreamLoop({
    queryClient,
    sessionId: 'sesn_123',
    workspaceId: 'workspace_123',
    threadId: '',
    signal: controller.signal,
    onCacheChange: () => undefined,
    reconnectJitterMs: () => 400,
  });
  await new Promise((resolve) => setTimeout(resolve, 25));
  controller.abort();
  await loop;

  expect(streamCount).toBe(1);
  expect(Date.now() - startedAt).toBeLessThan(500);
});

test('marks stream disconnected before sleeping through backoff so awaiters wait for the next stream and history scan', async () => {
  const queryClient = new QueryClient();
  const controller = new AbortController();
  const timeline: string[] = [];
  let streamCount = 0;
  let closeFirstStream: (() => void) | undefined;
  let releaseBackoff: (() => void) | undefined;
  const originalSetTimeout = window.setTimeout;
  window.setTimeout = ((callback: TimerHandler, delay?: number) => {
    if (typeof delay === 'number' && delay >= 1000 && delay < 90_000) {
      timeline.push(`backoff:${delay}`);
      releaseBackoff = () => {
        if (typeof callback === 'function') callback();
      };
      return 12345 as unknown as ReturnType<typeof window.setTimeout>;
    }
    return originalSetTimeout(callback, delay);
  }) as typeof window.setTimeout;

  globalThis.fetch = async (input, init) => {
    if (String(input).includes('/stream?')) {
      streamCount += 1;
      const attempt = streamCount;
      timeline.push(`stream:${attempt}`);
      return new Response(
        new ReadableStream({
          start(stream) {
            stream.enqueue(new TextEncoder().encode(': connected\n\n'));
            if (attempt === 1) {
              closeFirstStream = () => stream.close();
            } else {
              init?.signal?.addEventListener('abort', () => stream.close(), { once: true });
            }
          },
        }),
        { headers: { 'Content-Type': 'text/event-stream' } },
      );
    }
    timeline.push(`history:${streamCount}`);
    return Response.json({ data: [], next_page: null });
  };

  let connected = false;
  const loop = runSessionEventStreamLoop({
    queryClient,
    sessionId: 'sesn_123',
    workspaceId: 'workspace_123',
    threadId: '',
    signal: controller.signal,
    onCacheChange: () => undefined,
    onConnectionChange: (value) => {
      if (connected !== value) {
        connected = value;
        timeline.push(`connected:${value}`);
      }
    },
    reconnectJitterMs: () => 250,
  });

  try {
    await new Promise((resolve) => originalSetTimeout(resolve, 25));
    expect(connected).toBe(true);

    closeFirstStream?.();
    await new Promise((resolve) => originalSetTimeout(resolve, 25));
    expect(connected).toBe(false);
    expect(timeline.indexOf('connected:false')).toBeLessThan(timeline.indexOf('backoff:1250'));

    releaseBackoff?.();
    await new Promise((resolve) => originalSetTimeout(resolve, 25));
    expect(connected).toBe(true);
    expect(timeline.lastIndexOf('history:2')).toBeLessThan(timeline.lastIndexOf('connected:true'));
  } finally {
    controller.abort();
    window.setTimeout = originalSetTimeout;
    await loop;
  }
});

test('preserves remaining 429 rate-limit delay across loop restarts on the same QueryClient and expires unused entries via gcTime', async () => {
  const gcTime = 123_456;
  let scheduledGc: (() => void) | undefined;
  let gcTimerId = 0;
  const originalGlobalSetTimeout = globalThis.setTimeout;
  const originalGlobalClearTimeout = globalThis.clearTimeout;
  globalThis.setTimeout = ((callback: TimerHandler, delay?: number, ...args: unknown[]) => {
    if (delay === gcTime && typeof callback === 'function') {
      scheduledGc = callback as () => void;
      gcTimerId += 1;
      return (88_000 + gcTimerId) as unknown as ReturnType<typeof globalThis.setTimeout>;
    }
    return originalGlobalSetTimeout(callback, delay, ...args);
  }) as typeof globalThis.setTimeout;
  globalThis.clearTimeout = ((id?: ReturnType<typeof globalThis.setTimeout>) => {
    if (typeof id === 'number' && id === 88_000 + gcTimerId) {
      scheduledGc = undefined;
      return;
    }
    originalGlobalClearTimeout(id);
  }) as typeof globalThis.clearTimeout;

  const queryClient = new QueryClient({ defaultOptions: { queries: { gcTime } } });
  const rateLimitKey = ['managed-agents', 'session-stream-rate-limit', 'workspace_123', 'sesn_429', ''] as const;
  let currentNow = 10_000;
  let streamCount = 0;
  const recordedDelays: number[] = [];
  const originalSetTimeout = window.setTimeout;
  window.setTimeout = ((callback: TimerHandler, delay?: number) => {
    if (typeof delay === 'number' && delay >= 1000 && delay < 90_000) {
      recordedDelays.push(delay);
    }
    return originalSetTimeout(callback, delay);
  }) as typeof window.setTimeout;

  globalThis.fetch = async (input) => {
    if (String(input).includes('/stream?')) {
      streamCount += 1;
      if (streamCount === 1) return new Response('Too Many Requests', { status: 429 });
      return new Response(': connected\n\n', { headers: { 'Content-Type': 'text/event-stream' } });
    }
    return Response.json({ data: [], next_page: null });
  };

  try {
    const first = new AbortController();
    const firstLoop = runSessionEventStreamLoop({
      queryClient,
      sessionId: 'sesn_429',
      workspaceId: 'workspace_123',
      threadId: '',
      signal: first.signal,
      onCacheChange: () => undefined,
      reconnectJitterMs: () => 200,
      now: () => currentNow,
    });
    await new Promise((resolve) => originalSetTimeout(resolve, 10));
    expect(streamCount).toBe(1);
    expect(recordedDelays).toEqual([10_200]);
    first.abort();
    await firstLoop;

    currentNow += 2_000;
    const second = new AbortController();
    const secondLoop = runSessionEventStreamLoop({
      queryClient,
      sessionId: 'sesn_429',
      workspaceId: 'workspace_123',
      threadId: '',
      signal: second.signal,
      onCacheChange: () => undefined,
      reconnectJitterMs: () => 0,
      now: () => currentNow,
    });
    await new Promise((resolve) => originalSetTimeout(resolve, 10));
    expect(streamCount).toBe(1);
    expect(recordedDelays).toEqual([10_200, 8_200]);
    expect(queryClient.getQueryData(rateLimitKey)).toBe(20_200);
    second.abort();
    await secondLoop;

    expect(scheduledGc).toBeDefined();
    scheduledGc?.();
    expect(queryClient.getQueryData(rateLimitKey)).toBeUndefined();
  } finally {
    window.setTimeout = originalSetTimeout;
    globalThis.setTimeout = originalGlobalSetTimeout;
    globalThis.clearTimeout = originalGlobalClearTimeout;
  }
});

test('suppresses late connected callback when history resolves during the stream close turn', async () => {
  const queryClient = new QueryClient();
  const controller = new AbortController();
  const connectionChanges: boolean[] = [];
  let resolveHistory: ((response: Response) => void) | undefined;
  let streamCount = 0;

  globalThis.fetch = async (input) => {
    if (String(input).includes('/stream?')) {
      streamCount += 1;
      return new Response(
        new ReadableStream({
          start(stream) {
            stream.enqueue(new TextEncoder().encode(': connected\n\n'));
            stream.close();
          },
        }),
        { headers: { 'Content-Type': 'text/event-stream' } },
      );
    }
    return new Promise<Response>((resolve) => {
      resolveHistory = resolve;
    });
  };

  const loop = runSessionEventStreamLoop({
    queryClient,
    sessionId: 'sesn_close_turn',
    workspaceId: 'workspace_123',
    threadId: '',
    signal: controller.signal,
    onCacheChange: () => undefined,
    onConnectionChange: (value) => connectionChanges.push(value),
    reconnectJitterMs: () => 0,
  });

  await new Promise((resolve) => setTimeout(resolve, 0));
  resolveHistory?.(Response.json({ data: [{ id: 'sevt_late', type: 'user.message' }], next_page: null }));
  await new Promise((resolve) => setTimeout(resolve, 30));
  controller.abort();
  await loop;

  expect(streamCount).toBe(1);
  expect(connectionChanges).toEqual([]);
});

test('recovers via reconnect and history scan when the 1.5s post-idle reconciliation returns 503', async () => {
  const queryClient = new QueryClient();
  const controller = new AbortController();
  const originalSetTimeout = window.setTimeout;
  window.setTimeout = ((callback: TimerHandler, delay?: number) => {
    if (typeof delay === 'number' && delay >= 1000 && delay < 90_000) {
      return originalSetTimeout(callback, 0);
    }
    return originalSetTimeout(callback, delay);
  }) as typeof window.setTimeout;

  let streamCount = 0;
  let historyCalls = 0;
  const encoder = new TextEncoder();
  const frame = (event: object) => encoder.encode(`data: ${JSON.stringify(event)}\n\n`);
  let emitFirstStream: ((chunk: Uint8Array) => void) | undefined;

  globalThis.fetch = async (input, init) => {
    if (String(input).includes('/stream?')) {
      streamCount += 1;
      const attempt = streamCount;
      return new Response(
        new ReadableStream<Uint8Array>({
          start(stream) {
            stream.enqueue(encoder.encode(': connected\n\n'));
            if (attempt === 1) emitFirstStream = (chunk) => stream.enqueue(chunk);
            init?.signal?.addEventListener('abort', () => stream.close(), { once: true });
          },
        }),
        { headers: { 'Content-Type': 'text/event-stream' } },
      );
    }
    historyCalls += 1;
    if (historyCalls === 1) {
      return Response.json({ data: [], next_page: null });
    }
    if (historyCalls === 2) {
      emitFirstStream?.(
        frame({
          id: 'sevt_answer',
          type: 'agent.message',
          processed_at: '2026-08-26T13:13:02Z',
          content: [{ type: 'text', text: 'Final answer' }],
        }),
      );
      return new Response('Service Unavailable', { status: 503 });
    }
    return Response.json({
      data: [
        {
          id: 'sevt_answer',
          type: 'agent.message',
          processed_at: '2026-08-26T13:13:02Z',
          content: [{ type: 'text', text: 'Final answer' }],
        },
        { id: 'sevt_idle', type: 'session.status_idle', processed_at: '2026-08-26T13:13:03Z' },
      ],
      next_page: null,
    });
  };

  let syncCount = 0;
  try {
    await runSessionEventStreamLoop({
      queryClient,
      sessionId: 'sesn_reconcile_503',
      workspaceId: 'workspace_123',
      threadId: '',
      signal: controller.signal,
      onCacheChange: () => undefined,
      onHistorySynced: () => {
        syncCount += 1;
        if (syncCount === 1) {
          emitFirstStream?.(frame({ type: 'event_start', event: { id: 'sevt_answer', type: 'agent.message' } }));
          emitFirstStream?.(frame({ id: 'sevt_idle', type: 'session.status_idle' }));
        } else if (syncCount === 2) {
          controller.abort();
        }
      },
      reconnectJitterMs: () => 0,
    });
  } finally {
    window.setTimeout = originalSetTimeout;
    controller.abort();
  }

  expect(streamCount).toBe(2);
  expect(historyCalls).toBe(3);
  const cache = queryClient.getQueryData<SessionDetailEventCache>(
    sessionDetailEventCacheKey('workspace_123', 'sesn_reconcile_503', ''),
  );
  expect(cache?.historyComplete).toBe(true);
  expect(sessionDetailScopeEvents(queryClient, 'workspace_123', 'sesn_reconcile_503', ['']).map((e) => e.id)).toEqual([
    'sevt_answer',
    'sevt_idle',
  ]);
});

test('honors 10s rate-limit delay when history returns 429 on an open stream', async () => {
  const queryClient = new QueryClient();
  const controller = new AbortController();
  const rateLimitKey = ['managed-agents', 'session-stream-rate-limit', 'workspace_123', 'sesn_hist_429', ''] as const;
  const recordedDelays: number[] = [];
  const originalSetTimeout = window.setTimeout;
  window.setTimeout = ((callback: TimerHandler, delay?: number) => {
    if (typeof delay === 'number' && delay >= 1000 && delay < 90_000) {
      recordedDelays.push(delay);
    }
    return originalSetTimeout(callback, delay);
  }) as typeof window.setTimeout;

  globalThis.fetch = async (input, init) => {
    if (String(input).includes('/stream?')) {
      return new Response(
        new ReadableStream<Uint8Array>({
          start(stream) {
            stream.enqueue(new TextEncoder().encode(': connected\n\n'));
            init?.signal?.addEventListener('abort', () => stream.close(), { once: true });
          },
        }),
        { headers: { 'Content-Type': 'text/event-stream' } },
      );
    }
    return new Response('Too Many Requests', { status: 429 });
  };

  try {
    const loop = runSessionEventStreamLoop({
      queryClient,
      sessionId: 'sesn_hist_429',
      workspaceId: 'workspace_123',
      threadId: '',
      signal: controller.signal,
      onCacheChange: () => undefined,
      reconnectJitterMs: () => 150,
      now: () => 50_000,
    });
    await new Promise((resolve) => originalSetTimeout(resolve, 20));
    expect(recordedDelays).toEqual([10_150]);
    expect(queryClient.getQueryData(rateLimitKey)).toBe(60_150);
    controller.abort();
    await loop;
  } finally {
    window.setTimeout = originalSetTimeout;
    controller.abort();
  }
});

test('stops permanently when history returns 404 on an open stream', async () => {
  const queryClient = new QueryClient();
  const controller = new AbortController();
  let streamCount = 0;
  let historyCount = 0;
  globalThis.fetch = async (input, init) => {
    if (String(input).includes('/stream?')) {
      streamCount += 1;
      if (streamCount > 1) {
        controller.abort(new Error('unexpected reconnect after 404'));
        throw controller.signal.reason;
      }
      return new Response(
        new ReadableStream<Uint8Array>({
          start(stream) {
            stream.enqueue(new TextEncoder().encode(': connected\n\n'));
            init?.signal?.addEventListener('abort', () => stream.close(), { once: true });
          },
        }),
        { headers: { 'Content-Type': 'text/event-stream' } },
      );
    }
    historyCount += 1;
    return new Response('Not Found', { status: 404 });
  };

  let timeout: ReturnType<typeof setTimeout>;
  try {
    await expect(
      Promise.race([
        runSessionEventStreamLoop({
          queryClient,
          sessionId: 'sesn_hist_404',
          workspaceId: 'workspace_123',
          threadId: '',
          signal: controller.signal,
          onCacheChange: () => undefined,
          reconnectJitterMs: () => 0,
        }),
        new Promise<never>((_resolve, reject) => {
          timeout = setTimeout(() => reject(new Error('404 loop timed out')), 2500);
        }),
      ]),
    ).rejects.toThrow('Could not list session events (404)');
  } finally {
    clearTimeout(timeout!);
    controller.abort();
  }

  expect(streamCount).toBe(1);
  expect(historyCount).toBe(1);
});

test('backs off exponentially across repeated 503 history failures on an open stream and resets only after history succeeds', async () => {
  const queryClient = new QueryClient();
  const controller = new AbortController();
  const recordedDelays: number[] = [];
  const originalSetTimeout = window.setTimeout;
  window.setTimeout = ((callback: TimerHandler, delay?: number) => {
    if (typeof delay === 'number' && delay >= 1000 && delay < 90_000) {
      recordedDelays.push(delay);
      return originalSetTimeout(callback, 0);
    }
    return originalSetTimeout(callback, delay);
  }) as typeof window.setTimeout;

  let historyCount = 0;
  globalThis.fetch = async (input, init) => {
    if (String(input).includes('/stream?')) {
      return new Response(
        new ReadableStream<Uint8Array>({
          start(stream) {
            stream.enqueue(new TextEncoder().encode(': connected\n\n'));
            if (historyCount === 4) {
              stream.close();
              return;
            }
            init?.signal?.addEventListener('abort', () => stream.close(), { once: true });
          },
        }),
        { headers: { 'Content-Type': 'text/event-stream' } },
      );
    }
    historyCount += 1;
    if (historyCount <= 3) {
      return new Response('Service Unavailable', { status: 503 });
    }
    return Response.json({ data: [{ id: 'sevt_ok', type: 'user.message' }], next_page: null });
  };

  let syncCount = 0;
  try {
    await runSessionEventStreamLoop({
      queryClient,
      sessionId: 'sesn_hist_503',
      workspaceId: 'workspace_123',
      threadId: '',
      signal: controller.signal,
      onCacheChange: () => undefined,
      onHistorySynced: () => {
        syncCount += 1;
        if (syncCount === 3) controller.abort();
      },
      reconnectJitterMs: () => 0,
    });
  } finally {
    window.setTimeout = originalSetTimeout;
    controller.abort();
  }

  expect(recordedDelays).toEqual([1000, 2000, 4000, 1000]);
});
