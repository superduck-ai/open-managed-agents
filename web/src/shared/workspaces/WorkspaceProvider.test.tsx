import { canManageMembers } from '../permissions/members';
import { afterEach, expect, mock, test } from 'bun:test';
import { resetTestDom } from '../../test/setup';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { AuthContext, useAuth, type AuthContextValue } from '../auth/context';
import { useOrganizations, type OrganizationContextValue } from '../organizations/context';
import { useWorkspace, type WorkspaceContextValue } from './context';
import { WorkspaceProvider } from './WorkspaceProvider';
import { getConsoleRequestContext, reportApiAuthFailure, setConsoleRequestContext } from '../api/client';
import type { AuthAccount } from '../auth/api';
import { useScopeUnsavedChanges } from '../organizations/unsaved';
import { useScopeConfirmation } from '../../features/organizations/useScopeConfirmation';
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  RouterProvider,
} from '@tanstack/react-router';
import { workspaceSwitchPath } from './presentation';

const { act, cleanup, fireEvent, render, screen, waitFor } = await import('@testing-library/react');
const originalFetch = globalThis.fetch;
let organizations: OrganizationContextValue;
let workspaceContext: WorkspaceContextValue;
const account: AuthAccount = {
  uuid: 'account',
  email_address: 'a@example.com',
  default_organization_uuid: 'a',
  memberships: [
    { organization: { uuid: 'a' }, role: 'admin', user_id: 'self-a' },
    { organization: { uuid: 'b' }, role: 'user', user_id: 'self-b' },
    { organization: { uuid: 'c' }, role: 'user', user_id: 'self-c' },
  ],
};
const workspaces = (org: string) => [
  { id: `ws-${org}`, name: org, type: 'workspace', is_default: true, effective_role: 'workspace_user' },
];

afterEach(() => {
  cleanup();
  globalThis.fetch = originalFetch;
  setConsoleRequestContext({});
  window.localStorage.clear();
  window.sessionStorage.clear();
});

function Probe({ dirty = false }: { dirty?: boolean }) {
  organizations = useOrganizations()!;
  const workspace = useWorkspace();
  workspaceContext = workspace;
  const auth = useAuth();
  useScopeUnsavedChanges(dirty);
  const confirmation = useScopeConfirmation();
  return (
    <>
      <output data-testid="scope">
        {organizations.orgUuid}:{workspace.activeWorkspaceId}:{auth.account?.memberships?.[0]?.user_id}
      </output>
      <output data-testid="state">
        {organizations.switching ? 'loading' : organizations.error ? 'error' : 'ready'}
      </output>
      <output data-testid="workspace-name">{workspace.activeWorkspace.name}</output>
      <button onClick={() => confirmation.request(() => void organizations.switchOrganization('b'))}>切换 B</button>
      <button onClick={() => confirmation.request(() => workspace.selectWorkspace('ws-next'))}>切换工作区</button>
      {confirmation.dialog}
    </>
  );
}

function mount({
  refresh,
  navigate = mock(async () => {}),
  initialWorkspaceId,
  dirty = false,
  initialAccount = account,
  preferredOrg,
  persistedOrg,
  persistedWorkspace,
}: {
  refresh?: AuthContextValue['refresh'];
  navigate?: (workspaceId: string) => Promise<void>;
  initialWorkspaceId?: string;
  dirty?: boolean;
  initialAccount?: AuthAccount;
  preferredOrg?: string;
  persistedOrg?: string;
  persistedWorkspace?: string;
} = {}) {
  resetTestDom('https://oma.duck.ai/workspaces/ws-a/agents/agent-detail');
  if (preferredOrg) window.sessionStorage.setItem('oma.organization.account', preferredOrg);
  if (persistedOrg) window.localStorage.setItem('oma.organization.account', persistedOrg);
  if (persistedOrg && persistedWorkspace)
    window.localStorage.setItem(`oma.workspace.account.${persistedOrg}`, persistedWorkspace);
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const auth: AuthContextValue = {
    account: initialAccount,
    csrfToken: 'csrf',
    status: 'authenticated',
    logout: async () => {},
    refresh: refresh ?? (async () => ({ account: initialAccount })),
  };
  render(
    <QueryClientProvider client={queryClient}>
      <AuthContext.Provider value={auth}>
        <WorkspaceProvider navigateScope={navigate} currentWorkspaceTarget={() => initialWorkspaceId}>
          <Probe dirty={dirty} />
        </WorkspaceProvider>
      </AuthContext.Provider>
    </QueryClientProvider>,
  );
  return { queryClient, navigate };
}

