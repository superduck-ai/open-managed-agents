import { afterEach, expect, test } from 'bun:test';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { resetTestDom, resetTestVisibility, setTestVisibility } from '../../../test/setup';
import { mergeSessionStreamFrame, sessionDetailScopeEvents } from '../api';
import { useSessionDetailEventData } from './sessionDetailData';

const { act, cleanup, renderHook, waitFor } = await import('@testing-library/react');
const originalFetch = globalThis.fetch;

afterEach(() => {
  cleanup();
  resetTestVisibility();
  globalThis.fetch = originalFetch;
});

test('keeps a visible session history cache alive while the detail page is mounted', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_123');
  globalThis.fetch = async () => new Promise<Response>(() => undefined);
  const queryClient = new QueryClient({ defaultOptions: { queries: { gcTime: 10 } } });
  mergeSessionStreamFrame(queryClient, 'workspace_123', 'sesn_123', '', {
    id: 'sevt_old',
    type: 'user.message',
    processed_at: '2026-08-26T13:13:00Z',
  });

  const { result, unmount } = renderHook(
    () =>
      useSessionDetailEventData({
        sessionId: 'sesn_123',
        workspaceId: 'workspace_123',
        threads: [],
        includeArchivedThreads: false,
        live: true,
        refreshKey: 0,
      }),
    { wrapper: ({ children }) => <QueryClientProvider client={queryClient}>{children}</QueryClientProvider> },
  );

  expect(result.current.events.map((event) => event.id)).toEqual(['sevt_old']);
  await new Promise((resolve) => setTimeout(resolve, 30));
  expect(sessionDetailScopeEvents(queryClient, 'workspace_123', 'sesn_123', ['']).map((event) => event.id)).toEqual([
    'sevt_old',
  ]);
  act(() =>
    result.current.appendPrimaryEvents([
      { id: 'sevt_new', type: 'user.message', processed_at: '2026-08-26T13:13:01Z' },
    ]),
  );
  expect(result.current.events.map((event) => event.id)).toEqual(['sevt_old', 'sevt_new']);
  unmount();
  await new Promise((resolve) => setTimeout(resolve, 30));
  expect(sessionDetailScopeEvents(queryClient, 'workspace_123', 'sesn_123', [''])).toEqual([]);
});

test('a permanently unavailable child stream stops showing as loading', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_123');
  let finishChild: ((response: Response) => void) | undefined;
  globalThis.fetch = async (input) =>
    String(input).includes('/threads/')
      ? new Promise<Response>((resolve) => {
          finishChild = resolve;
        })
      : new Response('missing', { status: 404 });
  const queryClient = new QueryClient();
  const threads = [
    { id: 'sthr_child', type: 'session_thread', parent_thread_id: 'sthr_primary', created_at: '2026-08-26T13:13:00Z' },
  ];
  const { result } = renderHook(
    () =>
      useSessionDetailEventData({
        sessionId: 'sesn_123',
        workspaceId: 'workspace_123',
        threads,
        selectedThreadId: threads[0].id,
        includeArchivedThreads: false,
        live: true,
        refreshKey: 0,
      }),
    { wrapper: ({ children }) => <QueryClientProvider client={queryClient}>{children}</QueryClientProvider> },
  );

  await waitFor(() => expect(finishChild).toBeDefined());
  expect(result.current.childLoading).toBe(true);
  await act(async () => finishChild?.(new Response('missing', { status: 404 })));
  await waitFor(() => expect(result.current.childLoading).toBe(false));
});

