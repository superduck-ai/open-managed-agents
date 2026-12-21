import { I18nProvider, type Locale } from '../../shared/i18n';
import { afterEach, expect, mock, test } from 'bun:test';
import { resetTestDom } from '../../test/setup';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { AuthContext } from '../../shared/auth/context';
import type { AuthMembership, OrganizationAccess, PlatformAccess } from '../../shared/auth/api';
import { OrganizationContext } from '../../shared/organizations/context';
import { useScopeUnsavedChanges } from '../../shared/organizations/unsaved';
import { DropdownMenu, DropdownMenuContent, DropdownMenuTrigger } from '../../shared/ui/dropdown-menu';
import { Button } from '../../shared/ui/button';
import { ThemeProvider } from '../../shared/theme/ThemeProvider';
import { Toaster, toast } from '../../shared/ui/sonner';
import { OrganizationMenu } from './OrganizationMenu';
import { setConsoleRequestContext } from '../../shared/api/client';

const { cleanup, fireEvent, render, screen, waitFor } = await import('@testing-library/react');
const originalFetch = globalThis.fetch;
const invitation = {
  id: 'invite',
  organization_uuid: 'new-org',
  organization_name: '受邀组织',
  role: 'user',
  invited_at: '2026-01-01',
  expires_at: '2027-01-01',
};
afterEach(() => {
  toast.dismiss();
  cleanup();
  globalThis.fetch = originalFetch;
  setConsoleRequestContext({});
});

type MountOptions = {
  locale?: Locale;
  orgUuid?: string;
  platformAccess?: PlatformAccess;
  organizationAccess?: OrganizationAccess | null;
  enterOrganization?: (orgUuid: string) => Promise<boolean>;
  dirty?: boolean;
};

function DirtyScope({ dirty }: { dirty: boolean }) {
  useScopeUnsavedChanges(dirty);
  return null;
}

function mount(
  memberships: AuthMembership[] = [{ organization: { uuid: 'current', name: '当前组织' }, role: 'admin' }],
  localeOrOptions: Locale | MountOptions = 'zh-CN',
) {
  const options: MountOptions = typeof localeOrOptions === 'string' ? { locale: localeOrOptions } : localeOrOptions;
  const locale = options.locale ?? 'zh-CN';
  resetTestDom('https://oma.duck.ai/dashboard');
  const switchOrganization = mock(async () => true);
  const enterOrganization = options.enterOrganization ?? mock(async () => true);
  const refresh = mock(async () => ({ account: null }));
  const account = {
    uuid: 'account',
    email_address: 'a@example.com',
    memberships,
  };
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: 1 } } });
  render(
    <I18nProvider initialLocale={locale}>
      <ThemeProvider>
        <Toaster />
        {options.dirty ? <DirtyScope dirty /> : null}
        <QueryClientProvider client={queryClient}>
          <AuthContext.Provider
            value={{
              account,
              status: 'authenticated',
              platformAccess: options.platformAccess,
              organizationAccess: options.organizationAccess,
              refresh,
              logout: async () => {},
            }}
          >
            <OrganizationContext.Provider
              value={{
                memberships: account.memberships,
                orgUuid: options.orgUuid ?? 'current',
                switching: false,
                error: null,
                switchOrganization,
                enterOrganization,
                retry: async () => true,
              }}
            >
              <DropdownMenu defaultOpen>
                <DropdownMenuTrigger render={<Button />}>账号</DropdownMenuTrigger>
                <DropdownMenuContent>
                  <OrganizationMenu />
                </DropdownMenuContent>
              </DropdownMenu>
            </OrganizationContext.Provider>
          </AuthContext.Provider>
        </QueryClientProvider>
      </ThemeProvider>
    </I18nProvider>,
  );
  return { switchOrganization, enterOrganization, refresh, queryClient };
}