function mockWorkspaces() {
  globalThis.fetch = mock(async (input) => Response.json(workspaces(String(input).split('/').at(-2)!))) as typeof fetch;
}

for (const target of ['organization', 'workspace']) {
  test(`${target}导航失败保留原请求作用域与偏好`, async () => {
    globalThis.fetch = mock(async (input) => {
      const org = String(input).split('/').at(-2)!;
      return Response.json([...workspaces(org), { ...workspaces(org)[0], id: 'ws-next', is_default: false }]);
    }) as typeof fetch;
    let rejectNavigation!: (error: Error) => void;
    mount({
      navigate: () =>
        new Promise<void>((_, reject) => {
          rejectNavigation = reject;
        }),
    });
    await waitFor(() => expect(screen.getByTestId('state').textContent).toBe('ready'));
    await waitFor(() => expect(getConsoleRequestContext().organizationUuid).toBe('a'));
    const previousContext = getConsoleRequestContext();
    let pending: Promise<boolean> | undefined;
    await act(async () => {
      if (target === 'organization') pending = organizations.switchOrganization('b');
      else fireEvent.click(screen.getByRole('button', { name: '切换工作区' }));
    });
    await waitFor(() => expect(rejectNavigation).toBeDefined());
    const navigatingContext = getConsoleRequestContext();
    await act(async () => {
      rejectNavigation(new Error('navigation failed'));
      if (pending) expect(await pending).toBe(false);
    });
    expect(screen.getByTestId('state').textContent).toBe('error');
    expect(screen.getByTestId('scope').textContent).toBe('a:ws-a:self-a');
    expect(getConsoleRequestContext()).toEqual(previousContext);
    expect(navigatingContext).toEqual(target === 'organization' ? {} : previousContext);
    expect(window.sessionStorage.getItem('oma.organization.account')).toBe('a');
    expect(window.localStorage.getItem('oma.workspace.account.a')).toBe('ws-a');
    expect(window.localStorage.getItem('oma.workspace.account.b')).toBeNull();
  });
}

for (const newNavigationFinished of [false, true]) {
  test(`旧工作区导航错误不覆盖${newNavigationFinished ? '已完成' : '进行中'}的新组织切换`, async () => {
    globalThis.fetch = mock(async (input) => {
      const org = String(input).split('/').at(-2)!;
      return Response.json([...workspaces(org), { ...workspaces(org)[0], id: 'ws-next', is_default: false }]);
    }) as typeof fetch;
    let rejectOld!: (error: Error) => void;
    let finishNew!: () => void;
    mount({
      navigate: (id) =>
        new Promise<void>((resolve, reject) => {
          if (id === 'ws-next') rejectOld = reject;
          else finishNew = resolve;
        }),
    });
    await waitFor(() => expect(screen.getByTestId('state').textContent).toBe('ready'));
    fireEvent.click(screen.getByRole('button', { name: '切换工作区' }));
    await waitFor(() => expect(rejectOld).toBeDefined());
    let pending!: Promise<boolean>;
    await act(async () => {
      pending = organizations.switchOrganization('b');
    });
    await waitFor(() => expect(finishNew).toBeDefined());
    if (newNavigationFinished)
      await act(async () => {
        finishNew();
        expect(await pending).toBe(true);
      });
    await act(async () => {
      rejectOld(new Error('old navigation failed'));
    });
    const stateAfterOldFailure = screen.getByTestId('state').textContent;
    if (!newNavigationFinished)
      await act(async () => {
        finishNew();
        expect(await pending).toBe(true);
      });
    expect(screen.getByTestId('scope').textContent).toBe('b:ws-b:self-b');
    expect(getConsoleRequestContext().organizationUuid).toBe('b');
    expect(getConsoleRequestContext().workspaceId).toBe('ws-b');
    expect(screen.getByTestId('state').textContent).toBe('ready');
    expect(stateAfterOldFailure).toBe(newNavigationFinished ? 'ready' : 'loading');
  });
}

