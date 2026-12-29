import '../../test/setup';
import { afterEach, expect, test } from 'bun:test';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { createBrowserHistory, createRootRoute, createRouter, RouterProvider } from '@tanstack/react-router';
import { I18nProvider } from '../../shared/i18n';
import { WorkspaceContext } from '../../shared/workspaces/context';
import { defaultWorkspace } from '../../shared/workspaces/api';
import { ManagedEntitiesPage } from './resources/entities';
import { AgentsResourcePage } from './agents/AgentsResourcePage';
import { AgentDetailPage } from './agents/detail';
import { AgentConfigRenderedEditor } from './agents/create-dialog-rendered';
import { managedEntitiesQueryKey } from './query-keys';
import { SessionDetailPage } from './sessions/SessionDetailPage';
import { SessionFileResourcesField } from './sessions/SessionFileResourcesField';
import { blankAgentTemplate, createDialogAgentConfig } from './agentConfig';
import { resetTestDom } from '../../test/setup';
import { resourceConfigs } from './resources/ManagedResources';

const { act, cleanup, fireEvent, render, screen, waitFor, within } = await import('@testing-library/react');
const clients: QueryClient[] = [];
const originalFetch = globalThis.fetch;

afterEach(() => {
  cleanup();
  for (const client of clients) client.clear();
  clients.length = 0;
  globalThis.fetch = originalFetch;
});

function workspaceValue(orgUuid: string, workspaceId: string) {
  return {
    orgUuid,
    activeWorkspaceId: workspaceId,
    activeWorkspace: { ...defaultWorkspace, id: workspaceId, name: workspaceId },
    workspaces: [{ ...defaultWorkspace, id: workspaceId, name: workspaceId }],
    isLoading: false,
    error: null,
    selectWorkspace: () => {},
    createWorkspace: async () => defaultWorkspace,
    refreshWorkspaces: async () => {},
  };
}

function makeSession(id: string, title: string, agentId: string) {
  return {
    id,
    type: 'session',
    title,
    status: 'idle',
    agent: { id: agentId, name: 'Cached Agent', version: 1 },
    environment_id: 'env_1',
    created_at: '2026-08-01T10:00:00Z',
    updated_at: '2026-08-01T10:05:00Z',
    archived_at: null,
    resources: [],
    usage: {},
    stats: {},
    metadata: {},
  };
}

function makeDeployment(id: string, name: string, agentId: string) {
  return {
    id,
    type: 'deployment',
    name,
    status: 'active',
    agent: { id: agentId, version: 1 },
    environment_id: 'env_1',
    trigger: { type: 'manual' },
    created_at: '2026-08-01T10:00:00Z',
    updated_at: '2026-08-01T10:05:00Z',
    archived_at: null,
  };
}

function makeAgent(id: string, name: string) {
  return {
    id,
    type: 'agent',
    name,
    version: 1,
    model: 'claude-sonnet-4-5',
    created_at: '2026-08-01T10:00:00Z',
    updated_at: '2026-08-01T10:05:00Z',
    archived_at: null,
  };
}