test('25 children share two background reads and only the selected live child streams', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_123');
  const threads = Array.from({ length: 25 }, (_, index) => ({
    id: `sthr_${index}`,
    type: 'session_thread',
    parent_thread_id: 'sthr_primary',
    created_at: '2026-08-26T13:13:00Z',
    status: index === 23 ? 'terminated' : index === 0 ? 'idle' : 'running',
    archived_at: index === 24 ? '2026-08-26T13:14:00Z' : null,
  }));
  const streams = new Map<string, AbortSignal>();
  let activeReads = 0;
  let peakReads = 0;
  let peakStreams = 0;
  globalThis.fetch = async (input, init) => {
    const url = String(input);
    const id = url.match(/\/threads\/([^/]+)/)?.[1] ?? 'main';
    if (url.includes('/stream?')) {
      const signal = init?.signal;
      if (!signal) throw new Error('missing cancellation signal');
      streams.set(id, signal);
      peakStreams = Math.max(peakStreams, [...streams.values()].filter((item) => !item.aborted).length);
      return new Response(
        new ReadableStream({
          start(controller) {
            signal.addEventListener('abort', () => controller.close(), { once: true });
          },
        }),
        { headers: { 'Content-Type': 'text/event-stream' } },
      );
    }
    if (id === 'main') return Response.json({ data: [] });
    peakReads = Math.max(peakReads, ++activeReads);
    await new Promise((resolve) => setTimeout(resolve, 2));
    activeReads--;
    return Response.json({
      data: [{ id: `event_${id}`, type: 'agent.message', processed_at: '2026-08-26T13:13:00Z' }],
    });
  };
  const queryClient = new QueryClient();
  const { result, rerender, unmount } = renderHook(
    (selectedThreadId: string) =>
      useSessionDetailEventData({
        sessionId: 'sesn_123',
        workspaceId: 'workspace_123',
        threads,
        selectedThreadId,
        includeArchivedThreads: true,
        live: true,
        refreshKey: 0,
      }),
    {
      initialProps: '',
      wrapper: ({ children }) => <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>,
    },
  );
  await waitFor(() => expect(result.current.events).toHaveLength(25));
  expect([...streams.keys()]).toEqual(['main']);
  expect(peakReads).toBeLessThanOrEqual(2);
  const primary = streams.get('main');
  rerender('sthr_0');
  await waitFor(() => expect(streams.get('sthr_0')?.aborted).toBe(false));
  rerender('sthr_1');
  await waitFor(() => expect(streams.get('sthr_1')?.aborted).toBe(false));
  expect(streams.get('sthr_0')?.aborted).toBe(true);
  rerender('');
  expect(streams.get('sthr_1')?.aborted).toBe(true);
  rerender('sthr_23');
  rerender('sthr_24');
  expect([...streams.keys()]).toEqual(['main', 'sthr_0', 'sthr_1']);
  expect(peakStreams).toBe(2);
  expect(primary?.aborted).toBe(false);
  unmount();
  expect(primary?.aborted).toBe(true);
});

test('hiding a tab aborts main and selected child SSE without triggering background child history reads', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_123');
  const threads = [
    {
      id: 'sthr_selected',
      type: 'session_thread',
      parent_thread_id: 'sthr_primary',
      created_at: '2026-08-26T13:13:00Z',
      status: 'idle',
    },
    {
      id: 'sthr_other',
      type: 'session_thread',
      parent_thread_id: 'sthr_primary',
      created_at: '2026-08-26T13:13:01Z',
      status: 'idle',
    },
  ];
  const streams = new Map<string, AbortSignal>();
  const historyRequests: string[] = [];
  globalThis.fetch = async (input, init) => {
    const url = String(input);
    const id = url.match(/\/threads\/([^/]+)/)?.[1] ?? 'main';
    if (url.includes('/stream?')) {
      const signal = init?.signal;
      if (!signal) throw new Error('missing cancellation signal');
      streams.set(id, signal);
      return new Response(
        new ReadableStream({
          start(controller) {
            controller.enqueue(new TextEncoder().encode(': connected\n\n'));
            signal.addEventListener('abort', () => controller.close(), { once: true });
          },
        }),
        { headers: { 'Content-Type': 'text/event-stream' } },
      );
    }
    historyRequests.push(id);
    return Response.json({ data: [{ id: `evt_${id}`, type: 'agent.message', processed_at: '2026-08-26T13:13:00Z' }] });
  };

  const queryClient = new QueryClient();
  const { result } = renderHook(
    () =>
      useSessionDetailEventData({
        sessionId: 'sesn_123',
        workspaceId: 'workspace_123',
        threads,
        selectedThreadId: 'sthr_selected',
        includeArchivedThreads: false,
        live: true,
        refreshKey: 0,
      }),
    { wrapper: ({ children }) => <QueryClientProvider client={queryClient}>{children}</QueryClientProvider> },
  );

  await waitFor(() => expect(result.current.connected).toBe(true));
  await waitFor(() => expect(streams.get('sthr_selected')?.aborted).toBe(false));
  await waitFor(() => expect(historyRequests).toContain('sthr_other'));

  const beforeHideCount = historyRequests.length;
  act(() => setTestVisibility('hidden'));

  expect(streams.get('main')?.aborted).toBe(true);
  expect(streams.get('sthr_selected')?.aborted).toBe(true);
  expect(result.current.connected).toBe(false);
  await new Promise((resolve) => setTimeout(resolve, 30));
  expect(historyRequests.slice(beforeHideCount)).toEqual([]);
});