test('组织菜单显示当前 membership 的角色，邀请入口由顶部通知提供', async () => {
  globalThis.fetch = mock(async () => Response.json({ data: [invitation] })) as typeof fetch;
  mount();
  expect(await screen.findByRole('menuitemradio', { name: /当前组织/ })).toBeTruthy();
  expect(screen.getByText('管理员')).toBeTruthy();
  expect(screen.queryByRole('menuitem', { name: '切换组织' })).toBeNull();
  expect(screen.queryByRole('menuitem', { name: /组织邀请/ })).toBeNull();
  expect(globalThis.fetch).not.toHaveBeenCalled();
});

test('组织很多时菜单只保留当前组织，搜索后再切换，普通用户绝不请求平台目录', async () => {
  globalThis.fetch = mock(async () => Response.json({ data: [] })) as typeof fetch;
  const memberships = [
    { organization: { uuid: 'current', name: '集团-总部-财务中心-财务部' }, role: 'admin' },
    { organization: { uuid: 'other', name: '伙伴公司-星河-财务部' }, role: 'user' },
    ...Array.from({ length: 8 }, (_, index) => ({
      organization: { uuid: `org-${index}`, name: `集团-分部${index}` },
      role: 'admin',
    })),
  ];
  const { switchOrganization } = mount(memberships);
  expect(screen.queryByText('分部7')).toBeNull();
  expect(screen.getAllByRole('menuitemradio')).toHaveLength(3);
  expect(screen.getByText('财务中心 / 总部 / 集团')).toBeTruthy();
  fireEvent.click(screen.getByRole('menuitem', { name: '切换组织' }));
  expect(await screen.findByRole('option', { name: /星河/ })).toBeTruthy();
  expect(screen.queryByText(/还有 \d+ 个组织/)).toBeNull();
  fireEvent.change(screen.getByRole('combobox', { name: '搜索组织' }), { target: { value: '星河' } });
  fireEvent.click(await screen.findByRole('option', { name: /星河/ }));
  expect(switchOrganization).toHaveBeenCalledWith('other');
  fireEvent.click(screen.getByRole('menuitem', { name: '切换组织' }));
  expect(screen.getByRole('combobox', { name: '搜索组织' })).toHaveProperty('value', '');
  expect(await screen.findByRole('option', { name: /星河/ })).toBeTruthy();
  fireEvent.change(screen.getByRole('combobox', { name: '搜索组织' }), { target: { value: '不存在' } });
  expect(screen.queryByRole('option', { name: /星河/ })).toBeNull();
  expect(globalThis.fetch).not.toHaveBeenCalled();
});

test('uses English organization search, counts and roles while preserving the selected identity', async () => {
  globalThis.fetch = mock(async () => Response.json({ data: [invitation] })) as typeof fetch;
  const memberships = [
    { organization: { uuid: 'current', name: 'Current organization' }, role: 'admin' },
    ...Array.from({ length: 45 }, (_, index) => ({
      organization: { uuid: `org-${index}`, name: `Research Department ${index}` },
      role: 'user',
    })),
  ];
  const { switchOrganization } = mount(memberships, 'en');
  expect(screen.queryByRole('menuitem', { name: /Organization invitations/ })).toBeNull();
  expect(screen.getByText('Admin')).toBeTruthy();
  fireEvent.click(screen.getByRole('menuitem', { name: 'Switch organization' }));
  const search = await screen.findByRole('combobox', { name: 'Search organizations' });
  expect(screen.getAllByRole('option')).toHaveLength(40);
  expect(screen.getByText(/6 more organizations/)).toBeTruthy();
  fireEvent.change(search, { target: { value: 'Research' } });
  expect(await screen.findByText(/5 more matches/)).toBeTruthy();
  expect(screen.getAllByRole('option')).toHaveLength(40);
  expect(screen.getAllByText('User').length).toBeGreaterThan(0);
  fireEvent.change(search, { target: { value: 'no matching organization' } });
  expect(await screen.findByText('No matching organizations.')).toBeTruthy();
  expect(switchOrganization).not.toHaveBeenCalled();
});