test('revisiting sessions, agents and deployments renders cached rows instantaneously and shares agents lookup', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/ws_a/sessions');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  let sessionListCalls = 0;
  let deploymentListCalls = 0;
  let agentLookupCalls = 0;
  let agentPageCalls = 0;

  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname.includes('/sessions')) {
      sessionListCalls += 1;
      return Response.json({ data: [makeSession('sesn_1', 'Alpha Session', 'agent_1')], next_page: null });
    }
    if (url.pathname === '/v1/deployments') {
      deploymentListCalls += 1;
      return Response.json({ data: [makeDeployment('depl_1', 'Alpha Deployment', 'agent_1')], next_page: null });
    }
    if (url.pathname === '/v1/agents') {
      if (url.searchParams.get('limit') === '15') {
        agentPageCalls += 1;
      } else {
        agentLookupCalls += 1;
      }
      return Response.json({ data: [makeAgent('agent_1', 'Cached Agent')], next_page: null });
    }
    if (url.pathname.includes('/mcp_tunnels')) {
      return Response.json([]);
    }
    return Response.json({ data: [] });
  }) as typeof fetch;

  const view = render(
    <I18nProvider initialLocale="en">
      <QueryClientProvider client={client}>
        <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
          <ManagedEntitiesPage config={resourceConfigs.sessions} />
        </WorkspaceContext.Provider>
      </QueryClientProvider>
    </I18nProvider>,
  );

  expect(await screen.findByText('Alpha Session')).toBeTruthy();
  expect(sessionListCalls).toBe(1);
  expect(agentLookupCalls).toBe(1);

  view.rerender(
    <I18nProvider initialLocale="en">
      <QueryClientProvider client={client}>
        <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
          <ManagedEntitiesPage config={resourceConfigs.deployments} />
        </WorkspaceContext.Provider>
      </QueryClientProvider>
    </I18nProvider>,
  );

  expect(await screen.findByText('Alpha Deployment')).toBeTruthy();
  expect(deploymentListCalls).toBe(1);
  expect(agentLookupCalls).toBe(1);

  view.rerender(
    <I18nProvider initialLocale="en">
      <QueryClientProvider client={client}>
        <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
          <AgentsResourcePage config={resourceConfigs.agents} />
        </WorkspaceContext.Provider>
      </QueryClientProvider>
    </I18nProvider>,
  );

  expect(await screen.findByText('Cached Agent')).toBeTruthy();
  expect(agentPageCalls).toBe(1);

  view.rerender(
    <I18nProvider initialLocale="en">
      <QueryClientProvider client={client}>
        <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
          <ManagedEntitiesPage config={resourceConfigs.sessions} />
        </WorkspaceContext.Provider>
      </QueryClientProvider>
    </I18nProvider>,
  );

  expect(screen.getByText('Alpha Session')).toBeTruthy();
  expect(sessionListCalls).toBe(1);
  expect(agentLookupCalls).toBe(1);
});

test('switching org or workspace never shows stale rows from the previous scope', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/ws_a/deployments');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  let resolveWsB: ((response: Response) => void) | null = null;

  globalThis.fetch = ((input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    const ws = new Headers(init?.headers).get('X-Workspace-ID');
    if (url.pathname === '/v1/deployments') {
      if (ws === 'ws_a') {
        return Promise.resolve(
          Response.json({ data: [makeDeployment('depl_a', 'Workspace A Deployment', 'agent_a')], next_page: null }),
        );
      }
      return new Promise<Response>((resolve) => {
        resolveWsB = resolve;
      });
    }
    return Promise.resolve(Response.json({ data: [] }));
  }) as typeof fetch;

  const view = render(
    <I18nProvider initialLocale="en">
      <QueryClientProvider client={client}>
        <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
          <ManagedEntitiesPage config={resourceConfigs.deployments} />
        </WorkspaceContext.Provider>
      </QueryClientProvider>
    </I18nProvider>,
  );

  expect(await screen.findByText('Workspace A Deployment')).toBeTruthy();

  view.rerender(
    <I18nProvider initialLocale="en">
      <QueryClientProvider client={client}>
        <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_b')}>
          <ManagedEntitiesPage config={resourceConfigs.deployments} />
        </WorkspaceContext.Provider>
      </QueryClientProvider>
    </I18nProvider>,
  );

  expect(screen.queryByText('Workspace A Deployment')).toBeNull();
  await waitFor(() => expect(resolveWsB).not.toBeNull());
  resolveWsB?.(
    Response.json({ data: [makeDeployment('depl_b', 'Workspace B Deployment', 'agent_b')], next_page: null }),
  );
  expect(await screen.findByText('Workspace B Deployment')).toBeTruthy();
});

test('AgentConfigRenderedEditor does not refetch skills or MCP servers on window focus', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/ws_a/agents');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  let skillsCalls = 0;
  let mcpCalls = 0;

  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname === '/v1/skills') {
      skillsCalls += 1;
      return Response.json({ data: [], next_page: null });
    }
    if (url.pathname.includes('/mcp_servers')) {
      mcpCalls += 1;
      return Response.json({ data: [], next_page: null });
    }
    if (url.pathname.includes('/mcp_tunnels')) {
      return Response.json([]);
    }
    return Response.json({ data: [] });
  }) as typeof fetch;

  const draft = createDialogAgentConfig(blankAgentTemplate, 'en', undefined, 'provider/model-one');
  render(
    <I18nProvider initialLocale="en">
      <QueryClientProvider client={client}>
        <AgentConfigRenderedEditor
          orgUuid="org_1"
          workspaceId="ws_a"
          draft={draft}
          modelOptions={[{ id: 'provider/model-one', displayName: 'Model One' }]}
          onChange={() => {}}
        />
      </QueryClientProvider>
    </I18nProvider>,
  );

  await waitFor(() => {
    expect(skillsCalls).toBe(1);
    expect(mcpCalls).toBe(1);
  });

  fireEvent(window, new window.Event('focus'));
  await new Promise((resolve) => setTimeout(resolve, 30));

  expect(skillsCalls).toBe(1);
  expect(mcpCalls).toBe(1);
});

