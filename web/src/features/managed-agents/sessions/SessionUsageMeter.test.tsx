import { afterEach, expect, mock, test } from 'bun:test';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { I18nProvider } from '@/shared/i18n';
import { WorkspaceContext, useWorkspace } from '@/shared/workspaces/context';
import { SessionModelLabel, SessionUsageMeter } from './SessionUsageMeter';
import {
  compactTokens,
  contextReading,
  lastPrompt,
  latestSessionUsage,
  resolveSessionModel,
  sessionComposerModel,
  tokenReading,
} from './sessionUsage';
import { useSessionContext } from './useSessionContext';
import type { QuickstartSessionEvent } from '../types';

const { act, cleanup, fireEvent, render, screen, waitFor } = await import('@testing-library/react');
const originalFetch = globalThis.fetch;
const model = 'provider/chat';
const sample = {
  type: 'span.model_request_end',
  model,
  model_request_start_id: 'start',
  model_usage: { input_tokens: 73200, cache_read_input_tokens: 37500, output_tokens: 200 },
};
const compacted = { type: 'agent.thread_context_compacted', pre_compaction_tokens: 110700 };

afterEach(() => {
  cleanup();
  globalThis.fetch = originalFetch;
});

test('hides missing, invalid, compacted or mismatched prompt samples', () => {
  expect(lastPrompt([], model)).toBeNull();
  expect(lastPrompt([{ type: 'session.usage', usage: { input_tokens: 200 } }], model)).toBeNull();
  expect(lastPrompt([sample, compacted], model)).toBeNull();
  expect(lastPrompt([sample], 'other')).toBeNull();
  expect(lastPrompt([sample, { ...sample, model_usage: { output_tokens: 5 } }], model)).toBeNull();
  expect(lastPrompt([{ ...sample, model_usage: { input_tokens: -1 } }], model)).toBeNull();
  expect(contextReading(lastPrompt([sample], model), 0)).toBeNull();
  expect(contextReading(lastPrompt([sample], model))).toBeNull();
  expect(latestSessionUsage([], {})).toBeUndefined();
});