for (const preferredOrg of ['a', 'b']) {
  test(`初始化修正${preferredOrg === 'b' ? '失效组织' : '失效工作区'}的详情深链`, async () => {
    mockWorkspaces();
    const initialAccount = {
      ...account,
      memberships: account.memberships?.filter((item) => item.organization?.uuid !== 'b'),
    };
    const path = '/workspaces/ws-b/agents/agent-detail';
    const root = createRootRoute();
    const route = createRoute({ getParentRoute: () => root, path: '/workspaces/$workspaceId/agents/{-$agentId}' });
    const router = createRouter({
      routeTree: root.addChildren([route]),
      history: createMemoryHistory({ initialEntries: [path] }),
    });
    await router.load();
    const navigate = mock(async (id: string) => {
      await router.navigate({
        href: workspaceSwitchPath(router.state.location.pathname, id),
        replace: true,
        ignoreBlocker: true,
      });
    });
    mount({ initialAccount, initialWorkspaceId: 'ws-b', preferredOrg, navigate });
    await waitFor(() => expect(screen.getByTestId('state').textContent).toBe('ready'));
    expect(screen.getByTestId('scope').textContent).toBe('a:ws-a:self-a');
    expect(getConsoleRequestContext().organizationUuid).toBe('a');
    expect(getConsoleRequestContext().workspaceId).toBe('ws-a');
    expect(navigate).toHaveBeenCalledTimes(1);
    expect(router.state.location.pathname).toBe('/workspaces/ws-a/agents');
  });
}

test('组织管理员在继承角色的工作区获得工作区管理权限', async () => {
  globalThis.fetch = mock(async () =>
    Response.json([
      {
        id: 'ws-a',
        name: 'a',
        type: 'workspace',
        is_default: true,
        effective_role: 'workspace_admin',
        role_source: 'organization',
      },
      {
        id: 'ws-qa',
        name: 'Member QA',
        type: 'workspace',
        is_default: false,
        effective_role: 'workspace_admin',
        role_source: 'organization',
      },
    ]),
  ) as typeof fetch;
  let managed: boolean | undefined;
  const ManageProbe = () => {
    managed = useWorkspace().canManageWorkspaces;
    return null;
  };
  resetTestDom('https://oma.duck.ai/workspaces/ws-a/agents/agent-detail');
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const auth: AuthContextValue = {
    account,
    csrfToken: 'csrf',
    status: 'authenticated',
    logout: async () => {},
    refresh: async () => ({ account }),
  };
  const { render } = await import('@testing-library/react');
  const { cleanup } = await import('@testing-library/react');
  render(
    <QueryClientProvider client={queryClient}>
      <AuthContext.Provider value={auth}>
        <WorkspaceProvider>
          <ManageProbe />
        </WorkspaceProvider>
      </AuthContext.Provider>
    </QueryClientProvider>,
  );
  await waitFor(() => expect(managed).toBe(true));
  cleanup();
  globalThis.fetch = originalFetch;
});

test('保留前置分支的 Default 展示名但不改写真实工作区标识', async () => {
  mockWorkspaces();
  mount();
  await waitFor(() => expect(screen.getByTestId('workspace-name').textContent).toBe('Default'));
  expect(screen.getByTestId('scope').textContent).toBe('a:ws-a:self-a');
});