test('returns focus to the organization menu after dismissing search and clears the next search', async () => {
  globalThis.fetch = mock(async () => Response.json({ data: [invitation] })) as typeof fetch;
  const memberships = [
    { organization: { uuid: 'current', name: 'Current organization' }, role: 'admin' },
    ...Array.from({ length: 4 }, (_, index) => ({
      organization: { uuid: `org-${index}`, name: `Research Department ${index}` },
      role: 'user',
    })),
  ];
  const { switchOrganization } = mount(memberships, 'en');
  const trigger = await screen.findByRole('menuitem', { name: 'Switch organization' });
  trigger.focus();
  fireEvent.click(trigger);
  const search = await screen.findByRole('combobox', { name: 'Search organizations' });
  await waitFor(() => expect(document.activeElement).toBe(search));
  fireEvent.change(search, { target: { value: 'Research' } });
  fireEvent.keyDown(search, { key: 'Escape', code: 'Escape' });
  await waitFor(() => expect(screen.queryByRole('dialog', { name: 'Switch organization' })).toBeNull());
  await waitFor(() => expect(document.activeElement).toBe(trigger));
  fireEvent.click(trigger);
  expect((await screen.findByRole('combobox', { name: 'Search organizations' })).getAttribute('value')).toBe('');
  expect(switchOrganization).not.toHaveBeenCalled();
});

test('超管仅 1 个组织也展示切换入口，按名称与大写 UUID 搜索且不携带租户请求头', async () => {
  const requests: Array<{ url: string; orgHeader: string | null; workspaceHeader: string | null }> = [];
  const targetUuid = '550e8400-e29b-41d4-a716-446655440000';
  globalThis.fetch = mock(async (input, init) => {
    const url = String(input);
    const headers = new Headers(init?.headers);
    requests.push({
      url,
      orgHeader: headers.get('X-Organization-UUID'),
      workspaceHeader: headers.get('X-Workspace-ID'),
    });
    const parsed = new URL(url, 'https://oma.duck.ai');
    const query = parsed.searchParams.get('query') ?? '';
    if (query === targetUuid) {
      return Response.json({ data: [{ uuid: targetUuid, name: '定向目标组织' }], next_cursor: '' });
    }
    if (query === '外部') {
      return Response.json({ data: [{ uuid: 'ext-1', name: '外部合作组织' }], next_cursor: '' });
    }
    return Response.json({
      data: [
        { uuid: 'current', name: '当前组织' },
        { uuid: 'ext-first', name: '首屏外部组织' },
      ],
      next_cursor: '',
    });
  }) as typeof fetch;

  const { enterOrganization } = mount([{ organization: { uuid: 'current', name: '当前组织' }, role: 'admin' }], {
    platformAccess: { role: 'super_admin', permissions: ['platform:access'] },
  });

  const trigger = await screen.findByRole('menuitem', { name: '切换组织' });
  expect(requests).toHaveLength(0);

  fireEvent.click(trigger);
  expect(await screen.findByRole('option', { name: /首屏外部组织/ })).toBeTruthy();
  expect(requests).toHaveLength(1);
  expect(requests[0]).toEqual({
    url: '/api/platform-admin/organizations?query=&cursor=&limit=40',
    orgHeader: null,
    workspaceHeader: null,
  });

  const search = screen.getByRole('combobox', { name: '搜索组织' });
  fireEvent.change(search, { target: { value: '外部' } });
  expect(await screen.findByRole('option', { name: /外部合作组织/ }, { timeout: 1500 })).toBeTruthy();

  fireEvent.change(search, { target: { value: `  ${targetUuid.toUpperCase()}  ` } });
  const targetOption = await screen.findByRole('option', { name: /定向目标组织/ }, { timeout: 1500 });
  expect(requests.at(-1)?.url).toBe(`/api/platform-admin/organizations?query=${targetUuid}&cursor=&limit=40`);

  fireEvent.click(targetOption);
  await waitFor(() => expect(enterOrganization).toHaveBeenCalledWith(targetUuid));
});

