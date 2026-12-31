import { afterEach, expect, mock, test } from 'bun:test';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { resetTestDom } from '../../test/setup';
import { AuthContext, useAuth } from '../../shared/auth/context';
import type { AuthAccount } from '../../shared/auth/api';
import { getConsoleRequestContext, setConsoleRequestContext } from '../../shared/api/client';
import { I18nProvider } from '../../shared/i18n';
import { SidebarProvider } from '../../shared/ui/sidebar';
import { WorkspaceProvider } from '../../shared/workspaces/WorkspaceProvider';
import { useWorkspace } from '../../shared/workspaces/context';
import { workspaceSwitchPath } from '../../shared/workspaces/presentation';
import { AccountMenu } from './ConsoleLayout';

const { cleanup, fireEvent, render, screen, waitFor } = await import('@testing-library/react');
const originalFetch = globalThis.fetch;
const account: AuthAccount = {
  uuid: 'account',
  email_address: 'guanpeixian@example.com',
  display_name: 'guanpeixian',
  default_organization_uuid: 'a',
  memberships: [
    { organization: { uuid: 'a', name: '组织 A' }, role: 'admin' },
    { organization: { uuid: 'b', name: '组织 B' }, role: 'user' },
  ],
};
afterEach(() => {
  cleanup();
  globalThis.fetch = originalFetch;
  setConsoleRequestContext({});
  window.localStorage.clear();
  window.sessionStorage.clear();
});
function ScopedMenu({ collapsed }: { collapsed?: boolean }) {
  const auth = useAuth();
  const workspace = useWorkspace();
  return (
    <>
      <output data-testid="scope">{workspace.activeWorkspaceId}</output>
      <SidebarProvider>
        <AccountMenu account={auth.account} collapsed={collapsed} onLogout={() => {}} />
      </SidebarProvider>
    </>
  );
}
function mount(initialAccount = account, collapsed = false, navigateScope?: (workspaceId: string) => Promise<void>) {
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <I18nProvider initialLocale="zh-CN">
      <QueryClientProvider client={queryClient}>
        <AuthContext.Provider
          value={{
            account: initialAccount,
            status: 'authenticated',
            platformAccess: { role: 'super_admin', permissions: ['platform:access'] },
            logout: async () => {},
            refresh: async () => ({ account: initialAccount }),
          }}
        >
          <WorkspaceProvider navigateScope={navigateScope}>
            <ScopedMenu collapsed={collapsed} />
          </WorkspaceProvider>
        </AuthContext.Provider>
      </QueryClientProvider>
    </I18nProvider>,
  );
}
test('切换组织和刷新恢复后保留用户名，组织副标题与组织菜单保持一致', async () => {
  resetTestDom('https://oma.duck.ai/dashboard');
  globalThis.fetch = mock(async (input) => {
    const url = String(input);
    if (!url.endsWith('/workspaces')) return Response.json({ data: [] });
    const org = url.split('/').at(-2);
    return Response.json([
      {
        id: `ws-${org}`,
        name: 'Default',
        type: 'workspace',
        is_default: true,
        effective_role: org === 'a' ? 'workspace_admin' : 'workspace_user',
      },
    ]);
  }) as typeof fetch;
  const view = mount();
  await waitFor(() => expect(screen.getByTestId('scope').textContent).toBe('ws-a'));
  fireEvent.click(screen.getByRole('button', { name: 'guanpeixian 组织：组织 A' }));
  expect(screen.getByText(account.email_address)).toBeTruthy();
  const trigger = screen.getByRole('button', { name: 'guanpeixian 组织：组织 A' });
  const title = trigger.querySelector('.text-sm');
  expect(title?.textContent).toBe('guanpeixian');
  expect(title?.nextElementSibling?.textContent).toBe('组织：组织 A');
  fireEvent.click(await screen.findByRole('menuitemradio', { name: '组织 B 用户' }));
  await waitFor(() => expect(screen.getByTestId('scope').textContent).toBe('ws-b'));
  expect(trigger.querySelector('.text-sm')?.textContent).toBe('guanpeixian');
  expect(trigger.querySelector('.text-xs')?.textContent).toBe('组织：组织 B');
  expect(screen.getByRole('menuitemradio', { name: '组织 B 用户' }).getAttribute('aria-checked')).toBe('true');
  view.unmount();
  mount();
  await waitFor(() => expect(screen.getByTestId('scope').textContent).toBe('ws-b'));
  expect(screen.getByRole('button', { name: 'guanpeixian 组织：组织 B' })).toBeTruthy();
});
test('折叠菜单保持账号名称，不依赖当前组织是否命名或存在', async () => {
  resetTestDom('https://oma.duck.ai/dashboard');
  globalThis.fetch = mock(async () =>
    Response.json([{ id: 'ws-a', name: 'Default', is_default: true }]),
  ) as typeof fetch;
  const view = mount({ ...account, memberships: [{ organization: { uuid: 'a' }, role: 'admin' }] }, true);
  expect(await screen.findByRole('button', { name: 'guanpeixian', exact: true })).toBeTruthy();
  view.unmount();
  mount({ ...account, memberships: [] }, true);
  expect(await screen.findByRole('button', { name: 'guanpeixian', exact: true })).toBeTruthy();
});