test('empty-cache list error exposes retry and old agents batch never overwrites a newer 404 lookup', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/ws_a/agents');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  let failList = true;
  let resolveStaleList: ((response: Response) => void) | null = null;
  let listCalls = 0;

  globalThis.fetch = ((input: RequestInfo | URL) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname === '/v1/agents') {
      listCalls += 1;
      if (failList) {
        return Promise.resolve(Response.json({ error: { message: 'Temporary outage' } }, { status: 500 }));
      }
      return new Promise<Response>((resolve) => {
        resolveStaleList = resolve;
      });
    }
    if (url.pathname === '/v1/agents/agent_missing12345678901234') {
      return Promise.resolve(Response.json({ error: { message: 'Not found' } }, { status: 404 }));
    }
    return Promise.resolve(Response.json({ data: [] }));
  }) as typeof fetch;

  render(
    <I18nProvider initialLocale="en">
      <QueryClientProvider client={client}>
        <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
          <AgentsResourcePage config={resourceConfigs.agents} />
        </WorkspaceContext.Provider>
      </QueryClientProvider>
    </I18nProvider>,
  );

  expect(await screen.findByText('Temporary outage')).toBeTruthy();
  failList = false;
  fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
  await waitFor(() => expect(listCalls).toBe(2));

  fireEvent.change(screen.getByRole('searchbox'), { target: { value: 'agent_missing12345678901234' } });
  expect(await screen.findByText('No matching agents')).toBeTruthy();

  resolveStaleList?.(Response.json({ data: [makeAgent('agent_stale', 'Stale Agent')], next_page: null }));
  await new Promise((resolve) => setTimeout(resolve, 30));
  expect(screen.queryByText('Stale Agent')).toBeNull();
  expect(screen.getByText('No matching agents')).toBeTruthy();
});