test('超管非空搜索超过 40 条时保留匹配本地成员，真实成员走常规切换，非成员走平台进入', async () => {
  const remoteForty = Array.from({ length: 40 }, (_, index) => ({
    uuid: `remote-${index}`,
    name: `外部-财务部${index}`,
  }));
  globalThis.fetch = mock(async (input) => {
    const parsed = new URL(String(input), 'https://oma.duck.ai');
    const query = parsed.searchParams.get('query') ?? '';
    return Response.json({
      data: query === '财务' ? remoteForty : [{ uuid: 'remote-0', name: '外部-财务部0' }],
      next_cursor: '',
    });
  }) as typeof fetch;

  const { switchOrganization, enterOrganization } = mount(
    [
      { organization: { uuid: 'current', name: '总部-研发部' }, role: 'admin' },
      { organization: { uuid: 'member-fin', name: '自有-财务部' }, role: 'user' },
    ],
    {
      platformAccess: { role: 'super_admin', permissions: ['platform:access'] },
    },
  );

  fireEvent.click(await screen.findByRole('menuitem', { name: '切换组织' }));
  await screen.findByRole('option', { name: /财务部0/ });

  const search = screen.getByRole('combobox', { name: '搜索组织' });
  fireEvent.change(search, { target: { value: '财务' } });

  await waitFor(() => expect(screen.getAllByRole('option')).toHaveLength(41), { timeout: 1500 });
  const options = screen.getAllByRole('option');
  expect(options[0]?.textContent).toContain('财务部');
  expect(options[0]?.textContent).toContain('用户');
  expect(options[1]?.textContent).toContain('平台访问');

  fireEvent.click(options[0]);
  await waitFor(() => expect(switchOrganization).toHaveBeenCalledWith('member-fin'));
  expect(enterOrganization).not.toHaveBeenCalled();

  fireEvent.click(screen.getByRole('menuitem', { name: '切换组织' }));
  const remoteOption = await screen.findByRole('option', { name: /财务部0/ });
  fireEvent.click(remoteOption);
  await waitFor(() => expect(enterOrganization).toHaveBeenCalledWith('remote-0'));
});

test('重名组织展示 UUID 区分并支持游标加载更多', async () => {
  const cursors: string[] = [];
  globalThis.fetch = mock(async (input) => {
    const parsed = new URL(String(input), 'https://oma.duck.ai');
    const cursor = parsed.searchParams.get('cursor') ?? '';
    cursors.push(cursor);
    if (cursor === 'cursor-1') {
      return Response.json({
        data: [{ uuid: 'org-page-2', name: '第二页组织' }],
        next_cursor: '',
      });
    }
    return Response.json({
      data: [
        { uuid: 'org-dup-1', name: '同名字组织' },
        { uuid: 'org-dup-2', name: '同名字组织' },
      ],
      next_cursor: 'cursor-1',
    });
  }) as typeof fetch;

  mount([{ organization: { uuid: 'current', name: '同名字组织' }, role: 'admin' }], {
    platformAccess: { role: 'super_admin', permissions: ['platform:access'] },
  });

  fireEvent.click(await screen.findByRole('menuitem', { name: '切换组织' }));
  await screen.findByText('org-dup-1');
  expect(screen.getByText('current')).toBeTruthy();
  expect(screen.getByText('org-dup-2')).toBeTruthy();

  const loadMore = screen.getByRole('button', { name: '加载更多' });
  fireEvent.click(loadMore);
  expect(await screen.findByRole('option', { name: /第二页组织/ })).toBeTruthy();
  expect(cursors).toEqual(['', 'cursor-1']);
  expect(screen.queryByRole('button', { name: '加载更多' })).toBeNull();
});

