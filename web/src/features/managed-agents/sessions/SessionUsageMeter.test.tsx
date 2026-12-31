import { afterEach, expect, mock, test } from 'bun:test';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { I18nProvider } from '@/shared/i18n';
import { WorkspaceContext, useWorkspace } from '@/shared/workspaces/context';
import { SessionModelLabel, SessionUsageMeter } from './SessionUsageMeter';
import { latestSessionUsage, sessionComposerModel, tokenReading } from './sessionUsage';
import { useSessionContext } from './useSessionContext';
import type { QuickstartSessionEvent } from '../types';

const { act, cleanup, fireEvent, render, screen, waitFor } = await import('@testing-library/react');
const originalFetch = globalThis.fetch;
const model = 'provider/chat';
const snapshot = { used: 358000, capacity: 1000000, system_tokens: 1600, tools_tokens: 8400, message_tokens: 344900 };

afterEach(() => {
  cleanup();
  globalThis.fetch = originalFetch;
});

function Readings({
  mainLane,
  status,
  events,
}: {
  mainLane: boolean;
  status: string;
  events: QuickstartSessionEvent[];
}) {
  const usage = useSessionContext({ id: 'sesn_test', agent: { model }, status }, events, mainLane);
  return (
    <>
      <SessionModelLabel model={usage.model} />
      <SessionUsageMeter context={usage.context} />
    </>
  );
}

function Scope({ workspaceId = 'workspace1', ...props }: Parameters<typeof Readings>[0] & { workspaceId?: string }) {
  const workspace = useWorkspace();
  return (
    <WorkspaceContext.Provider value={{ ...workspace, orgUuid: 'org1', activeWorkspaceId: workspaceId }}>
      <Readings {...props} />
    </WorkspaceContext.Provider>
  );
}

test('hides the ring without a snapshot or after a failed refresh and never reads it for child threads', async () => {
  const calls: string[] = [];
  globalThis.fetch = mock(async (input: RequestInfo | URL) => {
    calls.push(String(input));
    if (calls.length === 1) return Response.json(null);
    if (calls.length === 2) return Response.json(snapshot);
    return new Response(null, { status: 503 });
  }) as typeof fetch;
  const client = new QueryClient();
  const view = (mainLane: boolean, status = 'running') => (
    <QueryClientProvider client={client}>
      <I18nProvider initialLocale="en">
        <Scope
          mainLane={mainLane}
          status={status}
          events={[{ type: 'span.model_request_end', model, model_usage: { input_tokens: 42 } }]}
        />
      </I18nProvider>
    </QueryClientProvider>
  );
  const { rerender } = render(view(false));
  expect(calls).toHaveLength(0);
  expect(screen.queryByTitle(model)).toBeNull();
  rerender(view(true));
  await waitFor(() => expect(client.isFetching()).toBe(0));
  expect(screen.getByTitle(model)).toBeTruthy();
  expect(screen.queryByRole('button')).toBeNull();
  rerender(view(true, 'idle'));
  expect(await screen.findByRole('button', { name: 'Context used 36%' })).toBeTruthy();
  await act(() => client.invalidateQueries());
  await waitFor(() => expect(screen.queryByRole('button')).toBeNull());
  expect(calls).toEqual(
    Array(3).fill('/api/console/organizations/org1/workspaces/workspace1/sessions/sesn_test/context'),
  );
});

test('keeps the open meter during a status refresh and clears it for a different workspace', async () => {
  const client = new QueryClient();
  let requests = 0;
  globalThis.fetch = mock(async () => {
    if (++requests === 1) return Response.json(snapshot);
    return new Promise<Response>(() => {});
  }) as typeof fetch;
  const view = (status: string, workspaceId: string) => (
    <QueryClientProvider client={client}>
      <I18nProvider initialLocale="en">
        <Scope mainLane status={status} events={[]} workspaceId={workspaceId} />
      </I18nProvider>
    </QueryClientProvider>
  );
  const { rerender } = render(view('idle', 'one'));
  fireEvent.click(await screen.findByRole('button', { name: 'Context used 36%' }));
  await screen.findByRole('dialog');
  rerender(view('running', 'one'));
  await waitFor(() => expect(requests).toBe(2));
  expect(screen.getByRole('button')).toBeTruthy();
  expect(screen.getByRole('dialog')).toBeTruthy();
  rerender(view('running', 'two'));
  expect(screen.queryByRole('button')).toBeNull();
});

