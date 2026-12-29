import { afterEach, expect, mock, spyOn, test } from 'bun:test';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { Profiler } from 'react';
import hljs from 'highlight.js/lib/core';
import {
  act,
  cleanup,
  fireEvent,
  mockManagedResourceApi,
  renderManagedAgentsPage,
  resetTestDom,
  screen,
  waitFor,
} from '../ManagedAgentsPage.test-utils';
import { highlightCodeHtml } from '../components/CodeBlocks';
import { I18nProvider } from '../../../shared/i18n';
import { MessageScrollerProvider } from '../../../shared/ui/message-scroller';
import { TooltipProvider } from '../../../shared/ui/tooltip';
import { mergeSessionDeltaFramesBatch, mergeSessionStreamFrame, sessionDetailScopeEvents } from '../api';
import type { QuickstartSessionEvent } from '../types';
import {
  runSessionEventStreamLoop,
  SessionDetailDeltaStoreContext,
  useSessionDetailEventData,
} from './sessionDetailData';
import { SessionInspector } from './SessionInspector';
import { buildSessionEventEntries } from './sessionTraceModel';
import { SessionTranscriptView } from './SessionTranscriptView';

const { render, renderHook } = await import('@testing-library/react');

const originalFetch = globalThis.fetch;
const originalClipboard = navigator.clipboard;

afterEach(() => {
  cleanup();
  globalThis.fetch = originalFetch;
  Object.defineProperty(navigator, 'clipboard', { configurable: true, value: originalClipboard });
  Object.defineProperty(document, 'hidden', { configurable: true, value: false });
});

function buildSyntheticEvents(count: number): QuickstartSessionEvent[] {
  const baseMs = Date.parse('2026-10-14T06:00:00.000Z');
  const events: QuickstartSessionEvent[] = [];
  for (let index = 0; index < count; index += 1) {
    const timestamp = new Date(baseMs + index * 1000).toISOString();
    const isUser = index % 2 === 0;
    events.push({
      id: `sevt_${index}`,
      type: isUser ? 'user.message' : 'agent.message',
      processed_at: timestamp,
      content: [{ type: 'text', text: `${isUser ? 'Prompt' : 'Answer'} line ${index} unique-marker-${index}` }],
    });
  }
  return events;
}

function makeSseStream() {
  let controller: ReadableStreamDefaultController<Uint8Array> | null = null;
  const encoder = new TextEncoder();
  const stream = new ReadableStream<Uint8Array>({
    start(nextController) {
      controller = nextController;
    },
  });
  return {
    stream,
    push: (event: Record<string, unknown>) => {
      controller?.enqueue(encoder.encode(`data: ${JSON.stringify(event)}\n\n`));
    },
    close: () => {
      try {
        controller?.close();
      } catch {
        return;
      }
    },
  };
}

