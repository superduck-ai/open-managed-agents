import { I18nProvider, type Locale } from '../../shared/i18n';
import { afterEach, expect, mock, test } from 'bun:test';
import { resetTestDom } from '../../test/setup';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  RouterProvider,
} from '@tanstack/react-router';
import { AuthProvider } from '../../shared/auth/AuthProvider';
import { AuthContext, type AuthStatus } from '../../shared/auth/context';
import { OrganizationContext, useOrganizations } from '../../shared/organizations/context';
import { getConsoleRequestContext, setConsoleRequestContext } from '../../shared/api/client';
import { ThemeProvider } from '../../shared/theme/ThemeProvider';
import { Toaster, toast } from '../../shared/ui/sonner';
import { WorkspaceProvider } from '../../shared/workspaces/WorkspaceProvider';
import { useWorkspace } from '../../shared/workspaces/context';
import { InvitationEntryGate } from './InvitationEntryGate';
import { InvitationsPage } from './InvitationsPage';
import { invitationReturnTo } from './api';

const { cleanup, fireEvent, render, screen, waitFor } = await import('@testing-library/react');
const originalFetch = globalThis.fetch;
afterEach(() => {
  toast.dismiss();
  cleanup();
  globalThis.fetch = originalFetch;
  setConsoleRequestContext({});
  window.sessionStorage.clear();
  window.localStorage.clear();
});
const invitation = {
  id: 'invite-first',
  organization_uuid: 'new-org',
  organization_name: '受邀组织',
  role: 'user',
  invited_at: '2026-09-01',
  expires_at: '2027-01-01',
};

function mount(path = '/agents/original', status: AuthStatus = 'authenticated', locale: Locale = 'zh-CN') {
  resetTestDom('https://oma.duck.ai' + path);
  Object.assign(globalThis, { scrollTo: () => {} });
  const refresh = mock(async () => undefined);
  const switchOrganization = mock(async () => true);
  const root = createRootRoute({ component: InvitationEntryGate });
  const routes = [
    createRoute({ getParentRoute: () => root, path: '/', component: () => <h1>控制台首页</h1> }),
    createRoute({ getParentRoute: () => root, path: '/agents/original', component: () => <h1>原始资源页面</h1> }),
    createRoute({ getParentRoute: () => root, path: '/login', component: () => <h1>登录页面</h1> }),
    createRoute({
      getParentRoute: () => root,
      path: '/invites',
      component: InvitationsPage,
      validateSearch: (search: Record<string, unknown>) => ({
        returnTo: invitationReturnTo(typeof search.returnTo === 'string' ? search.returnTo : undefined),
      }),
    }),
  ];
  const router = createRouter({
    routeTree: root.addChildren(routes),
    history: createMemoryHistory({ initialEntries: [path] }),
  });
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <I18nProvider initialLocale={locale}>
      <ThemeProvider>
        <Toaster portal={false} />
        <QueryClientProvider client={queryClient}>
          <AuthContext.Provider
            value={{
              status,
              account:
                status === 'authenticated'
                  ? { uuid: 'account', email_address: 'test@example.com', memberships: [] }
                  : null,
              refresh,
              logout: async () => {},
            }}
          >
            <OrganizationContext.Provider
              value={{
                memberships: [],
                switching: false,
                error: new Error('旧组织已失效'),
                switchOrganization,
                retry: async () => true,
              }}
            >
              <RouterProvider router={router} />
            </OrganizationContext.Provider>
          </AuthContext.Provider>
        </QueryClientProvider>
      </ThemeProvider>
    </I18nProvider>,
  );
  return { router, refresh, switchOrganization, queryClient };
}

test('查询失败不会渲染业务页面，可重试进入邀请页', async () => {
  let failed = true;
  globalThis.fetch = mock(async () =>
    failed ? Response.json({}, { status: 503 }) : Response.json({ data: [invitation] }),
  ) as typeof fetch;
  mount();
  await screen.findByText('组织邀请检查失败。');
  expect(screen.queryByText('原始资源页面')).toBeNull();
  failed = false;
  fireEvent.click(screen.getByRole('button', { name: '重试' }));
  await screen.findByRole('heading', { name: '接受组织邀请' });
});

test('查询失败可继续，不会在业务导航中重复检查', async () => {
  globalThis.fetch = mock(async () => Response.json({}, { status: 503 })) as typeof fetch;
  mount();
  fireEvent.click(await screen.findByRole('button', { name: '继续控制台' }));
  await screen.findByText('原始资源页面');
});