test('防抖窗口内立即清除旧远端行，防止输入新词后按回车误选旧组织', async () => {
  globalThis.fetch = mock(async (input) => {
    const parsed = new URL(String(input), 'https://oma.duck.ai');
    const query = parsed.searchParams.get('query') ?? '';
    if (query === '') {
      return Response.json({ data: [{ uuid: 'old-remote', name: '旧首屏组织' }], next_cursor: '' });
    }
    return Response.json({ data: [{ uuid: 'new-remote', name: '新匹配组织' }], next_cursor: '' });
  }) as typeof fetch;

  const { enterOrganization } = mount([{ organization: { uuid: 'current', name: '当前组织' }, role: 'admin' }], {
    platformAccess: { role: 'super_admin', permissions: ['platform:access'] },
  });

  fireEvent.click(await screen.findByRole('menuitem', { name: '切换组织' }));
  expect(await screen.findByRole('option', { name: /旧首屏组织/ })).toBeTruthy();

  const search = screen.getByRole('combobox', { name: '搜索组织' });
  fireEvent.change(search, { target: { value: '新匹配' } });

  expect(screen.queryByRole('option', { name: /旧首屏组织/ })).toBeNull();
  expect(screen.getByRole('status').textContent).toContain('正在搜索组织');
  fireEvent.keyDown(search, { key: 'Enter', code: 'Enter' });
  expect(enterOrganization).not.toHaveBeenCalled();

  expect(await screen.findByRole('option', { name: /新匹配组织/ }, { timeout: 1500 })).toBeTruthy();
});

test('403 verified_login_required 与 platform_access_denied 清除远端目录、保留本地切换，重开弹窗允许重新探测', async () => {
  for (const code of ['verified_login_required', 'platform_access_denied'] as const) {
    let calls = 0;
    let shouldDeny = false;
    globalThis.fetch = mock(async () => {
      calls += 1;
      if (shouldDeny) {
        return Response.json({ error: { code, message: 'denied' } }, { status: 403 });
      }
      return Response.json({ data: [{ uuid: 'remote-org', name: '远端组织' }], next_cursor: '' });
    }) as typeof fetch;

    const { switchOrganization } = mount(
      [
        { organization: { uuid: 'current', name: '当前组织' }, role: 'admin' },
        { organization: { uuid: 'local-other', name: '本地自有组织' }, role: 'user' },
      ],
      {
        platformAccess: { role: 'super_admin', permissions: ['platform:access'] },
      },
    );

    const trigger = await screen.findByRole('menuitem', { name: '切换组织' });
    fireEvent.click(trigger);
    expect(await screen.findByRole('option', { name: /远端组织/ })).toBeTruthy();

    shouldDeny = true;
    const search = screen.getByRole('combobox', { name: '搜索组织' });
    fireEvent.change(search, { target: { value: '本地' } });

    const alert = await screen.findByRole('alert', {}, { timeout: 1500 });
    expect(alert.textContent).toContain(code === 'verified_login_required' ? '邮箱验证码' : '超级管理员');
    expect(screen.queryByRole('button', { name: '重试' })).toBeNull();
    expect(screen.queryByRole('option', { name: /远端组织/ })).toBeNull();
    expect(screen.getByRole('option', { name: /本地自有组织/ })).toBeTruthy();

    const callsAfterDeny = calls;
    fireEvent.change(search, { target: { value: '本地自有' } });
    await new Promise((resolve) => setTimeout(resolve, 300));
    expect(calls).toBe(callsAfterDeny);

    fireEvent.click(screen.getByRole('option', { name: /本地自有组织/ }));
    await waitFor(() => expect(switchOrganization).toHaveBeenCalledWith('local-other'));

    shouldDeny = false;
    fireEvent.click(trigger);
    expect(await screen.findByRole('option', { name: /远端组织/ })).toBeTruthy();
    expect(calls).toBeGreaterThan(callsAfterDeny);

    cleanup();
  }
});