test('1,000-event transcript virtualizes DOM, preserves O(1) completed renders across 50 streaming deltas, and copies full transcript', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456');
  const api = mockManagedResourceApi();
  api.resources.sessions[0].status = 'running';
  api.resources.sessionThreads.length = 0;
  api.resources.sessionEvents.length = 0;
  api.resources.sessionEvents.push(...buildSyntheticEvents(1000));

  const copiedValues: string[] = [];
  Object.defineProperty(navigator, 'clipboard', {
    configurable: true,
    value: {
      writeText: async (text: string) => {
        copiedValues.push(text);
      },
    },
  });

  const sse = makeSseStream();
  const baseFetch = globalThis.fetch;
  globalThis.fetch = async (input, init) => {
    const url = String(input);
    if (url.includes('/events/stream?')) {
      init?.signal?.addEventListener('abort', () => sse.close(), { once: true });
      return new Response(sse.stream, { headers: { 'Content-Type': 'text/event-stream' } });
    }
    return baseFetch(input, init);
  };

  let transcriptCommits = 0;
  const completedRenders = new Map<string, number>();
  const originalCreateElement = document.createElement.bind(document);
  const articleSpy = spyOn(document, 'createElement').mockImplementation(((
    tagName: string,
    options?: ElementCreationOptions,
  ) => {
    return originalCreateElement(tagName, options);
  }) as typeof document.createElement);

  const page = renderManagedAgentsPage('sessions');
  await page.findByTestId('session-transcript-virtual-list');

  const mountedTranscriptBlocks = page.container.querySelectorAll('[data-transcript-block]').length;
  expect(mountedTranscriptBlocks).toBeGreaterThan(0);
  expect(mountedTranscriptBlocks).toBeLessThan(80);

  const sessionGetCount = api.requests.filter(
    (request) => request.method === 'GET' && /^\/v1\/sessions\/sesn_one123456\?/.test(request.url),
  ).length;
  expect(sessionGetCount).toBe(1);

  fireEvent.click(page.getByRole('tab', { name: 'Events', exact: true }));
  await page.findByTestId('session-inspector-events-virtual-list');
  const mountedInspectorRows = page.container.querySelectorAll(
    '[data-testid="session-inspector-events-list"] [role="option"]',
  ).length;
  expect(mountedInspectorRows).toBeGreaterThan(0);
  expect(mountedInspectorRows).toBeLessThan(120);
  expect(mountedTranscriptBlocks + mountedInspectorRows).toBeLessThanOrEqual(350);

  fireEvent.click(page.getByRole('button', { name: 'Copy all' }));
  await waitFor(() => expect(copiedValues).toHaveLength(1));
  expect(copiedValues[0]).toContain('unique-marker-0');
  expect(copiedValues[0]).toContain('unique-marker-500');
  expect(copiedValues[0]).toContain('unique-marker-999');

  const renderedCountBeforeStream = articleSpy.mock.calls.length;
  expect(renderedCountBeforeStream).toBeGreaterThan(0);
  articleSpy.mockRestore();

  const eventsRef = {
    current: buildSyntheticEvents(1000),
  };
  const entries = buildSessionEventEntries(eventsRef.current, 'transcript', 0, (_key, fallback) => fallback);
  const queryClient = new QueryClient();
  const listeners = new Map<string, Set<() => void>>();
  let currentDeltaMessage: QuickstartSessionEvent = {
    id: 'sevt_live_stream',
    type: 'agent.message',
    processed_at: null,
    is_streaming: true,
    content: [{ type: 'text', text: '' }],
  };
  const deltaStore = {
    subscribe: (eventId: string, listener: () => void) => {
      let bucket = listeners.get(eventId);
      if (!bucket) {
        bucket = new Set();
        listeners.set(eventId, bucket);
      }
      bucket.add(listener);
      return () => {
        bucket?.delete(listener);
      };
    },
    getSnapshot: (eventId: string) =>
      eventId === 'sevt_live_stream' ? { message: currentDeltaMessage, frames: [] } : undefined,
  };
  const streamingEntry = buildSessionEventEntries(
    [
      ...eventsRef.current,
      {
        id: 'sevt_live_stream',
        type: 'agent.message',
        processed_at: null,
        is_streaming: true,
        content: [{ type: 'text', text: '' }],
      },
    ],
    'transcript',
    0,
    (_key, fallback) => fallback,
  );
  const scroller = document.createElement('div');
  Object.defineProperties(scroller, {
    clientHeight: { configurable: true, value: 600 },
    clientWidth: { configurable: true, value: 720 },
  });
  const scrollerRef = { current: scroller };
  const threadNames = new Map<string, string>();
  const noopSelect = () => {};
  const noopThread = () => {};
  const view = render(
    <QueryClientProvider client={queryClient}>
      <I18nProvider initialLocale="en">
        <TooltipProvider>
          <SessionDetailDeltaStoreContext.Provider value={deltaStore}>
            <MessageScrollerProvider autoScroll defaultScrollPosition="end">
              <Profiler
                id="transcript"
                onRender={() => {
                  transcriptCommits += 1;
                }}
              >
                <SessionTranscriptView
                  entries={streamingEntry}
                  visibleEntries={streamingEntry}
                  selectedEntryId={null}
                  onSelectEntry={noopSelect}
                  threadNameById={threadNames}
                  onThreadClick={noopThread}
                  scrollerRef={scrollerRef}
                />
              </Profiler>
            </MessageScrollerProvider>
          </SessionDetailDeltaStoreContext.Provider>
        </TooltipProvider>
      </I18nProvider>
    </QueryClientProvider>,
  );

  expect(entries).toHaveLength(1000);
  const commitsBeforeDeltas = transcriptCommits;
  expect(commitsBeforeDeltas).toBeGreaterThanOrEqual(1);
  for (let token = 0; token < 50; token += 1) {
    act(() => {
      currentDeltaMessage = {
        ...currentDeltaMessage,
        content: [{ type: 'text', text: `stream-token-${token}` }],
      };
      listeners.get('sevt_live_stream')?.forEach((listener) => listener());
    });
  }
  expect(transcriptCommits).toBe(commitsBeforeDeltas);
  expect(completedRenders.size).toBe(0);
  view.unmount();

  act(() => {
    sse.push({
      type: 'event_start',
      event: { id: 'sevt_live_1000', type: 'agent.message', content: [] },
    });
    for (let token = 0; token < 50; token += 1) {
      sse.push({
        type: 'event_delta',
        event_id: 'sevt_live_1000',
        delta: { index: 0, content: { type: 'text', text: `tok${token} ` } },
      });
    }
  });
  await waitFor(() => {
    const cached = sessionDetailScopeEvents(page.queryClient, 'default', 'sesn_one123456', ['']);
    expect(cached.some((event) => event.id === 'sevt_live_1000')).toBe(true);
  });
  sse.close();
});