test('未登录直达邀请页先登录，保留返回邀请页的目标', async () => {
  const fetchMock = mock(async () => Response.json({ data: [] }));
  globalThis.fetch = fetchMock as typeof fetch;
  const { router } = mount('/invites', 'anonymous');
  await screen.findByText('登录页面');
  expect(router.state.location.search).toEqual({ returnTo: '/invites?returnTo=%2F' });
  expect(fetchMock).not.toHaveBeenCalled();
});

test('有邀请时主动呈现独立页面，不依赖旧组织权限，也不自动接受', async () => {
  const fetchMock = mock(async (_input: RequestInfo | URL, _options?: RequestInit) =>
    Response.json({ data: [invitation] }),
  );
  globalThis.fetch = fetchMock as typeof fetch;
  const { router, switchOrganization } = mount();
  await screen.findByText('管理员邀请你加入 受邀组织');
  expect(router.state.location.pathname).toBe('/invites');
  expect(screen.queryByText('原始资源页面')).toBeNull();
  expect(fetchMock.mock.calls.every(([, options]) => !options?.method)).toBe(true);
  expect(switchOrganization).not.toHaveBeenCalled();
});

test('没有邀请时保留原目标页面', async () => {
  globalThis.fetch = mock(async () => Response.json({ data: [] })) as typeof fetch;
  const { router } = mount();
  await screen.findByText('原始资源页面');
  expect(router.state.location.pathname).toBe('/agents/original');
});

test('稍后处理返回原页面，本次打开不会反复跳转；重新打开会再次提示', async () => {
  globalThis.fetch = mock(async () => Response.json({ data: [invitation] })) as typeof fetch;
  const { router } = mount();
  fireEvent.click(await screen.findByRole('button', { name: '稍后处理，返回控制台' }));
  await screen.findByText('原始资源页面');
  await router.navigate({ href: '/' });
  await screen.findByText('控制台首页');
  cleanup();
  mount('/');
  await screen.findByRole('heading', { name: '接受组织邀请' });
});

test('接受后刷新失败留在邀请页，重试只刷新不重复接受', async () => {
  let accepted = false;
  let accepts = 0;
  let failRefreshOnce = true;
  globalThis.fetch = mock(async (input) => {
    if (String(input).endsWith('/accept')) {
      accepted = true;
      accepts++;
      return Response.json({ id: invitation.id, status: 'accepted', organization_uuid: 'new-org' });
    }
    if (accepted && failRefreshOnce) {
      failRefreshOnce = false;
      return Response.json({}, { status: 503 });
    }
    return Response.json({ data: accepted ? [] : [invitation] });
  }) as typeof fetch;
  const { router, switchOrganization, refresh } = mount('/invites');
  fireEvent.click(await screen.findByRole('button', { name: '接受', exact: true }));
  const retry = await screen.findByRole('button', { name: '重试刷新' });
  expect(router.state.location.pathname).toBe('/invites');
  expect(refresh).not.toHaveBeenCalled();
  fireEvent.click(retry);
  await screen.findByText('控制台首页');
  expect(accepts).toBe(1);
  expect(refresh).not.toHaveBeenCalled();
  expect(switchOrganization).toHaveBeenCalledWith('new-org');
  expect(await screen.findByText('已加入并切换至「受邀组织」')).toBeTruthy();
});

test('接受后切换组织失败留在邀请页，重试只切换组织不重复接受', async () => {
  let accepted = false;
  let accepts = 0;
  globalThis.fetch = mock(async (input) => {
    if (String(input).endsWith('/accept')) {
      accepted = true;
      accepts++;
      return Response.json({ id: invitation.id, status: 'accepted', organization_uuid: 'new-org' });
    }
    return Response.json({ data: accepted ? [] : [invitation] });
  }) as typeof fetch;
  const { router, switchOrganization } = mount('/invites');
  switchOrganization.mockResolvedValueOnce(false);
  fireEvent.click(await screen.findByRole('button', { name: '接受', exact: true }));
  await screen.findByText('已加入「受邀组织」，但切换到新组织失败，请重试切换。');
  const retry = await screen.findByRole('button', { name: '重试切换' });
  expect(router.state.location.pathname).toBe('/invites');
  fireEvent.click(retry);
  await screen.findByText('控制台首页');
  expect(accepts).toBe(1);
  expect(switchOrganization).toHaveBeenCalledTimes(2);
  expect(switchOrganization).toHaveBeenLastCalledWith('new-org');
  expect(await screen.findByText('已加入并切换至「受邀组织」')).toBeTruthy();
});