test('late Refresh GET resolving after delete and refill cannot restore a deleted session', async () => {
  for (const order of ['resolve-before-refill', 'resolve-after-refill'] as const) {
    cleanup();
    resetTestDom('https://oma.duck.ai/workspaces/ws_a/sessions');
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    clients.push(client);
    let sessionGets = 0;
    let resolveHeldRefresh: ((response: Response) => void) | null = null;
    let resolveRefill: ((response: Response) => void) | null = null;

    globalThis.fetch = ((input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(String(input), 'https://oma.duck.ai');
      if (url.pathname.includes('/sessions/sesn_1') && init?.method === 'DELETE') {
        return Promise.resolve(new Response(null, { status: 204 }));
      }
      if (url.pathname.includes('/sessions')) {
        sessionGets += 1;
        if (sessionGets === 1) {
          return Promise.resolve(
            Response.json({
              data: [
                makeSession('sesn_1', 'Session To Delete', 'agent_1'),
                makeSession('sesn_2', 'Remaining Session', 'agent_1'),
              ],
              next_page: null,
            }),
          );
        }
        if (sessionGets === 2) {
          return new Promise<Response>((resolve) => {
            resolveHeldRefresh = resolve;
          });
        }
        return new Promise<Response>((resolve) => {
          resolveRefill = resolve;
        });
      }
      return Promise.resolve(Response.json({ data: [] }));
    }) as typeof fetch;

    render(
      <I18nProvider initialLocale="en">
        <QueryClientProvider client={client}>
          <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
            <ManagedEntitiesPage config={resourceConfigs.sessions} />
          </WorkspaceContext.Provider>
        </QueryClientProvider>
      </I18nProvider>,
    );

    expect(await screen.findByText('Session To Delete')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Refresh' }));
    await waitFor(() => expect(resolveHeldRefresh).not.toBeNull());

    const row = screen.getByText('Session To Delete').closest('tr')!;
    fireEvent.click(within(row).getByRole('button', { name: 'More actions' }));
    fireEvent.click(await screen.findByRole('menuitem', { name: 'Delete session' }));
    fireEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Delete' }));

    await waitFor(() => expect(resolveRefill).not.toBeNull());
    if (order === 'resolve-before-refill') {
      resolveHeldRefresh?.(
        Response.json({
          data: [
            makeSession('sesn_1', 'Session To Delete', 'agent_1'),
            makeSession('sesn_2', 'Remaining Session', 'agent_1'),
          ],
          next_page: null,
        }),
      );
      await new Promise((resolve) => setTimeout(resolve, 20));
      resolveRefill?.(
        Response.json({ data: [makeSession('sesn_2', 'Remaining Session', 'agent_1')], next_page: null }),
      );
    } else {
      resolveRefill?.(
        Response.json({ data: [makeSession('sesn_2', 'Remaining Session', 'agent_1')], next_page: null }),
      );
      await new Promise((resolve) => setTimeout(resolve, 20));
      resolveHeldRefresh?.(
        Response.json({
          data: [
            makeSession('sesn_1', 'Session To Delete', 'agent_1'),
            makeSession('sesn_2', 'Remaining Session', 'agent_1'),
          ],
          next_page: null,
        }),
      );
    }
    await new Promise((resolve) => setTimeout(resolve, 30));
    expect(screen.queryByText('Session To Delete')).toBeNull();
    expect(screen.getByText('Remaining Session')).toBeTruthy();
  }
});

test('AgentDetailPage hides old version config and Edit while switching from v3 to held v1', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/ws_a/agents/agent_ver');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  let resolveV1: ((response: Response) => void) | null = null;
  const v3 = { ...makeAgent('agent_ver', 'Versioned Agent'), version: 3, system: 'Prompt V3' };
  const v1 = { ...makeAgent('agent_ver', 'Versioned Agent'), version: 1, system: 'Prompt V1' };

  globalThis.fetch = ((input: RequestInfo | URL) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname === '/v1/agents/agent_ver/versions') {
      return Promise.resolve(Response.json({ data: [v3, v1], next_page: null }));
    }
    if (url.pathname === '/v1/agents/agent_ver') {
      if (url.searchParams.get('version') === '1') {
        return new Promise<Response>((resolve) => {
          resolveV1 = resolve;
        });
      }
      return Promise.resolve(Response.json(v3));
    }
    return Promise.resolve(Response.json({ data: [] }));
  }) as typeof fetch;

  render(
    <I18nProvider initialLocale="en">
      <QueryClientProvider client={client}>
        <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
          <AgentDetailPage agentId="agent_ver" routeWorkspaceId="ws_a" />
        </WorkspaceContext.Provider>
      </QueryClientProvider>
    </I18nProvider>,
  );

  expect(await screen.findByText('Prompt V3')).toBeTruthy();
  fireEvent.click(screen.getByRole('combobox', { name: /Version: v3/ }));
  fireEvent.click(await screen.findByRole('option', { name: 'v1' }));

  await waitFor(() => expect(resolveV1).not.toBeNull());
  expect(screen.queryByText('Prompt V3')).toBeNull();
  expect(screen.queryByRole('button', { name: 'Edit' })).toBeNull();

  resolveV1?.(Response.json(v1));
  expect(await screen.findByText('Prompt V1')).toBeTruthy();
});

test('session title polling continues after two identical untitled responses until generated title arrives', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/ws_a/sessions');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  const now = new Date().toISOString();
  let pollCount = 0;

  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname.includes('/sessions')) {
      pollCount += 1;
      const title = pollCount >= 4 ? 'Generated Session Title' : null;
      return Response.json({
        data: [{ ...makeSession('sesn_poll', '', 'agent_1'), title, created_at: now, updated_at: now }],
        next_page: null,
      });
    }
    return Response.json({ data: [] });
  }) as typeof fetch;

  render(
    <I18nProvider initialLocale="en">
      <QueryClientProvider client={client}>
        <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
          <ManagedEntitiesPage config={resourceConfigs.sessions} />
        </WorkspaceContext.Provider>
      </QueryClientProvider>
    </I18nProvider>,
  );

  expect(await screen.findByText('sesn_poll')).toBeTruthy();
  expect(pollCount).toBe(1);
  await act(async () => {
    document.dispatchEvent(new window.Event('visibilitychange'));
  });
  await waitFor(() => expect(pollCount).toBe(2));
  await act(async () => {
    document.dispatchEvent(new window.Event('visibilitychange'));
  });
  await waitFor(() => expect(pollCount).toBe(3));
  await act(async () => {
    document.dispatchEvent(new window.Event('visibilitychange'));
  });
  expect(await screen.findByText('Generated Session Title')).toBeTruthy();
});