test('取消未保存确认前不触碰 context、不刷新 bootstrap、不取消旧查询', async () => {
  mockWorkspaces();
  const refresh = mock(async () => ({ account }));
  const { queryClient } = mount({ refresh, dirty: true });
  await waitFor(() => expect(screen.getByTestId('state').textContent).toBe('ready'));
  queryClient.setQueryData(['files', 'ws-a'], ['existing']);
  fireEvent.click(screen.getByRole('button', { name: '切换 B' }));
  expect(screen.getByRole('alertdialog')).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Keep editing' }));
  expect(refresh).not.toHaveBeenCalled();
  expect(getConsoleRequestContext().organizationUuid).toBe('a');
  expect(queryClient.getQueryData(['files', 'ws-a'])).toEqual(['existing']);
});

test('初始化保留深链并选用该组织真实工作区，显式切换才导航', async () => {
  mockWorkspaces();
  const { navigate } = mount({ initialWorkspaceId: 'ws-a' });
  await waitFor(() => expect(screen.getByTestId('scope').textContent).toBe('a:ws-a:self-a'));
  expect(navigate).not.toHaveBeenCalled();
  await act(async () => organizations.switchOrganization('b'));
  expect(navigate).toHaveBeenCalledWith('ws-b');
  expect(screen.getByTestId('scope').textContent).toBe('b:ws-b:self-b');
  expect(window.sessionStorage.getItem('oma.organization.account')).toBe('b');
  expect(window.localStorage.getItem('oma.workspace.account.b')).toBe('ws-b');
  expect(window.localStorage.getItem('oma.organization.account')).toBe('b');
});

test('重开浏览器仅保留 localStorage 时恢复上次组织和工作区，且不覆盖其他标签页的 sessionStorage', async () => {
  globalThis.fetch = mock(async (input) => {
    const path = String(input);
    if (path.startsWith('/api/bootstrap')) return Response.json({ account, csrf_token: 'csrf' });
    const org = path.split('/').at(-2)!;
    if (org === 'b')
      return Response.json([
        { id: 'ws-b', name: 'Default', type: 'workspace', is_default: true, effective_role: 'workspace_user' },
        { id: 'ws-b-custom', name: 'Custom', type: 'workspace', effective_role: 'workspace_user' },
      ]);
    return Response.json(workspaces(org));
  }) as typeof fetch;
  mount({ persistedOrg: 'b', persistedWorkspace: 'ws-b-custom' });
  await waitFor(() => expect(screen.getByTestId('scope').textContent).toBe('b:ws-b-custom:self-b'));
  cleanup();
  mount({ preferredOrg: 'a', persistedOrg: 'c' });
  await waitFor(() => expect(screen.getByTestId('scope').textContent).toBe('a:ws-a:self-a'));
});

test('显式切换到缺失组织时回退有效组织并返回 false', async () => {
  mockWorkspaces();
  mount();
  await waitFor(() => expect(screen.getByTestId('scope').textContent).toBe('a:ws-a:self-a'));
  await act(async () => expect(await organizations.switchOrganization('missing')).toBe(false));
  expect(screen.getByTestId('scope').textContent).toBe('a:ws-a:self-a');
});

test('连续快速切换时旧组织迟到响应不能覆盖最后选择', async () => {
  let completeB!: (response: Response) => void;
  globalThis.fetch = mock(async (input) => {
    const org = String(input).split('/').at(-2)!;
    if (org === 'b')
      return new Promise<Response>((resolve) => {
        completeB = resolve;
      });
    return Response.json(workspaces(org));
  }) as typeof fetch;
  mount();
  await waitFor(() => expect(screen.getByTestId('state').textContent).toBe('ready'));
  let first!: Promise<boolean>;
  await act(async () => {
    first = organizations.switchOrganization('b');
  });
  await waitFor(() => expect(completeB).toBeDefined());
  await act(async () => organizations.switchOrganization('c'));
  await act(async () => {
    completeB(Response.json(workspaces('b')));
    expect(await first).toBe(false);
  });
  expect(screen.getByTestId('scope').textContent).toBe('c:ws-c:self-c');
  expect(getConsoleRequestContext().organizationUuid).toBe('c');
});

