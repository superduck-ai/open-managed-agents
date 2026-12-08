import { afterEach, expect, mock, test } from 'bun:test';
import { resetTestDom } from '../../../test/setup';
const { render, screen, fireEvent, cleanup, waitFor } = await import('@testing-library/react');
const { QueryClient, QueryClientProvider } = await import('@tanstack/react-query');
const { I18nProvider } = await import('../../../shared/i18n');
const { ChannelDetailContent } = await import('./ChannelDetailPage');
const originalFetch = globalThis.fetch;
afterEach(() => {
  cleanup();
  globalThis.fetch = originalFetch;
  mock.restore();
});

test('旧渠道缓存刷新时不会把新渠道显示为未找到', async () => {
  resetTestDom('/');
  const response = Promise.withResolvers<Response>();
  globalThis.fetch = mock(() => response.promise);
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  client.setQueryData(['workspace-channels', 'workspace-test'], { channels: [] });
  render(
    <QueryClientProvider client={client}>
      <I18nProvider initialLocale="zh-CN">
        <ChannelDetailContent
          workspaceId="workspace-test"
          channelId="new-channel"
          tab="basic"
          onTabChange={() => {}}
          onNavigate={() => {}}
        />
      </I18nProvider>
    </QueryClientProvider>,
  );
  expect(screen.queryByText('未找到该渠道')).toBeNull();
  response.resolve(Response.json({ data: [{ id: 'new-channel', name: '新渠道', agent_id: 'test-agent' }] }));
  await screen.findByRole('heading', { name: '新渠道' });
});

test('连接检测重新请求后端并更新已失效的连接状态', async () => {
  resetTestDom('/');
  let connected = true;
  let requests = 0;
  const checks: string[] = [];
  globalThis.fetch = (async (input) => {
    const path = String(input).split('?')[0];
    if (path.endsWith('/check')) {
      checks.push(path);
      return Response.json({
        ok: connected,
        execution_verified: false,
        checks: [{ code: 'connection', ok: connected, message: '渠道连接未建立' }],
      });
    }
    if (path.endsWith('/v1/channels')) {
      requests++;
      return Response.json({
        data: [
          {
            id: 'ch-test',
            name: '连接验收',
            agent_id: 'agent-test',
            agent_name: '验收助手',
            enabled: true,
            connected,
            binding_status: 'bound',
            mode: 'open',
            include_thinking: true,
            include_tool_calls: true,
            reply_in_thread: true,
            pending_pairings: 0,
          },
        ],
      });
    }
    return Response.json({ data: [] });
  }) as typeof fetch;
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <I18nProvider initialLocale="zh-CN">
        <ChannelDetailContent
          workspaceId="workspace-test"
          channelId="ch-test"
          tab="basic"
          onTabChange={() => {}}
          onNavigate={() => {}}
        />
      </I18nProvider>
    </QueryClientProvider>,
  );
  await screen.findByText('已连通');
  const before = requests;
  connected = false;
  fireEvent.click(screen.getByRole('button', { name: '连接检测' }));
  await waitFor(() => expect(requests).toBeGreaterThan(before));
  await screen.findByText('异常');
  expect(checks[0]).toEndWith('/v1/agents/agent-test/channels/ch-test/check');
});
