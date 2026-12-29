import { afterEach, expect, test } from 'bun:test';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { I18nProvider } from '../../../shared/i18n';
import { resetTestDom, resetTestVisibility, setTestVisibility } from '../../../test/setup';
import { useQuickstartConversation, type ConversationHost } from './useQuickstartConversation';

const { act, cleanup, renderHook, waitFor } = await import('@testing-library/react');
const originalFetch = globalThis.fetch;

afterEach(() => {
  cleanup();
  resetTestVisibility();
  globalThis.fetch = originalFetch;
});

function createWizard(sessionID: string, binding: string): ConversationHost {
  return {
    progress: {
      sessionID,
      sessionBinding: binding,
      unconfirmedMessage: '',
      pending: null,
    },
    busy: false,
    createSession: async () => null,
    patchSession: () => undefined,
  };
}

function renderConversation(queryClient: QueryClient, wizard: ConversationHost, binding: string) {
  return renderHook(() => useQuickstartConversation(wizard, 'ws_1', 'acct_1', binding), {
    wrapper: ({ children }) => (
      <I18nProvider>
        <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
      </I18nProvider>
    ),
  });
}

function requestUrl(input: RequestInfo | URL) {
  return typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
}

function requestMethod(input: RequestInfo | URL, init?: RequestInit) {
  return init?.method ?? (input instanceof Request ? input.method : 'GET');
}

test('keeps historyReady false during an interrupted two-page scan of a terminated session until page 2 finishes', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/ws_1/agent-quickstart');
  const binding = 'agent_1:1:env_1';
  let pageTwoCalls = 0;
  let resolveSecondAttemptPageTwo: ((response: Response) => void) | undefined;

  globalThis.fetch = async (input, init) => {
    const parsed = new URL(requestUrl(input), 'https://oma.duck.ai');
    if (parsed.pathname === '/v1/sessions/sesn_term') {
      return Response.json({
        id: 'sesn_term',
        type: 'session',
        status: 'terminated',
        agent: { id: 'agent_1', version: 1 },
        environment_id: 'env_1',
        archived_at: null,
      });
    }
    if (parsed.pathname === '/v1/sessions/sesn_term/events') {
      const page = parsed.searchParams.get('page');
      if (!page) {
        return Response.json({
          data: [
            {
              id: 'sevt_p1',
              type: 'agent.message',
              processed_at: '2026-08-26T13:13:00Z',
              content: [{ type: 'text', text: 'Page one' }],
            },
          ],
          next_page: 'p2',
        });
      }
      pageTwoCalls += 1;
      if (pageTwoCalls === 1) {
        return new Promise<Response>((_resolve, reject) => {
          init?.signal?.addEventListener('abort', () => reject(init.signal?.reason), { once: true });
        });
      }
      return new Promise<Response>((resolve) => {
        resolveSecondAttemptPageTwo = resolve;
      });
    }
    return Response.json({ data: [], next_page: null });
  };

  const queryClient = new QueryClient();
  const { result } = renderConversation(queryClient, createWizard('sesn_term', binding), binding);

  await waitFor(() => expect(result.current.bindingValid).toBe(true));
  await waitFor(() => expect(pageTwoCalls).toBe(1));
  expect(result.current.historyReady).toBe(false);

  act(() => setTestVisibility('hidden'));
  act(() => setTestVisibility('visible'));

  await waitFor(() => expect(pageTwoCalls).toBe(2));
  expect(result.current.data.loading).toBe(false);
  expect(result.current.historyReady).toBe(false);

  await act(async () => {
    resolveSecondAttemptPageTwo?.(
      Response.json({
        data: [
          {
            id: 'sevt_p2',
            type: 'agent.message',
            processed_at: '2026-08-26T13:13:01Z',
            content: [{ type: 'text', text: 'Page two' }],
          },
        ],
        next_page: null,
      }),
    );
  });

  await waitFor(() => expect(result.current.historyReady).toBe(true));
  expect(result.current.data.events.map((event) => event.id)).toEqual(['sevt_p1', 'sevt_p2']);
});

test('re-checks eligibility after awaitConnection resolves and preserves draft when resumed scan reveals pending approval', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/ws_1/agent-quickstart');
  const binding = 'agent_1:1:env_1';
  let holdResumedHistory = false;
  let resumedHistoryStarted = false;
  let postCalls = 0;
  let resolveResumedHistory: ((response: Response) => void) | undefined;

  globalThis.fetch = async (input, init) => {
    const parsed = new URL(requestUrl(input), 'https://oma.duck.ai');
    const method = requestMethod(input, init);
    if (parsed.pathname === '/v1/sessions/sesn_live') {
      return Response.json({
        id: 'sesn_live',
        type: 'session',
        status: 'idle',
        agent: { id: 'agent_1', version: 1 },
        environment_id: 'env_1',
        archived_at: null,
      });
    }
    if (parsed.pathname === '/v1/sessions/sesn_live/events/stream') {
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
    if (parsed.pathname === '/v1/sessions/sesn_live/events' && method.toUpperCase() === 'POST') {
      postCalls += 1;
      return Response.json({ data: [] });
    }
    if (parsed.pathname === '/v1/sessions/sesn_live/events') {
      if (!holdResumedHistory) {
        return Response.json({ data: [], next_page: null });
      }
      resumedHistoryStarted = true;
      return new Promise<Response>((resolve) => {
        resolveResumedHistory = resolve;
      });
    }
    return Response.json({ data: [], next_page: null });
  };

  const queryClient = new QueryClient();
  const { result } = renderConversation(queryClient, createWizard('sesn_live', binding), binding);

  await waitFor(() => expect(result.current.data.connected).toBe(true));

  act(() => setTestVisibility('hidden'));
  expect(result.current.data.connected).toBe(false);

  holdResumedHistory = true;
  act(() => setTestVisibility('visible'));
  await waitFor(() => expect(resumedHistoryStarted).toBe(true));
  expect(result.current.data.connected).toBe(false);

  act(() => result.current.setMessage('Draft should survive'));
  let sendPromise: Promise<void> | undefined;
  act(() => {
    sendPromise = result.current.send();
  });

  await act(async () => {
    resolveResumedHistory?.(
      Response.json({
        data: [
          {
            id: 'sevt_tool_pending',
            type: 'agent.tool_use',
            name: 'bash',
            input: { command: 'ls' },
            processed_at: '2026-08-26T13:13:02Z',
          },
          {
            id: 'sevt_idle_req',
            type: 'session.status_idle',
            processed_at: '2026-08-26T13:13:03Z',
            stop_reason: { type: 'requires_action', event_ids: ['sevt_tool_pending'] },
          },
        ],
        next_page: null,
      }),
    );
  });

  await act(async () => {
    await sendPromise;
  });

  expect(postCalls).toBe(0);
  expect(result.current.action).not.toBeNull();
  expect(result.current.message).toBe('Draft should survive');
});