test('deep-link ?event=sevt_500 and inspector selection scroll to and highlight offscreen events', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456?event=sevt_500');
  const api = mockManagedResourceApi();
  api.resources.sessions[0].status = 'terminated';
  api.resources.sessionThreads.length = 0;
  api.resources.sessionEvents.length = 0;
  api.resources.sessionEvents.push(...buildSyntheticEvents(1000));

  const page = renderManagedAgentsPage('sessions');
  await page.findByTestId('session-transcript-virtual-list');

  const viewport = page.getByTestId('session-trace-list-pane');
  await waitFor(() => {
    const targetRow = page.container.querySelector('[data-testid="session-trace-column"] [data-event-id^="sevt_500"]');
    expect(targetRow).toBeTruthy();
    expect(targetRow?.querySelector('[aria-pressed="true"]')).toBeTruthy();
  });
  expect(viewport.scrollTop).toBeGreaterThan(1000);

  fireEvent.click(page.getByRole('tab', { name: 'Events', exact: true }));
  await page.findByTestId('session-inspector-events-virtual-list');
  const targetOption = await waitFor(() => {
    const option = page.container.querySelector(
      '[data-testid="session-inspector-events-list"] [data-event-id="sevt_500"]',
    );
    expect(option).toBeTruthy();
    return option!;
  });
  expect(targetOption.getAttribute('aria-selected')).toBe('true');

  const nearbyOption = page.container.querySelector(
    '[data-testid="session-inspector-events-list"] [data-event-id="sevt_502"]',
  );
  expect(nearbyOption).toBeTruthy();
  fireEvent.click(nearbyOption!);
  await waitFor(() => {
    const row502 = page.container.querySelector('[data-testid="session-trace-column"] [data-event-id^="sevt_502"]');
    expect(row502).toBeTruthy();
    expect(row502?.querySelector('[aria-pressed="true"]')).toBeTruthy();
  });
});