test('503 故障展示重试按钮且点击重试可恢复，失败时仍可切换本地成员组织', async () => {
  let fail = true;
  let calls = 0;
  globalThis.fetch = mock(async () => {
    calls += 1;
    if (fail) return Response.json({ error: { code: 'unavailable', message: 'down' } }, { status: 503 });
    return Response.json({ data: [{ uuid: 'remote-ok', name: '恢复后的远端组织' }], next_cursor: '' });
  }) as typeof fetch;

  mount([{ organization: { uuid: 'current', name: '当前组织' }, role: 'admin' }], {
    platformAccess: { role: 'super_admin', permissions: ['platform:access'] },
  });

  fireEvent.click(await screen.findByRole('menuitem', { name: '切换组织' }));
  const alert = await screen.findByRole('alert');
  expect(alert.textContent).toContain('加载全部组织失败');
  expect(calls).toBe(1);

  fail = false;
  fireEvent.click(screen.getByRole('button', { name: '重试' }));
  expect(await screen.findByRole('option', { name: /恢复后的远端组织/ })).toBeTruthy();
  expect(calls).toBe(2);
});

test('enterOrganization 返回 false 或抛错时弹出错误提示', async () => {
  globalThis.fetch = mock(async () =>
    Response.json({ data: [{ uuid: 'remote-fail', name: '不可用组织' }], next_cursor: '' }),
  ) as typeof fetch;

  const enterReturnsFalse = mock(async () => false);
  mount([{ organization: { uuid: 'current', name: '当前组织' }, role: 'admin' }], {
    platformAccess: { role: 'super_admin', permissions: ['platform:access'] },
    enterOrganization: enterReturnsFalse,
  });

  fireEvent.click(await screen.findByRole('menuitem', { name: '切换组织' }));
  fireEvent.click(await screen.findByRole('option', { name: /不可用组织/ }));
  expect(await screen.findByText('切换组织失败，请重试。')).toBeTruthy();

  cleanup();
  toast.dismiss();

  const enterThrowsForbidden = mock(async () => {
    throw { status: 403, code: 'platform_access_denied', message: 'denied' };
  });
  mount([{ organization: { uuid: 'current', name: '当前组织' }, role: 'admin' }], {
    platformAccess: { role: 'super_admin', permissions: ['platform:access'] },
    enterOrganization: enterThrowsForbidden,
  });

  fireEvent.click(await screen.findByRole('menuitem', { name: '切换组织' }));
  fireEvent.click(await screen.findByRole('option', { name: /不可用组织/ }));
  expect(await screen.findByText('你无权进入此组织，或超级管理员权限已变更。')).toBeTruthy();
});

test('503 后聚焦重试按钮按 Enter 不误切高亮组织，点击重试后正常恢复', async () => {
  let fail = true;
  let calls = 0;
  globalThis.fetch = mock(async () => {
    calls += 1;
    if (fail) return Response.json({ error: { code: 'unavailable', message: 'down' } }, { status: 503 });
    return Response.json({ data: [{ uuid: 'remote-ok', name: '恢复后的远端组织' }], next_cursor: '' });
  }) as typeof fetch;

  const { switchOrganization, enterOrganization } = mount(
    [
      { organization: { uuid: 'current', name: '当前组织' }, role: 'admin' },
      { organization: { uuid: 'local-other', name: '本地备用组织' }, role: 'user' },
    ],
    {
      platformAccess: { role: 'super_admin', permissions: ['platform:access'] },
    },
  );

  fireEvent.click(await screen.findByRole('menuitem', { name: '切换组织' }));
  const retryButton = await screen.findByRole('button', { name: '重试' });
  const search = screen.getByRole('combobox', { name: '搜索组织' });
  fireEvent.keyDown(search, { key: 'ArrowDown', code: 'ArrowDown' });

  retryButton.focus();
  fireEvent.keyDown(retryButton, { key: 'Enter', code: 'Enter' });

  expect(switchOrganization).not.toHaveBeenCalled();
  expect(enterOrganization).not.toHaveBeenCalled();
  expect(screen.getByRole('dialog', { name: '切换组织' })).toBeTruthy();
  expect(calls).toBe(1);

  fail = false;
  fireEvent.click(retryButton);
  expect(await screen.findByRole('option', { name: /恢复后的远端组织/ })).toBeTruthy();
  expect(calls).toBe(2);
  expect(switchOrganization).not.toHaveBeenCalled();
});