test('mounting in a hidden tab opens zero streams or event reads until the tab becomes visible', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_123');
  setTestVisibility('hidden');
  const threads = [
    {
      id: 'sthr_selected',
      type: 'session_thread',
      parent_thread_id: 'sthr_primary',
      created_at: '2026-08-26T13:13:00Z',
      status: 'running',
    },
    {
      id: 'sthr_other',
      type: 'session_thread',
      parent_thread_id: 'sthr_primary',
      created_at: '2026-08-26T13:13:01Z',
      status: 'running',
    },
  ];
  const calls: string[] = [];
  globalThis.fetch = async (input, init) => {
    const url = String(input);
    calls.push(url);
    if (url.includes('/stream?')) {
      return new Response(
        new ReadableStream({
          start(controller) {
            controller.enqueue(new TextEncoder().encode(': connected\n\n'));
            init?.signal?.addEventListener('abort', () => controller.close(), { once: true });
          },
        }),
        { headers: { 'Content-Type': 'text/event-stream' } },
      );
    }
    const id = url.match(/\/threads\/([^/]+)/)?.[1] ?? 'main';
    return Response.json({ data: [{ id: `evt_${id}`, type: 'agent.message', processed_at: '2026-08-26T13:13:00Z' }] });
  };

  const queryClient = new QueryClient();
  const { result } = renderHook(
    () =>
      useSessionDetailEventData({
        sessionId: 'sesn_123',
        workspaceId: 'workspace_123',
        threads,
        selectedThreadId: 'sthr_selected',
        includeArchivedThreads: false,
        live: true,
        refreshKey: 0,
      }),
    { wrapper: ({ children }) => <QueryClientProvider client={queryClient}>{children}</QueryClientProvider> },
  );

  await new Promise((resolve) => setTimeout(resolve, 30));
  expect(calls).toEqual([]);
  expect(result.current.loading).toBe(false);
  expect(result.current.childLoading).toBe(false);
  expect(result.current.connected).toBe(false);

  act(() => setTestVisibility('visible'));

  await waitFor(() => expect(result.current.connected).toBe(true));
  await waitFor(() =>
    expect(result.current.events.map((event) => event.id)).toEqual(['evt_main', 'evt_sthr_selected', 'evt_sthr_other']),
  );
  expect(calls.some((url) => url.includes('/events/stream?'))).toBe(true);
  expect(calls.some((url) => url.includes('/threads/sthr_selected/stream?'))).toBe(true);
});