test('平台管理保持独立，完整设置不出现在账号菜单', async () => {
  resetTestDom('https://oma.duck.ai/');
  globalThis.fetch = mock(async () => Response.json([])) as typeof fetch;
  mount(account, true);
  fireEvent.click(await screen.findByRole('button', { name: 'guanpeixian', exact: true }));
  const platform = screen.getByRole('menuitem', { name: '超管后台' });
  expect(screen.queryByRole('menuitem', { name: '组织设置' })).toBeNull();
  expect(screen.queryByRole('menuitem', { name: /组织邀请/ })).toBeNull();
  expect(platform).toBeTruthy();
});

test('超管停留在非成员组织时菜单首位显示平台访问且勾选，可切回自有组织并从详情路径正确导航', async () => {
  let currentPath = '/workspaces/ws-a/sessions/sesn_123';
  const navigatedPaths: string[] = [];
  resetTestDom(`https://oma.duck.ai${currentPath}`);
  globalThis.fetch = mock(async (input, init) => {
    const url = String(input);
    const orgHeader = new Headers(init?.headers).get('X-Organization-UUID');
    if (url.startsWith('/api/platform-admin/organizations')) {
      return Response.json({
        data: [
          { uuid: 'a', name: '组织 A' },
          { uuid: 'ext', name: '外部客户组织' },
        ],
        next_cursor: '',
      });
    }
    if (url === '/api/bootstrap') {
      const orgUuid = orgHeader ?? 'a';
      const external = orgUuid === 'ext';
      return Response.json({
        account: {
          ...account,
          permissions: external ? ['organization:manage', 'members:manage'] : undefined,
        },
        csrf_token: 'csrf',
        organization_access: {
          source: external ? 'platform_admin' : 'organization_member',
          organization: { uuid: orgUuid, name: external ? '外部客户组织' : orgUuid === 'b' ? '组织 B' : '组织 A' },
          organization_role: orgUuid === 'b' ? 'user' : 'admin',
          workspace_role: orgUuid === 'b' ? 'workspace_user' : 'workspace_admin',
        },
      });
    }
    if (url.endsWith('/workspaces')) {
      const org = url.split('/').at(-2);
      return Response.json([
        {
          id: `ws-${org}`,
          name: 'Default',
          type: 'workspace',
          is_default: true,
          effective_role: org === 'b' ? 'workspace_user' : 'workspace_admin',
        },
      ]);
    }
    return Response.json({ data: [] });
  }) as typeof fetch;

  const navigateScope = mock(async (workspaceId: string) => {
    const nextPath = workspaceSwitchPath(currentPath, workspaceId);
    if (nextPath !== currentPath) {
      currentPath = nextPath;
      navigatedPaths.push(nextPath);
    }
  });

  mount(account, false, navigateScope);
  await waitFor(() => expect(screen.getByTestId('scope').textContent).toBe('ws-a'));

  fireEvent.click(screen.getByRole('button', { name: 'guanpeixian 组织：组织 A' }));
  fireEvent.click(await screen.findByRole('menuitem', { name: '切换组织' }));
  fireEvent.click(await screen.findByRole('option', { name: /外部客户组织/ }));

  await waitFor(() => expect(screen.getByTestId('scope').textContent).toBe('ws-ext'));
  expect(navigatedPaths).toEqual(['/workspaces/ws-ext/sessions']);
  expect(getConsoleRequestContext().organizationUuid).toBe('ext');
  expect(getConsoleRequestContext().workspaceId).toBe('ws-ext');
  expect(screen.getByRole('button', { name: 'guanpeixian 组织：外部客户组织' })).toBeTruthy();

  const orgRadios = screen
    .getAllByRole('menuitemradio')
    .filter((radio) => /外部客户组织|组织 A|组织 B/.test(radio.textContent ?? ''));
  expect(orgRadios).toHaveLength(3);
  expect(orgRadios[0]?.textContent).toContain('外部客户组织');
  expect(orgRadios[0]?.textContent).toContain('平台访问');
  expect(orgRadios[0]?.getAttribute('aria-checked')).toBe('true');
  expect(orgRadios[1]?.textContent).toContain('组织 A');
  expect(orgRadios[2]?.textContent).toContain('组织 B');

  fireEvent.click(orgRadios[1]);
  await waitFor(() => expect(screen.getByTestId('scope').textContent).toBe('ws-a'));
  expect(getConsoleRequestContext().organizationUuid).toBe('a');
  expect(screen.getByRole('button', { name: 'guanpeixian 组织：组织 A' })).toBeTruthy();
  expect(screen.queryByRole('menuitemradio', { name: /外部客户组织/ })).toBeNull();
});
