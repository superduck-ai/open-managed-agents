import { afterEach, expect, mock, spyOn, test } from 'bun:test';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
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
import {
  clearHighlightCache,
  highlightCacheMetrics,
  highlightCodeHtml,
  MAX_HIGHLIGHT_CACHE_TOTAL_CHARS,
} from '../components/CodeBlocks';
import { I18nProvider } from '../../../shared/i18n';
import { MessageScrollerProvider } from '../../../shared/ui/message-scroller';
import { TooltipProvider } from '../../../shared/ui/tooltip';
import {
  mergeSessionDeltaFramesBatch,
  mergeSessionStreamFrame,
  sessionDetailDeltaFrames,
  sessionDetailDeltaFramesKey,
  sessionDetailScopeEvents,
} from '../api';
import { budgetWireBody } from '../resources/budget';
import type { QuickstartSessionEvent } from '../types';
import {
  runSessionEventStreamLoop,
  SessionDetailDeltaStoreContext,
  useSessionDetailEventData,
} from './sessionDetailData';
import { createSessionHoverStore, SessionHoverStoreContext } from './sessionHoverStore';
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
  Object.defineProperty(document, 'visibilityState', { configurable: true, value: 'visible' });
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

function buildSingleLongTurnEvents(count: number): QuickstartSessionEvent[] {
  const baseMs = Date.parse('2026-10-14T06:00:00.000Z');
  const events: QuickstartSessionEvent[] = [
    {
      id: 'turn_start_0',
      type: 'span.model_request_start',
      processed_at: new Date(baseMs).toISOString(),
    },
  ];
  for (let index = 0; index < count; index += 1) {
    events.push({
      id: `turn_msg_${index}`,
      type: 'agent.message',
      processed_at: new Date(baseMs + (index + 1) * 1000).toISOString(),
      content: [{ type: 'text', text: `Long turn item ${index} turn-marker-${index}` }],
    });
  }
  events.push({
    id: 'turn_end_0',
    type: 'span.model_request_end',
    model_request_start_id: 'turn_start_0',
    processed_at: new Date(baseMs + (count + 2) * 1000).toISOString(),
  });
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

function setDocumentVisibility(hidden: boolean) {
  Object.defineProperty(document, 'hidden', { configurable: true, value: hidden });
  Object.defineProperty(document, 'visibilityState', { configurable: true, value: hidden ? 'hidden' : 'visible' });
  document.dispatchEvent(new window.Event('visibilitychange'));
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
  page.unmount();
  sse.close();

  const syntheticEvents = buildSyntheticEvents(10);
  const queryClient = new QueryClient();
  const listeners = new Map<string, Set<() => void>>();
  let currentDeltaMessage: QuickstartSessionEvent = {
    id: 'sevt_live_stream',
    type: 'agent.message',
    processed_at: null,
    is_streaming: true,
    content: [{ type: 'text', text: '' }],
  };
  let currentDeltaFrame = { message: currentDeltaMessage, frames: [] as QuickstartSessionEvent[] };
  const deltaSnapshotReads = new Map<string, number>();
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
    getSnapshot: (eventId: string) => {
      deltaSnapshotReads.set(eventId, (deltaSnapshotReads.get(eventId) ?? 0) + 1);
      return eventId === 'sevt_live_stream' ? currentDeltaFrame : undefined;
    },
  };
  const baseHoverStore = createSessionHoverStore();
  let completedRowSlotRenders = 0;
  const instrumentedHoverStore = {
    ...baseHoverStore,
    getSnapshot: () => {
      completedRowSlotRenders += 1;
      return baseHoverStore.getSnapshot();
    },
  };
  const streamingEntries = buildSessionEventEntries(
    [
      ...syntheticEvents,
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
  const threadNames = new Map<string, string>();
  const noopSelect = () => {};
  const noopThread = () => {};
  const view = render(
    <QueryClientProvider client={queryClient}>
      <I18nProvider initialLocale="en">
        <TooltipProvider>
          <SessionHoverStoreContext.Provider value={instrumentedHoverStore}>
            <SessionDetailDeltaStoreContext.Provider value={deltaStore}>
              <MessageScrollerProvider autoScroll defaultScrollPosition="end">
                <SessionTranscriptView
                  entries={streamingEntries}
                  visibleEntries={streamingEntries}
                  selectedEntryId={null}
                  onSelectEntry={noopSelect}
                  threadNameById={threadNames}
                  onThreadClick={noopThread}
                />
              </MessageScrollerProvider>
            </SessionDetailDeltaStoreContext.Provider>
          </SessionHoverStoreContext.Provider>
        </TooltipProvider>
      </I18nProvider>
    </QueryClientProvider>,
  );

  expect(listeners.get('sevt_live_stream')?.size ?? 0).toBeGreaterThan(0);
  const completedNode = view.container.querySelector('[data-event-id^="sevt_0"]');
  expect(completedNode).toBeTruthy();
  const slotRendersBeforeDeltas = completedRowSlotRenders;
  expect(slotRendersBeforeDeltas).toBeGreaterThanOrEqual(10);
  const completedDeltaReadsBefore = deltaSnapshotReads.get('sevt_1') ?? 0;

  for (let token = 0; token < 50; token += 1) {
    act(() => {
      currentDeltaMessage = {
        ...currentDeltaMessage,
        content: [{ type: 'text', text: `stream-token-${token}` }],
      };
      currentDeltaFrame = { message: currentDeltaMessage, frames: [] };
      listeners.get('sevt_live_stream')?.forEach((listener) => listener());
    });
  }
  expect(view.getByText('stream-token-49')).toBeTruthy();
  expect(view.container.querySelector('[data-event-id^="sevt_0"]')).toBe(completedNode);
  expect(completedRowSlotRenders).toBe(slotRendersBeforeDeltas);
  expect(deltaSnapshotReads.get('sevt_1') ?? 0).toBe(completedDeltaReadsBefore);
  expect(deltaSnapshotReads.get('sevt_live_stream') ?? 0).toBeGreaterThanOrEqual(50);
  view.unmount();
});

test('single long turn with 160 consecutive agent messages virtualizes transcript and inspector with distinct scroll offsets', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456?event=turn_msg_155');
  const api = mockManagedResourceApi();
  api.resources.sessions[0].status = 'terminated';
  api.resources.sessionThreads.length = 0;
  api.resources.sessionEvents.length = 0;
  api.resources.sessionEvents.push(...buildSingleLongTurnEvents(160));

  const page = renderManagedAgentsPage('sessions');
  await page.findByTestId('session-transcript-virtual-list');
  const viewport = page.getByTestId('session-trace-list-pane');

  await waitFor(() => {
    const targetRow = page.container.querySelector(
      '[data-testid="session-trace-column"] [data-event-id^="turn_msg_155"]',
    );
    expect(targetRow).toBeTruthy();
  });
  const offsetAtEnd = viewport.scrollTop;
  expect(offsetAtEnd).toBeGreaterThan(2000);
  const mountedSlices = page.container.querySelectorAll(
    '[data-testid="session-trace-column"] [data-transcript-block]',
  ).length;
  expect(mountedSlices).toBeGreaterThan(0);
  expect(mountedSlices).toBeLessThan(50);

  fireEvent.click(page.getByRole('tab', { name: 'Events', exact: true }));
  await page.findByTestId('session-inspector-events-virtual-list');
  const inspectorOptions = page.container.querySelectorAll(
    '[data-testid="session-inspector-events-list"] [role="option"]',
  ).length;
  expect(inspectorOptions).toBeGreaterThan(0);
  expect(inspectorOptions).toBeLessThan(80);

  const firstOption = await waitFor(() => {
    const listViewport = page.container.querySelector<HTMLElement>(
      '[data-testid="session-inspector-events-list"] [data-slot="scroll-area-viewport"]',
    );
    if (listViewport) {
      listViewport.scrollTop = 0;
      listViewport.dispatchEvent(new window.Event('scroll'));
    }
    const option = page.container.querySelector(
      '[data-testid="session-inspector-events-list"] [data-event-id="turn_msg_0"]',
    );
    expect(option).toBeTruthy();
    return option!;
  });
  fireEvent.click(firstOption);
  await waitFor(() => {
    const firstRow = page.container.querySelector('[data-testid="session-trace-column"] [data-event-id^="turn_msg_0"]');
    expect(firstRow).toBeTruthy();
  });
  expect(viewport.scrollTop).toBeLessThan(offsetAtEnd - 1000);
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

test('deep-link restores follow eligibility after fast message arrival during settle window and when target is missing', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456?event=sevt_missing_9999');
  const api = mockManagedResourceApi();
  api.resources.sessions[0].status = 'running';
  api.resources.sessionThreads.length = 0;
  api.resources.sessionEvents.length = 0;
  api.resources.sessionEvents.push(...buildSyntheticEvents(60));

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

  let currentScrollHeight = 4400;
  Object.defineProperties(viewport, {
    clientHeight: { configurable: true, value: 400 },
    scrollHeight: { configurable: true, get: () => currentScrollHeight },
  });
  Object.defineProperty(viewport, 'scrollTo', {
    configurable: true,
    value: (options?: ScrollToOptions) => {
      if (options && typeof options.top === 'number') {
        viewport.scrollTop = options.top;
      }
    },
  });
  const jumpButton = page.getByRole('button', { name: 'Jump to latest event' });
  fireEvent.click(jumpButton);
  viewport.scrollTop = 4000;
  fireEvent.scroll(viewport);

  currentScrollHeight = 4600;
  act(() => {
    sse.push({
      id: 'sevt_after_missing_deeplink',
      type: 'agent.message',
      processed_at: '2026-10-14T07:10:00.000Z',
      content: [{ type: 'text', text: 'Live after missing deep link' }],
    });
  });
  await waitFor(() => {
    const cached = sessionDetailScopeEvents(page.queryClient, 'default', 'sesn_one123456', ['']);
    expect(cached.some((event) => event.id === 'sevt_after_missing_deeplink')).toBe(true);
  });
  page.unmount();
  sse.close();

  resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456?event=sevt_1');
  const sse2 = makeSseStream();
  globalThis.fetch = async (input, init) => {
    const url = String(input);
    if (url.includes('/events/stream?')) {
      init?.signal?.addEventListener('abort', () => sse2.close(), { once: true });
      return new Response(sse2.stream, { headers: { 'Content-Type': 'text/event-stream' } });
    }
    return baseFetch(input, init);
  };
  const page2 = renderManagedAgentsPage('sessions');
  await page2.findByTestId('session-transcript-virtual-list');
  act(() => {
    sse2.push({
      id: 'sevt_fast_during_seek',
      type: 'agent.message',
      processed_at: '2026-10-14T07:11:00.000Z',
      content: [{ type: 'text', text: 'Arrived within 300ms settle' }],
    });
  });
  await act(async () => Bun.sleep(360));
  const viewport2 = page2.getByTestId('session-trace-list-pane');
  let height2 = 4600;
  Object.defineProperties(viewport2, {
    clientHeight: { configurable: true, value: 400 },
    scrollHeight: { configurable: true, get: () => height2 },
  });
  Object.defineProperty(viewport2, 'scrollTo', {
    configurable: true,
    value: (options?: ScrollToOptions) => {
      if (options && typeof options.top === 'number') {
        viewport2.scrollTop = options.top;
      }
    },
  });
  viewport2.scrollTop = 4200;
  fireEvent.scroll(viewport2);
  fireEvent.wheel(viewport2, { deltaY: 20 });
  await act(async () => await new Promise<void>((resolve) => requestAnimationFrame(() => resolve())));
  height2 = 4900;
  act(() => {
    sse2.push({
      id: 'sevt_after_settle',
      type: 'agent.message',
      processed_at: '2026-10-14T07:12:00.000Z',
      content: [{ type: 'text', text: 'Followed after settle' }],
    });
  });
  await waitFor(() => expect(viewport2.scrollTop).toBe(4500));
  sse2.close();
});

test('live budget_reached idle event refreshes usage, displays budget banner, and disables composer', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456');
  const api = mockManagedResourceApi();
  Object.assign(api.resources.sessions[0], {
    status: 'running',
    budget: budgetWireBody(100),
    usage: { list_cost: { amount: '0.10', currency: 'USD' } },
    updated_at: '2026-10-14T06:00:00.000Z',
  });
  api.resources.sessionThreads.length = 0;
  api.resources.sessionEvents.length = 0;
  api.resources.sessionEvents.push({
    id: 'sevt_start_prompt',
    type: 'user.message',
    processed_at: '2026-10-14T06:00:00.000Z',
    content: [{ type: 'text', text: 'Run work' }],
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

  const page = renderManagedAgentsPage('sessions');
  await page.findByText('Run work');
  expect(page.queryByText(/Budget reached/)).toBeNull();

  Object.assign(api.resources.sessions[0], {
    status: 'idle',
    usage: { list_cost: { amount: '7.00', currency: 'USD' } },
    updated_at: '2026-10-14T06:05:00.000Z',
  });
  act(() => {
    sse.push({
      id: 'sevt_budget_usage',
      type: 'session.usage',
      processed_at: '2026-10-14T06:04:59.000Z',
      usage: { list_cost: { amount: '7.00', currency: 'USD' } },
    });
    sse.push({
      id: 'sevt_budget_idle',
      type: 'session.status_idle',
      processed_at: '2026-10-14T06:05:00.000Z',
      stop_reason: { type: 'budget_reached' },
    });
  });

  await page.findByText(/Budget reached: \$7\.000000 spent of \$1\.000000\./);
  await waitFor(() => {
    expect(page.getByRole('textbox', { name: 'Message' }).hasAttribute('disabled')).toBe(true);
  });
  sse.close();
});

test('sticky-bottom follows live streaming on >40 virtualized blocks and does not yank user down after manual scroll up', async () => {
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

  let currentScrollHeight = 6000;
  Object.defineProperties(viewport, {
    clientHeight: { configurable: true, value: 400 },
    scrollHeight: { configurable: true, get: () => currentScrollHeight },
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

  viewport.scrollTop = 5600;
  fireEvent.scroll(viewport);
  fireEvent.wheel(viewport, { deltaY: 20 });
  await act(async () => await new Promise<void>((resolve) => requestAnimationFrame(() => resolve())));
  scrollCalls.length = 0;

  currentScrollHeight = 6300;
  act(() => {
    sse.push({
      id: 'sevt_auto_follow_81',
      type: 'agent.message',
      processed_at: '2026-10-14T07:00:00.000Z',
      content: [{ type: 'text', text: 'Auto-followed on virtualized list' }],
    });
  });
  await waitFor(() => expect(viewport.scrollTop).toBe(5900));

  viewport.scrollTop = 100;
  fireEvent.wheel(viewport, { deltaY: -120 });
  fireEvent.scroll(viewport);
  await act(async () => await new Promise<void>((resolve) => requestAnimationFrame(() => resolve())));
  scrollCalls.length = 0;

  currentScrollHeight = 6600;
  act(() => {
    sse.push({
      id: 'sevt_manual_up_82',
      type: 'agent.message',
      processed_at: '2026-10-14T07:01:00.000Z',
      content: [{ type: 'text', text: 'Incoming message while user reads history' }],
    });
  });
  await waitFor(() => {
    const cached = sessionDetailScopeEvents(page.queryClient, 'default', 'sesn_one123456', ['']);
    expect(cached.some((event) => event.id === 'sevt_manual_up_82')).toBe(true);
  });
  await act(async () => await new Promise<void>((resolve) => requestAnimationFrame(() => resolve())));
  expect(viewport.scrollTop).toBe(100);
  expect(scrollCalls).toHaveLength(0);
  sse.close();
});

test('history reconciliation preserves rAF-queued deltas in both SSE-final and history-final arrival orders', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_order');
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

  const rafQueue: Array<FrameRequestCallback> = [];
  const rafSpy = spyOn(window, 'requestAnimationFrame').mockImplementation((callback) => {
    rafQueue.push(callback);
    return rafQueue.length;
  });
  const cancelRafSpy = spyOn(window, 'cancelAnimationFrame').mockImplementation(() => {});

  const controller = new AbortController();
  const loop = runSessionEventStreamLoop({
    queryClient,
    sessionId: 'sesn_order',
    workspaceId: 'ws_order',
    threadId: '',
    signal: controller.signal,
    onCacheChange: () => {},
    onDeltaChange: () => {},
  });

  await waitFor(() => expect(resolveHistory).toBeDefined());

  sse.push({
    type: 'event_start',
    event: { id: 'sevt_hist_first', type: 'agent.message', content: [] },
  });
  sse.push({
    type: 'event_delta',
    event_id: 'sevt_hist_first',
    delta: { index: 0, content: { type: 'text', text: 'a' } },
  });
  sse.push({
    type: 'event_delta',
    event_id: 'sevt_hist_first',
    delta: { index: 0, content: { type: 'text', text: 'b' } },
  });
  await waitFor(() => expect(rafQueue.length).toBeGreaterThan(0));

  resolveHistory?.(
    Response.json({
      data: [
        {
          id: 'sevt_hist_first',
          type: 'agent.message',
          processed_at: '2026-10-14T06:00:05Z',
          content: [{ type: 'text', text: 'ab' }],
        },
      ],
      next_page: null,
    }),
  );

  await waitFor(() => {
    const frames = sessionDetailDeltaFrames(queryClient, 'ws_order', 'sesn_order', ['']).sevt_hist_first?.frames ?? [];
    expect(frames.map((frame) => frame.type)).toEqual(['event_start', 'event_delta', 'event_delta', 'agent.message']);
  });
  expect(
    sessionDetailDeltaFrames(queryClient, 'ws_order', 'sesn_order', ['']).sevt_hist_first?.message.content,
  ).toEqual([{ type: 'text', text: 'ab' }]);

  sse.push({
    type: 'event_start',
    event: { id: 'sevt_sse_first', type: 'agent.message', content: [] },
  });
  sse.push({
    type: 'event_delta',
    event_id: 'sevt_sse_first',
    delta: { index: 0, content: { type: 'text', text: 'x' } },
  });
  sse.push({
    type: 'event_delta',
    event_id: 'sevt_sse_first',
    delta: { index: 0, content: { type: 'text', text: 'y' } },
  });
  sse.push({
    id: 'sevt_sse_first',
    type: 'agent.message',
    processed_at: '2026-10-14T06:00:06Z',
    content: [{ type: 'text', text: 'xy' }],
  });

  await waitFor(() => {
    const frames = sessionDetailDeltaFrames(queryClient, 'ws_order', 'sesn_order', ['']).sevt_sse_first?.frames ?? [];
    expect(frames.map((frame) => frame.type)).toEqual(['event_start', 'event_delta', 'event_delta', 'agent.message']);
  });

  controller.abort();
  await loop;
  rafSpy.mockRestore();
  cancelRafSpy.mockRestore();
});

test('scheduled rAF delta batch flushes when tab becomes hidden without stalling', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_hidden_raf');
  const queryClient = new QueryClient();
  const sse = makeSseStream();
  globalThis.fetch = async (input, init) => {
    const url = String(input);
    if (url.includes('/events/stream?')) {
      init?.signal?.addEventListener('abort', () => sse.close(), { once: true });
      return new Response(sse.stream, { headers: { 'Content-Type': 'text/event-stream' } });
    }
    return Response.json({ data: [], next_page: null });
  };

  let rafScheduled = 0;
  const rafSpy = spyOn(window, 'requestAnimationFrame').mockImplementation(() => {
    rafScheduled += 1;
    return 700 + rafScheduled;
  });
  const cancelRafSpy = spyOn(window, 'cancelAnimationFrame').mockImplementation(() => {});

  const controller = new AbortController();
  const loop = runSessionEventStreamLoop({
    queryClient,
    sessionId: 'sesn_hidden_raf',
    workspaceId: 'ws_hidden',
    threadId: '',
    signal: controller.signal,
    onCacheChange: () => {},
    onDeltaChange: () => {},
  });

  sse.push({
    type: 'event_start',
    event: { id: 'sevt_hidden', type: 'agent.message', content: [] },
  });
  sse.push({
    type: 'event_delta',
    event_id: 'sevt_hidden',
    delta: { index: 0, content: { type: 'text', text: 'flushed-while-hidden' } },
  });
  await waitFor(() => expect(rafScheduled).toBeGreaterThan(0));

  setDocumentVisibility(true);

  await waitFor(() => {
    const frame = sessionDetailDeltaFrames(queryClient, 'ws_hidden', 'sesn_hidden_raf', ['']).sevt_hidden;
    expect(frame?.message.content).toEqual([{ type: 'text', text: 'flushed-while-hidden' }]);
  });

  controller.abort();
  await loop;
  rafSpy.mockRestore();
  cancelRafSpy.mockRestore();
});

test('active stream survives React Query delta cache GC mid-flight and never mutates published frame arrays', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_gc');
  const queryClient = new QueryClient();
  const sse = makeSseStream();
  globalThis.fetch = async (input, init) => {
    const url = String(input);
    if (url.includes('/events/stream?')) {
      init?.signal?.addEventListener('abort', () => sse.close(), { once: true });
      return new Response(sse.stream, { headers: { 'Content-Type': 'text/event-stream' } });
    }
    return Response.json({ data: [], next_page: null });
  };

  const controller = new AbortController();
  const inFlightFrames = new Map();
  const loop = runSessionEventStreamLoop({
    queryClient,
    sessionId: 'sesn_gc',
    workspaceId: 'ws_gc',
    threadId: '',
    signal: controller.signal,
    inFlightFrames,
    onCacheChange: () => {},
    onDeltaChange: () => {},
  });

  sse.push({
    type: 'event_start',
    event: { id: 'sevt_long', type: 'agent.message', content: [] },
  });
  sse.push({
    type: 'event_delta',
    event_id: 'sevt_long',
    delta: { index: 0, content: { type: 'text', text: 'part1-' } },
  });
  await waitFor(() => {
    const frame = sessionDetailDeltaFrames(queryClient, 'ws_gc', 'sesn_gc', ['']).sevt_long;
    expect(frame?.message.content).toEqual([{ type: 'text', text: 'part1-' }]);
  });
  const firstPublishedFrames = sessionDetailDeltaFrames(queryClient, 'ws_gc', 'sesn_gc', ['']).sevt_long!.frames;
  const firstSnapshotLength = firstPublishedFrames.length;

  queryClient.removeQueries({ queryKey: sessionDetailDeltaFramesKey('ws_gc', 'sesn_gc', '') });
  expect(sessionDetailDeltaFrames(queryClient, 'ws_gc', 'sesn_gc', ['']).sevt_long).toBeUndefined();

  sse.push({
    type: 'event_delta',
    event_id: 'sevt_long',
    delta: { index: 0, content: { type: 'text', text: 'part2' } },
  });
  await waitFor(() => {
    const frame = sessionDetailDeltaFrames(queryClient, 'ws_gc', 'sesn_gc', ['']).sevt_long;
    expect(frame?.message.content).toEqual([{ type: 'text', text: 'part1-part2' }]);
  });
  expect(firstPublishedFrames).toHaveLength(firstSnapshotLength);

  controller.abort();
  await loop;
});

test('3-way hover sync highlights transcript, inspector, and minimap consistently across ID formats', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456');
  const api = mockManagedResourceApi();
  api.resources.sessions[0].status = 'terminated';
  api.resources.sessionThreads.length = 0;
  api.resources.sessionEvents.length = 0;
  api.resources.sessionEvents.push(...buildSyntheticEvents(6));

  const page = renderManagedAgentsPage('sessions');
  await page.findByTestId('session-trace-list-pane');
  await page.findByText('Answer line 1 unique-marker-1');

  fireEvent.click(page.getByRole('tab', { name: 'Events', exact: true }));
  const inspectorOption = await waitFor(() => {
    const option = page.container.querySelector(
      '[data-testid="session-inspector-events-list"] [data-event-id="sevt_1"]',
    );
    expect(option).toBeTruthy();
    return option!;
  });

  fireEvent.mouseEnter(inspectorOption);
  await waitFor(() => {
    expect(inspectorOption.getAttribute('data-hovered')).toBe('true');
    const transcriptRow = page.container.querySelector(
      '[data-testid="session-trace-column"] [data-event-id^="sevt_1"]',
    );
    expect(transcriptRow?.closest('[data-transcript-entry-hovered="true"]')).toBeTruthy();
    const minimapTick = page.container.querySelector(
      '[data-testid="session-minimap-rail"] [data-timeline-tick-id*="sevt_1"]',
    );
    expect(minimapTick?.getAttribute('data-hovered')).toBe('true');
  });

  fireEvent.mouseLeave(inspectorOption);
  await waitFor(() => {
    expect(inspectorOption.getAttribute('data-hovered')).toBeNull();
  });

  const transcriptTarget = page.container.querySelector(
    '[data-testid="session-trace-column"] [data-event-id^="sevt_1"]',
  )!;
  fireEvent.mouseEnter(transcriptTarget.parentElement!);
  await waitFor(() => {
    expect(inspectorOption.getAttribute('data-hovered')).toBe('true');
    const minimapTick = page.container.querySelector(
      '[data-testid="session-minimap-rail"] [data-timeline-tick-id*="sevt_1"]',
    );
    expect(minimapTick?.getAttribute('data-hovered')).toBe('true');
  });
});

