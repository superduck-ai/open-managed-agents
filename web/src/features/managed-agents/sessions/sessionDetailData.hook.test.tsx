import { afterEach, expect, test } from 'bun:test';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { resetTestDom } from '../../../test/setup';
import { mergeSessionStreamFrame, sessionDetailScopeEvents } from '../api';
import { useSessionDetailEventData } from './sessionDetailData';

const { act, cleanup, renderHook, waitFor } = await import('@testing-library/react');
const originalFetch = globalThis.fetch;

afterEach(() => {
  cleanup();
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