test('uses per-request cache writes only with matching cumulative counters', () => {
  const usage = {
    input_tokens: 100,
    output_tokens: 40,
    cache_read_input_tokens: 60,
    cache_creation: { ephemeral_5m_input_tokens: 5 },
  };
  const events = [
    { type: 'span.model_request_end', model_usage: { ...usage, cache_creation_input_tokens: 7 } },
    { type: 'span.model_request_end', model_usage: { cache_creation_input_tokens: 1000 } },
    { type: 'span.model_request_end', model_usage: { cache_creation: { ephemeral_1h_input_tokens: 3 } } },
  ];
  expect(latestSessionUsage(events, { ...usage, input_tokens: 101 })?.cacheWrite).toBe(5);
  expect(latestSessionUsage(events, { ...usage, cache_creation_input_tokens: 0 })?.cacheWrite).toBe(0);
  expect(latestSessionUsage(events, usage)?.cacheWrite).toBe(1010);
});

test('keeps all three native estimates even when they do not add up to occupancy', async () => {
  render(
    <I18nProvider initialLocale="en">
      <SessionUsageMeter context={snapshot} />
    </I18nProvider>,
  );
  fireEvent.click(screen.getByRole('button', { name: 'Context used 36%' }));
  const dialog = await screen.findByRole('dialog');
  expect(screen.getByText('~358K / 1M')).toBeTruthy();
  expect(Array.from(dialog.querySelectorAll('dt'), (row) => row.textContent)).toEqual([
    'System prompt',
    'Tool definitions',
    'Conversation',
  ]);
  expect(Array.from(dialog.querySelectorAll('dd'), (row) => row.textContent)).toEqual(['~1.6K', '~8.4K', '~344.9K']);
  expect(dialog.textContent).not.toMatch(/cache|unattributed/i);
});

test('distinguishes nonzero, nearly full and full contexts', () => {
  const meter = (used: number) => (
    <I18nProvider initialLocale="en">
      <SessionUsageMeter context={{ ...snapshot, used, capacity: 1000 }} />
    </I18nProvider>
  );
  const { rerender } = render(meter(1));
  expect(screen.getByRole('button').getAttribute('aria-label')).toBe('Context used <1%');
  rerender(meter(996));
  expect(screen.getByRole('button').getAttribute('aria-label')).toBe('Context used >99%');
  rerender(meter(1000));
  expect(screen.getByRole('button').getAttribute('aria-label')).toBe('Context used 100%');
});

test('uses the initial model until a model event arrives', () => {
  const agent = { model: { id: 'initial' } };
  expect(sessionComposerModel({}, [])).toBe('');
  expect(sessionComposerModel(agent, [])).toBe('initial');
  expect(
    sessionComposerModel(agent, [
      { type: 'span.model_request_start', model },
      { type: 'agent.message', model: 'ignored' },
    ]),
  ).toBe(model);
});

test('counts cache creation once in cumulative usage', () => {
  expect(latestSessionUsage([], {})).toBeUndefined();
  expect(latestSessionUsage([], { input_tokens: Number.MAX_SAFE_INTEGER, output_tokens: 1 })).toBeUndefined();
  const cacheCreation = { ephemeral_5m_input_tokens: 30, ephemeral_1h_input_tokens: 10 };
  const usage = { input_tokens: 10, cache_read_input_tokens: 50, output_tokens: 200, cache_creation: cacheCreation };
  for (const value of [usage, { ...usage, cache_creation_input_tokens: 40 }]) {
    expect(tokenReading(latestSessionUsage([], value)!)).toEqual({ total: 300, hit: 50 });
  }
  expect(tokenReading(latestSessionUsage([], { output_tokens: 5 })!).hit).toBeNull();
});

test('keeps the larger cumulative snapshot when detail and idle events arrive out of order', () => {
  const older = { input_tokens: 100, output_tokens: 10, cache_read_input_tokens: 100 };
  const newer = { input_tokens: 250, output_tokens: 25, cache_read_input_tokens: 100 };
  for (const [usage, detail] of [
    [older, newer],
    [newer, older],
  ]) {
    const totals = latestSessionUsage([{ type: 'session.usage', usage }], detail);
    expect(tokenReading(totals!)).toEqual({ total: 375, hit: 29 });
  }
});