for (const initialEmpty of [false, true]) {
  test(`returning visible reconciles missed events without flashing loading (${initialEmpty ? 'empty' : 'populated'} session)`, async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_123');
    const threads = [
      {
        id: 'sthr_selected',
        type: 'session_thread',
        parent_thread_id: 'sthr_primary',
        created_at: '2026-08-26T13:13:00Z',
        status: 'idle',
      },
    ];
    let phase = 1;
    let mainStreamCount = 0;
    globalThis.fetch = async (input, init) => {
      const url = String(input);
      const id = url.match(/\/threads\/([^/]+)/)?.[1] ?? 'main';
      if (url.includes('/stream?')) {
        if (id === 'main') mainStreamCount += 1;
        return new Response(
          new ReadableStream({
            start(controller) {
              controller.enqueue(new TextEncoder().encode(': connected\n\n'));
              init?.signal?.addEventListener('abort', () => controller.close(), { once: true });
            },
          }),
          { headers: { 'Content-Type': 'text/event-stream' } },
        );
      }
      if (id === 'main') {
        const data = [
          ...(initialEmpty ? [] : [{ id: 'evt_initial', type: 'user.message', processed_at: '2026-08-26T13:13:00Z' }]),
          ...(phase >= 2
            ? [{ id: 'evt_missed_main', type: 'agent.message', processed_at: '2026-08-26T13:13:05Z' }]
            : []),
        ];
        return Response.json({ data, next_page: null });
      }
      const childData = [
        ...(initialEmpty
          ? []
          : [{ id: 'evt_child_initial', type: 'agent.message', processed_at: '2026-08-26T13:13:01Z' }]),
        ...(phase >= 2
          ? [{ id: 'evt_missed_child', type: 'agent.message', processed_at: '2026-08-26T13:13:06Z' }]
          : []),
      ];
      return Response.json({ data: childData, next_page: null });
    };

    const queryClient = new QueryClient();
    const loadingDuringResume: boolean[] = [];
    const childLoadingDuringResume: boolean[] = [];
    let recordingResume = false;
    const { result } = renderHook(
      () => {
        const state = useSessionDetailEventData({
          sessionId: 'sesn_123',
          workspaceId: 'workspace_123',
          threads,
          selectedThreadId: 'sthr_selected',
          includeArchivedThreads: false,
          live: true,
          refreshKey: 0,
        });
        if (recordingResume) {
          loadingDuringResume.push(state.loading);
          childLoadingDuringResume.push(state.childLoading);
        }
        return state;
      },
      { wrapper: ({ children }) => <QueryClientProvider client={queryClient}>{children}</QueryClientProvider> },
    );

    await waitFor(() => expect(result.current.connected).toBe(true));
    await waitFor(() => expect(result.current.loading).toBe(false));
    await waitFor(() => expect(result.current.childLoading).toBe(false));

    act(() => setTestVisibility('hidden'));
    expect(result.current.connected).toBe(false);

    phase = 2;
    recordingResume = true;
    act(() => setTestVisibility('visible'));

    await waitFor(() => expect(result.current.connected).toBe(true));
    await waitFor(() => expect(result.current.events.map((event) => event.id)).toContain('evt_missed_main'));
    await waitFor(() => expect(result.current.events.map((event) => event.id)).toContain('evt_missed_child'));
    expect(mainStreamCount).toBe(2);
    expect(loadingDuringResume.every((value) => value === false)).toBe(true);
    expect(childLoadingDuringResume.every((value) => value === false)).toBe(true);
  });
}

test('hiding a tab cancels queued background child-history queries so remaining children do not start while hidden', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_123');
  const threads = Array.from({ length: 6 }, (_, index) => ({
    id: `sthr_${index}`,
    type: 'session_thread',
    parent_thread_id: 'sthr_primary',
    created_at: `2026-08-26T13:13:0${index}Z`,
    status: 'running',
  }));
  const startedChildren: string[] = [];
  const resolvers: Array<() => void> = [];
  globalThis.fetch = async (input, init) => {
    const url = String(input);
    if (url.includes('/stream?')) {
      return new Response(
        new ReadableStream({
          start(controller) {
            controller.enqueue(new TextEncoder().encode(': connected\n\n'));
            init?.signal?.addEventListener('abort', () => controller.close(), { once: true });
          },
        }),
        { headers: { 'Content-Type': 'text/event-stream' } },
      );
    }
    const threadMatch = url.match(/\/threads\/([^/]+)\/events\?/);
    if (!threadMatch) {
      return Response.json({ data: [], next_page: null });
    }
    startedChildren.push(threadMatch[1]);
    return new Promise<Response>((resolve) => {
      resolvers.push(() =>
        resolve(
          Response.json({
            data: [{ id: `evt_${threadMatch[1]}`, type: 'agent.message', processed_at: '2026-08-26T13:13:00Z' }],
            next_page: null,
          }),
        ),
      );
    });
  };

  const queryClient = new QueryClient();
  renderHook(
    () =>
      useSessionDetailEventData({
        sessionId: 'sesn_123',
        workspaceId: 'workspace_123',
        threads,
        includeArchivedThreads: false,
        live: true,
        refreshKey: 0,
      }),
    { wrapper: ({ children }) => <QueryClientProvider client={queryClient}>{children}</QueryClientProvider> },
  );

  await waitFor(() => expect(startedChildren).toHaveLength(2));
  act(() => setTestVisibility('hidden'));
  await new Promise((resolve) => setTimeout(resolve, 10));
  resolvers.splice(0).forEach((release) => release());
  await new Promise((resolve) => setTimeout(resolve, 30));

  expect(startedChildren).toHaveLength(2);
});

