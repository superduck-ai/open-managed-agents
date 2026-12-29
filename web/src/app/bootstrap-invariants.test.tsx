import { afterEach, describe, expect, mock, test } from 'bun:test';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  RouterProvider,
} from '@tanstack/react-router';
import { resetTestDom } from '../test/setup';
import { I18nProvider } from '../shared/i18n';
import { AuthProvider } from '../shared/auth/AuthProvider';
import { useAuth } from '../shared/auth/context';
import { useOrganizations } from '../shared/organizations/context';
import { WorkspaceProvider } from '../shared/workspaces/WorkspaceProvider';
import { useWorkspace } from '../shared/workspaces/context';
import { getConsoleRequestContext, setConsoleRequestContext } from '../shared/api/client';
import { InvitationEntryGate } from '../features/organizations/InvitationEntryGate';
import { invitationReturnTo } from '../features/organizations/api';

const { cleanup, fireEvent, render, screen, waitFor } = await import('@testing-library/react');
const originalFetch = globalThis.fetch;

afterEach(() => {
  cleanup();
  globalThis.fetch = originalFetch;
  setConsoleRequestContext({});
  window.localStorage.clear();
  window.sessionStorage.clear();
});

function ConsoleProbe() {
  const auth = useAuth();
  const orgs = useOrganizations();
  const workspace = useWorkspace();
  return (
    <div>
      <h1>Console Ready</h1>
      <output data-testid="scope">
        {orgs?.orgUuid}:{workspace.activeWorkspaceId}:{auth.csrfToken}:
        {String(Boolean(auth.account?.permissions?.includes('organization:manage')))}
      </output>
      <button type="button" onClick={() => void orgs?.switchOrganization('org-b')}>
        Switch to Org B
      </button>
    </div>
  );
}

describe('cold-load bootstrap and non-blocking invitation invariants', () => {
  test('makes exactly 1 /api/bootstrap call on cold load, renders console while /api/invitations is pending, and scopes org switch cleanly', async () => {
    resetTestDom('https://oma.duck.ai/');
    Object.assign(globalThis, { scrollTo: () => {} });
    const bootstrapCalls: Array<string | null> = [];
    let resolveInvitations!: (value: Response) => void;

    globalThis.fetch = mock((input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const headers = new Headers(init?.headers);
      if (url === '/api/bootstrap') {
        const orgHeader = headers.get('X-Organization-UUID');
        bootstrapCalls.push(orgHeader);
        const activeOrg = orgHeader ?? 'org-a';
        return Promise.resolve(
          Response.json({
            account: {
              uuid: 'acct-1',
              email_address: 'dev@example.com',
              default_organization_uuid: 'org-a',
              permissions: activeOrg === 'org-b' ? ['org:read'] : ['org:admin', 'workspace:write'],
              memberships: [
                { organization: { uuid: 'org-a', name: 'Org A' }, role: 'admin' },
                { organization: { uuid: 'org-b', name: 'Org B' }, role: 'user' },
              ],
            },
            csrf_token: activeOrg === 'org-b' ? 'csrf-b' : 'csrf-a',
            organization_access: {
              source: 'organization_member',
              organization: { uuid: activeOrg, name: activeOrg === 'org-b' ? 'Org B' : 'Org A' },
              organization_role: activeOrg === 'org-b' ? 'user' : 'admin',
              workspace_role: activeOrg === 'org-b' ? 'workspace_user' : 'workspace_admin',
            },
          }),
        );
      }
      if (url === '/api/console/organizations/org-a/workspaces') {
        return Promise.resolve(
          Response.json([
            { id: 'ws-a', name: 'Default', type: 'workspace', is_default: true, effective_role: 'workspace_admin' },
          ]),
        );
      }
      if (url === '/api/console/organizations/org-b/workspaces') {
        return Promise.resolve(
          Response.json([
            { id: 'ws-b', name: 'Default', type: 'workspace', is_default: true, effective_role: 'workspace_user' },
          ]),
        );
      }
      if (url === '/api/invitations') {
        return new Promise<Response>((resolve) => {
          resolveInvitations = resolve;
        });
      }
      return Promise.resolve(Response.json({}));
    }) as typeof fetch;

    const root = createRootRoute({ component: InvitationEntryGate });
    const home = createRoute({ getParentRoute: () => root, path: '/', component: ConsoleProbe });
    const invites = createRoute({
      getParentRoute: () => root,
      path: '/invites',
      component: () => <h1>Invites View</h1>,
      validateSearch: (search: Record<string, unknown>) => ({
        returnTo: invitationReturnTo(typeof search.returnTo === 'string' ? search.returnTo : undefined),
      }),
    });
    const router = createRouter({
      routeTree: root.addChildren([home, invites]),
      history: createMemoryHistory({ initialEntries: ['/'] }),
    });
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });

    render(
      <I18nProvider initialLocale="en">
        <QueryClientProvider client={queryClient}>
          <AuthProvider>
            <WorkspaceProvider>
              <RouterProvider router={router} />
            </WorkspaceProvider>
          </AuthProvider>
        </QueryClientProvider>
      </I18nProvider>,
    );

    await screen.findByText('Console Ready');
    await waitFor(() => expect(screen.getByTestId('scope').textContent).toBe('org-a:ws-a:csrf-a:true'));
    expect(bootstrapCalls).toEqual([null]);
    expect(getConsoleRequestContext()).toEqual({
      organizationUuid: 'org-a',
      workspaceId: 'ws-a',
      csrfToken: 'csrf-a',
    });

    resolveInvitations(Response.json({ data: [] }));
    await waitFor(() => expect(bootstrapCalls).toHaveLength(1));

    fireEvent.click(screen.getByRole('button', { name: 'Switch to Org B' }));
    await waitFor(() => expect(screen.getByTestId('scope').textContent).toBe('org-b:ws-b:csrf-b:false'));
    expect(getConsoleRequestContext()).toEqual({
      organizationUuid: 'org-b',
      workspaceId: 'ws-b',
      csrfToken: 'csrf-b',
    });
    expect(bootstrapCalls).toEqual([null, null, 'org-b']);
  });
});