test('rejects unsafe totals and reads numeric input strings without treating missing input as zero', () => {
  expect(latestSessionUsage([], { input_tokens: Number.MAX_SAFE_INTEGER, output_tokens: 1 })).toBeUndefined();
  expect(lastPrompt([{ ...sample, model_usage: { cache_read_input_tokens: 5 } }], model)).toBeNull();
  expect(
    lastPrompt([{ ...sample, model_usage: { input_tokens: '10', cache_read_input_tokens: 5 } }], model),
  ).toMatchObject({
    used: 15,
    end: 0,
  });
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

test('shows only the total when the request start is unavailable', async () => {
  render(
    <I18nProvider initialLocale="en">
      <SessionUsageMeter context={contextReading(lastPrompt([sample], model), 512000)} />
    </I18nProvider>,
  );
  fireEvent.click(screen.getByRole('button'));
  expect(await screen.findByText('No breakdown available for the last request')).toBeTruthy();
  expect(screen.getByText('110.7K / 512K')).toBeTruthy();
  expect(screen.getByRole('dialog').querySelector('dl')).toBeNull();
});

test('reserves 100% for a full context window', () => {
  const meter = (used: number) => (
    <I18nProvider initialLocale="en">
      <SessionUsageMeter context={contextReading({ used, end: 0, events: [sample] }, 1000)} />
    </I18nProvider>
  );
  const { rerender } = render(meter(996));
  expect(screen.getByRole('button').getAttribute('aria-label')).toBe('Context used >99%');
  rerender(meter(1000));
  expect(screen.getByRole('button').getAttribute('aria-label')).toBe('Context used 100%');
});

test('requires an unambiguous provider model and supports slashes in upstream IDs', () => {
  const providers = [
    { slug: 'first', models: [{ id: 'chat' }, { id: 'org/chat' }] },
    { slug: 'second', models: [{ id: 'chat' }] },
  ];
  expect(resolveSessionModel(providers, 'chat')).toBeUndefined();
  expect(resolveSessionModel(providers, 'unknown')).toBeUndefined();
  expect(resolveSessionModel(providers, 'second/chat')).toBe(providers[1].models[0]);
  expect(resolveSessionModel(providers, 'first/org/chat')).toBe(providers[0].models[1]);
  expect(resolveSessionModel(providers, 'org/chat')).toBe(providers[0].models[1]);
});

test('uses only the last successful request input and counts cache writes once', () => {
  const cacheCreation = { ephemeral_5m_input_tokens: 30, ephemeral_1h_input_tokens: 10 };
  const usage = { input_tokens: 10, cache_read_input_tokens: 50, output_tokens: 200, cache_creation: cacheCreation };
  const prompt = lastPrompt([sample, { ...sample, model_usage: usage }, { ...sample, is_error: true }], model);
  expect(prompt).toMatchObject({ used: 100, end: 1 });
  expect(lastPrompt([{ ...sample, model_usage: { ...usage, cache_creation_input_tokens: 40 } }], model)?.used).toBe(
    prompt?.used,
  );
  expect(contextReading(prompt, 90)).toMatchObject({ percent: 100 });
  expect(contextReading(lastPrompt([sample], model), 512000)).toMatchObject({
    used: 110700,
    capacity: 512000,
  });
  expect(compactTokens(1000000)).toBe('1M');
  const totals = latestSessionUsage([{ type: 'session.usage', usage }], { input_tokens: 99 });
  expect(tokenReading(totals!)).toEqual({ total: 300, hit: 50 });
  expect(tokenReading(latestSessionUsage([], { output_tokens: 5 })!).hit).toBeNull();
});

test('shows the initial or current model and hides the main reading on child threads', () => {
  const agent = { model: { id: 'initial' } };
  expect(sessionComposerModel({}, [])).toBe('');
  expect(sessionComposerModel(agent, [])).toBe('initial');
  const current = sessionComposerModel(agent, [
    sample,
    { type: 'span.model_request_start', model: 'current' },
    { type: 'agent.message', model: 'ignored' },
  ]);
  expect(current).toBe('current');
  const client = new QueryClient();
  client.setQueryData(
    ['console', 'llm-providers', 'organization', 'org1'],
    [{ slug: 'provider', models: [{ id: 'chat', context_window: 512000 }] }],
  );
  const view = (mainLane: boolean) => (
    <QueryClientProvider client={client}>
      <I18nProvider>
        <Scope events={[sample]} mainLane={mainLane} />
      </I18nProvider>
    </QueryClientProvider>
  );
  const { rerender } = render(view(true));
  expect(screen.getByTitle(model)).toBeTruthy();
  expect(screen.getByRole('button')).toBeTruthy();
  rerender(view(false));
  expect(screen.queryByTitle(model)).toBeNull();
  expect(screen.queryByRole('button')).toBeNull();
});

type ReadingProps = { events: QuickstartSessionEvent[]; mainLane?: boolean };

function Readings({ events, mainLane = true }: ReadingProps) {
  const usage = useSessionContext(
    { agent: { model, system: 'role', tools: [{ type: 'agent_toolset_20260401' }] } },
    events,
    mainLane,
  );
  return (
    <>
      <SessionModelLabel model={usage.model} />
      <SessionUsageMeter context={usage.context} />
    </>
  );
}

function Scope(props: ReadingProps) {
  const workspace = useWorkspace();
  return (
    <WorkspaceContext.Provider value={{ ...workspace, orgUuid: 'org1', activeWorkspaceId: 'workspace1' }}>
      <Readings {...props} />
    </WorkspaceContext.Provider>
  );
}

for (const endpoint of ['llm_providers', 'llm_model_capabilities']) {
  test(`hides stale capacity when refreshing ${endpoint} fails and restores it on recovery`, async () => {
    let unavailable = false;
    globalThis.fetch = mock(async (input: RequestInfo | URL) => {
      if (unavailable && String(input).endsWith(endpoint)) return new Response(null, { status: 503 });
      return Response.json(
        String(input).endsWith('llm_providers')
          ? [{ slug: 'provider', models: [{ id: 'chat' }] }]
          : { models: [{ id: 'chat', context_window: 512000 }] },
      );
    }) as typeof fetch;
    const client = new QueryClient();
    render(
      <QueryClientProvider client={client}>
        <I18nProvider initialLocale="en">
          <Scope events={[sample]} />
        </I18nProvider>
      </QueryClientProvider>,
    );
    const name = 'Context used 22%';
    expect(await screen.findByRole('button', { name })).toBeTruthy();
    unavailable = true;
    await act(() => client.invalidateQueries());
    await waitFor(() => expect(screen.queryByRole('button')).toBeNull());
    unavailable = false;
    await act(() => client.invalidateQueries());
    expect(await screen.findByRole('button', { name })).toBeTruthy();
  });
}

test('reads existing provider settings once and follows main request events without a session usage API', async () => {
  const calls: string[] = [];
  globalThis.fetch = mock(async (input: RequestInfo | URL) => {
    calls.push(String(input));
    return Response.json([{ slug: 'provider', models: [{ id: 'chat', context_window: 512000 }] }]);
  }) as typeof fetch;
  const client = new QueryClient();
  const view = (events: QuickstartSessionEvent[]) => (
    <QueryClientProvider client={client}>
      <I18nProvider initialLocale="zh-CN">
        <Scope events={events} />
      </I18nProvider>
    </QueryClientProvider>
  );
  const { rerender } = render(view([]));
  expect(screen.queryByRole('button')).toBeNull();
  expect(calls).toEqual([]);
  rerender(
    view([
      { type: 'user.message', content: 'abcd'.repeat(2000) },
      { type: 'agent.tool_result', content: 'abcd'.repeat(3000) },
      { type: 'span.model_request_start', id: 'start', model },
      sample,
    ]),
  );
  fireEvent.click(await screen.findByRole('button', { name: '上下文已用 22%' }));
  expect(await screen.findByText('上次请求 · 分项按可见内容估算')).toBeTruthy();
  for (const text of [
    '上下文已用 22%',
    '110.7K / 512K',
    '系统提示词',
    '~5',
    '工具定义',
    '对话消息',
    '~2K',
    '工具返回',
    '~3K',
    '未归类',
  ])
    expect(screen.getByText(text)).toBeTruthy();
  expect(screen.getByRole('dialog').textContent).not.toMatch(/缓存|其他输入|剩余/);
  rerender(view([sample, compacted]));
  expect(screen.queryByRole('button')).toBeNull();
  rerender(view([sample, compacted, { ...sample, model_usage: { input_tokens: 3100 } }]));
  expect(await screen.findByRole('button', { name: '上下文已用 <1%' })).toBeTruthy();
  expect(calls).toEqual(['/api/console/organizations/org1/llm_providers']);
});

test('uses existing model capabilities when neither capacity is explicitly configured', async () => {
  const calls: string[] = [];
  globalThis.fetch = mock(async (input: RequestInfo | URL) => {
    calls.push(String(input));
    return Response.json(
      calls.length === 1
        ? [{ slug: 'provider', models: [{ id: 'chat' }] }]
        : { models: [{ id: 'chat', context_window: 1000000 }] },
    );
  }) as typeof fetch;
  render(
    <QueryClientProvider client={new QueryClient()}>
      <I18nProvider initialLocale="en">
        <Scope events={[sample]} />
      </I18nProvider>
    </QueryClientProvider>,
  );
  expect(await screen.findByRole('button', { name: 'Context used 11%' })).toBeTruthy();
  expect(calls).toEqual([
    '/api/console/organizations/org1/llm_providers',
    '/api/console/organizations/org1/llm_model_capabilities',
  ]);
});