test('组织列表为空时清除旧 scope，缺省工作区缺失时稳定为空', async () => {
  globalThis.fetch = mock(async () => Response.json([])) as typeof fetch;
  setConsoleRequestContext({ organizationUuid: 'stale', workspaceId: 'stale-ws' });
  mount({ initialAccount: { ...account, memberships: [] } });
  await waitFor(() => expect(screen.getByTestId('state').textContent).toBe('ready'));
  expect(getConsoleRequestContext().organizationUuid).toBeUndefined();
  expect(getConsoleRequestContext().workspaceId).toBeUndefined();
});

test('普通权限403不切换，之后被移出组织仍可恢复到有效默认组织', async () => {
  mockWorkspaces();
  let latest = account;
  const refresh = mock(async () => ({ account: latest }));
  mount({ refresh });
  await waitFor(() => expect(screen.getByTestId('scope').textContent).toBe('a:ws-a:self-a'));
  await act(async () => {
    reportApiAuthFailure(403, { organizationUuid: 'a', workspaceId: 'ws-a' });
  });
  expect(refresh).toHaveBeenCalledTimes(1);
  expect(screen.getByTestId('scope').textContent).toBe('a:ws-a:self-a');
  latest = {
    ...account,
    default_organization_uuid: 'c',
    memberships: account.memberships?.filter((item) => item.organization?.uuid !== 'a'),
  };
  await act(async () => {
    reportApiAuthFailure(403, { organizationUuid: 'a', workspaceId: 'ws-a' });
  });
  await waitFor(() => expect(screen.getByTestId('scope').textContent).toBe('c:ws-c:self-c'));
});

test('网络失败显示可重试状态且不会自动循环', async () => {
  const fetchMock = mock(async () => {
    throw new TypeError('offline');
  });
  globalThis.fetch = fetchMock as typeof fetch;
  mount();
  await waitFor(() => expect(screen.getByTestId('state').textContent).toBe('error'));
  expect(fetchMock).toHaveBeenCalledTimes(1);
  mockWorkspaces();
  await act(async () => organizations.retry());
  expect(screen.getByTestId('scope').textContent).toBe('a:ws-a:self-a');
});

test('组织不匹配或缺少组织标识的403不触发恢复', async () => {
  mockWorkspaces();
  const refresh = mock(async () => ({ account }));
  mount({ refresh });
  await waitFor(() => expect(screen.getByTestId('scope').textContent).toBe('a:ws-a:self-a'));
  await act(async () => {
    reportApiAuthFailure(403, { workspaceId: 'ws-a' });
    reportApiAuthFailure(403, { organizationUuid: 'b', workspaceId: 'ws-a' });
  });
  expect(refresh).not.toHaveBeenCalled();
});

for (const workspaceId of [undefined, '']) {
  test(`空工作区403允许同组织恢复：${String(workspaceId)}`, async () => {
    globalThis.fetch = mock(async () => Response.json([])) as typeof fetch;
    const refresh = mock(async () => ({ account }));
    mount({ refresh });
    await waitFor(() => expect(screen.getByTestId('scope').textContent).toBe('a::self-a'));
    mockWorkspaces();
    await act(async () => reportApiAuthFailure(403, { organizationUuid: 'a', workspaceId }));
    await waitFor(() => expect(screen.getByTestId('scope').textContent).toBe('a:ws-a:self-a'));
    expect(refresh).toHaveBeenCalledTimes(1);
  });
}