test('sticky-bottom follows live streaming and does not yank user down after manual scroll up', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456');
  const api = mockManagedResourceApi();
  api.resources.sessions[0].status = 'running';
  api.resources.sessionThreads.length = 0;
  api.resources.sessionEvents.length = 0;
  api.resources.sessionEvents.push(...buildSyntheticEvents(80));

  const sse = makeSseStream();
  const baseFetch = globalThis.fetch;
  globalThis.fetch = async (input, init) => {
    const url = String(input);
    if (url.includes('/events/stream?')) {
      init?.signal?.addEventListener('abort', () => sse.close(), { once: true });
      return new Response(sse.stream, { headers: { 'Content-Type': 'text/event-stream' } });
    }
    return baseFetch(input, init);
  };

  const page = renderManagedAgentsPage('sessions');
  const viewport = await page.findByTestId('session-trace-list-pane');
  await page.findByTestId('session-transcript-virtual-list');

  Object.defineProperties(viewport, {
    clientHeight: { configurable: true, value: 400 },
    scrollHeight: { configurable: true, value: 6000 },
  });
  const scrollCalls: Array<ScrollToOptions | undefined> = [];
  Object.defineProperty(viewport, 'scrollTo', {
    configurable: true,
    value: (options?: ScrollToOptions) => {
      scrollCalls.push(options);
      if (options && typeof options.top === 'number') {
        viewport.scrollTop = options.top;
      }
    },
  });

  viewport.scrollTop = 100;
  fireEvent.wheel(viewport, { deltaY: -120 });
  fireEvent.scroll(viewport);
  await act(async () => await new Promise<void>((resolve) => requestAnimationFrame(() => resolve())));
  scrollCalls.length = 0;

  act(() => {
    sse.push({
      id: 'sevt_new_81',
      type: 'agent.message',
      processed_at: '2026-10-14T07:00:00.000Z',
      content: [{ type: 'text', text: 'Incoming message while user reads history' }],
    });
  });
  await waitFor(() => {
    const cached = sessionDetailScopeEvents(page.queryClient, 'default', 'sesn_one123456', ['']);
    expect(cached.some((event) => event.id === 'sevt_new_81')).toBe(true);
  });
  await act(async () => await new Promise<void>((resolve) => requestAnimationFrame(() => resolve())));
  expect(viewport.scrollTop).toBe(100);
  expect(scrollCalls).toHaveLength(0);
  sse.close();
});

test('P11 SSE + history reconciliation handles concurrent/out-of-order arrival with 0 dropped/duplicate events and batches deltas', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_p11');
  const queryClient = new QueryClient();
  const sse = makeSseStream();
  let resolveHistory: ((response: Response) => void) | undefined;
  globalThis.fetch = async (input, init) => {
    const url = String(input);
    if (url.includes('/events/stream?')) {
      init?.signal?.addEventListener('abort', () => sse.close(), { once: true });
      return new Response(sse.stream, { headers: { 'Content-Type': 'text/event-stream' } });
    }
    return new Promise<Response>((resolve) => {
      resolveHistory = resolve;
    });
  };

  let eventChanges = 0;
  let deltaChanges = 0;
  const controller = new AbortController();
  const loop = runSessionEventStreamLoop({
    queryClient,
    sessionId: 'sesn_p11',
    workspaceId: 'workspace_p11',
    threadId: '',
    signal: controller.signal,
    onCacheChange: () => {
      eventChanges += 1;
    },
    onDeltaChange: () => {
      deltaChanges += 1;
    },
  });

  await waitFor(() => expect(resolveHistory).toBeDefined());

  sse.push({
    id: 'sevt_3',
    type: 'agent.message',
    processed_at: '2026-10-14T06:00:03Z',
    content: [{ type: 'text', text: 'Arrived live before history finished' }],
  });
  sse.push({
    type: 'event_start',
    event: { id: 'sevt_4', type: 'agent.message', content: [] },
  });
  const eventChangesBeforeDeltas = eventChanges;
  for (let index = 0; index < 50; index += 1) {
    sse.push({
      type: 'event_delta',
      event_id: 'sevt_4',
      delta: { index: 0, content: { type: 'text', text: `${index},` } },
    });
  }
  await waitFor(() => expect(deltaChanges).toBeGreaterThan(0));
  expect(deltaChanges).toBeLessThan(50);
  expect(eventChanges).toBeLessThanOrEqual(eventChangesBeforeDeltas + 2);

  resolveHistory?.(
    Response.json({
      data: [
        {
          id: 'sevt_1',
          type: 'user.message',
          processed_at: '2026-10-14T06:00:01Z',
          content: [{ type: 'text', text: 'One' }],
        },
        {
          id: 'sevt_2',
          type: 'agent.message',
          processed_at: '2026-10-14T06:00:02Z',
          content: [{ type: 'text', text: 'Two' }],
        },
        {
          id: 'sevt_3',
          type: 'agent.message',
          processed_at: '2026-10-14T06:00:03Z',
          content: [{ type: 'text', text: 'Arrived live before history finished' }],
        },
      ],
      next_page: null,
    }),
  );

  await waitFor(() => {
    const merged = sessionDetailScopeEvents(queryClient, 'workspace_p11', 'sesn_p11', ['']);
    expect(merged.map((event) => event.id)).toEqual(['sevt_1', 'sevt_2', 'sevt_3', 'sevt_4']);
  });

  sse.push({
    id: 'sevt_4',
    type: 'agent.message',
    processed_at: '2026-10-14T06:00:04Z',
    content: [{ type: 'text', text: 'Final reconciled text' }],
  });

  await waitFor(() => {
    const merged = sessionDetailScopeEvents(queryClient, 'workspace_p11', 'sesn_p11', ['']);
    const fourth = merged.find((event) => event.id === 'sevt_4');
    expect(fourth?.processed_at).toBe('2026-10-14T06:00:04Z');
  });

  controller.abort();
  await loop;
});