test('late debounced thread GET for session A cannot overwrite idle session B', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456');
  const api = mockManagedResourceApi();
  api.resources.sessions[0].status = 'running';
  api.resources.sessionThreads.length = 0;
  api.resources.sessionEvents.length = 0;

  let resolveStaleThreads: ((response: Response) => void) | undefined;
  let threadRequestsForA = 0;
  const sse = makeSseStream();
  const baseFetch = globalThis.fetch;
  globalThis.fetch = async (input, init) => {
    const url = String(input);
    if (url.includes('/events/stream?')) {
      init?.signal?.addEventListener('abort', () => sse.close(), { once: true });
      return new Response(sse.stream, { headers: { 'Content-Type': 'text/event-stream' } });
    }
    if (url.startsWith('/v1/sessions/sesn_one123456/threads?')) {
      threadRequestsForA += 1;
      if (threadRequestsForA >= 2) {
        return new Promise<Response>((resolve) => {
          resolveStaleThreads = resolve;
        });
      }
      return Response.json({ data: [], next_page: null });
    }
    return baseFetch(input, init);
  };

  const page = renderManagedAgentsPage('sessions');
  await page.findByTestId('session-trace-list-pane');
  act(() => {
    sse.push({
      id: 'sevt_thread_created',
      type: 'session.thread_created',
      processed_at: '2026-10-14T06:00:10Z',
    });
  });
  await waitFor(() => expect(resolveStaleThreads).toBeDefined(), { timeout: 2000 });

  api.resources.sessions[0].status = 'idle';
  fireEvent.click(page.getByRole('button', { name: 'Actions' }));
  fireEvent.click(await page.findByRole('menuitem', { name: 'Refresh' }));
  await act(async () => Bun.sleep(50));

  await act(async () => {
    resolveStaleThreads?.(
      Response.json({
        data: [
          {
            id: 'sthr_stale_ghost',
            type: 'session_thread',
            parent_thread_id: 'sthr_main',
            name: 'Stale Ghost Thread',
            status: 'idle',
            created_at: '2026-10-14T06:00:00Z',
          },
        ],
        next_page: null,
      }),
    );
  });
  await act(async () => Bun.sleep(50));
  expect(page.queryByText('Stale Ghost Thread')).toBeNull();
  sse.close();
});