test('拒绝后仍有邀请继续展示，接受后自动切换到新组织并进入首页', async () => {
  let pending = [invitation, { ...invitation, id: 'invite-second', organization_name: '另一组织' }];
  globalThis.fetch = mock(async (input) => {
    const path = String(input);
    if (path.endsWith('/accept') || path.endsWith('/decline')) {
      const id = path.split('/')[3];
      pending = pending.filter((item) => item.id !== id);
      return Response.json({
        id,
        organization_uuid: 'new-org',
        status: path.endsWith('/accept') ? 'accepted' : 'declined',
      });
    }
    return Response.json({ data: pending });
  }) as typeof fetch;
  const { router, switchOrganization, refresh } = mount('/invites');
  await screen.findByText('管理员邀请你加入 另一组织');
  fireEvent.click(screen.getAllByRole('button', { name: '拒绝', exact: true })[1]);
  await waitFor(() => expect(pending.map((item) => item.id)).toEqual(['invite-first']));
  await waitFor(() => expect(Boolean(screen.queryByText('管理员邀请你加入 另一组织'))).toBe(false));
  expect(router.state.location.pathname).toBe('/invites');
  expect(switchOrganization).not.toHaveBeenCalled();
  fireEvent.click(screen.getByRole('button', { name: '接受', exact: true }));
  await screen.findByText('控制台首页');
  expect(switchOrganization).toHaveBeenCalledWith('new-org');
  await waitFor(() => expect(refresh).toHaveBeenCalledTimes(1));
  expect(await screen.findByText('已加入并切换至「受邀组织」')).toBeTruthy();
  expect(screen.queryByRole('button', { name: '进入组织' })).toBeNull();
});

test('拒绝最后邀请直接回原组织首页，不使用外部返回地址', async () => {
  let declined = false;
  globalThis.fetch = mock(async (input) => {
    if (String(input).endsWith('/decline')) {
      declined = true;
      return Response.json({ id: invitation.id });
    }
    return Response.json({ data: declined ? [] : [invitation] });
  }) as typeof fetch;
  const { switchOrganization } = mount('/invites?returnTo=https://evil.example');
  fireEvent.click(await screen.findByRole('button', { name: '拒绝', exact: true }));
  await screen.findByText('控制台首页');
  expect(switchOrganization).not.toHaveBeenCalled();
  expect(invitationReturnTo('/invites?returnTo=/invites')).toBe('/');
});

test('直达邀请页没有邀请时直接回首页', async () => {
  globalThis.fetch = mock(async () => Response.json({ data: [] })) as typeof fetch;
  mount('/invites');
  await screen.findByText('控制台首页');
});

test('接受后即使仍有其他邀请也切换到新组织首页', async () => {
  let pending = [invitation, { ...invitation, id: 'other', organization_name: '其他组织' }];
  globalThis.fetch = mock(async (input) => {
    if (String(input).endsWith('/accept')) {
      pending = pending.filter((item) => item.id !== invitation.id);
      return Response.json({ id: invitation.id, status: 'accepted', organization_uuid: 'new-org' });
    }
    return Response.json({ data: pending });
  }) as typeof fetch;
  const { switchOrganization } = mount('/invites');
  fireEvent.click((await screen.findAllByRole('button', { name: '接受', exact: true }))[0]);
  await screen.findByText('控制台首页');
  expect(pending).toHaveLength(1);
  expect(switchOrganization).toHaveBeenCalledWith('new-org');
});

test('renders invitations, roles and expiration dates in the selected English locale without responding', async () => {
  const fetchMock = mock(async (_input: RequestInfo | URL, _options?: RequestInit) =>
    Response.json({ data: [invitation] }),
  );
  globalThis.fetch = fetchMock as typeof fetch;
  mount('/invites', 'authenticated', 'en');
  expect(await screen.findByRole('heading', { name: 'Accept organization invitations' })).toBeTruthy();
  expect(await screen.findByText('An administrator invited you to join 受邀组织.')).toBeTruthy();
  expect(screen.getByText('User')).toBeTruthy();
  const expiresAt = new Intl.DateTimeFormat('en', { dateStyle: 'medium', timeStyle: 'short' }).format(
    new Date(invitation.expires_at),
  );
  expect(screen.getByText(`Expires ${expiresAt}`)).toBeTruthy();
  expect(screen.getByRole('button', { name: 'Accept', exact: true })).toBeTruthy();
  expect(screen.getByRole('button', { name: 'Decline', exact: true })).toBeTruthy();
  expect(screen.getByRole('button', { name: 'Log out', exact: true })).toBeTruthy();
  expect(screen.queryByText('用户')).toBeNull();
  expect(fetchMock.mock.calls.every(([, options]) => !options?.method)).toBe(true);
});

