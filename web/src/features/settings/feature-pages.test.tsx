import { afterEach, describe, expect, test } from 'bun:test';
import { useMemo, type ReactNode } from 'react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { ConsoleShell } from '../../app/layout/ConsoleLayout';
import { AuthContext, type AuthContextValue } from '../../shared/auth/context';
import { I18nProvider } from '../../shared/i18n';
import { ThemeProvider } from '../../shared/theme/ThemeProvider';
import { defaultWorkspace } from '../../shared/workspaces/api';
import { WorkspaceContext, type WorkspaceContextValue } from '../../shared/workspaces/context';
import { resetTestDom, setTestViewport } from '../../test/setup';
import { AppearanceSettingsPage, ProfileSettingsPage, settingsSectionFromPath } from './feature-pages';

const testingLibrary = await import('@testing-library/react');
const { cleanup, render, screen } = testingLibrary;

afterEach(() => {
  cleanup();
});

describe('Settings feature pages', () => {
  test('keeps only working organization and personal settings routes', () => {
    for (const section of [
      'profile',
      'appearance',
      'organization',
      'members',
      'workspaces',
      'cost',
      'telemetry',
      'api-keys',
    ]) {
      expect(settingsSectionFromPath(`/settings/${section}`)).toBe(section);
    }
    for (const section of [
      'billing',
      'limits',
      'admin-keys',
      'service-accounts',
      'workload-identity',
      'privacy-controls',
      'identity-and-access',
      'unknown',
    ]) {
      expect(settingsSectionFromPath(`/settings/${section}`)).toBe('retired');
    }
  });

  test('renders profile settings with account identity instead of the organization page', async () => {
    resetTestDom('https://oma.duck.ai/settings/profile');

    const { container } = renderSettingsFeature('/settings/profile', <ProfileSettingsPage />);

    expect(screen.getByText('Personal settings')).toBeTruthy();
    expect(screen.queryByRole('link', { name: 'Organization' })).toBeNull();
    expect(screen.getByRole('heading', { name: 'Profile' })).toBeTruthy();
    expect(screen.queryByRole('heading', { name: 'Organization' })).toBeNull();
    expect((screen.getByLabelText('Display name') as HTMLInputElement).value).toBe('Ada Lovelace');
    expect((screen.getByLabelText('Email address') as HTMLInputElement).value).toBe('ada@example.com');
    expect((screen.getByLabelText('Organization role') as HTMLInputElement).value).toBe('Admin');
    expect(container.querySelector('.surface-card')).toBeNull();
  });

  test('renders appearance settings with shared language and theme selects', () => {
    resetTestDom('https://oma.duck.ai/settings/appearance');

    const { container } = renderSettingsFeature('/settings/appearance', <AppearanceSettingsPage />, {
      withThemeProvider: true,
    });

    expect(screen.getByRole('heading', { name: 'Appearance' })).toBeTruthy();
    expect(screen.getByRole('combobox', { name: 'Language' }).textContent).toContain('English');
    expect(screen.getByRole('combobox', { name: 'Theme' }).textContent).toContain('System');
    expect(container.querySelector('.surface-card')).toBeNull();
  });

  test('organization navigation only expands its selected category', () => {
    resetTestDom('https://oma.duck.ai/settings/organization');
    renderSettingsFeature('/settings/organization', <div>Organization form</div>);
    const nav = screen.getByRole('navigation', { name: 'Settings navigation' });
    expect(Array.from(nav.querySelectorAll('a')).map((link) => link.getAttribute('href'))).toEqual([
      '/settings/members',
      '/settings/workspaces',
      '/settings/organization',
    ]);
  });
});

function renderSettingsFeature(
  currentPath: string,
  children: ReactNode,
  options: { withThemeProvider?: boolean } = {},
) {
  setTestViewport(1280, 900);
  const tree = (
    <SettingsFeatureHarness>
      <ConsoleShell
        currentPath={currentPath}
        account={{
          uuid: 'acct_test',
          email_address: 'ada@example.com',
          display_name: 'Ada Lovelace',
          effectiveOrganizationUuid: 'org_test',
          permissions: ['organization:manage', 'members:manage', 'members:view'],
          memberships: [{ organization: { uuid: 'org_test', name: 'default' }, role: 'admin' }],
        }}
        onLogout={() => undefined}
      >
        {children}
      </ConsoleShell>
    </SettingsFeatureHarness>
  );

  return render(
    <I18nProvider initialLocale="en">
      {options.withThemeProvider ? <ThemeProvider>{tree}</ThemeProvider> : tree}
    </I18nProvider>,
  );
}

function SettingsFeatureHarness({ children }: { children: ReactNode }) {
  const queryClient = useMemo(() => new QueryClient({ defaultOptions: { queries: { retry: false } } }), []);
  const authValue = useMemo<AuthContextValue>(
    () => ({
      account: {
        uuid: 'acct_test',
        email_address: 'ada@example.com',
        display_name: 'Ada Lovelace',
        effectiveOrganizationUuid: 'org_test',
        permissions: ['organization:manage', 'members:manage', 'members:view'],
        memberships: [{ organization: { uuid: 'org_test', name: 'default' }, role: 'admin' }],
      },
      status: 'authenticated',
      csrfToken: 'csrf_test',
      refresh: async () => ({ account: { uuid: 'acct_test', email_address: 'ada@example.com' } }),
      logout: async () => undefined,
    }),
    [],
  );
  const workspaceValue = useMemo<WorkspaceContextValue>(
    () => ({
      orgUuid: 'org_test',
      workspaces: [defaultWorkspace],
      activeWorkspace: defaultWorkspace,
      activeWorkspaceId: defaultWorkspace.id,
      isLoading: false,
      error: null,
      selectWorkspace: () => undefined,
      createWorkspace: async () => defaultWorkspace,
      refreshWorkspaces: async () => undefined,
    }),
    [],
  );

  return (
    <QueryClientProvider client={queryClient}>
      <AuthContext.Provider value={authValue}>
        <WorkspaceContext.Provider value={workspaceValue}>{children}</WorkspaceContext.Provider>
      </AuthContext.Provider>
    </QueryClientProvider>
  );
}

test('非成员平台来源的个人资料展示服务器当前组织和有效角色', () => {
  resetTestDom('https://oma.duck.ai/settings/profile');
  render(
    <I18nProvider initialLocale="zh-CN">
      <AuthContext.Provider
        value={{
          account: { uuid: 'stable-account', email_address: 'admin@example.com', memberships: [] },
          organizationAccess: {
            source: 'platform_admin',
            organization: { uuid: 'target', name: '目标组织' },
            organization_role: 'admin',
            workspace_role: 'workspace_admin',
          },
          status: 'authenticated',
          refresh: async () => undefined,
          logout: async () => {},
        }}
      >
        <ProfileSettingsPage />
      </AuthContext.Provider>
    </I18nProvider>,
  );
  expect(screen.getByDisplayValue('目标组织')).toBeTruthy();
  expect(screen.getByDisplayValue('管理员')).toBeTruthy();
  expect(screen.getByDisplayValue('stable-account')).toBeTruthy();
});