test('manual Actions -> Refresh refetches files on terminated session and visibility return triggers active catch-up', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456');
  const api = mockManagedResourceApi();
  api.resources.sessions[0].status = 'terminated';
  api.resources.sessionThreads.length = 0;
  api.resources.sessionEvents.length = 0;
  api.resources.sessionEvents.push(...buildSyntheticEvents(4));

  const page = renderManagedAgentsPage('sessions');
  await page.findByText('Answer line 3 unique-marker-3');
  const fileGetsBefore = api.requests.filter((request) => request.url.startsWith('/v1/files?')).length;
  expect(fileGetsBefore).toBe(1);

  fireEvent.click(page.getByRole('button', { name: 'Actions' }));
  fireEvent.click(await page.findByRole('menuitem', { name: 'Refresh' }));
  await waitFor(() => {
    const fileGetsAfter = api.requests.filter((request) => request.url.startsWith('/v1/files?')).length;
    expect(fileGetsAfter).toBeGreaterThan(fileGetsBefore);
  });
  page.unmount();

  resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456');
  const api2 = mockManagedResourceApi();
  api2.resources.sessions[0].status = 'idle';
  api2.resources.sessions[0].updated_at = '2025-01-01T00:00:00Z';
  api2.resources.sessionThreads.length = 0;
  api2.resources.sessionEvents.length = 0;
  api2.resources.sessionEvents.push(...buildSyntheticEvents(4));

  const page2 = renderManagedAgentsPage('sessions');
  await page2.findByText('Answer line 3 unique-marker-3');
  const threadsBefore = api2.requests.filter((request) => request.url.includes('/threads?')).length;
  const filesBefore = api2.requests.filter((request) => request.url.startsWith('/v1/files?')).length;

  act(() => setDocumentVisibility(true));
  act(() => setDocumentVisibility(false));

  await waitFor(() => {
    expect(api2.requests.filter((request) => request.url.includes('/threads?')).length).toBeGreaterThan(threadsBefore);
    expect(api2.requests.filter((request) => request.url.startsWith('/v1/files?')).length).toBeGreaterThan(filesBefore);
  });
});