test('interrupted first load keeps loading true on return until page 1 finishes', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_123');
  let listCalls = 0;
  let resolveSecondLoad: ((response: Response) => void) | undefined;
  globalThis.fetch = async (input, init) => {
    const url = String(input);
    if (url.includes('/stream?')) {
      return new Response(
        new ReadableStream({
          start(controller) {
            controller.enqueue(new TextEncoder().encode(': connected\n\n'));
            init?.signal?.addEventListener('abort', () => controller.close(), { once: true });
          },
        }),
        { headers: { 'Content-Type': 'text/event-stream' } },
      );
    }
    listCalls += 1;
    if (listCalls === 1) {
      return new Promise<Response>((_resolve, reject) => {
        init?.signal?.addEventListener('abort', () => reject(init.signal?.reason), { once: true });
      });
    }
    return new Promise<Response>((resolve) => {
      resolveSecondLoad = resolve;
    });
  };

  const queryClient = new QueryClient();
  const { result } = renderHook(
    () =>
      useSessionDetailEventData({
        sessionId: 'sesn_123',
        workspaceId: 'workspace_123',
        threads: [],
        includeArchivedThreads: false,
        live: true,
        refreshKey: 0,
      }),
    { wrapper: ({ children }) => <QueryClientProvider client={queryClient}>{children}</QueryClientProvider> },
  );

  await waitFor(() => expect(listCalls).toBe(1));
  expect(result.current.loading).toBe(true);

  act(() => setTestVisibility('hidden'));
  expect(result.current.loading).toBe(false);

  act(() => setTestVisibility('visible'));
  await waitFor(() => expect(listCalls).toBe(2));
  expect(result.current.loading).toBe(true);

  await act(async () => {
    resolveSecondLoad?.(
      Response.json({
        data: [{ id: 'evt_loaded', type: 'user.message', processed_at: '2026-08-26T13:13:00Z' }],
        next_page: null,
      }),
    );
  });
  await waitFor(() => expect(result.current.loading).toBe(false));
  expect(result.current.events.map((event) => event.id)).toEqual(['evt_loaded']);
});

test('quick hide and return after 429 honors the remaining rate-limit delay before reopening SSE', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_123');
  let streamAttempts = 0;
  globalThis.fetch = async (input) => {
    if (String(input).includes('/stream?')) {
      streamAttempts += 1;
      return new Response('Too Many Requests', { status: 429 });
    }
    return Response.json({ data: [], next_page: null });
  };

  const queryClient = new QueryClient();
  renderHook(
    () =>
      useSessionDetailEventData({
        sessionId: 'sesn_123',
        workspaceId: 'workspace_123',
        threads: [],
        includeArchivedThreads: false,
        live: true,
        refreshKey: 0,
      }),
    { wrapper: ({ children }) => <QueryClientProvider client={queryClient}>{children}</QueryClientProvider> },
  );

  await waitFor(() => expect(streamAttempts).toBe(1));
  act(() => setTestVisibility('hidden'));
  await new Promise((resolve) => setTimeout(resolve, 20));
  act(() => setTestVisibility('visible'));
  await new Promise((resolve) => setTimeout(resolve, 40));

  expect(streamAttempts).toBe(1);
});