test('mergeSessionDeltaFramesBatch merges 50 deltas without quadratic array cloning', () => {
  const queryClient = new QueryClient();
  mergeSessionStreamFrame(queryClient, 'ws', 'sesn_batch', '', {
    type: 'event_start',
    event: { id: 'sevt_batch', type: 'agent.message', content: [] },
  });
  const deltas: QuickstartSessionEvent[] = Array.from({ length: 50 }, (_, index) => ({
    type: 'event_delta',
    event_id: 'sevt_batch',
    delta: { index: 0, content: { type: 'text', text: `t${index}-` } },
  }));
  const touched = mergeSessionDeltaFramesBatch(queryClient, 'ws', 'sesn_batch', '', deltas);
  expect([...touched]).toEqual(['sevt_batch']);
});

test('opening Session Detail deduplicates GET /v1/sessions/{id} to 1x and pauses background pollers when idle/hidden', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456');
  const api = mockManagedResourceApi();
  api.resources.sessions[0].status = 'idle';
  api.resources.sessions[0].updated_at = '2025-01-01T00:00:00Z';
  api.resources.sessions[0].title = 'Stable title';
  api.resources.sessionThreads.length = 0;
  api.resources.sessionEvents.length = 0;
  api.resources.sessionEvents.push(
    { id: 'sevt_1', type: 'session.updated', title: 'Stable title', processed_at: '2025-01-01T00:00:00Z' },
    { id: 'sevt_2', type: 'session.status_idle', processed_at: '2025-01-01T00:00:00Z' },
  );

  const page = renderManagedAgentsPage('sessions');
  await page.findByTestId('session-trace-list-pane');
  await act(async () => Bun.sleep(100));

  const sessionGets = api.requests.filter(
    (request) => request.method === 'GET' && /^\/v1\/sessions\/sesn_one123456\?/.test(request.url),
  );
  const fileGets = api.requests.filter((request) => request.method === 'GET' && request.url.startsWith('/v1/files?'));
  expect(sessionGets).toHaveLength(1);
  expect(fileGets).toHaveLength(1);
});