test('mergeSessionDeltaFramesBatch merges 50 deltas without quadratic cloning or mutating prior snapshots', () => {
  const queryClient = new QueryClient();
  mergeSessionStreamFrame(queryClient, 'ws', 'sesn_batch', '', {
    type: 'event_start',
    event: { id: 'sevt_batch', type: 'agent.message', content: [] },
  });
  const initialFrames = sessionDetailDeltaFrames(queryClient, 'ws', 'sesn_batch', ['']).sevt_batch!.frames;
  const deltas: QuickstartSessionEvent[] = Array.from({ length: 50 }, (_, index) => ({
    type: 'event_delta',
    event_id: 'sevt_batch',
    delta: { index: 0, content: { type: 'text', text: `t${index}-` } },
  }));
  const touched = mergeSessionDeltaFramesBatch(queryClient, 'ws', 'sesn_batch', '', deltas);
  expect([...touched]).toEqual(['sevt_batch']);
  expect(initialFrames).toHaveLength(1);
  expect(sessionDetailDeltaFrames(queryClient, 'ws', 'sesn_batch', ['']).sevt_batch!.frames).toHaveLength(51);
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

test('highlightCodeHtml caches cleanly, skips oversized rendered HTML, and enforces total character budget', () => {
  clearHighlightCache();
  const highlightSpy = spyOn(hljs, 'highlight');
  const uniqueNonce = `${Date.now()}-${Math.random()}`;
  const snippet = `const omaPerfWave2 = { nonce: "${uniqueNonce}", tokens: 42 };`;
  const first = highlightCodeHtml(snippet, 'typescript');
  const second = highlightCodeHtml(snippet, 'typescript');
  expect(second).toBe(first);
  expect(highlightSpy).toHaveBeenCalledTimes(1);

  const oversizedJson = JSON.stringify(
    Object.fromEntries(Array.from({ length: 1200 }, (_, index) => [`key_${index}`, index])),
  );
  const oversizedHtml = highlightCodeHtml(oversizedJson, 'json');
  expect(oversizedHtml.length).toBeGreaterThan(100_000);
  const entriesBefore = highlightCacheMetrics().entries;
  highlightCodeHtml(oversizedJson, 'json');
  expect(highlightCacheMetrics().entries).toBe(entriesBefore);

  for (let index = 0; index < 80; index += 1) {
    const chunk = JSON.stringify(
      Object.fromEntries(Array.from({ length: 450 }, (_, field) => [`k_${index}_${field}`, field])),
    );
    highlightCodeHtml(chunk, 'json');
  }
  expect(highlightCacheMetrics().totalChars).toBeLessThanOrEqual(MAX_HIGHLIGHT_CACHE_TOTAL_CHARS);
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
