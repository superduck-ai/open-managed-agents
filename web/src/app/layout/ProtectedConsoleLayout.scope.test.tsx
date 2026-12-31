import { afterEach, expect, mock, test } from 'bun:test';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  RouterProvider,
} from '@tanstack/react-router';
import { resetTestDom } from '../../test/setup';
import { AuthContext } from '../../shared/auth/context';
import { I18nProvider } from '../../shared/i18n';
import { OrganizationContext, type OrganizationContextValue } from '../../shared/organizations/context';
import { WorkspaceContext } from '../../shared/workspaces/context';
import { defaultWorkspace } from '../../shared/workspaces/api';
import { buildWorkspaceFilterHref } from '../../features/settings/workspace-members/memberWorkspaceFilter';
import { ProtectedConsoleLayout } from './ProtectedConsoleLayout';

const { act, cleanup, render, screen, waitFor } = await import('@testing-library/react');
const originalFetch = globalThis.fetch;
afterEach(() => {
  cleanup();
  globalThis.fetch = originalFetch;
});

function ProtectedLayoutHarness({
  client,
  router,
  organization,
  withWorkspace,
}: {
  client: QueryClient;
  router: ReturnType<typeof createRouter>;
  organization: OrganizationContextValue;
  withWorkspace?: boolean;
}) {
  const outlet = <RouterProvider router={router} />;
  return (
    <QueryClientProvider client={client}>
      <I18nProvider initialLocale="en">
        <AuthContext.Provider
          value={{
            account: { uuid: 'operator', email_address: 'operator@example.com' },
            status: 'authenticated',
            refresh: async () => undefined,
            logout: async () => {},
          }}
        >
          <OrganizationContext.Provider value={organization}>
            {withWorkspace ? (
              <WorkspaceContext.Provider
                value={{
                  orgUuid: organization.orgUuid,
                  workspaces: [defaultWorkspace],
                  activeWorkspace: defaultWorkspace,
                  activeWorkspaceId: defaultWorkspace.id,
                  isLoading: false,
                  error: null,
                  selectWorkspace: () => undefined,
                  createWorkspace: async () => defaultWorkspace,
                  refreshWorkspaces: async () => undefined,
                }}
              >
                {outlet}
              </WorkspaceContext.Provider>
            ) : (
              outlet
            )}
          </OrganizationContext.Provider>
        </AuthContext.Provider>
      </I18nProvider>
    </QueryClientProvider>
  );
}

for (const [status, message] of [
  [403, 'You do not have access to this workspace.'],
  [404, 'This workspace does not exist or is archived.'],
  [503, 'Could not load the organization. Please try again.'],
] as const) {
  test(`workspace scope failure renders a useful localized error ${status}`, async () => {
    resetTestDom('https://oma.duck.ai/workspaces/missing/agents');
    Object.assign(globalThis, { scrollTo: () => {} });
    globalThis.fetch = mock(async () => Response.json({ data: [] })) as typeof fetch;
    const root = createRootRoute({ component: ProtectedConsoleLayout });
    const page = createRoute({
      getParentRoute: () => root,
      path: '/workspaces/$workspaceId/agents',
      component: () => <p>Private resource</p>,
    });
    const router = createRouter({
      routeTree: root.addChildren([page]),
      history: createMemoryHistory({ initialEntries: ['/workspaces/missing/agents'] }),
    });
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    await act(async () => {
      render(
        <ProtectedLayoutHarness
          client={client}
          router={router}
          organization={{
            memberships: [],
            switching: false,
            error: { status, code: 'workspace_link_unavailable', message: '' },
            switchOrganization: async () => false,
            retry: async () => false,
          }}
        />,
      );
      await new Promise((resolve) => setTimeout(resolve, 0));
    });
    expect(await screen.findByText(message)).toBeTruthy();
    expect(screen.queryByText('Private resource')).toBeNull();
    expect(screen.getByRole('button', { name: '重试' })).toBeTruthy();
  });
}

test('clears workspace query parameter on /settings/members across real Outlet key={orgUuid} remount when switching organizations', async () => {
  resetTestDom('https://oma.duck.ai/settings/members?workspace=wrkspc_a#member-list');
  Object.assign(globalThis, { scrollTo: () => {} });
  let mounts = 0;
  function ProbePage() {
    mounts += 1;
    return <div data-testid="members-probe">mounted</div>;
  }
  const root = createRootRoute({ component: ProtectedConsoleLayout });
  const membersRoute = createRoute({
    getParentRoute: () => root,
    path: '/settings/members',
    component: ProbePage,
  });
  const router = createRouter({
    routeTree: root.addChildren([membersRoute]),
    history: createMemoryHistory({ initialEntries: ['/settings/members?workspace=wrkspc_a#member-list'] }),
  });
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const renderOrg = (orgUuid: string) => (
    <ProtectedLayoutHarness
      client={client}
      router={router}
      withWorkspace
      organization={{
        orgUuid,
        memberships: [],
        switching: false,
        error: null,
        switchOrganization: async () => true,
        retry: async () => true,
      }}
    />
  );

  let view!: ReturnType<typeof render>;
  await act(async () => {
    view = render(renderOrg('org_a'));
    await new Promise((resolve) => setTimeout(resolve, 0));
  });
  expect(await screen.findByTestId('members-probe')).toBeTruthy();
  expect(router.state.location.searchStr).toBe('?workspace=wrkspc_a');
  const initialMounts = mounts;

  await act(async () => {
    view.rerender(renderOrg('org_b'));
    await new Promise((resolve) => setTimeout(resolve, 0));
  });
  await waitFor(() => expect(router.state.location.searchStr).toBe(''));
  expect(router.state.location.pathname).toBe('/settings/members');
  expect(router.state.location.hash).toBe('member-list');
  expect(mounts).toBeGreaterThan(initialMounts);
  expect(buildWorkspaceFilterHref('/settings/members', '', 'member-list', 'wrkspc_prod')).toBe(
    '/settings/members?workspace=wrkspc_prod#member-list',
  );
  expect(buildWorkspaceFilterHref('/settings/members', '?workspace=wrkspc_prod', 'member-list', '')).toBe(
    '/settings/members#member-list',
  );
  expect(buildWorkspaceFilterHref('/settings/members', '', '#member-list', 'wrkspc_prod')).toBe(
    '/settings/members?workspace=wrkspc_prod#member-list',
  );
});