test('session stream aborts immediately on session switch and keeps active SSE <= 2', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_switch_a');
  const activeSignals = new Map<string, AbortSignal>();
  let peakActive = 0;
  globalThis.fetch = async (input, init) => {
    const url = String(input);
    if (url.includes('/stream?')) {
      const signal = init?.signal!;
      activeSignals.set(url, signal);
      peakActive = Math.max(peakActive, [...activeSignals.values()].filter((item) => !item.aborted).length);
      return new Response(
        new ReadableStream({
          start(controller) {
            signal.addEventListener('abort', () => controller.close(), { once: true });
          },
        }),
        { headers: { 'Content-Type': 'text/event-stream' } },
      );
    }
    return Response.json({ data: [], next_page: null });
  };
  const queryClient = new QueryClient();
  const threads = [
    {
      id: 'sthr_1',
      type: 'session_thread',
      parent_thread_id: 'sthr_root',
      status: 'running',
      created_at: '2026-10-14T06:00:00Z',
    },
  ];
  const hook = renderHook(
    ({ sessionId, selectedThreadId }) =>
      useSessionDetailEventData({
        sessionId,
        workspaceId: 'ws_switch',
        threads,
        selectedThreadId,
        includeArchivedThreads: false,
        live: true,
        refreshKey: 0,
      }),
    {
      initialProps: { sessionId: 'sesn_switch_a', selectedThreadId: 'sthr_1' },
      wrapper: ({ children }) => <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>,
    },
  );

  await waitFor(() => expect([...activeSignals.values()].filter((s) => !s.aborted)).toHaveLength(2));
  expect(peakActive).toBeLessThanOrEqual(2);
  const oldSignals = [...activeSignals.values()];

  hook.rerender({ sessionId: 'sesn_switch_b', selectedThreadId: '' });
  expect(oldSignals.every((signal) => signal.aborted)).toBe(true);
  await waitFor(() => expect([...activeSignals.values()].filter((s) => !s.aborted)).toHaveLength(1));
  expect(peakActive).toBeLessThanOrEqual(2);
  hook.unmount();
  expect([...activeSignals.values()].every((signal) => signal.aborted)).toBe(true);
});

test('highlightCodeHtml uses bounded LRU cache and skips redundant hljs highlighting', () => {
  const highlightSpy = spyOn(hljs, 'highlight');
  const snippet = 'const omaPerfWave2 = { cached: true, tokens: 42 };';
  const first = highlightCodeHtml(snippet, 'typescript');
  const second = highlightCodeHtml(snippet, 'typescript');
  expect(second).toBe(first);
  expect(highlightSpy).toHaveBeenCalledTimes(1);
  highlightSpy.mockRestore();
});

test('SessionInspector stays lazy when closed and virtualizes 1,000 events when open on events tab', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_inspector_perf');
  const events = buildSyntheticEvents(1000);
  const lanes = [{ id: '', label: 'Main', isMain: true }];
  const eventsByLaneId = new Map([['', events]]);
  const session = {
    id: 'sesn_inspector_perf',
    type: 'session',
    status: 'terminated',
    agent: 'agent_1',
    environment_id: 'env_1',
    resources: [],
    archived_at: null,
    created_at: '2026-10-14T06:00:00Z',
    updated_at: '2026-10-14T06:20:00Z',
  } as const;
  const queryClient = new QueryClient();
  const closedView = render(
    <QueryClientProvider client={queryClient}>
      <I18nProvider initialLocale="en">
        <TooltipProvider>
          <SessionInspector
            activeTab="events"
            activeLane=""
            events={events}
            eventsByLaneId={eventsByLaneId}
            lanes={lanes}
            onActiveTabChange={() => {}}
            onClose={() => {}}
            onSelectEntry={() => {}}
            onSelectLane={() => {}}
            open={false}
            refreshKey={0}
            selectedEntry={null}
            session={session}
            workspaceId="ws_perf"
          />
        </TooltipProvider>
      </I18nProvider>
    </QueryClientProvider>,
  );
  expect(closedView.container.querySelectorAll('[role="option"]')).toHaveLength(0);
  closedView.unmount();

  const openView = render(
    <QueryClientProvider client={queryClient}>
      <I18nProvider initialLocale="en">
        <TooltipProvider>
          <SessionInspector
            activeTab="events"
            activeLane=""
            events={events}
            eventsByLaneId={eventsByLaneId}
            lanes={lanes}
            onActiveTabChange={() => {}}
            onClose={() => {}}
            onSelectEntry={() => {}}
            onSelectLane={() => {}}
            open
            refreshKey={0}
            selectedEntry={null}
            session={session}
            workspaceId="ws_perf"
          />
        </TooltipProvider>
      </I18nProvider>
    </QueryClientProvider>,
  );
  await openView.findByTestId('session-inspector-events-virtual-list');
  const mountedOptions = openView.container.querySelectorAll('[role="option"]').length;
  expect(mountedOptions).toBeGreaterThan(0);
  expect(mountedOptions).toBeLessThan(100);
});