test('read-only mode defers hidden mount reads and clears a 503 error after visible recovery', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_123');
  setTestVisibility('hidden');
  let requests = 0;
  globalThis.fetch = async () => {
    requests += 1;
    if (requests === 1) {
      return new Response('Service Unavailable', { status: 503 });
    }
    return Response.json({
      data: [{ id: 'evt_recovered', type: 'agent.message', processed_at: '2026-08-26T13:13:00Z' }],
      next_page: null,
    });
  };

  const queryClient = new QueryClient();
  const { result } = renderHook(
    () =>
      useSessionDetailEventData({
        sessionId: 'sesn_123',
        workspaceId: 'workspace_123',
        threads: [],
        includeArchivedThreads: false,
        live: false,
        refreshKey: 0,
      }),
    { wrapper: ({ children }) => <QueryClientProvider client={queryClient}>{children}</QueryClientProvider> },
  );

  await new Promise((resolve) => setTimeout(resolve, 30));
  expect(requests).toBe(0);
  expect(result.current.loading).toBe(false);

  act(() => setTestVisibility('visible'));
  await waitFor(() => expect(result.current.error).toContain('503'));
  expect(requests).toBe(1);

  act(() => setTestVisibility('hidden'));
  act(() => setTestVisibility('visible'));
  await waitFor(() => expect(result.current.events.map((event) => event.id)).toEqual(['evt_recovered']));
  expect(result.current.error).toBeNull();
  expect(requests).toBe(2);
});