test('通配符或远端改名命中已有成员 UUID 时走常规切换并保留成员角色', async () => {
  globalThis.fetch = mock(async (input) => {
    const parsed = new URL(String(input), 'https://oma.duck.ai');
    const query = parsed.searchParams.get('query') ?? '';
    if (query === '%') {
      return Response.json({
        data: [
          { uuid: 'ext-org', name: '外部平台组织' },
          { uuid: 'member-renamed', name: '已改名的成员组织' },
        ],
        next_cursor: '',
      });
    }
    return Response.json({ data: [], next_cursor: '' });
  }) as typeof fetch;

  const { switchOrganization, enterOrganization } = mount(
    [
      { organization: { uuid: 'current', name: '当前组织' }, role: 'admin' },
      { organization: { uuid: 'member-renamed', name: '旧成员组织名' }, role: 'user' },
    ],
    {
      platformAccess: { role: 'super_admin', permissions: ['platform:access'] },
    },
  );

  fireEvent.click(await screen.findByRole('menuitem', { name: '切换组织' }));
  const search = await screen.findByRole('combobox', { name: '搜索组织' });
  fireEvent.change(search, { target: { value: '%' } });

  const memberOption = await screen.findByRole('option', { name: /已改名的成员组织/ }, { timeout: 1500 });
  expect(memberOption.textContent).toContain('用户');
  expect(memberOption.textContent).not.toContain('平台访问');

  fireEvent.click(memberOption);
  await waitFor(() => expect(switchOrganization).toHaveBeenCalledWith('member-renamed'));
  expect(enterOrganization).not.toHaveBeenCalled();
});

test('加载期本地匹配的非当前成员禁用且按 Enter 或点击不误切，加载完成后恢复可切换', async () => {
  let resolveSearch: ((response: Response) => void) | undefined;
  globalThis.fetch = mock(async (input) => {
    const parsed = new URL(String(input), 'https://oma.duck.ai');
    const query = parsed.searchParams.get('query') ?? '';
    if (query === '财务') {
      return new Promise<Response>((resolve) => {
        resolveSearch = resolve;
      });
    }
    return Response.json({ data: [], next_cursor: '' });
  }) as typeof fetch;

  const { switchOrganization, enterOrganization } = mount(
    [
      { organization: { uuid: 'current', name: '总部-研发部' }, role: 'admin' },
      { organization: { uuid: 'member-fin', name: '自有-财务部' }, role: 'user' },
    ],
    {
      platformAccess: { role: 'super_admin', permissions: ['platform:access'] },
    },
  );

  fireEvent.click(await screen.findByRole('menuitem', { name: '切换组织' }));
  const search = await screen.findByRole('combobox', { name: '搜索组织' });
  await waitFor(() => expect(screen.queryByRole('status')).toBeNull());

  fireEvent.change(search, { target: { value: '财务' } });
  expect(screen.getByRole('status').textContent).toContain('正在搜索组织');
  const localOption = screen.getByRole('option', { name: /财务部/ });
  expect(localOption.getAttribute('aria-disabled')).toBe('true');

  fireEvent.keyDown(search, { key: 'Enter', code: 'Enter' });
  fireEvent.click(localOption);
  expect(switchOrganization).not.toHaveBeenCalled();
  expect(enterOrganization).not.toHaveBeenCalled();
  expect(screen.getByRole('dialog', { name: '切换组织' })).toBeTruthy();

  await waitFor(() => expect(resolveSearch).toBeDefined(), { timeout: 1500 });
  resolveSearch?.(Response.json({ data: [{ uuid: 'remote-fin', name: '外部-财务部' }], next_cursor: '' }));

  await waitFor(() => expect(screen.queryByRole('status')).toBeNull());
  const readyOption = screen.getByRole('option', { name: /自有/ });
  expect(readyOption.getAttribute('aria-disabled')).not.toBe('true');
  fireEvent.click(readyOption);
  await waitFor(() => expect(switchOrganization).toHaveBeenCalledWith('member-fin'));
});

