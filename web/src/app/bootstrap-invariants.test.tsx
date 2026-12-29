import { afterEach, describe, expect, mock, test } from 'bun:test';
import { useState } from 'react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  RouterProvider,
} from '@tanstack/react-router';
import { resetTestDom } from '../test/setup';
import {
  I18nProvider,
  clearLocaleCatalogCacheForTest,
  resolveInitialLocale,
  seedLocaleCatalog,
  setLocaleLoaderForTest,
} from '../shared/i18n';
import enMessages from '../shared/i18n/messages/en.json';
import zhCnMessages from '../shared/i18n/messages/zh-CN.json';
import { prefetchInitialBootstrap } from './App';
import { AuthProvider } from '../shared/auth/AuthProvider';
import { useAuth } from '../shared/auth/context';
import { readPlatformScope, savePlatformScope } from '../shared/organizations/platform-scope';
import { useOrganizations } from '../shared/organizations/context';
import { WorkspaceProvider } from '../shared/workspaces/WorkspaceProvider';
import { useWorkspace } from '../shared/workspaces/context';
import { getConsoleRequestContext, setConsoleRequestContext } from '../shared/api/client';
import { InvitationEntryGate } from '../features/organizations/InvitationEntryGate';
import { invitationReturnTo } from '../features/organizations/api';
import { LoginPage } from '../features/auth/LoginPage';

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

  test('does not reuse unscoped startup bootstrap for dual-role platform admins so org-scoped admin permissions stay intact', async () => {
    resetTestDom('https://oma.duck.ai/dashboard');
    Object.assign(globalThis, { scrollTo: () => {} });
    const bootstrapCalls: Array<string | null> = [];

    globalThis.fetch = mock((input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const headers = new Headers(init?.headers);
      if (url === '/api/bootstrap') {
        const orgHeader = headers.get('X-Organization-UUID');
        bootstrapCalls.push(orgHeader);
        return Promise.resolve(
          Response.json({
            account: {
              uuid: 'acct-admin',
              email_address: 'super@example.com',
              default_organization_uuid: 'org-member',
              permissions: orgHeader ? ['organization:manage', 'workspaces:manage'] : [],
              memberships: [{ organization: { uuid: 'org-member', name: 'Member Org' }, role: 'user' }],
            },
            csrf_token: orgHeader ? 'csrf-scoped' : 'csrf-initial',
            platform_access: { role: 'super_admin', permissions: ['platform:access'] },
            organization_access: orgHeader
              ? {
                  source: 'platform_admin',
                  organization: { uuid: 'org-member', name: 'Member Org' },
                  organization_role: 'admin',
                  workspace_role: 'workspace_admin',
                }
              : {
                  source: 'organization_member',
                  organization: { uuid: 'org-member', name: 'Member Org' },
                  organization_role: 'user',
                  workspace_role: 'workspace_user',
                },
          }),
        );
      }
      if (url === '/api/console/organizations/org-member/workspaces') {
        return Promise.resolve(
          Response.json([
            {
              id: 'ws-default',
              name: 'Default',
              type: 'workspace',
              is_default: true,
              effective_role: 'workspace_user',
            },
          ]),
        );
      }
      if (url === '/api/invitations') {
        return Promise.resolve(Response.json({ data: [] }));
      }
      return Promise.resolve(Response.json({}));
    }) as typeof fetch;

    const root = createRootRoute({ component: InvitationEntryGate });
    const dashboard = createRoute({ getParentRoute: () => root, path: '/dashboard', component: ConsoleProbe });
    const router = createRouter({
      routeTree: root.addChildren([dashboard]),
      history: createMemoryHistory({ initialEntries: ['/dashboard'] }),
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
    await waitFor(() => expect(screen.getByTestId('scope').textContent).toBe('org-member:ws-default:csrf-scoped:true'));
    expect(bootstrapCalls).toEqual([null, 'org-member']);
  });

  test('does not hijack route or discard user draft when delayed /api/invitations resolves after editing or navigating', async () => {
    resetTestDom('https://oma.duck.ai/draft');
    Object.assign(globalThis, { scrollTo: () => {} });
    let resolveInvitations!: (value: Response) => void;

    globalThis.fetch = mock((input: RequestInfo | URL) => {
      const url = String(input);
      if (url === '/api/bootstrap') {
        return Promise.resolve(
          Response.json({
            account: {
              uuid: 'acct-editor',
              email_address: 'editor@example.com',
              default_organization_uuid: 'org-a',
              memberships: [{ organization: { uuid: 'org-a', name: 'Org A' }, role: 'admin' }],
            },
            csrf_token: 'csrf-a',
            organization_access: {
              source: 'organization_member',
              organization: { uuid: 'org-a', name: 'Org A' },
              organization_role: 'admin',
              workspace_role: 'workspace_admin',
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
      if (url === '/api/invitations') {
        return new Promise<Response>((resolve) => {
          resolveInvitations = resolve;
        });
      }
      return Promise.resolve(Response.json({}));
    }) as typeof fetch;

    function DraftForm() {
      return (
        <div>
          <h1>Draft Editor</h1>
          <input aria-label="Agent draft" defaultValue="" />
        </div>
      );
    }

    const root = createRootRoute({ component: InvitationEntryGate });
    const draft = createRoute({ getParentRoute: () => root, path: '/draft', component: DraftForm });
    const invites = createRoute({
      getParentRoute: () => root,
      path: '/invites',
      component: () => <h1>Invites View</h1>,
      validateSearch: (search: Record<string, unknown>) => ({
        returnTo: invitationReturnTo(typeof search.returnTo === 'string' ? search.returnTo : undefined),
      }),
    });
    const router = createRouter({
      routeTree: root.addChildren([draft, invites]),
      history: createMemoryHistory({ initialEntries: ['/draft'] }),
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

    const input = (await screen.findByLabelText('Agent draft')) as HTMLInputElement;
    await waitFor(() => expect(resolveInvitations).toBeDefined());
    fireEvent.input(input, { target: { value: 'Unsaved prompt text' } });

    resolveInvitations(
      Response.json({
        data: [
          {
            id: 'inv-late',
            organization_uuid: 'org-invited',
            organization_name: 'Invited Org',
            role: 'user',
            invited_at: '2026-09-01',
            expires_at: '2027-01-01',
          },
        ],
      }),
    );

    await new Promise((resolve) => setTimeout(resolve, 30));
    expect(router.state.location.pathname).toBe('/draft');
    expect(screen.queryByText('Invites View')).toBeNull();
    expect(input.value).toBe('Unsaved prompt text');
  });

  test('does not discard button-driven template edits when delayed /api/invitations resolves', async () => {
    resetTestDom('https://oma.duck.ai/agents/new');
    Object.assign(globalThis, { scrollTo: () => {} });
    let resolveInvitations!: (value: Response) => void;

    globalThis.fetch = mock((input: RequestInfo | URL) => {
      const url = String(input);
      if (url === '/api/bootstrap') {
        return Promise.resolve(
          Response.json({
            account: {
              uuid: 'acct-template',
              email_address: 'template@example.com',
              default_organization_uuid: 'org-a',
              memberships: [{ organization: { uuid: 'org-a', name: 'Org A' }, role: 'admin' }],
            },
            csrf_token: 'csrf-a',
            organization_access: {
              source: 'organization_member',
              organization: { uuid: 'org-a', name: 'Org A' },
              organization_role: 'admin',
              workspace_role: 'workspace_admin',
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
      if (url === '/api/invitations') {
        return new Promise<Response>((resolve) => {
          resolveInvitations = resolve;
        });
      }
      return Promise.resolve(Response.json({}));
    }) as typeof fetch;

    function TemplatePickerDraft() {
      const [selected, setSelected] = useState('Blank');
      return (
        <div>
          <output data-testid="selected-template">{selected}</output>
          <button type="button" onClick={() => setSelected('Deep researcher')}>
            Deep researcher
          </button>
        </div>
      );
    }

    const root = createRootRoute({ component: InvitationEntryGate });
    const createAgent = createRoute({
      getParentRoute: () => root,
      path: '/agents/new',
      component: TemplatePickerDraft,
    });
    const invites = createRoute({
      getParentRoute: () => root,
      path: '/invites',
      component: () => <h1>Invites View</h1>,
      validateSearch: (search: Record<string, unknown>) => ({
        returnTo: invitationReturnTo(typeof search.returnTo === 'string' ? search.returnTo : undefined),
      }),
    });
    const router = createRouter({
      routeTree: root.addChildren([createAgent, invites]),
      history: createMemoryHistory({ initialEntries: ['/agents/new'] }),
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

    const templateBtn = await screen.findByRole('button', { name: 'Deep researcher' });
    await waitFor(() => expect(resolveInvitations).toBeDefined());
    fireEvent.click(templateBtn);
    expect(screen.getByTestId('selected-template').textContent).toBe('Deep researcher');

    resolveInvitations(
      Response.json({
        data: [
          {
            id: 'inv-template',
            organization_uuid: 'org-invited',
            organization_name: 'Invited Org',
            role: 'user',
            invited_at: '2026-09-01',
            expires_at: '2027-01-01',
          },
        ],
      }),
    );

    await new Promise((resolve) => setTimeout(resolve, 30));
    expect(router.state.location.pathname).toBe('/agents/new');
    expect(screen.queryByText('Invites View')).toBeNull();
    expect(screen.getByTestId('selected-template').textContent).toBe('Deep researcher');
  });

  test.each(['immediate', 'after-login-redirect'] as const)(
    'redirects signed-in user from /login?returnTo=/dashboard to /invites when invitations arrive %s',
    async (arrival) => {
      resetTestDom('https://oma.duck.ai/login?returnTo=%2Fdashboard');
      Object.assign(globalThis, { scrollTo: () => {} });
      let resolveInvitations!: (value: Response) => void;
      const invitationPayload = {
        data: [
          {
            id: 'inv-login',
            organization_uuid: 'org-invited',
            organization_name: 'Invited Org',
            role: 'user',
            invited_at: '2026-09-01',
            expires_at: '2027-01-01',
          },
        ],
      };

      globalThis.fetch = mock((input: RequestInfo | URL) => {
        const url = String(input);
        if (url === '/api/bootstrap') {
          return Promise.resolve(
            Response.json({
              account: {
                uuid: `acct-login-${arrival}`,
                email_address: 'login@example.com',
                default_organization_uuid: 'org-a',
                memberships: [{ organization: { uuid: 'org-a', name: 'Org A' }, role: 'admin' }],
              },
              csrf_token: 'csrf-a',
              organization_access: {
                source: 'organization_member',
                organization: { uuid: 'org-a', name: 'Org A' },
                organization_role: 'admin',
                workspace_role: 'workspace_admin',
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
        if (url === '/api/invitations') {
          if (arrival === 'immediate') {
            return Promise.resolve(Response.json(invitationPayload));
          }
          return new Promise<Response>((resolve) => {
            resolveInvitations = resolve;
          });
        }
        return Promise.resolve(Response.json({}));
      }) as typeof fetch;

      const root = createRootRoute({ component: InvitationEntryGate });
      const login = createRoute({ getParentRoute: () => root, path: '/login', component: LoginPage });
      const dashboard = createRoute({
        getParentRoute: () => root,
        path: '/dashboard',
        component: () => <h1>Dashboard Landing</h1>,
      });
      const invites = createRoute({
        getParentRoute: () => root,
        path: '/invites',
        component: () => <h1>Invites View</h1>,
        validateSearch: (search: Record<string, unknown>) => ({
          returnTo: invitationReturnTo(typeof search.returnTo === 'string' ? search.returnTo : undefined),
        }),
      });
      const router = createRouter({
        routeTree: root.addChildren([login, dashboard, invites]),
        history: createMemoryHistory({ initialEntries: ['/login?returnTo=/dashboard'] }),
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

      if (arrival === 'after-login-redirect') {
        await screen.findByText('Dashboard Landing');
        await waitFor(() => expect(resolveInvitations).toBeDefined());
        resolveInvitations(Response.json(invitationPayload));
      }

      await screen.findByText('Invites View');
      expect(router.state.location.pathname).toBe('/invites');
      expect((router.state.location.search as { returnTo?: string }).returnTo).toBe('/dashboard');
    },
  );

  test('starts /api/bootstrap prefetch in parallel with locale download and reuses single response on mount', async () => {
    resetTestDom('https://oma.duck.ai/');
    clearLocaleCatalogCacheForTest();
    let resolveLocaleChunk!: (module: { default: Record<string, string> }) => void;
    const events: string[] = [];
    let bootstrapCount = 0;

    setLocaleLoaderForTest({
      en: () =>
        new Promise((resolve) => {
          events.push('locale:start');
          resolveLocaleChunk = resolve;
        }),
    });

    globalThis.fetch = mock((input: RequestInfo | URL) => {
      const url = String(input);
      if (url === '/api/bootstrap') {
        bootstrapCount += 1;
        events.push('bootstrap:start');
        return Promise.resolve(
          Response.json({
            account: {
              uuid: 'acct-parallel',
              email_address: 'parallel@example.com',
              default_organization_uuid: 'org-a',
              memberships: [{ organization: { uuid: 'org-a', name: 'Org A' }, role: 'admin' }],
            },
            csrf_token: 'csrf-parallel',
            organization_access: {
              source: 'organization_member',
              organization: { uuid: 'org-a', name: 'Org A' },
              organization_role: 'admin',
              workspace_role: 'workspace_admin',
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
      return Promise.resolve(Response.json({ data: [] }));
    }) as typeof fetch;

    const queryClient = new QueryClient({
      defaultOptions: { queries: { retry: false, staleTime: 15_000 } },
    });

    try {
      const bootstrapPromise = prefetchInitialBootstrap(queryClient);
      const localePromise = resolveInitialLocale('en');
      await bootstrapPromise;
      expect(bootstrapCount).toBe(1);
      expect(events).toEqual(['bootstrap:start', 'locale:start']);

      resolveLocaleChunk({ default: enMessages });
      const resolvedLocale = await localePromise;

      render(
        <I18nProvider initialLocale={resolvedLocale}>
          <QueryClientProvider client={queryClient}>
            <AuthProvider>
              <WorkspaceProvider>
                <ConsoleProbe />
              </WorkspaceProvider>
            </AuthProvider>
          </QueryClientProvider>
        </I18nProvider>,
      );

      await screen.findByText('Console Ready');
      await waitFor(() => expect(screen.getByTestId('scope').textContent).toBe('org-a:ws-a:csrf-parallel:true'));
      expect(bootstrapCount).toBe(1);
    } finally {
      setLocaleLoaderForTest(null);
      seedLocaleCatalog('en', enMessages);
      seedLocaleCatalog('zh-CN', zhCnMessages);
    }
  });

  test.each([
    { ageMs: 14_999, expectReused: true, secondResponse: 'signed-out' as const },
    { ageMs: 15_000, expectReused: false, secondResponse: 'signed-out' as const },
    { ageMs: 15_001, expectReused: false, secondResponse: 'error-503' as const },
  ])(
    'handles startup bootstrap prefetch age $ageMs ms (reused=$expectReused, followUp=$secondResponse)',
    async ({ ageMs, expectReused, secondResponse }) => {
      resetTestDom('https://oma.duck.ai/');
      const originalDateNow = Date.now;
      let fakeNow = 1_700_000_000_000;
      Date.now = () => fakeNow;

      let bootstrapCalls = 0;
      let resolveSecondBootstrap!: (value: Response) => void;
      const observedStatuses: string[] = [];

      function AuthStatusProbe() {
        const auth = useAuth();
        observedStatuses.push(auth.status);
        return <output data-testid="auth-status">{auth.status}</output>;
      }

      globalThis.fetch = mock((input: RequestInfo | URL) => {
        if (String(input) === '/api/bootstrap') {
          bootstrapCalls += 1;
          if (bootstrapCalls === 1) {
            return Promise.resolve(
              Response.json({
                account: {
                  uuid: 'acct-stale',
                  email_address: 'stale@example.com',
                  default_organization_uuid: 'org-a',
                  memberships: [{ organization: { uuid: 'org-a', name: 'Org A' }, role: 'admin' }],
                },
                csrf_token: 'csrf-stale',
              }),
            );
          }
          return new Promise<Response>((resolve) => {
            resolveSecondBootstrap = resolve;
          });
        }
        return Promise.resolve(Response.json({}));
      }) as typeof fetch;

      const queryClient = new QueryClient({
        defaultOptions: { queries: { retry: false, staleTime: 15_000 } },
      });

      try {
        await prefetchInitialBootstrap(queryClient);
        expect(bootstrapCalls).toBe(1);

        fakeNow += ageMs;

        render(
          <I18nProvider initialLocale="en">
            <QueryClientProvider client={queryClient}>
              <AuthProvider>
                <AuthStatusProbe />
              </AuthProvider>
            </QueryClientProvider>
          </I18nProvider>,
        );

        if (expectReused) {
          expect(screen.getByTestId('auth-status').textContent).toBe('authenticated');
          expect(bootstrapCalls).toBe(1);
        } else {
          expect(screen.getByTestId('auth-status').textContent).toBe('loading');
          expect(observedStatuses).not.toContain('authenticated');
          await waitFor(() => expect(bootstrapCalls).toBe(2));
          expect(observedStatuses).not.toContain('authenticated');

          if (secondResponse === 'signed-out') {
            resolveSecondBootstrap(Response.json({ account: null }));
            await waitFor(() => expect(screen.getByTestId('auth-status').textContent).toBe('anonymous'));
          } else {
            resolveSecondBootstrap(Response.json({ error: { message: 'bootstrap unavailable' } }, { status: 503 }));
            await waitFor(() => expect(screen.getByTestId('auth-status').textContent).toBe('error'));
          }
          expect(observedStatuses).not.toContain('authenticated');
        }
      } finally {
        Date.now = originalDateNow;
      }
    },
  );

  test('does not fire duplicate bootstrap on fast 401 prefetch and runs scope cleanup on mount', async () => {
    resetTestDom('https://oma.duck.ai/');
    savePlatformScope({ accountUuid: 'acct-prior', targetOrganizationUuid: 'org-prior' });
    setConsoleRequestContext({ organizationUuid: 'org-prior', workspaceId: 'ws-prior', csrfToken: 'csrf-prior' });
    let bootstrapCalls = 0;

    globalThis.fetch = mock((input: RequestInfo | URL) => {
      if (String(input) === '/api/bootstrap') {
        bootstrapCalls += 1;
        return Promise.resolve(Response.json({ error: { message: 'unauthorized' } }, { status: 401 }));
      }
      return Promise.resolve(Response.json({}));
    }) as typeof fetch;

    function StatusProbe() {
      const auth = useAuth();
      return <output data-testid="auth-status">{auth.status}</output>;
    }

    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    await prefetchInitialBootstrap(queryClient);
    expect(bootstrapCalls).toBe(1);

    render(
      <I18nProvider initialLocale="en">
        <QueryClientProvider client={queryClient}>
          <AuthProvider>
            <StatusProbe />
          </AuthProvider>
        </QueryClientProvider>
      </I18nProvider>,
    );

    await waitFor(() => expect(screen.getByTestId('auth-status').textContent).toBe('anonymous'));
    expect(bootstrapCalls).toBe(1);
    expect(readPlatformScope('acct-prior')).toBeUndefined();
    expect(getConsoleRequestContext()).toEqual({});
  });

  test.each([14_999, 15_000, 15_001])(
    'clears saved platform scope immediately on early 401 (age %d ms) so same-account sign-in lands on default org and workspace',
    async (ageMs) => {
      resetTestDom('https://oma.duck.ai/');
      const originalDateNow = Date.now;
      let fakeNow = 1_700_000_000_000;
      Date.now = () => fakeNow;

      savePlatformScope({
        accountUuid: 'acct-platform',
        targetOrganizationUuid: 'org-prior-impersonated',
        targetWorkspaceId: 'ws-prior',
      });
      setConsoleRequestContext({
        organizationUuid: 'org-prior-impersonated',
        workspaceId: 'ws-prior',
        csrfToken: 'csrf-prior',
      });

      let bootstrapPhase: 'early-401' | 'anonymous' | 'signed-in' = 'early-401';
      let bootstrapCalls = 0;

      globalThis.fetch = mock((input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        const headers = new Headers(init?.headers);
        if (url === '/api/bootstrap') {
          bootstrapCalls += 1;
          if (bootstrapPhase === 'early-401') {
            return Promise.resolve(Response.json({ error: { message: 'unauthorized' } }, { status: 401 }));
          }
          if (bootstrapPhase === 'anonymous') {
            return Promise.resolve(Response.json({ account: null }));
          }
          const orgHeader = headers.get('X-Organization-UUID');
          const activeOrg = orgHeader ?? 'org-default';
          return Promise.resolve(
            Response.json({
              account: {
                uuid: 'acct-platform',
                email_address: 'admin@example.com',
                default_organization_uuid: 'org-default',
                permissions: ['organization:manage', 'workspaces:manage'],
                memberships: [
                  { organization: { uuid: 'org-default', name: 'Default Org' }, role: 'admin' },
                  { organization: { uuid: 'org-prior-impersonated', name: 'Prior Org' }, role: 'admin' },
                ],
              },
              csrf_token: 'csrf-fresh',
              platform_access: { role: 'super_admin', permissions: ['platform:access'] },
              organization_access: {
                source: 'platform_admin',
                organization: {
                  uuid: activeOrg,
                  name: activeOrg === 'org-default' ? 'Default Org' : 'Prior Org',
                },
                organization_role: 'admin',
                workspace_role: 'workspace_admin',
              },
            }),
          );
        }
        if (url === '/api/console/organizations/org-default/workspaces') {
          return Promise.resolve(
            Response.json([
              {
                id: 'ws-default',
                name: 'Default',
                type: 'workspace',
                is_default: true,
                effective_role: 'workspace_admin',
              },
            ]),
          );
        }
        if (url === '/api/console/organizations/org-prior-impersonated/workspaces') {
          return Promise.resolve(
            Response.json([
              { id: 'ws-prior', name: 'Prior', type: 'workspace', is_default: true, effective_role: 'workspace_admin' },
            ]),
          );
        }
        return Promise.resolve(Response.json({ data: [] }));
      }) as typeof fetch;

      function SignInProbe() {
        const auth = useAuth();
        const orgs = useOrganizations();
        const workspace = useWorkspace();
        return (
          <div>
            <output data-testid="auth-status">{auth.status}</output>
            <output data-testid="active-scope">
              {orgs?.orgUuid}:{workspace.activeWorkspaceId}
            </output>
            <button
              type="button"
              onClick={() => {
                bootstrapPhase = 'signed-in';
                void auth.refresh();
              }}
            >
              Sign in again
            </button>
          </div>
        );
      }

      const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
      try {
        await prefetchInitialBootstrap(queryClient);
        expect(bootstrapCalls).toBe(1);
        expect(readPlatformScope('acct-platform')).toBeUndefined();
        expect(getConsoleRequestContext()).toEqual({});

        bootstrapPhase = 'anonymous';
        fakeNow += ageMs;

        render(
          <I18nProvider initialLocale="en">
            <QueryClientProvider client={queryClient}>
              <AuthProvider>
                <WorkspaceProvider>
                  <SignInProbe />
                </WorkspaceProvider>
              </AuthProvider>
            </QueryClientProvider>
          </I18nProvider>,
        );

        await waitFor(() => expect(screen.getByTestId('auth-status').textContent).toBe('anonymous'));
        expect(bootstrapCalls).toBe(ageMs >= 15_000 ? 2 : 1);

        fireEvent.click(screen.getByRole('button', { name: 'Sign in again' }));
        await waitFor(() => expect(screen.getByTestId('active-scope').textContent).toBe('org-default:ws-default'));
        expect(readPlatformScope('acct-platform')).toBeUndefined();
      } finally {
        Date.now = originalDateNow;
      }
    },
  );

  test.each(['before-catalog', 'after-catalog', 'after-dual-locale-failure'] as const)(
    'avoids duplicate bootstrap on 503 prefetch (%s) and recovers on explicit retry',
    async (mode) => {
      resetTestDom('https://oma.duck.ai/');
      clearLocaleCatalogCacheForTest();
      let bootstrapCalls = 0;
      let resolveFirstBootstrap!: (value: Response) => void;
      let localeAttempt = 0;

      if (mode === 'after-dual-locale-failure') {
        setLocaleLoaderForTest({
          'zh-CN': () => Promise.reject(new TypeError('Failed to fetch dynamically imported module')),
          en: () => {
            localeAttempt += 1;
            return localeAttempt === 1
              ? Promise.reject(new TypeError('Failed to fetch dynamically imported module'))
              : Promise.resolve({ default: enMessages });
          },
        });
      } else {
        seedLocaleCatalog('en', enMessages);
      }

      globalThis.fetch = mock((input: RequestInfo | URL) => {
        if (String(input) === '/api/bootstrap') {
          bootstrapCalls += 1;
          if (bootstrapCalls === 1) {
            if (mode === 'after-catalog') {
              return new Promise<Response>((resolve) => {
                resolveFirstBootstrap = resolve;
              });
            }
            return Promise.resolve(Response.json({ error: { message: 'service unavailable' } }, { status: 503 }));
          }
          return Promise.resolve(
            Response.json({
              account: {
                uuid: 'acct-recovered',
                email_address: 'recovered@example.com',
                default_organization_uuid: 'org-a',
                memberships: [{ organization: { uuid: 'org-a', name: 'Org A' }, role: 'admin' }],
              },
              csrf_token: 'csrf-recovered',
            }),
          );
        }
        return Promise.resolve(Response.json({}));
      }) as typeof fetch;

      function RetryProbe() {
        const auth = useAuth();
        return (
          <div>
            <output data-testid="auth-status">{auth.status}</output>
            <button type="button" onClick={() => void auth.refresh().catch(() => undefined)}>
              Retry bootstrap
            </button>
          </div>
        );
      }

      const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
      try {
        const prefetchPromise = prefetchInitialBootstrap(queryClient);
        if (mode !== 'after-catalog') {
          await prefetchPromise;
        }
        expect(bootstrapCalls).toBe(1);

        render(
          <I18nProvider initialLocale={mode === 'after-dual-locale-failure' ? 'zh-CN' : 'en'}>
            <QueryClientProvider client={queryClient}>
              <AuthProvider>
                <RetryProbe />
              </AuthProvider>
            </QueryClientProvider>
          </I18nProvider>,
        );

        if (mode === 'after-dual-locale-failure') {
          expect(await screen.findByRole('alert')).toBeTruthy();
          fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
        } else if (mode === 'after-catalog') {
          await waitFor(() => expect(resolveFirstBootstrap).toBeDefined());
          resolveFirstBootstrap(Response.json({ error: { message: 'service unavailable' } }, { status: 503 }));
        }

        await waitFor(() => expect(screen.getByTestId('auth-status').textContent).toBe('error'));
        expect(bootstrapCalls).toBe(1);

        fireEvent.click(screen.getByRole('button', { name: 'Retry bootstrap' }));
        await waitFor(() => expect(screen.getByTestId('auth-status').textContent).toBe('authenticated'));
        expect(bootstrapCalls).toBe(2);
      } finally {
        setLocaleLoaderForTest(null);
        seedLocaleCatalog('en', enMessages);
        seedLocaleCatalog('zh-CN', zhCnMessages);
      }
    },
  );
});