test('double-clicking Next while page 2 is held does not push duplicate cursors', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/ws_a/agents');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  const cursors: Array<string | null> = [];
  let resolvePage2: ((response: Response) => void) | null = null;

  globalThis.fetch = ((input: RequestInfo | URL) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname === '/v1/agents') {
      const page = url.searchParams.get('page');
      cursors.push(page);
      if (!page) {
        return Promise.resolve(
          Response.json({
            data: [makeAgent('agent_p1', 'Page One Agent')],
            next_page: 'cursor_p2',
            total_count: 30,
          }),
        );
      }
      return new Promise<Response>((resolve) => {
        resolvePage2 = resolve;
      });
    }
    return Promise.resolve(Response.json({ data: [] }));
  }) as typeof fetch;

  render(
    <I18nProvider initialLocale="en">
      <QueryClientProvider client={client}>
        <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
          <AgentsResourcePage config={resourceConfigs.agents} />
        </WorkspaceContext.Provider>
      </QueryClientProvider>
    </I18nProvider>,
  );

  expect(await screen.findByText('Page One Agent')).toBeTruthy();
  const nextButton = screen.getByRole('button', { name: 'Next page' });
  fireEvent.click(nextButton);
  await waitFor(() => expect(resolvePage2).not.toBeNull());
  expect(nextButton.hasAttribute('disabled')).toBe(true);
  fireEvent.click(nextButton);
  expect(cursors).toEqual([null, 'cursor_p2']);

  resolvePage2?.(
    Response.json({
      data: [makeAgent('agent_p2', 'Page Two Agent')],
      next_page: null,
      total_count: 30,
    }),
  );
  expect(await screen.findByText('Page Two Agent')).toBeTruthy();
});

test('detail delete invalidates cached list and agent archive patches all cached versions', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/ws_a/sessions');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  let deleted = false;
  let archived = false;
  const v2 = { ...makeAgent('agent_arch', 'Arch Agent'), version: 2, system: 'V2' };
  const v1 = { ...makeAgent('agent_arch', 'Arch Agent'), version: 1, system: 'V1' };

  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname.includes('/sessions/sesn_del') && init?.method === 'DELETE') {
      deleted = true;
      return new Response(null, { status: 204 });
    }
    if (url.pathname === '/v1/sessions/sesn_del') {
      return Response.json(makeSession('sesn_del', 'Detail Delete Target', 'agent_1'));
    }
    if (url.pathname.includes('/sessions/sesn_del/events')) {
      return Response.json({ data: [], next_page: null });
    }
    if (url.pathname.includes('/sessions/sesn_del/threads')) {
      return Response.json({ data: [], next_page: null });
    }
    if (url.pathname.includes('/sessions')) {
      return Response.json({
        data: deleted ? [] : [makeSession('sesn_del', 'Detail Delete Target', 'agent_1')],
        next_page: null,
      });
    }
    if (url.pathname === '/v1/agents/agent_arch/archive' && init?.method === 'POST') {
      archived = true;
      return Response.json({ ...v2, archived_at: '2026-08-02T00:00:00Z' });
    }
    if (url.pathname === '/v1/agents/agent_arch/versions') {
      return Response.json({ data: [v2, v1], next_page: null });
    }
    if (url.pathname === '/v1/agents/agent_arch') {
      const base = url.searchParams.get('version') === '1' ? v1 : v2;
      return Response.json(archived ? { ...base, archived_at: '2026-08-02T00:00:00Z' } : base);
    }
    return Response.json({ data: [] });
  }) as typeof fetch;

  const view = render(
    <I18nProvider initialLocale="en">
      <QueryClientProvider client={client}>
        <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
          <ManagedEntitiesPage config={resourceConfigs.sessions} />
        </WorkspaceContext.Provider>
      </QueryClientProvider>
    </I18nProvider>,
  );
  expect(await screen.findByText('Detail Delete Target')).toBeTruthy();

  const history = createBrowserHistory({ window });
  const rootRoute = createRootRoute({
    component: () => <SessionDetailPage config={resourceConfigs.sessions} sessionId="sesn_del" />,
  });
  const router = createRouter({ history, routeTree: rootRoute });

  view.rerender(
    <I18nProvider initialLocale="en">
      <QueryClientProvider client={client}>
        <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
          <RouterProvider router={router} />
        </WorkspaceContext.Provider>
      </QueryClientProvider>
    </I18nProvider>,
  );
  fireEvent.click(await screen.findByRole('button', { name: 'Actions' }));
  fireEvent.click(await screen.findByRole('menuitem', { name: 'Delete' }));
  fireEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Delete' }));
  await waitFor(() => expect(deleted).toBe(true));

  view.rerender(
    <I18nProvider initialLocale="en">
      <QueryClientProvider client={client}>
        <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
          <ManagedEntitiesPage config={resourceConfigs.sessions} />
        </WorkspaceContext.Provider>
      </QueryClientProvider>
    </I18nProvider>,
  );
  expect(screen.queryByText('Detail Delete Target')).toBeNull();

  view.rerender(
    <I18nProvider initialLocale="en">
      <QueryClientProvider client={client}>
        <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
          <AgentDetailPage agentId="agent_arch" routeWorkspaceId="ws_a" />
        </WorkspaceContext.Provider>
      </QueryClientProvider>
    </I18nProvider>,
  );
  expect(await screen.findByText('V2')).toBeTruthy();
  fireEvent.click(screen.getByRole('combobox', { name: /Version: v2/ }));
  fireEvent.click(await screen.findByRole('option', { name: 'v1' }));
  expect(await screen.findByText('V1')).toBeTruthy();
  fireEvent.click(screen.getByRole('combobox', { name: /Version: v1/ }));
  fireEvent.click(await screen.findByRole('option', { name: 'v2' }));
  expect(await screen.findByText('V2')).toBeTruthy();

  fireEvent.click(screen.getByRole('button', { name: 'More actions' }));
  fireEvent.click(await screen.findByRole('menuitem', { name: 'Archive' }));
  fireEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Archive' }));
  expect(await screen.findByText('Archived')).toBeTruthy();

  fireEvent.click(screen.getByRole('combobox', { name: /Version: v2/ }));
  fireEvent.click(await screen.findByRole('option', { name: 'v1' }));
  expect(await screen.findByText('Archived')).toBeTruthy();
});

