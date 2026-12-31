import { expect, test } from 'bun:test';
import { createMemoryHistory, createRouter } from '@tanstack/react-router';
import { router as appRouter } from './router';

test('旧渠道详情地址去掉智能体 ID 后仍打开同一渠道的会话管理', async () => {
  const legacy = '/workspaces/default/channels/old-agent/chnl_test?tab=sessions';
  const canonical = '/workspaces/default/channels/chnl_test?tab=sessions';
  const history = createMemoryHistory({ initialEntries: [legacy] });
  const router = createRouter({ routeTree: appRouter.options.routeTree, history, isServer: true });

  await router.load();
  expect(router.state.redirect?.headers.get('Location')).toBe(canonical);
  expect(router.state.redirect?.options.replace).toBe(true);

  history.replace(canonical);
  await router.load();
  const match = router.state.matches.at(-1);
  expect(match?.params).toEqual({ workspaceId: 'default', channelId: 'chnl_test' });
  expect(match?.search).toEqual({ tab: 'sessions' });
});