test('keeps empty-session ready state across a second quick tab switch after an interrupted refresh', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_123');
  let historyCalls = 0;
  let resolveThirdHistory: ((response: Response) => void) | undefined;
  globalThis.fetch = async (input, init) => {
    const url = String(input);
    if (url.includes('/stream?')) {
      return new Response(
        new ReadableStream({
          start(controller) {
            controller.enqueue(new TextEncoder().encode(': connected\n\n'));
            init?.signal?.addEventListener('abort', () => controller.close(), { once: true });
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
      return new Promise<Response>((_resolve, reject) => {
        init?.signal?.addEventListener('abort', () => reject(init.signal?.reason), { once: true });
      });
    }
    return new Promise<Response>((resolve) => {
      resolveThirdHistory = resolve;
    });
  };

  const queryClient = new QueryClient();
  const secondReturnLoading: boolean[] = [];
  let recordSecondReturn = false;
  const { result } = renderHook(
    () => {
      const state = useSessionDetailEventData({
        sessionId: 'sesn_123',
        workspaceId: 'workspace_123',
        threads: [],
        includeArchivedThreads: false,
        live: true,
        refreshKey: 0,
      });
      if (recordSecondReturn) secondReturnLoading.push(state.loading);
      return state;
    },
    { wrapper: ({ children }) => <QueryClientProvider client={queryClient}>{children}</QueryClientProvider> },
  );

  await waitFor(() => expect(result.current.connected).toBe(true));
  expect(result.current.historyComplete).toBe(true);
  expect(result.current.loading).toBe(false);

  act(() => setTestVisibility('hidden'));
  act(() => setTestVisibility('visible'));
  await waitFor(() => expect(historyCalls).toBe(2));
  expect(result.current.loading).toBe(false);

  act(() => setTestVisibility('hidden'));
  recordSecondReturn = true;
  act(() => setTestVisibility('visible'));
  await waitFor(() => expect(historyCalls).toBe(3));
  expect(secondReturnLoading.every((value) => value === false)).toBe(true);

  await act(async () => {
    resolveThirdHistory?.(Response.json({ data: [], next_page: null }));
  });
  await waitFor(() => expect(result.current.connected).toBe(true));
  expect(result.current.historyComplete).toBe(true);
});

test('remembers already-complete empty caches after reopening with the same QueryClient when hidden mid-refresh', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_123');
  const childThread = {
    id: 'sthr_empty_child',
    type: 'session_thread' as const,
    name: 'worker',
    parent_thread_id: 'sthr_root',
    status: 'running',
    created_at: '2026-08-26T13:13:00Z',
    updated_at: '2026-08-26T13:13:00Z',
  };
  let primaryHistoryCalls = 0;
  let childHistoryCalls = 0;
  let resolvePrimaryReturn: ((response: Response) => void) | undefined;
  let resolveChildReturn: ((response: Response) => void) | undefined;
  globalThis.fetch = async (input, init) => {
    const url = String(input);
    if (url.includes('/stream?')) {
      return new Response(
        new ReadableStream({
          start(controller) {
            controller.enqueue(new TextEncoder().encode(': connected\n\n'));
            init?.signal?.addEventListener('abort', () => controller.close(), { once: true });
          },
        }),
        { headers: { 'Content-Type': 'text/event-stream' } },
      );
    }
    if (url.includes('/threads/sthr_empty_child/events?')) {
      childHistoryCalls += 1;
      if (childHistoryCalls === 1) return Response.json({ data: [], next_page: null });
      if (childHistoryCalls === 2) {
        return new Promise<Response>((_resolve, reject) => {
          init?.signal?.addEventListener('abort', () => reject(init.signal?.reason), { once: true });
        });
      }
      return new Promise<Response>((resolve) => {
        resolveChildReturn = resolve;
      });
    }
    primaryHistoryCalls += 1;
    if (primaryHistoryCalls === 1) return Response.json({ data: [], next_page: null });
    if (primaryHistoryCalls === 2) {
      return new Promise<Response>((_resolve, reject) => {
        init?.signal?.addEventListener('abort', () => reject(init.signal?.reason), { once: true });
      });
    }
    return new Promise<Response>((resolve) => {
      resolvePrimaryReturn = resolve;
    });
  };

  const queryClient = new QueryClient();
  const wrapper = ({ children }: { children: React.ReactNode }) => (
    <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
  );
  const firstMount = renderHook(
    () =>
      useSessionDetailEventData({
        sessionId: 'sesn_123',
        workspaceId: 'workspace_123',
        threads: [childThread],
        selectedThreadId: childThread.id,
        includeArchivedThreads: false,
        live: true,
        refreshKey: 0,
      }),
    { wrapper },
  );

  await waitFor(() => expect(firstMount.result.current.connected).toBe(true));
  await waitFor(() => expect(childHistoryCalls).toBe(1));
  expect(firstMount.result.current.historyComplete).toBe(true);
  expect(firstMount.result.current.loading).toBe(false);
  expect(firstMount.result.current.childLoading).toBe(false);
  firstMount.unmount();

  const returnLoading: boolean[] = [];
  const returnChildLoading: boolean[] = [];
  let recordReturn = false;
  const secondMount = renderHook(
    () => {
      const state = useSessionDetailEventData({
        sessionId: 'sesn_123',
        workspaceId: 'workspace_123',
        threads: [childThread],
        selectedThreadId: childThread.id,
        includeArchivedThreads: false,
        live: true,
        refreshKey: 0,
      });
      if (recordReturn) {
        returnLoading.push(state.loading);
        returnChildLoading.push(state.childLoading);
      }
      return state;
    },
    { wrapper },
  );

  await waitFor(() => expect(primaryHistoryCalls).toBe(2));
  await waitFor(() => expect(childHistoryCalls).toBe(2));
  expect(secondMount.result.current.loading).toBe(false);
  expect(secondMount.result.current.childLoading).toBe(false);

  act(() => setTestVisibility('hidden'));
  recordReturn = true;
  act(() => setTestVisibility('visible'));
  await waitFor(() => expect(primaryHistoryCalls).toBe(3));
  await waitFor(() => expect(childHistoryCalls).toBe(3));
  expect(returnLoading.every((value) => value === false)).toBe(true);
  expect(returnChildLoading.every((value) => value === false)).toBe(true);

  await act(async () => {
    resolvePrimaryReturn?.(Response.json({ data: [], next_page: null }));
    resolveChildReturn?.(Response.json({ data: [], next_page: null }));
  });
  await waitFor(() => expect(secondMount.result.current.connected).toBe(true));
  expect(secondMount.result.current.historyComplete).toBe(true);
});