test('cached empty list exposes error and Retry when a subsequent refresh fails', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/ws_a/agents');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  let calls = 0;

  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname === '/v1/agents') {
      calls += 1;
      if (calls === 1) {
        return Response.json({ data: [], next_page: null });
      }
      return Response.json({ error: { message: 'Refresh outage' } }, { status: 500 });
    }
    return Response.json({ data: [] });
  }) as typeof fetch;

  render(
    <I18nProvider initialLocale="en">
      <QueryClientProvider client={client}>
        <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
          <AgentsResourcePage config={resourceConfigs.agents} />
        </WorkspaceContext.Provider>
      </QueryClientProvider>
    </I18nProvider>,
  );

  expect(await screen.findByText('No agents yet')).toBeTruthy();
  await act(async () => {
    await client.refetchQueries();
  });
  expect(await screen.findByText('Refresh outage')).toBeTruthy();
  expect(screen.getByRole('button', { name: 'Retry' })).toBeTruthy();
});

test('deleting a row does not refetch 20 inactive cached pages', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/ws_a/sessions');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  const filters = {
    agentId: undefined,
    created: 'all_time' as const,
    deploymentId: undefined,
    includeArchived: false,
    sortBy: 'updated_at' as const,
    statuses: ['running', 'idle', 'rescheduling'],
  };
  for (let i = 1; i <= 20; i += 1) {
    client.setQueryData(managedEntitiesQueryKey('org_1', 'ws_a', 'sessions', `cursor_${i}`, filters), {
      data: [makeSession(`sesn_bg_${i}`, `Background ${i}`, 'agent_1')],
      next_page: null,
    });
  }
  const requestedPages: Array<string | null> = [];
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname.includes('/sessions/sesn_1') && init?.method === 'DELETE') {
      return new Response(null, { status: 204 });
    }
    if (url.pathname.includes('/sessions')) {
      const page = url.searchParams.get('page');
      requestedPages.push(page);
      return Response.json({
        data: requestedPages.length === 1 ? [makeSession('sesn_1', 'Page One Session', 'agent_1')] : [],
        next_page: null,
      });
    }
    return Response.json({ data: [] });
  }) as typeof fetch;

  render(
    <I18nProvider initialLocale="en">
      <QueryClientProvider client={client}>
        <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
          <ManagedEntitiesPage config={resourceConfigs.sessions} />
        </WorkspaceContext.Provider>
      </QueryClientProvider>
    </I18nProvider>,
  );

  expect(await screen.findByText('Page One Session')).toBeTruthy();
  const row = screen.getByText('Page One Session').closest('tr')!;
  fireEvent.click(within(row).getByRole('button', { name: 'More actions' }));
  fireEvent.click(await screen.findByRole('menuitem', { name: 'Delete session' }));
  fireEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Delete' }));

  await waitFor(() => expect(screen.queryByText('Page One Session')).toBeNull());
  await new Promise((resolve) => setTimeout(resolve, 30));
  expect(requestedPages.filter((page) => page !== null)).toEqual([]);
});