test('localizes invitation lookup errors without exposing the server message', async () => {
  globalThis.fetch = mock(async () =>
    Response.json({ message: 'private server detail' }, { status: 403 }),
  ) as typeof fetch;
  mount('/invites', 'authenticated', 'en');
  expect(await screen.findByText('You do not have permission to respond to this invitation.')).toBeTruthy();
  expect(screen.getByRole('button', { name: 'Retry', exact: true })).toBeTruthy();
  expect(screen.queryByText('private server detail')).toBeNull();
});

function RealScopeHome() {
  const organizations = useOrganizations();
  const { activeWorkspaceId } = useWorkspace();
  return (
    <div>
      <h1>控制台首页</h1>
      <output data-testid="real-scope">
        {organizations?.orgUuid}:{activeWorkspaceId}
      </output>
    </div>
  );
}

function mountWithRealProviders() {
  resetTestDom('https://oma.duck.ai/invites');
  Object.assign(globalThis, { scrollTo: () => {} });
  window.sessionStorage.setItem('oma.organization.account', 'old-org');
  const root = createRootRoute({ component: InvitationEntryGate });
  const routes = [
    createRoute({ getParentRoute: () => root, path: '/', component: RealScopeHome }),
    createRoute({
      getParentRoute: () => root,
      path: '/invites',
      component: InvitationsPage,
      validateSearch: (search: Record<string, unknown>) => ({
        returnTo: invitationReturnTo(typeof search.returnTo === 'string' ? search.returnTo : undefined),
      }),
    }),
  ];
  const router = createRouter({
    routeTree: root.addChildren(routes),
    history: createMemoryHistory({ initialEntries: ['/invites'] }),
  });
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <I18nProvider initialLocale="zh-CN">
      <ThemeProvider>
        <Toaster portal={false} />
        <QueryClientProvider client={queryClient}>
          <AuthProvider>
            <WorkspaceProvider>
              <RouterProvider router={router} />
            </WorkspaceProvider>
          </AuthProvider>
        </QueryClientProvider>
      </ThemeProvider>
    </I18nProvider>,
  );
  return { router, queryClient };
}

test('旧组织中途失效时，真实 WorkspaceProvider 下接受邀请可自动切入新组织并持久化偏好', async () => {
  let accepted = false;
  let oldOrgRevoked = false;
  const bootstrapHeadersAfterAccept: Array<string | null> = [];
  globalThis.fetch = mock(async (input: RequestInfo | URL, init?: RequestInit) => {
    const path = String(input);
    const headers = new Headers(init?.headers);
    const headerOrg = headers.get('X-Organization-UUID');
    if (path === '/api/bootstrap') {
      if (accepted) bootstrapHeadersAfterAccept.push(headerOrg);
      const memberships = [
        ...(oldOrgRevoked ? [] : [{ organization: { uuid: 'old-org', name: '旧组织' }, role: 'admin' }]),
        ...(accepted ? [{ organization: { uuid: 'new-org', name: '受邀组织' }, role: 'user' }] : []),
      ];
      const account = {
        uuid: 'account',
        email_address: 'test@example.com',
        default_organization_uuid: oldOrgRevoked ? 'new-org' : 'old-org',
        memberships,
      };
      if (headerOrg === 'old-org' && oldOrgRevoked) {
        return Response.json({ account, csrf_token: 'csrf', organization_access: null });
      }
      if (headerOrg === 'new-org' && accepted) {
        return Response.json({
          account,
          csrf_token: 'csrf',
          organization_access: {
            source: 'organization_member',
            organization: { uuid: 'new-org', name: '受邀组织' },
            organization_role: 'user',
            workspace_role: 'workspace_user',
          },
        });
      }
      return Response.json({
        account,
        csrf_token: 'csrf',
        organization_access:
          headerOrg === 'old-org'
            ? {
                source: 'organization_member',
                organization: { uuid: 'old-org', name: '旧组织' },
                organization_role: 'admin',
                workspace_role: 'workspace_admin',
              }
            : null,
      });
    }
    if (path === '/api/console/organizations/old-org/workspaces') {
      return Response.json([
        { id: 'ws-old', name: 'Default', type: 'workspace', is_default: true, effective_role: 'workspace_admin' },
      ]);
    }
    if (path === '/api/console/organizations/new-org/workspaces') {
      return Response.json([
        { id: 'ws-new', name: 'Default', type: 'workspace', is_default: true, effective_role: 'workspace_user' },
      ]);
    }
    if (path === '/api/invitations/invite-first/accept') {
      accepted = true;
      return Response.json({ id: invitation.id, status: 'accepted', organization_uuid: 'new-org' });
    }
    if (path === '/api/invitations') {
      return Response.json({ data: accepted ? [] : [invitation] });
    }
    return Response.json({});
  }) as typeof fetch;

  mountWithRealProviders();
  await screen.findByText('管理员邀请你加入 受邀组织');
  await waitFor(() => expect(getConsoleRequestContext().organizationUuid).toBe('old-org'));
  oldOrgRevoked = true;
  fireEvent.click(screen.getByRole('button', { name: '接受', exact: true }));
  await screen.findByText('控制台首页');
  expect(screen.getByTestId('real-scope').textContent).toBe('new-org:ws-new');
  expect(window.sessionStorage.getItem('oma.organization.account')).toBe('new-org');
  expect(window.localStorage.getItem('oma.organization.account')).toBe('new-org');
  expect(window.localStorage.getItem('oma.workspace.account.new-org')).toBe('ws-new');
  expect(bootstrapHeadersAfterAccept).toEqual([null, 'new-org']);
  expect(await screen.findByText('已加入并切换至「受邀组织」')).toBeTruthy();
});