for (const path of ['/workspaces/ws-a/agents', '/workspaces/ws-a/agents/agent-detail']) {
  test(`真实Provider切换工作区只导航一次并移除详情标识：${path}`, async () => {
    resetTestDom(`https://oma.duck.ai${path}`);
    const scrollDescriptor = Object.getOwnPropertyDescriptor(globalThis, 'scrollTo');
    Object.assign(globalThis, { scrollTo: () => {} });
    globalThis.fetch = mock(async () =>
      Response.json([...workspaces('a'), { ...workspaces('a')[0], id: 'ws-next', is_default: false }]),
    ) as typeof fetch;
    const root = createRootRoute();
    const route = createRoute({
      getParentRoute: () => root,
      path: '/workspaces/$workspaceId/agents/{-$agentId}',
      component: () => null,
    });
    const router = createRouter({
      routeTree: root.addChildren([route]),
      history: createMemoryHistory({ initialEntries: [path] }),
    });
    await router.load();
    const navigate = mock(async (workspaceId: string) => {
      await router.navigate({
        href: workspaceSwitchPath(router.state.location.pathname, workspaceId),
        replace: true,
        ignoreBlocker: true,
      });
    });
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={queryClient}>
        <AuthContext.Provider
          value={{
            account,
            status: 'authenticated',
            csrfToken: 'csrf',
            refresh: async () => ({ account }),
            logout: async () => {},
          }}
        >
          <WorkspaceProvider navigateScope={navigate} currentWorkspaceTarget={() => 'ws-a'}>
            <Probe />
            <RouterProvider router={router} />
          </WorkspaceProvider>
        </AuthContext.Provider>
      </QueryClientProvider>,
    );
    await waitFor(() => expect(screen.getByTestId('scope').textContent).toBe('a:ws-a:self-a'));
    expect(navigate).not.toHaveBeenCalled();
    fireEvent.click(screen.getByRole('button', { name: '切换工作区' }));
    await waitFor(() => expect(screen.getByTestId('scope').textContent).toBe('a:ws-next:self-a'));
    expect(navigate).toHaveBeenCalledTimes(1);
    expect(router.state.location.pathname).toBe('/workspaces/ws-next/agents');
    expect(getConsoleRequestContext().workspaceId).toBe('ws-next');
    cleanup();
    if (scrollDescriptor) Object.defineProperty(globalThis, 'scrollTo', scrollDescriptor);
    else Reflect.deleteProperty(globalThis, 'scrollTo');
  });
}

test('403恢复失败后不受后续403触发，显式重试才能恢复', async () => {
  mockWorkspaces();
  const refresh = mock(async (): Promise<{ account: AuthAccount }> => {
    throw new TypeError('offline');
  });
  mount({ refresh });
  await waitFor(() => expect(screen.getByTestId('state').textContent).toBe('ready'));
  const context = { organizationUuid: 'a', workspaceId: 'ws-a' };
  await act(async () => reportApiAuthFailure(403, context));
  expect(screen.getByTestId('state').textContent).toBe('error');
  await act(async () => reportApiAuthFailure(403, context));
  expect(refresh).toHaveBeenCalledTimes(1);
  refresh.mockImplementation(async () => ({ account }));
  await act(async () => expect(await organizations.retry()).toBe(true));
  expect(screen.getByTestId('state').textContent).toBe('ready');
});

test('目标组织加载失败返回false，不提交新scope，重试成功返回true', async () => {
  mockWorkspaces();
  mount();
  await waitFor(() => expect(screen.getByTestId('state').textContent).toBe('ready'));
  globalThis.fetch = mock(async () => {
    throw new TypeError('offline');
  }) as typeof fetch;
  await act(async () => expect(await organizations.switchOrganization('b')).toBe(false));
  expect(screen.getByTestId('scope').textContent).toBe('a:ws-a:self-a');
  mockWorkspaces();
  await act(async () => expect(await organizations.retry()).toBe(true));
  expect(screen.getByTestId('scope').textContent).toBe('b:ws-b:self-b');
});

test('空权限或缺失权限均不回退真实成员角色', () => {
  expect(canManageMembers({ ...account, permissions: [] })).toBe(false);
  expect(canManageMembers({ ...account, permissions: ['workspaces:view'] })).toBe(false);
  expect(canManageMembers({ ...account, permissions: ['members:manage'] })).toBe(true);
  expect(canManageMembers(account)).toBe(false);
});