test('reopening skills picker discovers a newly created skill even when initial list is non-empty', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/ws_a/agents');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  let skillsCalls = 0;

  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname === '/v1/skills') {
      skillsCalls += 1;
      return Response.json({
        data:
          skillsCalls === 1
            ? [{ id: 'skill_1', display_title: 'Existing Skill', source: 'custom' }]
            : [
                { id: 'skill_1', display_title: 'Existing Skill', source: 'custom' },
                { id: 'skill_2', display_title: 'Newly Created Skill', source: 'custom' },
              ],
        next_page: null,
      });
    }
    if (url.pathname.includes('/mcp_tunnels')) {
      return Response.json([]);
    }
    return Response.json({ data: [] });
  }) as typeof fetch;

  const draft = createDialogAgentConfig(blankAgentTemplate, 'en', undefined, 'provider/model-one');
  render(
    <I18nProvider initialLocale="en">
      <QueryClientProvider client={client}>
        <AgentConfigRenderedEditor
          orgUuid="org_1"
          workspaceId="ws_a"
          draft={draft}
          modelOptions={[{ id: 'provider/model-one', displayName: 'Model One' }]}
          onChange={() => {}}
        />
      </QueryClientProvider>
    </I18nProvider>,
  );

  await waitFor(() => expect(skillsCalls).toBe(1));
  fireEvent.click(screen.getByRole('combobox', { name: 'Add skill' }));
  expect(await screen.findByText('Newly Created Skill')).toBeTruthy();
  expect(skillsCalls).toBe(2);
});

test('reopening file picker discovers a newly uploaded file even when initial page is non-empty', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/ws_a/sessions');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  let filesCalls = 0;

  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname === '/v1/files') {
      filesCalls += 1;
      return Response.json({
        data:
          filesCalls === 1
            ? [
                {
                  id: 'file_1',
                  type: 'file',
                  filename: 'existing.txt',
                  mime_type: 'text/plain',
                  size_bytes: 120,
                  created_at: '2026-08-01T10:00:00Z',
                  downloadable: true,
                },
              ]
            : [
                {
                  id: 'file_1',
                  type: 'file',
                  filename: 'existing.txt',
                  mime_type: 'text/plain',
                  size_bytes: 120,
                  created_at: '2026-08-01T10:00:00Z',
                  downloadable: true,
                },
                {
                  id: 'file_2',
                  type: 'file',
                  filename: 'newly-uploaded.csv',
                  mime_type: 'text/csv',
                  size_bytes: 512,
                  created_at: '2026-08-01T10:05:00Z',
                  downloadable: true,
                },
              ],
        has_more: false,
      });
    }
    return Response.json({ data: [] });
  }) as typeof fetch;

  render(
    <I18nProvider initialLocale="en">
      <QueryClientProvider client={client}>
        <SessionFileResourcesField workspaceId="ws_a" resources={[{ fileId: '', mountPath: '' }]} onChange={() => {}} />
      </QueryClientProvider>
    </I18nProvider>,
  );

  await waitFor(() => expect(filesCalls).toBe(1));
  const trigger = document.querySelector<HTMLButtonElement>('[data-slot="combobox-trigger"]');
  expect(trigger).not.toBeNull();
  fireEvent.click(trigger!);
  expect(await screen.findByText(/newly-uploaded\.csv/)).toBeTruthy();
  expect(filesCalls).toBe(2);
});