test('目标组织未出现在最新 memberships 时不误报切换成功，停留在邀请页可重试切换', async () => {
  let accepted = false;
  let accepts = 0;
  let includeNewOrg = false;
  globalThis.fetch = mock(async (input: RequestInfo | URL, init?: RequestInit) => {
    const path = String(input);
    const headers = new Headers(init?.headers);
    const headerOrg = headers.get('X-Organization-UUID');
    if (path === '/api/bootstrap') {
      const memberships = [
        { organization: { uuid: 'old-org', name: '旧组织' }, role: 'admin' },
        ...(includeNewOrg ? [{ organization: { uuid: 'new-org', name: '受邀组织' }, role: 'user' }] : []),
      ];
      const account = {
        uuid: 'account',
        email_address: 'test@example.com',
        default_organization_uuid: 'old-org',
        memberships,
      };
      return Response.json({
        account,
        csrf_token: 'csrf',
        organization_access: headerOrg
          ? {
              source: 'organization_member',
              organization: { uuid: headerOrg, name: headerOrg === 'new-org' ? '受邀组织' : '旧组织' },
              organization_role: headerOrg === 'new-org' ? 'user' : 'admin',
              workspace_role: headerOrg === 'new-org' ? 'workspace_user' : 'workspace_admin',
            }
          : null,
      });
    }
    if (path === '/api/console/organizations/old-org/workspaces') {
      return Response.json([
        { id: 'ws-old', name: 'Default', type: 'workspace', is_default: true, effective_role: 'workspace_admin' },
      ]);
    }
    if (path === '/api/console/organizations/new-org/workspaces') {
      return Response.json([
        { id: 'ws-new', name: 'Default', type: 'workspace', is_default: true, effective_role: 'workspace_user' },
      ]);
    }
    if (path === '/api/invitations/invite-first/accept') {
      accepted = true;
      accepts++;
      return Response.json({ id: invitation.id, status: 'accepted', organization_uuid: 'new-org' });
    }
    if (path === '/api/invitations') {
      return Response.json({ data: accepted ? [] : [invitation] });
    }
    return Response.json({});
  }) as typeof fetch;

  const { router } = mountWithRealProviders();
  await screen.findByText('管理员邀请你加入 受邀组织');
  await waitFor(() => expect(getConsoleRequestContext().organizationUuid).toBe('old-org'));
  fireEvent.click(screen.getByRole('button', { name: '接受', exact: true }));
  await screen.findByText('已加入「受邀组织」，但切换到新组织失败，请重试切换。');
  expect(router.state.location.pathname).toBe('/invites');
  expect(screen.queryByText('已加入并切换至「受邀组织」')).toBeNull();
  includeNewOrg = true;
  fireEvent.click(screen.getByRole('button', { name: '重试切换' }));
  await screen.findByText('控制台首页');
  expect(accepts).toBe(1);
  expect(screen.getByTestId('real-scope').textContent).toBe('new-org:ws-new');
  expect(await screen.findByText('已加入并切换至「受邀组织」')).toBeTruthy();
});