test('存在未保存修改时点击组织先关闭切换弹窗再弹出确认框，确认后才切换', async () => {
  globalThis.fetch = mock(async () =>
    Response.json({ data: [{ uuid: 'ext-target', name: '目标外部组织' }], next_cursor: '' }),
  ) as typeof fetch;

  const { enterOrganization } = mount([{ organization: { uuid: 'current', name: '当前组织' }, role: 'admin' }], {
    platformAccess: { role: 'super_admin', permissions: ['platform:access'] },
    dirty: true,
  });

  const trigger = await screen.findByRole('menuitem', { name: '切换组织' });
  fireEvent.click(trigger);
  fireEvent.click(await screen.findByRole('option', { name: /目标外部组织/ }));

  await waitFor(() => expect(screen.queryByRole('dialog', { name: '切换组织' })).toBeNull());
  expect(await screen.findByRole('alertdialog')).toBeTruthy();
  expect(enterOrganization).not.toHaveBeenCalled();

  fireEvent.click(screen.getByRole('button', { name: '继续编辑' }));
  await waitFor(() => expect(screen.queryByRole('alertdialog')).toBeNull());
  expect(enterOrganization).not.toHaveBeenCalled();

  fireEvent.click(trigger);
  fireEvent.click(await screen.findByRole('option', { name: /目标外部组织/ }));
  await waitFor(() => expect(screen.queryByRole('dialog', { name: '切换组织' })).toBeNull());
  fireEvent.click(await screen.findByRole('button', { name: '放弃更改并切换' }));
  await waitFor(() => expect(enterOrganization).toHaveBeenCalledWith('ext-target'));
});

test('平台非成员组织占首位挤出第 3 个真实成员且无全局搜索权限时，仍展示切换入口且不请求平台目录', async () => {
  globalThis.fetch = mock(async () => Response.json({ data: [], next_cursor: '' })) as typeof fetch;

  const { switchOrganization, enterOrganization } = mount(
    [
      { organization: { uuid: 'member-1', name: '成员组织一' }, role: 'admin' },
      { organization: { uuid: 'member-2', name: '成员组织二' }, role: 'user' },
      { organization: { uuid: 'member-3', name: '成员组织三' }, role: 'user' },
    ],
    {
      orgUuid: 'platform-org',
      platformAccess: { role: null, permissions: [] },
      organizationAccess: {
        source: 'platform_admin',
        organization: { uuid: 'platform-org', name: '平台进入组织' },
        organization_role: 'admin',
        workspace_role: 'admin',
      },
    },
  );

  const previewItems = await screen.findAllByRole('menuitemradio');
  expect(previewItems).toHaveLength(3);
  expect(previewItems[0]?.textContent).toContain('平台进入组织');
  expect(previewItems[1]?.textContent).toContain('成员组织一');
  expect(previewItems[2]?.textContent).toContain('成员组织二');
  expect(screen.queryByRole('menuitemradio', { name: /成员组织三/ })).toBeNull();

  const trigger = screen.getByRole('menuitem', { name: '切换组织' });
  fireEvent.click(trigger);
  const thirdOption = await screen.findByRole('option', { name: /成员组织三/ });
  fireEvent.click(thirdOption);

  await waitFor(() => expect(switchOrganization).toHaveBeenCalledWith('member-3'));
  expect(enterOrganization).not.toHaveBeenCalled();
  expect(globalThis.fetch).not.toHaveBeenCalled();
});