test('创建工作区从服务端列表安装有效权限，归档当前空间后回退默认空间', async () => {
  let created = false;
  let archived = false;
  globalThis.fetch = mock(async (_input, init) => {
    if (init?.method === 'POST') {
      created = true;
      return Response.json({ id: 'ws-created', type: 'workspace', name: 'Created' });
    }
    return Response.json([
      { ...workspaces('a')[0], effective_role: 'workspace_admin' },
      ...(created && !archived
        ? [{ id: 'ws-created', type: 'workspace', name: 'Created', effective_role: 'workspace_admin' }]
        : []),
    ]);
  }) as typeof fetch;
  mount();
  await waitFor(() => expect(workspaceContext.canManageWorkspaces).toBe(true));
  await act(async () => {
    await workspaceContext.createWorkspace({
      name: 'Created',
      display_color: '#9B87F5',
      data_residency: { workspace_geo: 'us' },
    });
  });
  expect(workspaceContext.activeWorkspaceId).toBe('ws-created');
  expect(workspaceContext.canManageWorkspaces).toBe(true);
  archived = true;
  await act(async () => workspaceContext.refreshWorkspaces());
  expect(workspaceContext.activeWorkspaceId).toBe('ws-a');
  expect(getConsoleRequestContext().workspaceId).toBe('ws-a');
  expect(workspaceContext.canManageWorkspaces).toBe(true);
});

for (const fail of [true, false]) {
  test(`工作区加载及${fail ? '失败' : '成功'}期间保留按组织隔离的偏好`, async () => {
    let finish!: (response: Response) => void;
    globalThis.fetch = mock((input) =>
      String(input) === '/api/bootstrap'
        ? Promise.resolve(Response.json({ account }))
        : new Promise<Response>((resolve) => {
            finish = resolve;
          }),
    ) as typeof fetch;
    const { queryClient } = mount();
    const key = 'oma.workspace.account.a';
    window.localStorage.setItem(key, 'ws-saved');
    await waitFor(() => expect(finish).toBeDefined());
    expect(window.localStorage.getItem(key)).toBe('ws-saved');
    await act(async () => {
      finish(
        fail
          ? new Response('{}', { status: 500 })
          : Response.json([
              ...workspaces('a'),
              { id: 'ws-saved', name: 'Saved', type: 'workspace', effective_role: 'workspace_user' },
            ]),
      );
    });
    await waitFor(() => expect(screen.getByTestId('state').textContent).toBe(fail ? 'error' : 'ready'));
    expect(window.localStorage.getItem(key)).toBe('ws-saved');
    if (!fail) expect(screen.getByTestId('scope').textContent).toBe('a:ws-saved:self-a');
    queryClient.clear();
  });
}

for (const switchScope of [true, false]) {
  test(`创建成功后${switchScope ? '切换组织保留成功结果' : '过期列表仍能选择新工作区'}`, async () => {
    let finish!: (response: Response) => void;
    let created = false;
    globalThis.fetch = mock(async (input, init) => {
      if (init?.method === 'POST') {
        created = true;
        return Response.json({ id: 'ws-created', type: 'workspace', name: 'Created' });
      }
      const org = String(input).split('/').at(-2)!;
      if (created && org === 'a')
        return new Promise<Response>((resolve) => {
          finish = resolve;
        });
      return Response.json(workspaces(org));
    }) as typeof fetch;
    mount();
    await waitFor(() => expect(screen.getByTestId('state').textContent).toBe('ready'));
    let pending!: ReturnType<WorkspaceContextValue['createWorkspace']>;
    await act(async () => {
      pending = workspaceContext.createWorkspace({
        name: 'Created',
        display_color: '#9B87F5',
        data_residency: { workspace_geo: 'us' },
      });
    });
    await waitFor(() => expect(finish).toBeDefined());
    if (switchScope)
      await act(async () => {
        await organizations.switchOrganization('b');
      });
    await act(async () => {
      finish(Response.json(workspaces('a')));
      expect((await pending).id).toBe('ws-created');
    });
    expect(workspaceContext.activeWorkspaceId).toBe(switchScope ? 'ws-b' : 'ws-created');
    expect(getConsoleRequestContext().organizationUuid).toBe(switchScope ? 'b' : 'a');
  });
}