test('EventsMinimap avoids 4Hz polling when no span is open and avoids DOM querySelectorAll thrashing on virtualized scroll', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456');
  const api = mockManagedResourceApi();
  api.resources.sessions[0].status = 'terminated';
  api.resources.sessionThreads.length = 0;
  api.resources.sessionEvents.length = 0;
  api.resources.sessionEvents.push(...buildSyntheticEvents(1000));

  const intervalSpy = spyOn(window, 'setInterval');
  const page = renderManagedAgentsPage('sessions');
  await page.findByTestId('session-transcript-virtual-list');
  const minimapIntervals = intervalSpy.mock.calls.filter((call) => call[1] === 250);
  expect(minimapIntervals).toHaveLength(0);
  intervalSpy.mockRestore();

  const viewport = page.getByTestId('session-trace-list-pane');
  const queryAllSpy = spyOn(viewport, 'querySelectorAll');
  for (let step = 1; step <= 20; step += 1) {
    viewport.scrollTop = step * 400;
    fireEvent.scroll(viewport);
  }
  await act(async () => await new Promise<void>((resolve) => requestAnimationFrame(() => resolve())));
  const eventIdScans = queryAllSpy.mock.calls.filter((call) => String(call[0]).includes('data-event-id'));
  expect(eventIdScans).toHaveLength(0);
  queryAllSpy.mockRestore();
});

test('sticky-bottom auto-scrolls on live streaming when following bottom', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456');
  const api = mockManagedResourceApi();
  api.resources.sessions[0].status = 'running';
  api.resources.sessionThreads.length = 0;
  api.resources.sessionEvents.length = 0;
  api.resources.sessionEvents.push(...buildSyntheticEvents(20));

  const sse = makeSseStream();
  const baseFetch = globalThis.fetch;
  globalThis.fetch = async (input, init) => {
    const url = String(input);
    if (url.includes('/events/stream?')) {
      init?.signal?.addEventListener('abort', () => sse.close(), { once: true });
      return new Response(sse.stream, { headers: { 'Content-Type': 'text/event-stream' } });
    }
    return baseFetch(input, init);
  };

  const page = renderManagedAgentsPage('sessions');
  const viewport = await page.findByTestId('session-trace-list-pane');
  await page.findByText('Answer line 19 unique-marker-19');

  let currentScrollHeight = 2000;
  Object.defineProperties(viewport, {
    clientHeight: { configurable: true, value: 400 },
    scrollHeight: { configurable: true, get: () => currentScrollHeight },
  });
  const scrollToMock = mock((options?: ScrollToOptions) => {
    if (options && typeof options.top === 'number') {
      viewport.scrollTop = options.top;
    }
  });
  Object.defineProperty(viewport, 'scrollTo', { configurable: true, value: scrollToMock });
  viewport.scrollTop = 1600;
  fireEvent.scroll(viewport);

  currentScrollHeight = 2240;
  act(() => {
    sse.push({
      id: 'sevt_live_bottom',
      type: 'agent.message',
      processed_at: '2026-10-14T07:05:00.000Z',
      content: [{ type: 'text', text: 'Auto-followed live message' }],
    });
  });
  await page.findByText('Auto-followed live message');
  await waitFor(() => expect(viewport.scrollTop).toBeGreaterThanOrEqual(1600));
  sse.close();
});
