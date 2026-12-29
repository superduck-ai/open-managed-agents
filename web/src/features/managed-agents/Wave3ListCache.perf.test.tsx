import '../../test/setup';
import { afterEach, expect, test } from 'bun:test';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { createBrowserHistory, createRootRoute, createRouter, RouterProvider } from '@tanstack/react-router';
import { I18nProvider } from '../../shared/i18n';
import { WorkspaceContext } from '../../shared/workspaces/context';
import { defaultWorkspace } from '../../shared/workspaces/api';
import { ManagedEntitiesPage } from './resources/entities';
import { ManagedEntityDetailPage } from './resources/detail';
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
  await waitFor(() => expect(agentLookupCalls).toBe(1));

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
  let inactivePageFetches = 0;
  for (let i = 1; i <= 20; i += 1) {
    await client.fetchQuery({
      queryKey: managedEntitiesQueryKey('org_1', 'ws_a', 'sessions', `cursor_${i}`, filters),
      queryFn: async () => {
        inactivePageFetches += 1;
        return {
          data: [makeSession(`sesn_bg_${i}`, `Background ${i}`, 'agent_1')],
          next_page: null,
        };
      },
      staleTime: 15_000,
    });
  }
  expect(inactivePageFetches).toBe(20);
  inactivePageFetches = 0;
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
  expect(inactivePageFetches).toBe(0);
  expect(requestedPages.filter((page) => page !== null)).toEqual([]);
  for (let i = 1; i <= 20; i += 1) {
    const state = client.getQueryState(managedEntitiesQueryKey('org_1', 'ws_a', 'sessions', `cursor_${i}`, filters));
    expect(state?.isInvalidated).toBe(true);
  }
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

test('late list Refresh GET resolving after detail-page delete cannot resurrect deleted session', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/ws_a/sessions');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  let deleted = false;
  let sessionListCalls = 0;
  let resolveHeldRefresh: ((response: Response) => void) | null = null;

  globalThis.fetch = ((input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname.includes('/sessions/sesn_resurrect') && init?.method === 'DELETE') {
      deleted = true;
      return Promise.resolve(new Response(null, { status: 204 }));
    }
    if (url.pathname === '/v1/sessions/sesn_resurrect') {
      return Promise.resolve(Response.json(makeSession('sesn_resurrect', 'Resurrect Guard Target', 'agent_1')));
    }
    if (
      url.pathname.includes('/sessions/sesn_resurrect/events') ||
      url.pathname.includes('/sessions/sesn_resurrect/threads')
    ) {
      return Promise.resolve(Response.json({ data: [], next_page: null }));
    }
    if (url.pathname.includes('/sessions')) {
      sessionListCalls += 1;
      if (sessionListCalls === 1) {
        return Promise.resolve(
          Response.json({
            data: [makeSession('sesn_resurrect', 'Resurrect Guard Target', 'agent_1')],
            next_page: null,
          }),
        );
      }
      if (sessionListCalls === 2) {
        return new Promise<Response>((resolve) => {
          resolveHeldRefresh = resolve;
        });
      }
      return Promise.resolve(
        Response.json({
          data: deleted ? [] : [makeSession('sesn_resurrect', 'Resurrect Guard Target', 'agent_1')],
          next_page: null,
        }),
      );
    }
    return Promise.resolve(Response.json({ data: [] }));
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

  expect(await screen.findByText('Resurrect Guard Target')).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Refresh' }));
  await waitFor(() => expect(resolveHeldRefresh).not.toBeNull());

  const history = createBrowserHistory({ window });
  const rootRoute = createRootRoute({
    component: () => <SessionDetailPage config={resourceConfigs.sessions} sessionId="sesn_resurrect" />,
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

  await act(async () => {
    resolveHeldRefresh?.(
      Response.json({ data: [makeSession('sesn_resurrect', 'Resurrect Guard Target', 'agent_1')], next_page: null }),
    );
    await Promise.resolve();
  });

  view.rerender(
    <I18nProvider initialLocale="en">
      <QueryClientProvider client={client}>
        <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
          <ManagedEntitiesPage config={resourceConfigs.sessions} />
        </WorkspaceContext.Provider>
      </QueryClientProvider>
    </I18nProvider>,
  );

  await waitFor(() => expect(screen.queryByText('Resurrect Guard Target')).toBeNull());
});

test('archiving an agent from the list updates cached agent detail to Archived even when list refill fails', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/ws_a/agents/agent_cached');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  const activeAgent = { ...makeAgent('agent_cached', 'Cached Detail Agent'), version: 2, system: 'Active Prompt' };
  const archivedAgent = { ...activeAgent, archived_at: '2026-08-03T00:00:00Z', updated_at: '2026-08-03T00:00:00Z' };
  let archived = false;
  let agentListCalls = 0;

  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname === '/v1/agents/agent_cached/archive' && init?.method === 'POST') {
      archived = true;
      return Response.json(archivedAgent);
    }
    if (url.pathname === '/v1/agents/agent_cached/versions') {
      return Response.json({ data: [archived ? archivedAgent : activeAgent], next_page: null });
    }
    if (url.pathname === '/v1/agents/agent_cached') {
      return Response.json(archived ? archivedAgent : activeAgent);
    }
    if (url.pathname === '/v1/agents') {
      agentListCalls += 1;
      if (agentListCalls === 1) {
        return Response.json({ data: [activeAgent], next_page: null });
      }
      return Response.json({ error: { message: 'Refill outage' } }, { status: 500 });
    }
    return Response.json({ data: [] });
  }) as typeof fetch;

  const view = render(
    <I18nProvider initialLocale="en">
      <QueryClientProvider client={client}>
        <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
          <AgentDetailPage agentId="agent_cached" routeWorkspaceId="ws_a" />
        </WorkspaceContext.Provider>
      </QueryClientProvider>
    </I18nProvider>,
  );

  expect(await screen.findByText('Active Prompt')).toBeTruthy();
  expect(screen.getByRole('button', { name: 'Edit' }).hasAttribute('disabled')).toBe(false);

  view.rerender(
    <I18nProvider initialLocale="en">
      <QueryClientProvider client={client}>
        <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
          <AgentsResourcePage config={resourceConfigs.agents} />
        </WorkspaceContext.Provider>
      </QueryClientProvider>
    </I18nProvider>,
  );

  expect(await screen.findByText('Cached Detail Agent')).toBeTruthy();
  const row = screen.getByText('Cached Detail Agent').closest('tr')!;
  fireEvent.click(within(row).getByRole('button', { name: 'More actions' }));
  fireEvent.click(await screen.findByRole('menuitem', { name: 'Archive agent' }));
  fireEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Archive' }));
  await waitFor(() => expect(archived).toBe(true));
  expect(await screen.findByText('Refill outage')).toBeTruthy();

  view.rerender(
    <I18nProvider initialLocale="en">
      <QueryClientProvider client={client}>
        <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
          <AgentDetailPage agentId="agent_cached" routeWorkspaceId="ws_a" />
        </WorkspaceContext.Provider>
      </QueryClientProvider>
    </I18nProvider>,
  );

  expect(await screen.findByText('Archived')).toBeTruthy();
  expect(screen.getByRole('button', { name: 'Edit' }).hasAttribute('disabled')).toBe(true);
  fireEvent.click(screen.getByRole('button', { name: 'More actions' }));
  expect((await screen.findByRole('menuitem', { name: 'Start session' })).getAttribute('aria-disabled')).toBe('true');
  expect(screen.getByRole('menuitem', { name: 'Create deployment' }).getAttribute('aria-disabled')).toBe('true');
});

test('deleting sole row on page 3 with delayed refill steps cleanly to page 2 without fetching page 1', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/ws_a/sessions');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  const page1 = Array.from({ length: 15 }, (_, idx) => makeSession(`sesn_${idx + 1}`, `Session ${idx + 1}`, 'agent_1'));
  const page2 = Array.from({ length: 15 }, (_, idx) =>
    makeSession(`sesn_${idx + 16}`, `Session ${idx + 16}`, 'agent_1'),
  );
  const page3 = [makeSession('sesn_31', 'Session 31', 'agent_1')];
  let deleted = false;
  const postDeleteCursors: Array<string | null> = [];

  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname.includes('/sessions/sesn_31') && init?.method === 'DELETE') {
      deleted = true;
      return new Response(null, { status: 204 });
    }
    if (url.pathname.includes('/sessions')) {
      const page = url.searchParams.get('page');
      if (deleted) {
        postDeleteCursors.push(page);
        await new Promise((resolve) => setTimeout(resolve, 90));
      }
      if (!page) {
        return Response.json({ data: page1, next_page: 'cursor_2', total_count: deleted ? 30 : 31 });
      }
      if (page === 'cursor_2') {
        return Response.json({ data: page2, next_page: deleted ? null : 'cursor_3', total_count: deleted ? 30 : 31 });
      }
      return Response.json({ data: deleted ? [] : page3, next_page: null, total_count: deleted ? 30 : 31 });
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

  expect(await screen.findByText('Session 1')).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Next page' }));
  expect(await screen.findByText('Session 16')).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Next page' }));
  expect(await screen.findByText('Session 31')).toBeTruthy();

  const row = screen.getByText('Session 31').closest('tr')!;
  fireEvent.click(within(row).getByRole('button', { name: 'More actions' }));
  fireEvent.click(await screen.findByRole('menuitem', { name: 'Delete session' }));
  fireEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Delete' }));

  expect(await screen.findByText('Session 16')).toBeTruthy();
  expect(postDeleteCursors).toEqual(['cursor_3', 'cursor_2']);
});

test('title polling continues after a delete with a delayed identical refill until generated title arrives', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/ws_a/sessions');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  const now = new Date().toISOString();
  const dropRow = { ...makeSession('sesn_drop', 'Drop Me', 'agent_1'), created_at: now, updated_at: now };
  const untitledRow = { ...makeSession('sesn_keep', '', 'agent_1'), title: null, created_at: now, updated_at: now };
  let deleted = false;
  let postDeleteFetches = 0;
  let resolveDelayedRefill: ((response: Response) => void) | null = null;

  globalThis.fetch = ((input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname.includes('/sessions/sesn_drop') && init?.method === 'DELETE') {
      deleted = true;
      return Promise.resolve(new Response(null, { status: 204 }));
    }
    if (url.pathname.includes('/sessions')) {
      if (!deleted) {
        return Promise.resolve(Response.json({ data: [dropRow, untitledRow], next_page: null }));
      }
      postDeleteFetches += 1;
      if (postDeleteFetches === 1) {
        return new Promise<Response>((resolve) => {
          resolveDelayedRefill = resolve;
        });
      }
      return Promise.resolve(
        Response.json({
          data: [{ ...untitledRow, title: 'Generated After Delete' }],
          next_page: null,
        }),
      );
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

  expect(await screen.findByText('Drop Me')).toBeTruthy();
  const row = screen.getByText('Drop Me').closest('tr')!;
  fireEvent.click(within(row).getByRole('button', { name: 'More actions' }));
  fireEvent.click(await screen.findByRole('menuitem', { name: 'Delete session' }));
  fireEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Delete' }));

  await waitFor(() => expect(resolveDelayedRefill).not.toBeNull());
  expect(screen.queryByText('Drop Me')).toBeNull();
  expect(screen.getByText('sesn_keep')).toBeTruthy();

  await act(async () => {
    resolveDelayedRefill?.(Response.json({ data: [untitledRow], next_page: null }));
    await Promise.resolve();
  });

  await act(async () => {
    document.dispatchEvent(new window.Event('visibilitychange'));
  });
  expect(await screen.findByText('Generated After Delete')).toBeTruthy();
});

test('pausing a deployment on All view invalidates cached Paused filter so returning to Paused shows it', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/ws_a/deployments');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  let paused = false;

  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname === '/v1/deployments/dep_pause/pause' && init?.method === 'POST') {
      paused = true;
      return Response.json({ ...makeDeployment('dep_pause', 'Pause Target', 'agent_1'), status: 'paused' });
    }
    if (url.pathname === '/v1/deployments') {
      const status = url.searchParams.get('status');
      const current = {
        ...makeDeployment('dep_pause', 'Pause Target', 'agent_1'),
        status: paused ? 'paused' : 'active',
      };
      if (status === 'paused') {
        return Response.json({ data: paused ? [current] : [], next_page: null });
      }
      return Response.json({ data: [current], next_page: null });
    }
    return Response.json({ data: [] });
  }) as typeof fetch;

  render(
    <I18nProvider initialLocale="en">
      <QueryClientProvider client={client}>
        <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
          <ManagedEntitiesPage config={resourceConfigs.deployments} />
        </WorkspaceContext.Provider>
      </QueryClientProvider>
    </I18nProvider>,
  );

  expect(await screen.findByText('Pause Target')).toBeTruthy();

  fireEvent.click(screen.getByRole('combobox', { name: 'Status All' }));
  fireEvent.click(await screen.findByRole('option', { name: 'Paused' }));
  await waitFor(() => expect(screen.queryByText('Pause Target')).toBeNull());

  fireEvent.click(screen.getByRole('combobox', { name: 'Status Paused' }));
  fireEvent.click(await screen.findByRole('option', { name: 'All' }));
  expect(await screen.findByText('Pause Target')).toBeTruthy();

  const row = screen.getByText('Pause Target').closest('tr')!;
  fireEvent.click(within(row).getByRole('button', { name: 'More actions' }));
  fireEvent.click(await screen.findByRole('menuitem', { name: 'Pause deployment' }));
  await waitFor(() => expect(paused).toBe(true));

  fireEvent.click(screen.getByRole('combobox', { name: 'Status All' }));
  fireEvent.click(await screen.findByRole('option', { name: 'Paused' }));
  expect(await screen.findByText('Pause Target')).toBeTruthy();
});

test('reopening file picker after loading 4 pages only refreshes page 1 and resets cursors when page 1 changes', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/ws_a/sessions');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  let pageOneMutated = false;
  const requestedAfterIds: Array<string | null> = [];
  const makeFile = (id: string, filename: string) => ({
    id,
    type: 'file',
    filename,
    mime_type: 'text/plain',
    size_bytes: 128,
    created_at: '2026-08-01T10:00:00Z',
    downloadable: true,
  });

  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname === '/v1/files') {
      const afterId = url.searchParams.get('after_id');
      requestedAfterIds.push(afterId);
      if (!afterId) {
        return Response.json({
          data: pageOneMutated
            ? [makeFile('file_new', 'fresh.txt'), makeFile('file_1', 'page1.txt')]
            : [makeFile('file_1', 'page1.txt')],
          has_more: true,
          last_id: 'file_1',
        });
      }
      if (afterId === 'file_1') {
        return Response.json({ data: [makeFile('file_2', 'page2.txt')], has_more: true, last_id: 'file_2' });
      }
      if (afterId === 'file_2') {
        return Response.json({ data: [makeFile('file_3', 'page3.txt')], has_more: true, last_id: 'file_3' });
      }
      return Response.json({ data: [makeFile('file_4', 'page4.txt')], has_more: false, last_id: 'file_4' });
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

  await waitFor(() => expect(requestedAfterIds).toEqual([null]));
  const trigger = document.querySelector<HTMLButtonElement>('[data-slot="combobox-trigger"]')!;
  fireEvent.click(trigger);
  expect(await screen.findByText(/page1\.txt/)).toBeTruthy();

  fireEvent.click(screen.getByRole('button', { name: 'Load more' }));
  expect(await screen.findByText(/page2\.txt/)).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Load more' }));
  expect(await screen.findByText(/page3\.txt/)).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Load more' }));
  expect(await screen.findByText(/page4\.txt/)).toBeTruthy();

  const input = screen.getByRole('combobox', { name: 'File ID' });
  fireEvent.keyDown(input, { key: 'Escape' });
  requestedAfterIds.length = 0;

  fireEvent.click(trigger);
  await waitFor(() => expect(requestedAfterIds).toEqual([null]));
  expect(await screen.findByText(/page4\.txt/)).toBeTruthy();

  fireEvent.keyDown(input, { key: 'Escape' });
  requestedAfterIds.length = 0;
  pageOneMutated = true;

  fireEvent.click(trigger);
  expect(await screen.findByText(/fresh\.txt/)).toBeTruthy();
  expect(requestedAfterIds).toEqual([null]);
  expect(screen.queryByText(/page4\.txt/)).toBeNull();
});

test('failing refresh on cached rows and failing next-page pagination both surface error with Retry', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/ws_a/agents');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  let page1Attempts = 0;
  let page2Attempts = 0;

  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname === '/v1/agents') {
      const page = url.searchParams.get('page');
      if (!page) {
        page1Attempts += 1;
        if (page1Attempts === 2) {
          return Response.json({ error: { message: 'Background refresh failed' } }, { status: 500 });
        }
        return Response.json({
          data: [makeAgent('agent_p1', 'Cached Page One')],
          next_page: 'cursor_p2',
          total_count: 30,
        });
      }
      page2Attempts += 1;
      if (page2Attempts === 1) {
        return Response.json({ error: { message: 'Page 2 failed' } }, { status: 500 });
      }
      return Response.json({
        data: [makeAgent('agent_p2', 'Recovered Page Two')],
        next_page: null,
        total_count: 30,
      });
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

  expect(await screen.findByText('Cached Page One')).toBeTruthy();
  await act(async () => {
    await client.refetchQueries();
  });
  expect(await screen.findByText('Background refresh failed')).toBeTruthy();
  expect(screen.getByText('Cached Page One')).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
  await waitFor(() => expect(screen.queryByText('Background refresh failed')).toBeNull());

  fireEvent.click(screen.getByRole('button', { name: 'Next page' }));
  expect(await screen.findByText('Page 2 failed')).toBeTruthy();
  expect(screen.getByText('Cached Page One')).toBeTruthy();
  expect(screen.getByRole('button', { name: 'Next page' }).hasAttribute('disabled')).toBe(true);
  fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
  expect(await screen.findByText('Recovered Page Two')).toBeTruthy();
});

test('held agent Sessions tab refresh resolving after session detail delete cannot resurrect deleted session', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/ws_a/agents/agent_tab?tab=sessions');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  const agent = makeAgent('agent_tab', 'Tab Agent');
  const targetSession = makeSession('sesn_tab_del', 'Agent Tab Target', 'agent_tab');
  let deleted = false;
  let tabSessionCalls = 0;
  let resolveHeldTabRefresh: ((response: Response) => void) | null = null;

  globalThis.fetch = ((input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname.includes('/sessions/sesn_tab_del') && init?.method === 'DELETE') {
      deleted = true;
      return Promise.resolve(new Response(null, { status: 204 }));
    }
    if (url.pathname === '/v1/sessions/sesn_tab_del') {
      return Promise.resolve(Response.json(targetSession));
    }
    if (
      url.pathname.includes('/sessions/sesn_tab_del/events') ||
      url.pathname.includes('/sessions/sesn_tab_del/threads')
    ) {
      return Promise.resolve(Response.json({ data: [], next_page: null }));
    }
    if (url.pathname === '/v1/agents/agent_tab/versions') {
      return Promise.resolve(Response.json({ data: [agent], next_page: null }));
    }
    if (url.pathname === '/v1/agents/agent_tab') {
      return Promise.resolve(Response.json(agent));
    }
    if (url.pathname === '/v1/sessions' && url.searchParams.get('agent_id') === 'agent_tab') {
      tabSessionCalls += 1;
      if (tabSessionCalls === 1) {
        return Promise.resolve(Response.json({ data: [targetSession], next_page: null }));
      }
      if (tabSessionCalls === 2) {
        return new Promise<Response>((resolve) => {
          resolveHeldTabRefresh = resolve;
        });
      }
      return Promise.resolve(Response.json({ data: deleted ? [] : [targetSession], next_page: null }));
    }
    return Promise.resolve(Response.json({ data: [] }));
  }) as typeof fetch;

  const view = render(
    <I18nProvider initialLocale="en">
      <QueryClientProvider client={client}>
        <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
          <AgentDetailPage agentId="agent_tab" routeWorkspaceId="ws_a" />
        </WorkspaceContext.Provider>
      </QueryClientProvider>
    </I18nProvider>,
  );

  expect(await screen.findByText('Agent Tab Target')).toBeTruthy();
  void client.refetchQueries({ queryKey: ['managed-agents', 'agent-detail-sessions', 'ws_a', 'agent_tab'] });
  await waitFor(() => expect(resolveHeldTabRefresh).not.toBeNull());

  const history = createBrowserHistory({ window });
  const rootRoute = createRootRoute({
    component: () => <SessionDetailPage config={resourceConfigs.sessions} sessionId="sesn_tab_del" />,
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

  await act(async () => {
    resolveHeldTabRefresh?.(Response.json({ data: [targetSession], next_page: null }));
    await Promise.resolve();
  });

  view.rerender(
    <I18nProvider initialLocale="en">
      <QueryClientProvider client={client}>
        <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
          <AgentDetailPage agentId="agent_tab" routeWorkspaceId="ws_a" />
        </WorkspaceContext.Provider>
      </QueryClientProvider>
    </I18nProvider>,
  );

  await waitFor(() => expect(screen.queryByText('Agent Tab Target')).toBeNull());
});

test('deleting one of two sessions with HTTP 500 refill shows Retry banner beside surviving row and clears cached All filter', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/ws_a/sessions');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  const keepRow = makeSession('sesn_survive', 'Surviving Session', 'agent_1');
  const delRow = makeSession('sesn_del_fail', 'Delete Fail Refill Target', 'agent_1');
  let deleted = false;
  let failNextRefill = true;

  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname.includes('/sessions/sesn_del_fail') && init?.method === 'DELETE') {
      deleted = true;
      return new Response(null, { status: 204 });
    }
    if (url.pathname.includes('/sessions')) {
      if (deleted && failNextRefill) {
        failNextRefill = false;
        return Response.json({ error: { message: 'Post-delete refill failed' } }, { status: 500 });
      }
      return Response.json({
        data: deleted ? [keepRow] : [keepRow, delRow],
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

  expect(await screen.findByText('Delete Fail Refill Target')).toBeTruthy();

  fireEvent.click(screen.getByRole('combobox', { name: 'Status Active' }));
  fireEvent.click(await screen.findByRole('option', { name: 'All' }));
  expect(await screen.findByText('Delete Fail Refill Target')).toBeTruthy();

  fireEvent.click(screen.getByRole('combobox', { name: 'Status All' }));
  fireEvent.click(await screen.findByRole('option', { name: 'Active' }));
  expect(await screen.findByText('Delete Fail Refill Target')).toBeTruthy();

  const row = screen.getByText('Delete Fail Refill Target').closest('tr')!;
  fireEvent.click(within(row).getByRole('button', { name: 'More actions' }));
  fireEvent.click(await screen.findByRole('menuitem', { name: 'Delete session' }));
  fireEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Delete' }));

  expect(await screen.findByText('Post-delete refill failed')).toBeTruthy();
  expect(screen.getByText('Surviving Session')).toBeTruthy();
  expect(screen.getByRole('button', { name: 'Retry' })).toBeTruthy();

  fireEvent.click(screen.getByRole('combobox', { name: 'Status Active' }));
  fireEvent.click(await screen.findByRole('option', { name: 'All' }));
  expect(await screen.findByText('Surviving Session')).toBeTruthy();
  expect(screen.queryByText('Delete Fail Refill Target')).toBeNull();
});

test('held empty Paused GET resolving after pausing deployment on All view cannot overwrite stale flag', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/ws_a/deployments');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  let paused = false;
  let pausedGets = 0;
  let resolveHeldPaused: ((response: Response) => void) | null = null;

  globalThis.fetch = ((input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname === '/v1/deployments/dep_hold/pause' && init?.method === 'POST') {
      paused = true;
      return Promise.resolve(
        Response.json({ ...makeDeployment('dep_hold', 'Held Pause Target', 'agent_1'), status: 'paused' }),
      );
    }
    if (url.pathname === '/v1/deployments') {
      const status = url.searchParams.get('status');
      const current = {
        ...makeDeployment('dep_hold', 'Held Pause Target', 'agent_1'),
        status: paused ? 'paused' : 'active',
      };
      if (status === 'paused') {
        pausedGets += 1;
        if (pausedGets === 1) {
          return new Promise<Response>((resolve) => {
            resolveHeldPaused = resolve;
          });
        }
        return Promise.resolve(Response.json({ data: paused ? [current] : [], next_page: null }));
      }
      return Promise.resolve(Response.json({ data: [current], next_page: null }));
    }
    return Promise.resolve(Response.json({ data: [] }));
  }) as typeof fetch;

  render(
    <I18nProvider initialLocale="en">
      <QueryClientProvider client={client}>
        <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
          <ManagedEntitiesPage config={resourceConfigs.deployments} />
        </WorkspaceContext.Provider>
      </QueryClientProvider>
    </I18nProvider>,
  );

  expect(await screen.findByText('Held Pause Target')).toBeTruthy();

  fireEvent.click(screen.getByRole('combobox', { name: 'Status All' }));
  fireEvent.click(await screen.findByRole('option', { name: 'Paused' }));
  await waitFor(() => expect(resolveHeldPaused).not.toBeNull());

  fireEvent.click(screen.getByRole('combobox', { name: 'Status Paused' }));
  fireEvent.click(await screen.findByRole('option', { name: 'All' }));
  expect(await screen.findByText('Held Pause Target')).toBeTruthy();

  const row = screen.getByText('Held Pause Target').closest('tr')!;
  fireEvent.click(within(row).getByRole('button', { name: 'More actions' }));
  fireEvent.click(await screen.findByRole('menuitem', { name: 'Pause deployment' }));
  await waitFor(() => expect(paused).toBe(true));

  await act(async () => {
    resolveHeldPaused?.(Response.json({ data: [], next_page: null }));
    await Promise.resolve();
  });

  fireEvent.click(screen.getByRole('combobox', { name: 'Status All' }));
  fireEvent.click(await screen.findByRole('option', { name: 'Paused' }));
  expect(await screen.findByText('Held Pause Target')).toBeTruthy();
  expect(pausedGets).toBe(2);
});

test('file picker disables and guards Load more while page-1 reopen refresh is in flight across both response orders', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/ws_a/sessions');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  let page1Calls = 0;
  let resolveReopenRefresh: ((response: Response) => void) | null = null;
  let resolveHeldNextPage: ((response: Response) => void) | null = null;
  const afterIdsRequested: Array<string | null> = [];
  const makeFile = (id: string, filename: string) => ({
    id,
    type: 'file',
    filename,
    mime_type: 'text/plain',
    size_bytes: 128,
    created_at: '2026-08-01T10:00:00Z',
    downloadable: true,
  });

  globalThis.fetch = ((input: RequestInfo | URL) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname === '/v1/files') {
      const afterId = url.searchParams.get('after_id');
      afterIdsRequested.push(afterId);
      if (!afterId) {
        page1Calls += 1;
        if (page1Calls === 1) {
          return Promise.resolve(
            Response.json({ data: [makeFile('file_old', 'old.txt')], has_more: true, last_id: 'cursor_old' }),
          );
        }
        if (page1Calls === 2) {
          return new Promise<Response>((resolve) => {
            resolveReopenRefresh = resolve;
          });
        }
        return Promise.resolve(
          Response.json({ data: [makeFile('file_latest', 'latest.txt')], has_more: true, last_id: 'cursor_latest' }),
        );
      }
      if (afterId === 'cursor_new') {
        return new Promise<Response>((resolve) => {
          resolveHeldNextPage = resolve;
        });
      }
      return Promise.resolve(Response.json({ data: [makeFile('file_p2', 'page2.txt')], has_more: false }));
    }
    return Promise.resolve(Response.json({ data: [] }));
  }) as typeof fetch;

  render(
    <I18nProvider initialLocale="en">
      <QueryClientProvider client={client}>
        <SessionFileResourcesField workspaceId="ws_a" resources={[{ fileId: '', mountPath: '' }]} onChange={() => {}} />
      </QueryClientProvider>
    </I18nProvider>,
  );

  await waitFor(() => expect(page1Calls).toBe(1));
  const trigger = document.querySelector<HTMLButtonElement>('[data-slot="combobox-trigger"]')!;
  const input = screen.getByRole('combobox', { name: 'File ID' });

  fireEvent.click(trigger);
  await waitFor(() => expect(resolveReopenRefresh).not.toBeNull());
  const loadMoreButton = screen.getByRole('button', { name: 'Load more' });
  expect(loadMoreButton.hasAttribute('disabled')).toBe(true);
  fireEvent.click(loadMoreButton);
  expect(afterIdsRequested).toEqual([null, null]);

  await act(async () => {
    resolveReopenRefresh?.(
      Response.json({ data: [makeFile('file_fresh', 'fresh.txt')], has_more: true, last_id: 'cursor_new' }),
    );
    await Promise.resolve();
  });
  expect(await screen.findByText(/fresh\.txt/)).toBeTruthy();
  await waitFor(() => expect(screen.getByRole('button', { name: 'Load more' }).hasAttribute('disabled')).toBe(false));

  fireEvent.click(screen.getByRole('button', { name: 'Load more' }));
  await waitFor(() => expect(resolveHeldNextPage).not.toBeNull());
  expect(afterIdsRequested[afterIdsRequested.length - 1]).toBe('cursor_new');

  fireEvent.keyDown(input, { key: 'Escape' });
  fireEvent.click(trigger);
  expect(await screen.findByText(/latest\.txt/)).toBeTruthy();

  await act(async () => {
    resolveHeldNextPage?.(Response.json({ data: [makeFile('file_stale_p2', 'stale-p2.txt')], has_more: false }));
    await Promise.resolve();
  });
  expect(screen.getByText(/latest\.txt/)).toBeTruthy();
  expect(screen.queryByText(/stale-p2\.txt/)).toBeNull();
});

test('clicking Retry on Sessions page 2 retries page 2 without resetting to page 1', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/ws_a/sessions');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  let page2Calls = 0;
  const retryCursors: Array<string | null> = [];
  let recordCursors = false;

  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname.includes('/sessions')) {
      const page = url.searchParams.get('page');
      if (recordCursors) {
        retryCursors.push(page);
      }
      if (!page) {
        return Response.json({
          data: [makeSession('sesn_p1', 'Page One Session', 'agent_1')],
          next_page: 'cursor_p2',
          total_count: 30,
        });
      }
      page2Calls += 1;
      if (page2Calls === 2) {
        return Response.json({ error: { message: 'Page 2 refresh failed' } }, { status: 500 });
      }
      return Response.json({
        data: [makeSession('sesn_p2', page2Calls >= 3 ? 'Page Two Recovered' : 'Page Two Session', 'agent_1')],
        next_page: null,
        total_count: 30,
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
  fireEvent.click(screen.getByRole('button', { name: 'Next page' }));
  expect(await screen.findByText('Page Two Session')).toBeTruthy();

  fireEvent.click(screen.getByRole('button', { name: 'Refresh' }));
  expect(await screen.findByText('Page 2 refresh failed')).toBeTruthy();
  expect(screen.getByText('Page Two Session')).toBeTruthy();

  recordCursors = true;
  fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
  expect(await screen.findByText('Page Two Recovered')).toBeTruthy();
  expect(retryCursors).toEqual(['cursor_p2']);
});

test('switching Active to Paused while pause is in flight refetches Paused in both completion orders', async () => {
  for (const order of ['pause-first', 'paused-get-first'] as const) {
    cleanup();
    resetTestDom('https://oma.duck.ai/workspaces/ws_a/deployments');
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    clients.push(client);
    let paused = false;
    let pausedGets = 0;
    let resolvePause: ((response: Response) => void) | null = null;
    let resolveFirstPausedGet: ((response: Response) => void) | null = null;

    globalThis.fetch = ((input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(String(input), 'https://oma.duck.ai');
      if (url.pathname === '/v1/deployments/dep_inflight/pause' && init?.method === 'POST') {
        return new Promise<Response>((resolve) => {
          resolvePause = (response) => {
            paused = true;
            resolve(response);
          };
        });
      }
      if (url.pathname === '/v1/deployments') {
        const status = url.searchParams.get('status');
        const current = {
          ...makeDeployment('dep_inflight', `Inflight Pause ${order}`, 'agent_1'),
          status: paused ? 'paused' : 'active',
        };
        if (status === 'paused') {
          pausedGets += 1;
          if (pausedGets === 1) {
            return new Promise<Response>((resolve) => {
              resolveFirstPausedGet = resolve;
            });
          }
          return Promise.resolve(Response.json({ data: paused ? [current] : [], next_page: null }));
        }
        if (status === 'active') {
          return Promise.resolve(Response.json({ data: paused ? [] : [current], next_page: null }));
        }
        return Promise.resolve(Response.json({ data: [current], next_page: null }));
      }
      return Promise.resolve(Response.json({ data: [] }));
    }) as typeof fetch;

    render(
      <I18nProvider initialLocale="en">
        <QueryClientProvider client={client}>
          <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
            <ManagedEntitiesPage config={resourceConfigs.deployments} />
          </WorkspaceContext.Provider>
        </QueryClientProvider>
      </I18nProvider>,
    );

    expect(await screen.findByText(`Inflight Pause ${order}`)).toBeTruthy();
    fireEvent.click(screen.getByRole('combobox', { name: 'Status All' }));
    fireEvent.click(await screen.findByRole('option', { name: 'Active' }));
    expect(await screen.findByText(`Inflight Pause ${order}`)).toBeTruthy();

    const row = screen.getByText(`Inflight Pause ${order}`).closest('tr')!;
    fireEvent.click(within(row).getByRole('button', { name: 'More actions' }));
    fireEvent.click(await screen.findByRole('menuitem', { name: 'Pause deployment' }));
    await waitFor(() => expect(resolvePause).not.toBeNull());

    fireEvent.click(screen.getByRole('combobox', { name: 'Status Active' }));
    fireEvent.click(await screen.findByRole('option', { name: 'Paused' }));
    await waitFor(() => expect(resolveFirstPausedGet).not.toBeNull());

    const pausedPayload = {
      ...makeDeployment('dep_inflight', `Inflight Pause ${order}`, 'agent_1'),
      status: 'paused',
    };
    if (order === 'pause-first') {
      await act(async () => {
        resolvePause?.(Response.json(pausedPayload));
        await Promise.resolve();
      });
      await act(async () => {
        resolveFirstPausedGet?.(Response.json({ data: [], next_page: null }));
        await Promise.resolve();
      });
    } else {
      await act(async () => {
        resolveFirstPausedGet?.(Response.json({ data: [], next_page: null }));
        await Promise.resolve();
      });
      await act(async () => {
        resolvePause?.(Response.json(pausedPayload));
        await Promise.resolve();
      });
    }

    expect(await screen.findByText(`Inflight Pause ${order}`)).toBeTruthy();
    expect(pausedGets).toBe(2);
  }
});

test('row delete on restored page 1 after page 2 failure disables Previous and refills page 1 instead of failed page 2', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/ws_a/sessions');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  const page1Rows = Array.from({ length: 15 }, (_, idx) =>
    makeSession(`sesn_r_${idx + 1}`, `Restored Row ${idx + 1}`, 'agent_1'),
  );
  let deleted = false;
  const postDeleteCursors: Array<string | null> = [];

  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname.includes('/sessions/sesn_r_1') && init?.method === 'DELETE') {
      deleted = true;
      return new Response(null, { status: 204 });
    }
    if (url.pathname.includes('/sessions')) {
      const page = url.searchParams.get('page');
      if (deleted) {
        postDeleteCursors.push(page);
      }
      if (page === 'cursor_p2') {
        return Response.json({ error: { message: 'Page 2 broken' } }, { status: 500 });
      }
      return Response.json({
        data: deleted ? page1Rows.slice(1) : page1Rows,
        next_page: deleted ? null : 'cursor_p2',
        total_count: deleted ? 14 : 30,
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

  expect(await screen.findByText('Restored Row 1')).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Next page' }));
  expect(await screen.findByText('Page 2 broken')).toBeTruthy();
  expect(screen.getByText('Restored Row 1')).toBeTruthy();
  expect(screen.getByRole('button', { name: 'Previous page' }).hasAttribute('disabled')).toBe(true);

  const row = screen.getByText('Restored Row 1').closest('tr')!;
  fireEvent.click(within(row).getByRole('button', { name: 'More actions' }));
  fireEvent.click(await screen.findByRole('menuitem', { name: 'Delete session' }));
  fireEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Delete' }));

  await waitFor(() => expect(screen.queryByText('Restored Row 1')).toBeNull());
  expect(screen.getByText('Restored Row 2')).toBeTruthy();
  expect(screen.getByText('Restored Row 15')).toBeTruthy();
  await waitFor(() => expect(postDeleteCursors).toEqual([null]));
});

test('switching from Active with failed page 2 to Terminated with held GET never leaks Active rows', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/ws_a/sessions');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  let resolveTerminated: ((response: Response) => void) | null = null;

  globalThis.fetch = ((input: RequestInfo | URL) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname.includes('/sessions')) {
      const statuses = url.searchParams.getAll('statuses[]');
      if (statuses.includes('terminated')) {
        return new Promise<Response>((resolve) => {
          resolveTerminated = resolve;
        });
      }
      if (url.searchParams.get('page') === 'cursor_p2') {
        return Promise.resolve(Response.json({ error: { message: 'Active page 2 failed' } }, { status: 500 }));
      }
      return Promise.resolve(
        Response.json({
          data: [makeSession('sesn_active_idle', 'Active Idle Row', 'agent_1')],
          next_page: 'cursor_p2',
          total_count: 30,
        }),
      );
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

  expect(await screen.findByText('Active Idle Row')).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Next page' }));
  expect(await screen.findByText('Active page 2 failed')).toBeTruthy();

  fireEvent.click(screen.getByRole('combobox', { name: 'Status Active' }));
  fireEvent.click(await screen.findByRole('option', { name: 'Terminated' }));
  await waitFor(() => expect(resolveTerminated).not.toBeNull());
  expect(screen.queryByText('Active Idle Row')).toBeNull();

  resolveTerminated?.(
    Response.json({
      data: [{ ...makeSession('sesn_term', 'Terminated Row', 'agent_1'), status: 'terminated' }],
      next_page: null,
    }),
  );
  expect(await screen.findByText('Terminated Row')).toBeTruthy();
});

test('unmounted file picker held first-page refresh cannot overwrite a newly mounted picker in the same workspace', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/ws_a/sessions');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  let calls = 0;
  let resolveOldReopen: ((response: Response) => void) | null = null;
  let abortedSignals = 0;
  const makeFile = (id: string, filename: string) => ({
    id,
    type: 'file',
    filename,
    mime_type: 'text/plain',
    size_bytes: 64,
    created_at: '2026-08-01T10:00:00Z',
    downloadable: true,
  });

  globalThis.fetch = ((input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname === '/v1/files') {
      calls += 1;
      if (calls === 1) {
        return Promise.resolve(Response.json({ data: [makeFile('file_1', 'initial.txt')], has_more: false }));
      }
      if (calls === 2) {
        init?.signal?.addEventListener('abort', () => {
          abortedSignals += 1;
        });
        return new Promise<Response>((resolve) => {
          resolveOldReopen = resolve;
        });
      }
      return Promise.resolve(Response.json({ data: [makeFile('file_2', 'latest.txt')], has_more: false }));
    }
    return Promise.resolve(Response.json({ data: [] }));
  }) as typeof fetch;

  const firstView = render(
    <I18nProvider initialLocale="en">
      <QueryClientProvider client={client}>
        <SessionFileResourcesField workspaceId="ws_a" resources={[{ fileId: '', mountPath: '' }]} onChange={() => {}} />
      </QueryClientProvider>
    </I18nProvider>,
  );

  await waitFor(() => expect(calls).toBe(1));
  const trigger1 = document.querySelector<HTMLButtonElement>('[data-slot="combobox-trigger"]')!;
  fireEvent.click(trigger1);
  await waitFor(() => expect(resolveOldReopen).not.toBeNull());

  firstView.unmount();
  expect(abortedSignals).toBe(1);

  render(
    <I18nProvider initialLocale="en">
      <QueryClientProvider client={client}>
        <SessionFileResourcesField workspaceId="ws_a" resources={[{ fileId: '', mountPath: '' }]} onChange={() => {}} />
      </QueryClientProvider>
    </I18nProvider>,
  );

  const trigger2 = document.querySelector<HTMLButtonElement>('[data-slot="combobox-trigger"]')!;
  fireEvent.click(trigger2);
  expect(await screen.findByText(/latest\.txt/)).toBeTruthy();

  await act(async () => {
    resolveOldReopen?.(Response.json({ data: [makeFile('file_stale', 'stale-old.txt')], has_more: false }));
    await Promise.resolve();
  });

  expect(screen.getByText(/latest\.txt/)).toBeTruthy();
  expect(screen.queryByText(/stale-old\.txt/)).toBeNull();
});

test('switching from Active with agent refill error to healthy All clears refill error banner', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/ws_a/agents');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  const alpha = makeAgent('agent_alpha', 'Agent Alpha');
  const beta = makeAgent('agent_beta', 'Agent Beta');
  let archivedAlpha = false;
  let activeRefillFailedOnce = false;

  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname === '/v1/agents/agent_alpha/archive' && init?.method === 'POST') {
      archivedAlpha = true;
      return Response.json({ ...alpha, archived_at: '2026-08-03T00:00:00Z' });
    }
    if (url.pathname === '/v1/agents') {
      const includeArchived = url.searchParams.get('include_archived') === 'true';
      if (includeArchived) {
        return Response.json({
          data: [archivedAlpha ? { ...alpha, archived_at: '2026-08-03T00:00:00Z' } : alpha, beta],
          next_page: null,
        });
      }
      if (archivedAlpha && !activeRefillFailedOnce) {
        activeRefillFailedOnce = true;
        return Response.json({ error: { message: 'Refill outage' } }, { status: 500 });
      }
      return Response.json({ data: archivedAlpha ? [beta] : [alpha, beta], next_page: null });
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

  expect(await screen.findByText('Agent Alpha')).toBeTruthy();
  const row = screen.getByText('Agent Alpha').closest('tr')!;
  fireEvent.click(within(row).getByRole('button', { name: 'More actions' }));
  fireEvent.click(await screen.findByRole('menuitem', { name: 'Archive agent' }));
  fireEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Archive' }));

  expect(await screen.findByText('Refill outage')).toBeTruthy();
  expect(screen.getByText('Agent Beta')).toBeTruthy();

  fireEvent.click(screen.getByRole('combobox', { name: 'Status Active' }));
  fireEvent.click(await screen.findByRole('option', { name: 'All' }));
  expect(await screen.findByText('Agent Alpha')).toBeTruthy();
  expect(screen.getByText('Agent Beta')).toBeTruthy();
  expect(screen.queryByText('Refill outage')).toBeNull();
});

test('archiving deployment from detail page cancels held agent Deployments tab refresh and updates tab', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/ws_a/agents/agent_dep?tab=deployments');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  const agent = makeAgent('agent_dep', 'Deployment Tab Agent');
  const activeDep = makeDeployment('depl_tab', 'Tab Deployment', 'agent_dep');
  const archivedDep = { ...activeDep, archived_at: '2026-08-03T00:00:00Z', status: 'archived' };
  let archived = false;
  let tabCalls = 0;
  let resolveHeldTabRefresh: ((response: Response) => void) | null = null;

  globalThis.fetch = ((input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname === '/v1/deployments/depl_tab/archive' && init?.method === 'POST') {
      archived = true;
      return Promise.resolve(Response.json(archivedDep));
    }
    if (url.pathname === '/v1/deployments/depl_tab') {
      return Promise.resolve(Response.json(archived ? archivedDep : activeDep));
    }
    if (url.pathname === '/v1/deployments/depl_tab/runs') {
      return Promise.resolve(Response.json({ data: [], next_page: null }));
    }
    if (url.pathname === '/v1/agents/agent_dep/versions') {
      return Promise.resolve(Response.json({ data: [agent], next_page: null }));
    }
    if (url.pathname === '/v1/agents/agent_dep') {
      return Promise.resolve(Response.json(agent));
    }
    if (url.pathname === '/v1/deployments' && url.searchParams.get('agent_id') === 'agent_dep') {
      tabCalls += 1;
      if (tabCalls === 1) {
        return Promise.resolve(Response.json({ data: [activeDep], next_page: null }));
      }
      if (tabCalls === 2) {
        return new Promise<Response>((resolve) => {
          resolveHeldTabRefresh = resolve;
        });
      }
      return Promise.resolve(Response.json({ data: [archived ? archivedDep : activeDep], next_page: null }));
    }
    return Promise.resolve(Response.json({ data: [] }));
  }) as typeof fetch;

  const view = render(
    <I18nProvider initialLocale="en">
      <QueryClientProvider client={client}>
        <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
          <AgentDetailPage agentId="agent_dep" routeWorkspaceId="ws_a" />
        </WorkspaceContext.Provider>
      </QueryClientProvider>
    </I18nProvider>,
  );

  expect(await screen.findByText('Tab Deployment')).toBeTruthy();
  void client.refetchQueries({ queryKey: ['managed-agents', 'agent-detail-deployments', 'ws_a', 'agent_dep'] });
  await waitFor(() => expect(resolveHeldTabRefresh).not.toBeNull());

  view.rerender(
    <I18nProvider initialLocale="en">
      <QueryClientProvider client={client}>
        <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
          <ManagedEntityDetailPage config={resourceConfigs.deployments} entityId="depl_tab" />
        </WorkspaceContext.Provider>
      </QueryClientProvider>
    </I18nProvider>,
  );

  expect(await screen.findByRole('heading', { name: 'Tab Deployment' })).toBeTruthy();
  await act(async () => {
    fireEvent.click(screen.getByRole('button', { name: 'More actions' }));
  });
  fireEvent.click(await screen.findByRole('menuitem', { name: 'Archive' }));
  fireEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Archive' }));
  await waitFor(() => expect(archived).toBe(true));

  await act(async () => {
    resolveHeldTabRefresh?.(Response.json({ data: [activeDep], next_page: null }));
    await Promise.resolve();
  });

  view.rerender(
    <I18nProvider initialLocale="en">
      <QueryClientProvider client={client}>
        <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
          <AgentDetailPage agentId="agent_dep" routeWorkspaceId="ws_a" />
        </WorkspaceContext.Provider>
      </QueryClientProvider>
    </I18nProvider>,
  );

  expect(await screen.findByText('Tab Deployment')).toBeTruthy();
  expect(await screen.findByText('Archived')).toBeTruthy();
  expect(tabCalls).toBe(3);
});

test('visibilitychange while sessions page 2 is placeholder loading does not write page 1 rows into page 2 cache', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/ws_a/sessions');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  let page1Calls = 0;
  let resolvePage2: ((response: Response) => void) | null = null;
  const untitledRow = { ...makeSession('sesn_untitled_p1', '', 'agent_1'), title: null };
  const page2Row = makeSession('sesn_p2_real', 'Real Page Two Session', 'agent_1');

  globalThis.fetch = ((input: RequestInfo | URL) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname === '/api/console/organizations/org_1/workspaces/ws_a/sessions') {
      const page = url.searchParams.get('page');
      if (page === 'cursor_p2') {
        return new Promise<Response>((resolve) => {
          resolvePage2 = resolve;
        });
      }
      page1Calls += 1;
      return Promise.resolve(Response.json({ data: [untitledRow], next_page: 'cursor_p2', total_count: 30 }));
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

  expect(await screen.findByText('sesn_untitled_p1')).toBeTruthy();
  expect(page1Calls).toBe(1);

  fireEvent.click(screen.getByRole('button', { name: 'Next page' }));
  await waitFor(() => expect(resolvePage2).not.toBeNull());

  Object.defineProperty(document, 'visibilityState', { configurable: true, value: 'visible' });
  await act(async () => {
    document.dispatchEvent(new window.Event('visibilitychange'));
    await new Promise((resolve) => setTimeout(resolve, 20));
  });

  expect(page1Calls).toBe(1);
  const page2Query = client
    .getQueryCache()
    .getAll()
    .find((query) => query.queryKey[1] === 'entities' && query.queryKey[6] === 'cursor_p2');
  expect(page2Query?.state.data).toBeUndefined();

  await act(async () => {
    resolvePage2?.(Response.json({ data: [page2Row], next_page: null, total_count: 30 }));
    await Promise.resolve();
  });
  expect(await screen.findByText('Real Page Two Session')).toBeTruthy();
});

test('pausing a visible deployment on restored page 1 after page 2 fails updates page 1 without retrying page 2', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/ws_a/deployments');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  let page2Calls = 0;
  let paused = false;
  const page1Rows = Array.from({ length: 15 }, (_, index) =>
    makeDeployment(`depl_f_${index + 1}`, `Restored Dep ${index + 1}`, 'agent_1'),
  );

  globalThis.fetch = ((input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname === '/v1/deployments/depl_f_1/pause' && init?.method === 'POST') {
      paused = true;
      return Promise.resolve(Response.json({ ...page1Rows[0], status: 'paused' }));
    }
    if (url.pathname === '/v1/deployments') {
      if (url.searchParams.get('page') === 'cursor_p2') {
        page2Calls += 1;
        return Promise.resolve(Response.json({ error: { message: 'Page 2 unavailable' } }, { status: 500 }));
      }
      return Promise.resolve(
        Response.json({
          data: page1Rows.map((row, index) => (index === 0 && paused ? { ...row, status: 'paused' } : row)),
          next_page: 'cursor_p2',
          total_count: 30,
        }),
      );
    }
    return Promise.resolve(Response.json({ data: [] }));
  }) as typeof fetch;

  render(
    <I18nProvider initialLocale="en">
      <QueryClientProvider client={client}>
        <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
          <ManagedEntitiesPage config={resourceConfigs.deployments} />
        </WorkspaceContext.Provider>
      </QueryClientProvider>
    </I18nProvider>,
  );

  expect(await screen.findByText('Restored Dep 1')).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Next page' }));
  expect(await screen.findByText('Page 2 unavailable')).toBeTruthy();
  expect(page2Calls).toBe(1);

  const row = screen.getByText('Restored Dep 1').closest('tr')!;
  fireEvent.click(within(row).getByRole('button', { name: 'More actions' }));
  fireEvent.click(await screen.findByRole('menuitem', { name: 'Pause deployment' }));

  await waitFor(() =>
    expect(within(screen.getByText('Restored Dep 1').closest('tr')!).getByText('Paused')).toBeTruthy(),
  );
  expect(screen.queryByText('Page 2 unavailable')).toBeNull();
  expect(page2Calls).toBe(1);
  expect(screen.getByRole('button', { name: 'Next page' }).hasAttribute('disabled')).toBe(false);
});

test('archiving a deployment while page 2 is held restores page 1 and keeps pagination usable on 1 / 2', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/ws_a/deployments');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  let page2Calls = 0;
  let resolveHeldPage2: ((response: Response) => void) | null = null;
  const page1Rows = Array.from({ length: 15 }, (_, index) =>
    makeDeployment(`depl_h_${index + 1}`, `Held Dep ${index + 1}`, 'agent_1'),
  );
  const page2Row = makeDeployment('depl_h_p2', 'Held Page Two Dep', 'agent_1');

  globalThis.fetch = ((input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname === '/v1/deployments/depl_h_1/archive' && init?.method === 'POST') {
      return Promise.resolve(
        Response.json({ ...page1Rows[0], archived_at: '2026-08-03T00:00:00Z', status: 'archived' }),
      );
    }
    if (url.pathname === '/v1/deployments') {
      if (url.searchParams.get('page') === 'cursor_p2') {
        page2Calls += 1;
        if (page2Calls === 1) {
          return new Promise<Response>((resolve) => {
            resolveHeldPage2 = resolve;
          });
        }
        return Promise.resolve(Response.json({ data: [page2Row], next_page: null, total_count: 30 }));
      }
      return Promise.resolve(Response.json({ data: page1Rows, next_page: 'cursor_p2', total_count: 30 }));
    }
    return Promise.resolve(Response.json({ data: [] }));
  }) as typeof fetch;

  render(
    <I18nProvider initialLocale="en">
      <QueryClientProvider client={client}>
        <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
          <ManagedEntitiesPage config={resourceConfigs.deployments} />
        </WorkspaceContext.Provider>
      </QueryClientProvider>
    </I18nProvider>,
  );

  expect(await screen.findByText('Held Dep 1')).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Next page' }));
  await waitFor(() => expect(resolveHeldPage2).not.toBeNull());
  expect(screen.getByRole('button', { name: 'Next page' }).hasAttribute('disabled')).toBe(true);

  const row = screen.getByText('Held Dep 1').closest('tr')!;
  fireEvent.click(within(row).getByRole('button', { name: 'More actions' }));
  fireEvent.click(await screen.findByRole('menuitem', { name: 'Archive deployment' }));
  fireEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Archive' }));

  await waitFor(() => expect(within(screen.getByText('Held Dep 1').closest('tr')!).getByText('Archived')).toBeTruthy());
  expect(screen.getByRole('button', { name: 'Next page' }).hasAttribute('disabled')).toBe(false);
  expect(screen.getByRole('button', { name: 'Previous page' }).hasAttribute('disabled')).toBe(true);

  await act(async () => {
    resolveHeldPage2?.(Response.json({ data: [page2Row], next_page: null, total_count: 30 }));
    await Promise.resolve();
  });
  expect(screen.getByText('Held Dep 1')).toBeTruthy();

  fireEvent.click(screen.getByRole('button', { name: 'Next page' }));
  expect(await screen.findByText('Held Page Two Dep')).toBeTruthy();
  expect(page2Calls).toBe(2);
});

test('deleting a session while page 2 is held with failed refill retries page 1 instead of page 2', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/ws_a/sessions');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  let deleted = false;
  let page1Calls = 0;
  let resolveHeldPage2: ((response: Response) => void) | null = null;
  let recordRetries = false;
  const retryCursors: Array<string | null> = [];
  const page1Rows = Array.from({ length: 15 }, (_, index) =>
    makeSession(`sesn_h_${index + 1}`, `Held Session ${index + 1}`, 'agent_1'),
  );

  globalThis.fetch = ((input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname === '/v1/sessions/sesn_h_1' && init?.method === 'DELETE') {
      deleted = true;
      return Promise.resolve(new Response(null, { status: 204 }));
    }
    if (url.pathname === '/api/console/organizations/org_1/workspaces/ws_a/sessions') {
      const page = url.searchParams.get('page');
      if (recordRetries) {
        retryCursors.push(page);
      }
      if (page === 'cursor_p2') {
        return new Promise<Response>((resolve) => {
          resolveHeldPage2 = resolve;
        });
      }
      page1Calls += 1;
      if (deleted && page1Calls === 2) {
        return Promise.resolve(Response.json({ error: { message: 'Page 1 refill failed' } }, { status: 500 }));
      }
      return Promise.resolve(
        Response.json({
          data: deleted ? page1Rows.slice(1) : page1Rows,
          next_page: 'cursor_p2',
          total_count: deleted ? 29 : 30,
        }),
      );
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

  expect(await screen.findByText('Held Session 1')).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Next page' }));
  await waitFor(() => expect(resolveHeldPage2).not.toBeNull());

  const row = screen.getByText('Held Session 1').closest('tr')!;
  fireEvent.click(within(row).getByRole('button', { name: 'More actions' }));
  fireEvent.click(await screen.findByRole('menuitem', { name: 'Delete session' }));
  fireEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Delete' }));

  expect(await screen.findByText('Page 1 refill failed')).toBeTruthy();
  expect(screen.queryByText('Held Session 1')).toBeNull();
  expect(screen.getByText('Held Session 2')).toBeTruthy();

  recordRetries = true;
  fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
  await waitFor(() => expect(screen.queryByText('Page 1 refill failed')).toBeNull());
  expect(retryCursors).toEqual([null]);
  expect(screen.getByText('Held Session 2')).toBeTruthy();
});

test('pausing deployment in Active then unmounting and remounting on Paused refetches Paused in both response orders', async () => {
  for (const order of ['pause-first', 'paused-get-first'] as const) {
    cleanup();
    resetTestDom('https://oma.duck.ai/workspaces/ws_a/deployments');
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    clients.push(client);
    let paused = false;
    let pausedGets = 0;
    let resolvePause: ((response: Response) => void) | null = null;
    let resolveFirstPausedGet: ((response: Response) => void) | null = null;

    globalThis.fetch = ((input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(String(input), 'https://oma.duck.ai');
      if (url.pathname === '/v1/deployments/dep_remount/pause' && init?.method === 'POST') {
        return new Promise<Response>((resolve) => {
          resolvePause = (response) => {
            paused = true;
            resolve(response);
          };
        });
      }
      if (url.pathname === '/v1/deployments') {
        const status = url.searchParams.get('status');
        const current = {
          ...makeDeployment('dep_remount', `Remount Pause ${order}`, 'agent_1'),
          status: paused ? 'paused' : 'active',
        };
        if (status === 'paused') {
          pausedGets += 1;
          if (pausedGets === 1) {
            return new Promise<Response>((resolve) => {
              resolveFirstPausedGet = resolve;
            });
          }
          return Promise.resolve(Response.json({ data: paused ? [current] : [], next_page: null }));
        }
        if (status === 'active') {
          return Promise.resolve(Response.json({ data: paused ? [] : [current], next_page: null }));
        }
        return Promise.resolve(Response.json({ data: [current], next_page: null }));
      }
      return Promise.resolve(Response.json({ data: [] }));
    }) as typeof fetch;

    const firstView = render(
      <I18nProvider initialLocale="en">
        <QueryClientProvider client={client}>
          <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
            <ManagedEntitiesPage config={resourceConfigs.deployments} />
          </WorkspaceContext.Provider>
        </QueryClientProvider>
      </I18nProvider>,
    );

    expect(await screen.findByText(`Remount Pause ${order}`)).toBeTruthy();
    fireEvent.click(screen.getByRole('combobox', { name: 'Status All' }));
    fireEvent.click(await screen.findByRole('option', { name: 'Active' }));
    expect(await screen.findByText(`Remount Pause ${order}`)).toBeTruthy();

    const row = screen.getByText(`Remount Pause ${order}`).closest('tr')!;
    fireEvent.click(within(row).getByRole('button', { name: 'More actions' }));
    fireEvent.click(await screen.findByRole('menuitem', { name: 'Pause deployment' }));
    await waitFor(() => expect(resolvePause).not.toBeNull());

    firstView.unmount();

    render(
      <I18nProvider initialLocale="en">
        <QueryClientProvider client={client}>
          <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
            <ManagedEntitiesPage config={resourceConfigs.deployments} />
          </WorkspaceContext.Provider>
        </QueryClientProvider>
      </I18nProvider>,
    );

    expect(await screen.findByText(`Remount Pause ${order}`)).toBeTruthy();
    fireEvent.click(screen.getByRole('combobox', { name: 'Status All' }));
    fireEvent.click(await screen.findByRole('option', { name: 'Paused' }));
    await waitFor(() => expect(resolveFirstPausedGet).not.toBeNull());

    const pausedPayload = {
      ...makeDeployment('dep_remount', `Remount Pause ${order}`, 'agent_1'),
      status: 'paused',
    };
    if (order === 'pause-first') {
      await act(async () => {
        resolvePause?.(Response.json(pausedPayload));
        await Promise.resolve();
      });
      await act(async () => {
        resolveFirstPausedGet?.(Response.json({ data: [], next_page: null }));
        await Promise.resolve();
      });
    } else {
      await act(async () => {
        resolveFirstPausedGet?.(Response.json({ data: [], next_page: null }));
        await Promise.resolve();
      });
      await act(async () => {
        resolvePause?.(Response.json(pausedPayload));
        await Promise.resolve();
      });
    }

    expect(await screen.findByText(`Remount Pause ${order}`)).toBeTruthy();
    expect(screen.queryByText('Loading deployments...')).toBeNull();
    expect(pausedGets).toBe(2);
  }
});

test('pausing deployment on page 1 then clicking Next restores page 1 in both completion orders', async () => {
  for (const order of ['pause-first', 'page2-fails-first'] as const) {
    cleanup();
    resetTestDom('https://oma.duck.ai/workspaces/ws_a/deployments');
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    clients.push(client);
    let paused = false;
    let page2Calls = 0;
    let resolvePause: ((response: Response) => void) | null = null;
    let resolvePage2: ((response: Response) => void) | null = null;
    const page1Rows = Array.from({ length: 15 }, (_, index) =>
      makeDeployment(`depl_ord_${index + 1}`, `Order Dep ${order} ${index + 1}`, 'agent_1'),
    );
    const page2Row = makeDeployment('depl_ord_p2', `Order Page Two ${order}`, 'agent_1');

    globalThis.fetch = ((input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(String(input), 'https://oma.duck.ai');
      if (url.pathname === '/v1/deployments/depl_ord_1/pause' && init?.method === 'POST') {
        return new Promise<Response>((resolve) => {
          resolvePause = (response) => {
            paused = true;
            resolve(response);
          };
        });
      }
      if (url.pathname === '/v1/deployments') {
        if (url.searchParams.get('page') === 'cursor_p2') {
          page2Calls += 1;
          if (page2Calls === 1) {
            return new Promise<Response>((resolve) => {
              resolvePage2 = resolve;
            });
          }
          return Promise.resolve(Response.json({ data: [page2Row], next_page: null, total_count: 30 }));
        }
        return Promise.resolve(
          Response.json({
            data: page1Rows.map((row, index) => (index === 0 && paused ? { ...row, status: 'paused' } : row)),
            next_page: 'cursor_p2',
            total_count: 30,
          }),
        );
      }
      return Promise.resolve(Response.json({ data: [] }));
    }) as typeof fetch;

    render(
      <I18nProvider initialLocale="en">
        <QueryClientProvider client={client}>
          <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
            <ManagedEntitiesPage config={resourceConfigs.deployments} />
          </WorkspaceContext.Provider>
        </QueryClientProvider>
      </I18nProvider>,
    );

    expect(await screen.findByText(`Order Dep ${order} 1`)).toBeTruthy();
    const row = screen.getByText(`Order Dep ${order} 1`).closest('tr')!;
    fireEvent.click(within(row).getByRole('button', { name: 'More actions' }));
    fireEvent.click(await screen.findByRole('menuitem', { name: 'Pause deployment' }));
    await waitFor(() => expect(resolvePause).not.toBeNull());

    fireEvent.click(screen.getByRole('button', { name: 'Next page' }));
    await waitFor(() => expect(resolvePage2).not.toBeNull());

    const pausedPayload = { ...page1Rows[0], status: 'paused' };
    if (order === 'pause-first') {
      await act(async () => {
        resolvePause?.(Response.json(pausedPayload));
        await Promise.resolve();
      });
      await waitFor(() =>
        expect(within(screen.getByText(`Order Dep ${order} 1`).closest('tr')!).getByText('Paused')).toBeTruthy(),
      );
      expect(screen.getByRole('button', { name: 'Next page' }).hasAttribute('disabled')).toBe(false);
      expect(screen.getByRole('button', { name: 'Previous page' }).hasAttribute('disabled')).toBe(true);
      await act(async () => {
        resolvePage2?.(Response.json({ data: [page2Row], next_page: null, total_count: 30 }));
        await Promise.resolve();
      });
      expect(screen.getByText(`Order Dep ${order} 1`)).toBeTruthy();
      fireEvent.click(screen.getByRole('button', { name: 'Next page' }));
      expect(await screen.findByText(`Order Page Two ${order}`)).toBeTruthy();
      expect(page2Calls).toBe(2);
    } else {
      await act(async () => {
        resolvePage2?.(Response.json({ error: { message: 'Page 2 timed out' } }, { status: 500 }));
        await Promise.resolve();
      });
      expect(await screen.findByText('Page 2 timed out')).toBeTruthy();
      await act(async () => {
        resolvePause?.(Response.json(pausedPayload));
        await Promise.resolve();
      });
      await waitFor(() =>
        expect(within(screen.getByText(`Order Dep ${order} 1`).closest('tr')!).getByText('Paused')).toBeTruthy(),
      );
      expect(screen.queryByText('Page 2 timed out')).toBeNull();
      expect(screen.getByRole('button', { name: 'Next page' }).hasAttribute('disabled')).toBe(false);
      expect(page2Calls).toBe(1);
    }
  }
});

test('creating a memory store on restored page 1 after page 2 fails does not refetch failed page 2', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/ws_a/memory-stores');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  let page1Calls = 0;
  let page2Calls = 0;
  const page1Stores = Array.from({ length: 15 }, (_, index) => ({
    id: `mstr_${index + 1}`,
    type: 'memory_store',
    name: `Store ${index + 1}`,
    description: '',
    created_at: '2026-08-01T10:00:00Z',
    updated_at: '2026-08-01T10:05:00Z',
    archived_at: null,
  }));
  let createdStore: (typeof page1Stores)[number] | null = null;

  globalThis.fetch = ((input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname === '/v1/memory_stores' && init?.method === 'POST') {
      createdStore = {
        id: 'mstr_fresh',
        type: 'memory_store',
        name: 'Fresh Store',
        description: '',
        created_at: '2026-08-02T10:00:00Z',
        updated_at: '2026-08-02T10:00:00Z',
        archived_at: null,
      };
      return Promise.resolve(Response.json(createdStore, { status: 201 }));
    }
    if (url.pathname === '/v1/memory_stores') {
      if (url.searchParams.get('page') === 'cursor_p2') {
        page2Calls += 1;
        return Promise.resolve(Response.json({ error: { message: 'Memory page 2 down' } }, { status: 500 }));
      }
      page1Calls += 1;
      const rows = createdStore ? [createdStore, ...page1Stores.slice(0, 14)] : page1Stores;
      return Promise.resolve(
        Response.json({ data: rows, next_page: 'cursor_p2', total_count: createdStore ? 31 : 30 }),
      );
    }
    return Promise.resolve(Response.json({ data: [] }));
  }) as typeof fetch;

  render(
    <I18nProvider initialLocale="en">
      <QueryClientProvider client={client}>
        <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
          <ManagedEntitiesPage config={resourceConfigs['memory-stores']} />
        </WorkspaceContext.Provider>
      </QueryClientProvider>
    </I18nProvider>,
  );

  expect(await screen.findByText('Store 1')).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Next page' }));
  expect(await screen.findByText('Memory page 2 down')).toBeTruthy();
  expect(page2Calls).toBe(1);

  fireEvent.click(screen.getByRole('button', { name: 'Create memory store' }));
  const dialog = await screen.findByRole('dialog');
  fireEvent.change(within(dialog).getByLabelText(/name/i), { target: { value: 'Fresh Store' } });
  fireEvent.click(within(dialog).getByRole('button', { name: /create/i }));

  expect(await screen.findByText('Fresh Store')).toBeTruthy();
  await waitFor(() => expect(screen.queryByText('Memory page 2 down')).toBeNull());
  await waitFor(() => expect(page1Calls).toBeGreaterThanOrEqual(2));
  expect(page2Calls).toBe(1);
});

test('pausing a deployment while navigating to agent Deployments tab refreshes live tab in both response orders', async () => {
  for (const order of ['pause-first', 'tab-get-first'] as const) {
    cleanup();
    resetTestDom('https://oma.duck.ai/workspaces/ws_a/deployments');
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    clients.push(client);
    const agent = makeAgent('agent_live', 'Live Tab Agent');
    const activeDep = makeDeployment('depl_live', `Live Tab Dep ${order}`, 'agent_live');
    const pausedDep = { ...activeDep, status: 'paused' };
    let paused = false;
    let tabGets = 0;
    let resolvePause: ((response: Response) => void) | null = null;
    let resolveFirstTabGet: ((response: Response) => void) | null = null;

    globalThis.fetch = ((input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(String(input), 'https://oma.duck.ai');
      if (url.pathname === '/v1/deployments/depl_live/pause' && init?.method === 'POST') {
        return new Promise<Response>((resolve) => {
          resolvePause = (response) => {
            paused = true;
            resolve(response);
          };
        });
      }
      if (url.pathname === '/v1/agents/agent_live/versions') {
        return Promise.resolve(Response.json({ data: [agent], next_page: null }));
      }
      if (url.pathname === '/v1/agents/agent_live') {
        return Promise.resolve(Response.json(agent));
      }
      if (url.pathname === '/v1/deployments' && url.searchParams.get('agent_id') === 'agent_live') {
        tabGets += 1;
        if (tabGets === 1) {
          return new Promise<Response>((resolve) => {
            resolveFirstTabGet = resolve;
          });
        }
        return Promise.resolve(Response.json({ data: [paused ? pausedDep : activeDep], next_page: null }));
      }
      if (url.pathname === '/v1/deployments') {
        return Promise.resolve(Response.json({ data: [paused ? pausedDep : activeDep], next_page: null }));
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

    expect(await screen.findByText(`Live Tab Dep ${order}`)).toBeTruthy();
    const row = screen.getByText(`Live Tab Dep ${order}`).closest('tr')!;
    fireEvent.click(within(row).getByRole('button', { name: 'More actions' }));
    fireEvent.click(await screen.findByRole('menuitem', { name: 'Pause deployment' }));
    await waitFor(() => expect(resolvePause).not.toBeNull());

    window.history.replaceState(null, '', '/workspaces/ws_a/agents/agent_live?tab=deployments');
    view.rerender(
      <I18nProvider initialLocale="en">
        <QueryClientProvider client={client}>
          <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
            <AgentDetailPage agentId="agent_live" routeWorkspaceId="ws_a" />
          </WorkspaceContext.Provider>
        </QueryClientProvider>
      </I18nProvider>,
    );

    await waitFor(() => expect(resolveFirstTabGet).not.toBeNull());

    if (order === 'pause-first') {
      await act(async () => {
        resolvePause?.(Response.json(pausedDep));
        await Promise.resolve();
      });
      await act(async () => {
        resolveFirstTabGet?.(Response.json({ data: [activeDep], next_page: null }));
        await Promise.resolve();
      });
    } else {
      await act(async () => {
        resolveFirstTabGet?.(Response.json({ data: [activeDep], next_page: null }));
        await Promise.resolve();
      });
      expect(await screen.findByText(`Live Tab Dep ${order}`)).toBeTruthy();
      await act(async () => {
        resolvePause?.(Response.json(pausedDep));
        await Promise.resolve();
      });
    }

    expect(await screen.findByText(`Live Tab Dep ${order}`)).toBeTruthy();
    expect(await screen.findByText('Paused')).toBeTruthy();
    expect(screen.queryByText('Loading deployments...')).toBeNull();
    expect(tabGets).toBe(2);
  }
});

test('archiving deployment moved from agent A to B patches returned deployment and refreshes B open tab and cached pages in both orders', async () => {
  for (const order of ['archive-first', 'tab-get-first'] as const) {
    cleanup();
    resetTestDom('https://oma.duck.ai/workspaces/ws_a/deployments');
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    clients.push(client);
    const agentA = makeAgent('agent_a', 'Agent Alpha');
    const agentB = makeAgent('agent_b', 'Agent Beta');
    const depUnderA = makeDeployment('depl_moved', `Moved Dep ${order}`, 'agent_a');
    const archivedUnderB = {
      ...makeDeployment('depl_moved', `Moved Dep ${order}`, 'agent_b'),
      archived_at: '2026-08-04T00:00:00Z',
      status: 'archived',
    };
    let archived = false;
    let bTabGets = 0;
    let inactiveBPageFetches = 0;
    let resolveArchive: ((response: Response) => void) | null = null;
    let resolveFirstBTabGet: ((response: Response) => void) | null = null;

    await client.fetchQuery({
      queryKey: ['managed-agents', 'agent-detail-deployments', 'ws_a', 'agent_b', 'cursor_b2'],
      queryFn: async () => {
        inactiveBPageFetches += 1;
        return { data: [], next_page: null };
      },
      staleTime: 15_000,
    });
    inactiveBPageFetches = 0;

    globalThis.fetch = ((input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(String(input), 'https://oma.duck.ai');
      if (url.pathname === '/v1/deployments/depl_moved/archive' && init?.method === 'POST') {
        return new Promise<Response>((resolve) => {
          resolveArchive = (response) => {
            archived = true;
            resolve(response);
          };
        });
      }
      if (url.pathname === '/v1/agents') {
        return Promise.resolve(Response.json({ data: [agentA, agentB], next_page: null }));
      }
      if (url.pathname === '/v1/agents/agent_b/versions') {
        return Promise.resolve(Response.json({ data: [agentB], next_page: null }));
      }
      if (url.pathname === '/v1/agents/agent_b') {
        return Promise.resolve(Response.json(agentB));
      }
      if (url.pathname === '/v1/deployments' && url.searchParams.get('agent_id') === 'agent_b') {
        bTabGets += 1;
        if (bTabGets === 1) {
          return new Promise<Response>((resolve) => {
            resolveFirstBTabGet = resolve;
          });
        }
        return Promise.resolve(Response.json({ data: [archived ? archivedUnderB : depUnderA], next_page: null }));
      }
      if (url.pathname === '/v1/deployments') {
        return Promise.resolve(Response.json({ data: [archived ? archivedUnderB : depUnderA], next_page: null }));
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

    expect(await screen.findByText(`Moved Dep ${order}`)).toBeTruthy();
    const row = screen.getByText(`Moved Dep ${order}`).closest('tr')!;
    fireEvent.click(within(row).getByRole('button', { name: 'More actions' }));
    fireEvent.click(await screen.findByRole('menuitem', { name: 'Archive deployment' }));
    fireEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Archive' }));
    await waitFor(() => expect(resolveArchive).not.toBeNull());

    window.history.replaceState(null, '', '/workspaces/ws_a/agents/agent_b?tab=deployments');
    view.rerender(
      <I18nProvider initialLocale="en">
        <QueryClientProvider client={client}>
          <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
            <AgentDetailPage agentId="agent_b" routeWorkspaceId="ws_a" />
          </WorkspaceContext.Provider>
        </QueryClientProvider>
      </I18nProvider>,
    );

    await waitFor(() => expect(resolveFirstBTabGet).not.toBeNull());

    if (order === 'archive-first') {
      await act(async () => {
        resolveArchive?.(Response.json(archivedUnderB));
        await Promise.resolve();
      });
      await act(async () => {
        resolveFirstBTabGet?.(Response.json({ data: [depUnderA], next_page: null }));
        await Promise.resolve();
      });
    } else {
      await act(async () => {
        resolveFirstBTabGet?.(Response.json({ data: [depUnderA], next_page: null }));
        await Promise.resolve();
      });
      expect(await screen.findByText(`Moved Dep ${order}`)).toBeTruthy();
      await act(async () => {
        resolveArchive?.(Response.json(archivedUnderB));
        await Promise.resolve();
      });
    }

    expect(await screen.findByText(`Moved Dep ${order}`)).toBeTruthy();
    expect(await screen.findByText('Archived')).toBeTruthy();
    expect(screen.queryByText('Loading deployments...')).toBeNull();
    expect(bTabGets).toBe(2);
    expect(inactiveBPageFetches).toBe(0);
    const cachedBPage2 = client.getQueryCache().find({
      queryKey: ['managed-agents', 'agent-detail-deployments', 'ws_a', 'agent_b', 'cursor_b2'],
      exact: true,
    });
    expect(cachedBPage2?.state.isInvalidated).toBe(true);
  }

  cleanup();
  resetTestDom('https://oma.duck.ai/workspaces/ws_a/deployments');
  const patchClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(patchClient);
  const agentA = makeAgent('agent_a', 'Agent Alpha');
  const agentB = makeAgent('agent_b', 'Agent Beta');
  const depUnderA = makeDeployment('depl_patch_move', 'Patch Move Dep', 'agent_a');
  const archivedUnderB = {
    ...makeDeployment('depl_patch_move', 'Patch Move Dep', 'agent_b'),
    archived_at: '2026-08-04T00:00:00Z',
    status: 'archived',
  };
  globalThis.fetch = ((input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname === '/v1/deployments/depl_patch_move/archive' && init?.method === 'POST') {
      return Promise.resolve(Response.json(archivedUnderB));
    }
    if (url.pathname === '/v1/agents') {
      return Promise.resolve(Response.json({ data: [agentA, agentB], next_page: null }));
    }
    if (url.pathname === '/v1/deployments') {
      return Promise.resolve(Response.json({ data: [depUnderA], next_page: null }));
    }
    return Promise.resolve(Response.json({ data: [] }));
  }) as typeof fetch;

  render(
    <I18nProvider initialLocale="en">
      <QueryClientProvider client={patchClient}>
        <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
          <ManagedEntitiesPage config={resourceConfigs.deployments} />
        </WorkspaceContext.Provider>
      </QueryClientProvider>
    </I18nProvider>,
  );

  expect(await screen.findByText('Patch Move Dep')).toBeTruthy();
  expect(await screen.findByText('Agent Alpha')).toBeTruthy();
  const row = screen.getByText('Patch Move Dep').closest('tr')!;
  fireEvent.click(within(row).getByRole('button', { name: 'More actions' }));
  fireEvent.click(await screen.findByRole('menuitem', { name: 'Archive deployment' }));
  fireEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Archive' }));
  await waitFor(() =>
    expect(within(screen.getByText('Patch Move Dep').closest('tr')!).getByText('Agent Beta')).toBeTruthy(),
  );
  expect(within(screen.getByText('Patch Move Dep').closest('tr')!).getByText('Archived')).toBeTruthy();
});

test('editing deployment from agent A to B refreshes A and B without touching unrelated agent C open tab or 20 cached pages', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/ws_a/agents/agent_c?tab=deployments');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  const agentA = makeAgent('agent_a', 'Agent Alpha');
  const agentB = makeAgent('agent_b', 'Agent Beta');
  const agentC = makeAgent('agent_c', 'Agent Gamma');
  const initialEvents = [{ type: 'user.message', content: [{ type: 'text', text: 'Run scheduled task' }] }];
  const depUnderA = {
    ...makeDeployment('depl_move_ab', 'Move AB Deployment', 'agent_a'),
    initial_events: initialEvents,
    schedule: null,
  };
  const depUnderB = {
    ...makeDeployment('depl_move_ab', 'Move AB Deployment Renamed', 'agent_b'),
    initial_events: initialEvents,
    schedule: null,
  };
  const depUnderC = makeDeployment('depl_c_only', 'Unrelated C Deployment', 'agent_c');
  let cOpenTabGets = 0;
  let cInactiveGets = 0;
  let updated = false;

  await client.fetchQuery({
    queryKey: ['managed-agents', 'agent-detail-deployments', 'ws_a', 'agent_a', null],
    queryFn: async () => ({ data: [depUnderA], next_page: null }),
    staleTime: 15_000,
  });
  await client.fetchQuery({
    queryKey: ['managed-agents', 'agent-detail-deployments', 'ws_a', 'agent_b', null],
    queryFn: async () => ({ data: [], next_page: null }),
    staleTime: 15_000,
  });
  for (let index = 1; index <= 20; index += 1) {
    await client.fetchQuery({
      queryKey: ['managed-agents', 'agent-detail-deployments', 'ws_a', 'agent_c', `cursor_c_${index}`],
      queryFn: async () => {
        cInactiveGets += 1;
        return { data: [depUnderC], next_page: null };
      },
      staleTime: 15_000,
    });
  }
  cInactiveGets = 0;

  globalThis.fetch = ((input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname === '/v1/deployments/depl_move_ab' && (init?.method === 'POST' || init?.method === 'PATCH')) {
      updated = true;
      return Promise.resolve(Response.json(depUnderB));
    }
    if (url.pathname === '/v1/agents') {
      return Promise.resolve(Response.json({ data: [agentA, agentB, agentC], next_page: null }));
    }
    if (url.pathname === '/v1/agents/agent_c/versions') {
      return Promise.resolve(Response.json({ data: [agentC], next_page: null }));
    }
    if (url.pathname === '/v1/agents/agent_c') {
      return Promise.resolve(Response.json(agentC));
    }
    if (url.pathname === '/v1/environments') {
      return Promise.resolve(
        Response.json({
          data: [{ id: 'env_1', type: 'environment', name: 'Default Env', archived_at: null }],
          next_page: null,
        }),
      );
    }
    if (url.pathname === '/v1/deployments' && url.searchParams.get('agent_id') === 'agent_c') {
      cOpenTabGets += 1;
      return Promise.resolve(Response.json({ data: [depUnderC], next_page: null }));
    }
    if (url.pathname === '/v1/deployments') {
      return Promise.resolve(Response.json({ data: [updated ? depUnderB : depUnderA], next_page: null }));
    }
    return Promise.resolve(Response.json({ data: [] }));
  }) as typeof fetch;

  render(
    <I18nProvider initialLocale="en">
      <QueryClientProvider client={client}>
        <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
          <>
            <ManagedEntitiesPage config={resourceConfigs.deployments} />
            <AgentDetailPage agentId="agent_c" routeWorkspaceId="ws_a" />
          </>
        </WorkspaceContext.Provider>
      </QueryClientProvider>
    </I18nProvider>,
  );

  expect(await screen.findByText('Move AB Deployment')).toBeTruthy();
  expect(await screen.findByText('Unrelated C Deployment')).toBeTruthy();
  expect(cOpenTabGets).toBe(1);

  const row = screen.getByText('Move AB Deployment').closest('tr')!;
  fireEvent.click(within(row).getByRole('button', { name: 'More actions' }));
  fireEvent.click(await screen.findByRole('menuitem', { name: 'Edit deployment' }));
  const dialog = await screen.findByRole('dialog');
  fireEvent.change(within(dialog).getByLabelText(/name/i), { target: { value: 'Move AB Deployment Renamed' } });
  fireEvent.click(within(dialog).getByRole('button', { name: 'Save changes' }));

  expect(await screen.findByText('Move AB Deployment Renamed')).toBeTruthy();
  const cachedA = client.getQueryCache().find({
    queryKey: ['managed-agents', 'agent-detail-deployments', 'ws_a', 'agent_a', null],
    exact: true,
  });
  const cachedB = client.getQueryCache().find({
    queryKey: ['managed-agents', 'agent-detail-deployments', 'ws_a', 'agent_b', null],
    exact: true,
  });
  expect(cachedA?.state.isInvalidated).toBe(true);
  expect(cachedB?.state.isInvalidated).toBe(true);

  expect(cOpenTabGets).toBe(1);
  expect(cInactiveGets).toBe(0);
  for (let index = 1; index <= 20; index += 1) {
    const cachedC = client.getQueryCache().find({
      queryKey: ['managed-agents', 'agent-detail-deployments', 'ws_a', 'agent_c', `cursor_c_${index}`],
      exact: true,
    });
    expect(cachedC?.state.isInvalidated).toBe(false);
    expect(cachedC?.isStaleByTime(15_000)).toBe(false);
  }
});

test('archiving sole page-2 deployment moved from filtered Agent A to B refills and returns to page 1 with 15 Agent A rows', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/ws_a/deployments');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  const agentA = makeAgent('agent_a', 'Agent Alpha');
  const agentB = makeAgent('agent_b', 'Agent Beta');
  const page1AgentARows = Array.from({ length: 15 }, (_, index) =>
    makeDeployment(`depl_a_${index + 1}`, `Agent A Dep ${index + 1}`, 'agent_a'),
  );
  const page2SoleRow = makeDeployment('depl_a_16', 'Agent A Dep 16', 'agent_a');
  const archivedUnderB = {
    ...makeDeployment('depl_a_16', 'Agent A Dep 16', 'agent_b'),
    archived_at: '2026-08-05T00:00:00Z',
    status: 'archived',
  };
  let archived = false;
  let agentAPage1Gets = 0;
  let agentAPage2Gets = 0;

  globalThis.fetch = ((input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname === '/v1/deployments/depl_a_16/archive' && init?.method === 'POST') {
      archived = true;
      return Promise.resolve(Response.json(archivedUnderB));
    }
    if (url.pathname === '/v1/agents') {
      return Promise.resolve(Response.json({ data: [agentA, agentB], next_page: null }));
    }
    if (url.pathname === '/v1/deployments') {
      const agentFilter = url.searchParams.get('agent_id');
      const page = url.searchParams.get('page');
      if (agentFilter === 'agent_a') {
        if (page === 'cursor_a_p2') {
          agentAPage2Gets += 1;
          return Promise.resolve(
            Response.json({
              data: archived ? [] : [page2SoleRow],
              next_page: null,
              total_count: archived ? 15 : 16,
            }),
          );
        }
        agentAPage1Gets += 1;
        return Promise.resolve(
          Response.json({
            data: page1AgentARows,
            next_page: archived ? null : 'cursor_a_p2',
            total_count: archived ? 15 : 16,
          }),
        );
      }
      return Promise.resolve(
        Response.json({
          data: page1AgentARows,
          next_page: 'cursor_all_p2',
          total_count: 16,
        }),
      );
    }
    return Promise.resolve(Response.json({ data: [] }));
  }) as typeof fetch;

  render(
    <I18nProvider initialLocale="en">
      <QueryClientProvider client={client}>
        <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
          <ManagedEntitiesPage config={resourceConfigs.deployments} />
        </WorkspaceContext.Provider>
      </QueryClientProvider>
    </I18nProvider>,
  );

  expect(await screen.findByText('Agent A Dep 1')).toBeTruthy();
  fireEvent.click(screen.getByRole('combobox', { name: 'Agent All' }));
  fireEvent.click(await screen.findByRole('option', { name: /Agent Alpha/i }));
  await waitFor(() => expect(agentAPage1Gets).toBe(1));

  fireEvent.click(screen.getByRole('button', { name: 'Next page' }));
  expect(await screen.findByText('Agent A Dep 16')).toBeTruthy();
  expect(agentAPage2Gets).toBe(1);

  const row = screen.getByText('Agent A Dep 16').closest('tr')!;
  fireEvent.click(within(row).getByRole('button', { name: 'More actions' }));
  fireEvent.click(await screen.findByRole('menuitem', { name: 'Archive deployment' }));
  fireEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Archive' }));

  expect(await screen.findByText('Agent A Dep 1')).toBeTruthy();
  expect(screen.getByText('Agent A Dep 15')).toBeTruthy();
  expect(screen.queryByText('Agent A Dep 16')).toBeNull();
  expect(screen.queryByText('No matching deployments')).toBeNull();
  expect(agentAPage2Gets).toBe(2);
  expect(agentAPage1Gets).toBe(2);
});

test('editing, pausing, or unpausing sole page-3 Agent A deployment moved to B steps cleanly to page 2 without fetching page 1 or double-fetching page 3', async () => {
  const initialEvents = [{ type: 'user.message', content: [{ type: 'text', text: 'Run scheduled task' }] }];
  for (const action of ['edit', 'pause', 'unpause'] as const) {
    cleanup();
    resetTestDom('https://oma.duck.ai/workspaces/ws_a/deployments');
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    clients.push(client);
    const agentA = makeAgent('agent_a', 'Agent Alpha');
    const agentB = makeAgent('agent_b', 'Agent Beta');
    const makeRow = (index: number, status: 'active' | 'paused' = 'active') => ({
      ...makeDeployment(`depl_p3_${action}_${index}`, `Page3 ${action} Dep ${index}`, 'agent_a'),
      status,
      initial_events: initialEvents,
      schedule: null,
    });
    const page1Rows = Array.from({ length: 15 }, (_, index) => makeRow(index + 1));
    const page2Rows = Array.from({ length: 15 }, (_, index) => makeRow(index + 16));
    const page3Row = makeRow(31, action === 'unpause' ? 'paused' : 'active');
    const movedToB = {
      ...page3Row,
      name: action === 'edit' ? `Page3 ${action} Dep 31 Updated` : page3Row.name,
      status: action === 'pause' ? 'paused' : 'active',
      agent: { id: 'agent_b', version: 1 },
    };
    let moved = false;
    let agentAPage1Gets = 0;
    const postMutationCursors: Array<string | null> = [];

    globalThis.fetch = ((input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(String(input), 'https://oma.duck.ai');
      if (url.pathname === `/v1/deployments/${page3Row.id}` && (init?.method === 'POST' || init?.method === 'PATCH')) {
        moved = true;
        return Promise.resolve(Response.json(movedToB));
      }
      if (
        (url.pathname === `/v1/deployments/${page3Row.id}/pause` ||
          url.pathname === `/v1/deployments/${page3Row.id}/unpause`) &&
        init?.method === 'POST'
      ) {
        moved = true;
        return Promise.resolve(Response.json(movedToB));
      }
      if (url.pathname === '/v1/agents') {
        return Promise.resolve(Response.json({ data: [agentA, agentB], next_page: null }));
      }
      if (url.pathname === '/v1/environments') {
        return Promise.resolve(
          Response.json({
            data: [{ id: 'env_1', type: 'environment', name: 'Default Env', archived_at: null }],
            next_page: null,
          }),
        );
      }
      if (url.pathname === '/v1/deployments') {
        const agentFilter = url.searchParams.get('agent_id');
        const page = url.searchParams.get('page');
        if (agentFilter === 'agent_a') {
          if (moved) {
            postMutationCursors.push(page);
          }
          if (page === 'cursor_3') {
            return Promise.resolve(
              Response.json({
                data: moved ? [] : [page3Row],
                next_page: null,
                total_count: moved ? 30 : 31,
              }),
            );
          }
          if (page === 'cursor_2') {
            return Promise.resolve(
              Response.json({
                data: page2Rows,
                next_page: moved ? null : 'cursor_3',
                total_count: moved ? 30 : 31,
              }),
            );
          }
          agentAPage1Gets += 1;
          return Promise.resolve(
            Response.json({
              data: page1Rows,
              next_page: 'cursor_2',
              total_count: moved ? 30 : 31,
            }),
          );
        }
        return Promise.resolve(Response.json({ data: page1Rows, next_page: 'cursor_2', total_count: 31 }));
      }
      return Promise.resolve(Response.json({ data: [] }));
    }) as typeof fetch;

    render(
      <I18nProvider initialLocale="en">
        <QueryClientProvider client={client}>
          <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
            <ManagedEntitiesPage config={resourceConfigs.deployments} />
          </WorkspaceContext.Provider>
        </QueryClientProvider>
      </I18nProvider>,
    );

    expect(await screen.findByText(`Page3 ${action} Dep 1`)).toBeTruthy();
    fireEvent.click(screen.getByRole('combobox', { name: 'Agent All' }));
    fireEvent.click(await screen.findByRole('option', { name: /Agent Alpha/i }));
    await waitFor(() => expect(agentAPage1Gets).toBe(1));

    fireEvent.click(screen.getByRole('button', { name: 'Next page' }));
    expect(await screen.findByText(`Page3 ${action} Dep 16`)).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Next page' }));
    expect(await screen.findByText(`Page3 ${action} Dep 31`)).toBeTruthy();

    const row = screen.getByText(`Page3 ${action} Dep 31`).closest('tr')!;
    fireEvent.click(within(row).getByRole('button', { name: 'More actions' }));
    if (action === 'edit') {
      fireEvent.click(await screen.findByRole('menuitem', { name: 'Edit deployment' }));
      const dialog = await screen.findByRole('dialog');
      fireEvent.change(within(dialog).getByLabelText(/name/i), {
        target: { value: `Page3 ${action} Dep 31 Updated` },
      });
      fireEvent.click(within(dialog).getByRole('button', { name: 'Save changes' }));
    } else if (action === 'pause') {
      fireEvent.click(await screen.findByRole('menuitem', { name: 'Pause deployment' }));
    } else {
      fireEvent.click(await screen.findByRole('menuitem', { name: 'Unpause deployment' }));
    }

    expect(await screen.findByText(`Page3 ${action} Dep 16`)).toBeTruthy();
    expect(screen.getByText(`Page3 ${action} Dep 30`)).toBeTruthy();
    expect(screen.queryByText(`Page3 ${action} Dep 31`)).toBeNull();
    expect(screen.queryByText(`Page3 ${action} Dep 1`)).toBeNull();
    expect(screen.getByRole('button', { name: 'Next page' }).hasAttribute('disabled')).toBe(true);
    expect(screen.getByRole('button', { name: 'Previous page' }).hasAttribute('disabled')).toBe(false);
    expect(postMutationCursors).toEqual(['cursor_3', 'cursor_2']);
  }
});

test('pausing or unpausing a deployment on 16-row page 1 refills to 15 rows and disables Next', async () => {
  const cases = [
    { name: 'pause-status-active', action: 'pause' as const, mode: 'status' as const },
    { name: 'unpause-status-paused', action: 'unpause' as const, mode: 'status' as const },
    { name: 'pause-moved-agent', action: 'pause' as const, mode: 'agent' as const },
    { name: 'unpause-moved-agent', action: 'unpause' as const, mode: 'agent' as const },
  ];
  for (const testCase of cases) {
    cleanup();
    resetTestDom('https://oma.duck.ai/workspaces/ws_a/deployments');
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    clients.push(client);
    const agentA = makeAgent('agent_a', 'Agent Alpha');
    const agentB = makeAgent('agent_b', 'Agent Beta');
    const initialStatus = testCase.action === 'pause' ? 'active' : 'paused';
    const nextStatus = testCase.action === 'pause' ? 'paused' : 'active';
    const allRows = Array.from({ length: 16 }, (_, index) => ({
      ...makeDeployment(`depl_16_${testCase.name}_${index + 1}`, `Refill16 ${testCase.name} ${index + 1}`, 'agent_a'),
      status: initialStatus,
    }));
    const mutatedRow = {
      ...allRows[0],
      status: nextStatus,
      agent: { id: testCase.mode === 'agent' ? 'agent_b' : 'agent_a', version: 1 },
    };
    let mutated = false;
    let filteredPage1Gets = 0;

    globalThis.fetch = ((input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(String(input), 'https://oma.duck.ai');
      if (url.pathname === `/v1/deployments/${allRows[0].id}/${testCase.action}` && init?.method === 'POST') {
        mutated = true;
        return Promise.resolve(Response.json(mutatedRow));
      }
      if (url.pathname === '/v1/agents') {
        return Promise.resolve(Response.json({ data: [agentA, agentB], next_page: null }));
      }
      if (url.pathname === '/v1/deployments') {
        const status = url.searchParams.get('status');
        const agentId = url.searchParams.get('agent_id');
        const matchesFilteredScope = testCase.mode === 'status' ? status === initialStatus : agentId === 'agent_a';
        if (matchesFilteredScope) {
          filteredPage1Gets += 1;
          const remaining = mutated ? allRows.slice(1) : allRows.slice(0, 15);
          return Promise.resolve(
            Response.json({
              data: remaining,
              next_page: mutated ? null : 'cursor_2',
              total_count: mutated ? 15 : 16,
            }),
          );
        }
        return Promise.resolve(
          Response.json({
            data: allRows.slice(0, 15),
            next_page: 'cursor_2',
            total_count: 16,
          }),
        );
      }
      return Promise.resolve(Response.json({ data: [] }));
    }) as typeof fetch;

    render(
      <I18nProvider initialLocale="en">
        <QueryClientProvider client={client}>
          <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
            <ManagedEntitiesPage config={resourceConfigs.deployments} />
          </WorkspaceContext.Provider>
        </QueryClientProvider>
      </I18nProvider>,
    );

    expect(await screen.findByText(`Refill16 ${testCase.name} 1`)).toBeTruthy();
    if (testCase.mode === 'status') {
      fireEvent.click(screen.getByRole('combobox', { name: 'Status All' }));
      fireEvent.click(await screen.findByRole('option', { name: initialStatus === 'active' ? 'Active' : 'Paused' }));
    } else {
      fireEvent.click(screen.getByRole('combobox', { name: 'Agent All' }));
      fireEvent.click(await screen.findByRole('option', { name: /Agent Alpha/i }));
    }
    await waitFor(() => expect(filteredPage1Gets).toBe(1));
    expect(screen.getByRole('button', { name: 'Next page' }).hasAttribute('disabled')).toBe(false);

    const row = screen.getByText(`Refill16 ${testCase.name} 1`).closest('tr')!;
    fireEvent.click(within(row).getByRole('button', { name: 'More actions' }));
    fireEvent.click(
      await screen.findByRole('menuitem', {
        name: testCase.action === 'pause' ? 'Pause deployment' : 'Unpause deployment',
      }),
    );

    expect(await screen.findByText(`Refill16 ${testCase.name} 16`)).toBeTruthy();
    expect(screen.queryByText(`Refill16 ${testCase.name} 1`)).toBeNull();
    expect(screen.getByText(`Refill16 ${testCase.name} 2`)).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Next page' }).hasAttribute('disabled')).toBe(true);
    expect(filteredPage1Gets).toBe(2);
  }
});

test('pausing row 2 during a held archive refill retires the old refill and keeps row 2 Paused with complete page in both response orders', async () => {
  for (const order of ['old-refill-first', 'new-refill-first'] as const) {
    cleanup();
    resetTestDom('https://oma.duck.ai/workspaces/ws_a/deployments');
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    clients.push(client);
    const agentA = makeAgent('agent_a', 'Agent Alpha');
    const agentB = makeAgent('agent_b', 'Agent Beta');
    const rows = Array.from({ length: 16 }, (_, index) =>
      makeDeployment(`depl_race_${order}_${index + 1}`, `Race ${order} Dep ${index + 1}`, 'agent_a'),
    );
    const archivedRow1UnderB = {
      ...rows[0],
      agent: { id: 'agent_b', version: 1 },
      archived_at: '2026-08-06T00:00:00Z',
      status: 'archived',
    };
    const pausedRow2 = { ...rows[1], status: 'paused' };
    let agentAGets = 0;
    let resolveOldRefill: ((response: Response) => void) | null = null;
    let resolveNewRefill: ((response: Response) => void) | null = null;

    globalThis.fetch = ((input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(String(input), 'https://oma.duck.ai');
      if (url.pathname === `/v1/deployments/${rows[0].id}/archive` && init?.method === 'POST') {
        return Promise.resolve(Response.json(archivedRow1UnderB));
      }
      if (url.pathname === `/v1/deployments/${rows[1].id}/pause` && init?.method === 'POST') {
        return Promise.resolve(Response.json(pausedRow2));
      }
      if (url.pathname === '/v1/agents') {
        return Promise.resolve(Response.json({ data: [agentA, agentB], next_page: null }));
      }
      if (url.pathname === '/v1/deployments') {
        if (url.searchParams.get('agent_id') === 'agent_a') {
          agentAGets += 1;
          if (agentAGets === 1) {
            return Promise.resolve(
              Response.json({
                data: rows.slice(0, 15),
                next_page: 'cursor_2',
                total_count: 16,
              }),
            );
          }
          if (agentAGets === 2) {
            return new Promise<Response>((resolve) => {
              resolveOldRefill = resolve;
            });
          }
          return new Promise<Response>((resolve) => {
            resolveNewRefill = resolve;
          });
        }
        return Promise.resolve(
          Response.json({
            data: rows.slice(0, 15),
            next_page: 'cursor_2',
            total_count: 16,
          }),
        );
      }
      return Promise.resolve(Response.json({ data: [] }));
    }) as typeof fetch;

    render(
      <I18nProvider initialLocale="en">
        <QueryClientProvider client={client}>
          <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
            <ManagedEntitiesPage config={resourceConfigs.deployments} />
          </WorkspaceContext.Provider>
        </QueryClientProvider>
      </I18nProvider>,
    );

    expect(await screen.findByText(`Race ${order} Dep 1`)).toBeTruthy();
    fireEvent.click(screen.getByRole('combobox', { name: 'Agent All' }));
    fireEvent.click(await screen.findByRole('option', { name: /Agent Alpha/i }));
    await waitFor(() => expect(agentAGets).toBe(1));

    const row1 = screen.getByText(`Race ${order} Dep 1`).closest('tr')!;
    fireEvent.click(within(row1).getByRole('button', { name: 'More actions' }));
    fireEvent.click(await screen.findByRole('menuitem', { name: 'Archive deployment' }));
    fireEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Archive' }));
    await waitFor(() => expect(resolveOldRefill).not.toBeNull());
    expect(screen.queryByText(`Race ${order} Dep 1`)).toBeNull();

    const row2 = screen.getByText(`Race ${order} Dep 2`).closest('tr')!;
    fireEvent.click(within(row2).getByRole('button', { name: 'More actions' }));
    fireEvent.click(await screen.findByRole('menuitem', { name: 'Pause deployment' }));
    await waitFor(() =>
      expect(within(screen.getByText(`Race ${order} Dep 2`).closest('tr')!).getByText('Paused')).toBeTruthy(),
    );
    await waitFor(() => expect(resolveNewRefill).not.toBeNull());

    const staleOldRefillPayload = {
      data: rows.slice(1),
      next_page: null,
      total_count: 15,
    };
    const freshNewRefillPayload = {
      data: [pausedRow2, ...rows.slice(2)],
      next_page: null,
      total_count: 15,
    };

    if (order === 'old-refill-first') {
      await act(async () => {
        resolveOldRefill?.(Response.json(staleOldRefillPayload));
        await Promise.resolve();
      });
      await new Promise((resolve) => setTimeout(resolve, 20));
      expect(within(screen.getByText(`Race ${order} Dep 2`).closest('tr')!).getByText('Paused')).toBeTruthy();
      expect(screen.queryByText(`Race ${order} Dep 16`)).toBeNull();

      await act(async () => {
        resolveNewRefill?.(Response.json(freshNewRefillPayload));
        await Promise.resolve();
      });
    } else {
      await act(async () => {
        resolveNewRefill?.(Response.json(freshNewRefillPayload));
        await Promise.resolve();
      });
      expect(await screen.findByText(`Race ${order} Dep 16`)).toBeTruthy();
      expect(within(screen.getByText(`Race ${order} Dep 2`).closest('tr')!).getByText('Paused')).toBeTruthy();

      await act(async () => {
        resolveOldRefill?.(Response.json(staleOldRefillPayload));
        await Promise.resolve();
      });
      await new Promise((resolve) => setTimeout(resolve, 20));
    }

    expect(await screen.findByText(`Race ${order} Dep 16`)).toBeTruthy();
    expect(within(screen.getByText(`Race ${order} Dep 2`).closest('tr')!).getByText('Paused')).toBeTruthy();
    expect(screen.queryByText(`Race ${order} Dep 1`)).toBeNull();
    expect(screen.getByRole('button', { name: 'Next page' }).hasAttribute('disabled')).toBe(true);
    expect(agentAGets).toBe(3);

    const page1Query = client.getQueryCache().find({
      queryKey: managedEntitiesQueryKey('org_1', 'ws_a', 'deployments', null, {
        agentId: 'agent_a',
        status: 'all',
      }),
      exact: true,
    });
    expect(page1Query?.state.isInvalidated).toBe(false);
  }
});

test('releasing row 1 edit refill does not close row 2 edit dialog or wipe its unsaved draft', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/ws_a/deployments');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  const agentA = makeAgent('agent_a', 'Agent Alpha');
  const agentB = makeAgent('agent_b', 'Agent Beta');
  const initialEvents = [{ type: 'user.message', content: [{ type: 'text', text: 'Run scheduled task' }] }];
  const rows = Array.from({ length: 16 }, (_, index) => ({
    ...makeDeployment(`depl_ed_${index + 1}`, `EditDraft Dep ${index + 1}`, 'agent_a'),
    initial_events: initialEvents,
    schedule: null,
  }));
  const row1MovedToB = {
    ...rows[0],
    name: 'EditDraft Dep 1 Moved',
    agent: { id: 'agent_b', version: 1 },
  };
  let agentAGets = 0;
  let resolveRow1Refill: ((response: Response) => void) | null = null;

  globalThis.fetch = ((input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname === `/v1/deployments/${rows[0].id}` && (init?.method === 'POST' || init?.method === 'PATCH')) {
      return Promise.resolve(Response.json(row1MovedToB));
    }
    if (url.pathname === '/v1/agents') {
      return Promise.resolve(Response.json({ data: [agentA, agentB], next_page: null }));
    }
    if (url.pathname === '/v1/environments') {
      return Promise.resolve(
        Response.json({
          data: [{ id: 'env_1', type: 'environment', name: 'Default Env', archived_at: null }],
          next_page: null,
        }),
      );
    }
    if (url.pathname === '/v1/deployments') {
      if (url.searchParams.get('agent_id') === 'agent_a') {
        agentAGets += 1;
        if (agentAGets === 1) {
          return Promise.resolve(Response.json({ data: rows.slice(0, 15), next_page: 'cursor_2', total_count: 16 }));
        }
        return new Promise<Response>((resolve) => {
          resolveRow1Refill = resolve;
        });
      }
      return Promise.resolve(Response.json({ data: rows.slice(0, 15), next_page: 'cursor_2', total_count: 16 }));
    }
    return Promise.resolve(Response.json({ data: [] }));
  }) as typeof fetch;

  render(
    <I18nProvider initialLocale="en">
      <QueryClientProvider client={client}>
        <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
          <ManagedEntitiesPage config={resourceConfigs.deployments} />
        </WorkspaceContext.Provider>
      </QueryClientProvider>
    </I18nProvider>,
  );

  expect(await screen.findByText('EditDraft Dep 1')).toBeTruthy();
  fireEvent.click(screen.getByRole('combobox', { name: 'Agent All' }));
  fireEvent.click(await screen.findByRole('option', { name: /Agent Alpha/i }));
  await waitFor(() => expect(agentAGets).toBe(1));

  const row1 = screen.getByText('EditDraft Dep 1').closest('tr')!;
  fireEvent.click(within(row1).getByRole('button', { name: 'More actions' }));
  fireEvent.click(await screen.findByRole('menuitem', { name: 'Edit deployment' }));
  const row1Dialog = await screen.findByRole('dialog');
  fireEvent.change(within(row1Dialog).getByLabelText(/name/i), { target: { value: 'EditDraft Dep 1 Moved' } });
  fireEvent.click(within(row1Dialog).getByRole('button', { name: 'Save changes' }));

  await waitFor(() => expect(resolveRow1Refill).not.toBeNull());
  await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
  expect(screen.queryByText('EditDraft Dep 1')).toBeNull();

  const row2 = screen.getByText('EditDraft Dep 2').closest('tr')!;
  fireEvent.click(within(row2).getByRole('button', { name: 'More actions' }));
  fireEvent.click(await screen.findByRole('menuitem', { name: 'Edit deployment' }));
  const row2Dialog = await screen.findByRole('dialog');
  const row2NameInput = within(row2Dialog).getByLabelText(/name/i) as HTMLInputElement;
  fireEvent.change(row2NameInput, { target: { value: 'Row 2 Unsaved Draft' } });
  expect(row2NameInput.value).toBe('Row 2 Unsaved Draft');

  await act(async () => {
    resolveRow1Refill?.(Response.json({ data: rows.slice(1), next_page: null, total_count: 15 }));
    await Promise.resolve();
  });

  expect(await screen.findByText('EditDraft Dep 16')).toBeTruthy();
  const survivingDialog = screen.getByRole('dialog');
  expect((within(survivingDialog).getByLabelText(/name/i) as HTMLInputElement).value).toBe('Row 2 Unsaved Draft');
});

test('overlapping pause and refill finishing first does not drop a concurrent archive completion on Active deployments', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/ws_a/deployments');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  const rows = Array.from({ length: 16 }, (_, index) =>
    makeDeployment(`depl_ov_${index + 1}`, `Overlap Dep ${index + 1}`, 'agent_a'),
  );
  let pausedRow1 = false;
  let archivedRow2 = false;
  let activeGets = 0;
  let resolvePause: ((response: Response) => void) | null = null;
  let resolveArchive: ((response: Response) => void) | null = null;

  globalThis.fetch = ((input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname === `/v1/deployments/${rows[0].id}/pause` && init?.method === 'POST') {
      return new Promise<Response>((resolve) => {
        resolvePause = (response) => {
          pausedRow1 = true;
          resolve(response);
        };
      });
    }
    if (url.pathname === `/v1/deployments/${rows[1].id}/archive` && init?.method === 'POST') {
      return new Promise<Response>((resolve) => {
        resolveArchive = (response) => {
          archivedRow2 = true;
          resolve(response);
        };
      });
    }
    if (url.pathname === '/v1/deployments') {
      const status = url.searchParams.get('status');
      const remaining = rows.filter(
        (row) => !(pausedRow1 && row.id === rows[0].id) && !(archivedRow2 && row.id === rows[1].id),
      );
      if (status === 'active') {
        activeGets += 1;
        return Promise.resolve(
          Response.json({
            data: remaining.slice(0, 15),
            next_page: remaining.length > 15 ? 'cursor_2' : null,
            total_count: remaining.length,
          }),
        );
      }
      return Promise.resolve(Response.json({ data: rows.slice(0, 15), next_page: 'cursor_2', total_count: 16 }));
    }
    return Promise.resolve(Response.json({ data: [] }));
  }) as typeof fetch;

  render(
    <I18nProvider initialLocale="en">
      <QueryClientProvider client={client}>
        <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
          <ManagedEntitiesPage config={resourceConfigs.deployments} />
        </WorkspaceContext.Provider>
      </QueryClientProvider>
    </I18nProvider>,
  );

  expect(await screen.findByText('Overlap Dep 1')).toBeTruthy();
  fireEvent.click(screen.getByRole('combobox', { name: 'Status All' }));
  fireEvent.click(await screen.findByRole('option', { name: 'Active' }));
  await waitFor(() => expect(activeGets).toBe(1));

  const row1 = screen.getByText('Overlap Dep 1').closest('tr')!;
  fireEvent.click(within(row1).getByRole('button', { name: 'More actions' }));
  fireEvent.click(await screen.findByRole('menuitem', { name: 'Pause deployment' }));
  await waitFor(() => expect(resolvePause).not.toBeNull());

  const row2 = screen.getByText('Overlap Dep 2').closest('tr')!;
  fireEvent.click(within(row2).getByRole('button', { name: 'More actions' }));
  fireEvent.click(await screen.findByRole('menuitem', { name: 'Archive deployment' }));
  fireEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Archive' }));
  await waitFor(() => expect(resolveArchive).not.toBeNull());

  await act(async () => {
    resolvePause?.(Response.json({ ...rows[0], status: 'paused' }));
    await Promise.resolve();
  });
  expect(await screen.findByText('Overlap Dep 16')).toBeTruthy();
  expect(screen.queryByText('Overlap Dep 1')).toBeNull();
  expect(screen.getByText('Overlap Dep 2')).toBeTruthy();
  expect(activeGets).toBe(2);

  await act(async () => {
    resolveArchive?.(Response.json({ ...rows[1], archived_at: '2026-08-06T00:00:00Z', status: 'archived' }));
    await Promise.resolve();
  });
  await waitFor(() => expect(screen.queryByText('Overlap Dep 2')).toBeNull());
  expect(screen.getByText('Overlap Dep 3')).toBeTruthy();
  expect(screen.getByText('Overlap Dep 16')).toBeTruthy();
  expect(screen.getByRole('button', { name: 'Next page' }).hasAttribute('disabled')).toBe(true);
  await waitFor(() => expect(activeGets).toBe(3));
});

test('switching filters retires a pending refill and marks the partial Active page stale so returning fetches 15 complete rows', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/ws_a/deployments');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  const rows = Array.from({ length: 16 }, (_, index) =>
    makeDeployment(`depl_sn_${index + 1}`, `StaleNav Dep ${index + 1}`, 'agent_a'),
  );
  let pausedRow1 = false;
  let activeGets = 0;
  let resolveOldActiveRefill: ((response: Response) => void) | null = null;

  globalThis.fetch = ((input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname === `/v1/deployments/${rows[0].id}/pause` && init?.method === 'POST') {
      pausedRow1 = true;
      return Promise.resolve(Response.json({ ...rows[0], status: 'paused' }));
    }
    if (url.pathname === '/v1/deployments') {
      const status = url.searchParams.get('status');
      if (status === 'active') {
        activeGets += 1;
        if (activeGets === 1) {
          return Promise.resolve(Response.json({ data: rows.slice(0, 15), next_page: 'cursor_2', total_count: 16 }));
        }
        if (activeGets === 2) {
          return new Promise<Response>((resolve) => {
            resolveOldActiveRefill = resolve;
          });
        }
        return Promise.resolve(Response.json({ data: rows.slice(1), next_page: null, total_count: 15 }));
      }
      return Promise.resolve(
        Response.json({
          data: rows.slice(0, 15).map((row, index) => (index === 0 && pausedRow1 ? { ...row, status: 'paused' } : row)),
          next_page: 'cursor_2',
          total_count: 16,
        }),
      );
    }
    return Promise.resolve(Response.json({ data: [] }));
  }) as typeof fetch;

  render(
    <I18nProvider initialLocale="en">
      <QueryClientProvider client={client}>
        <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
          <ManagedEntitiesPage config={resourceConfigs.deployments} />
        </WorkspaceContext.Provider>
      </QueryClientProvider>
    </I18nProvider>,
  );

  expect(await screen.findByText('StaleNav Dep 1')).toBeTruthy();
  fireEvent.click(screen.getByRole('combobox', { name: 'Status All' }));
  fireEvent.click(await screen.findByRole('option', { name: 'Active' }));
  await waitFor(() => expect(activeGets).toBe(1));

  const row1 = screen.getByText('StaleNav Dep 1').closest('tr')!;
  fireEvent.click(within(row1).getByRole('button', { name: 'More actions' }));
  fireEvent.click(await screen.findByRole('menuitem', { name: 'Pause deployment' }));
  await waitFor(() => expect(resolveOldActiveRefill).not.toBeNull());
  expect(screen.queryByText('StaleNav Dep 1')).toBeNull();

  fireEvent.click(screen.getByRole('combobox', { name: 'Status Active' }));
  fireEvent.click(await screen.findByRole('option', { name: 'All' }));
  expect(await screen.findByText('StaleNav Dep 1')).toBeTruthy();

  fireEvent.click(screen.getByRole('combobox', { name: 'Status All' }));
  fireEvent.click(await screen.findByRole('option', { name: 'Active' }));
  expect(await screen.findByText('StaleNav Dep 16')).toBeTruthy();
  expect(screen.queryByText('StaleNav Dep 1')).toBeNull();
  expect(screen.getByRole('button', { name: 'Next page' }).hasAttribute('disabled')).toBe(true);
  expect(activeGets).toBe(3);

  await act(async () => {
    resolveOldActiveRefill?.(
      Response.json({
        data: rows.slice(1, 15),
        next_page: 'cursor_2',
        total_count: 16,
      }),
    );
    await Promise.resolve();
  });
  await new Promise((resolve) => setTimeout(resolve, 20));

  expect(screen.getByText('StaleNav Dep 16')).toBeTruthy();
  expect(screen.queryByText('StaleNav Dep 1')).toBeNull();
  expect(screen.getByRole('button', { name: 'Next page' }).hasAttribute('disabled')).toBe(true);
  expect(activeGets).toBe(3);
});

test('selecting already-active Status Active during a held pause refill does not retire the refill', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/ws_a/deployments');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  const rows = Array.from({ length: 16 }, (_, index) =>
    makeDeployment(`depl_sf_${index + 1}`, `SameFilter Dep ${index + 1}`, 'agent_a'),
  );
  let activeGets = 0;
  let resolveRefill: ((response: Response) => void) | null = null;

  globalThis.fetch = ((input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname === `/v1/deployments/${rows[0].id}/pause` && init?.method === 'POST') {
      return Promise.resolve(Response.json({ ...rows[0], status: 'paused' }));
    }
    if (url.pathname === '/v1/deployments') {
      if (url.searchParams.get('status') === 'active') {
        activeGets += 1;
        if (activeGets === 1) {
          return Promise.resolve(Response.json({ data: rows.slice(0, 15), next_page: 'cursor_2', total_count: 16 }));
        }
        return new Promise<Response>((resolve) => {
          resolveRefill = resolve;
        });
      }
      return Promise.resolve(Response.json({ data: rows.slice(0, 15), next_page: 'cursor_2', total_count: 16 }));
    }
    return Promise.resolve(Response.json({ data: [] }));
  }) as typeof fetch;

  render(
    <I18nProvider initialLocale="en">
      <QueryClientProvider client={client}>
        <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
          <ManagedEntitiesPage config={resourceConfigs.deployments} />
        </WorkspaceContext.Provider>
      </QueryClientProvider>
    </I18nProvider>,
  );

  expect(await screen.findByText('SameFilter Dep 1')).toBeTruthy();
  fireEvent.click(screen.getByRole('combobox', { name: 'Status All' }));
  fireEvent.click(await screen.findByRole('option', { name: 'Active' }));
  await waitFor(() => expect(activeGets).toBe(1));

  const row1 = screen.getByText('SameFilter Dep 1').closest('tr')!;
  fireEvent.click(within(row1).getByRole('button', { name: 'More actions' }));
  fireEvent.click(await screen.findByRole('menuitem', { name: 'Pause deployment' }));
  await waitFor(() => expect(resolveRefill).not.toBeNull());
  expect(screen.queryByText('SameFilter Dep 1')).toBeNull();

  fireEvent.click(screen.getByRole('combobox', { name: 'Status Active' }));
  fireEvent.click(await screen.findByRole('option', { name: 'Active' }));

  await act(async () => {
    resolveRefill?.(Response.json({ data: rows.slice(1), next_page: null, total_count: 15 }));
    await Promise.resolve();
  });

  expect(await screen.findByText('SameFilter Dep 16')).toBeTruthy();
  expect(screen.queryByText('SameFilter Dep 1')).toBeNull();
  expect(screen.getByText('SameFilter Dep 2')).toBeTruthy();
  expect(screen.getByRole('button', { name: 'Next page' }).hasAttribute('disabled')).toBe(true);
  expect(activeGets).toBe(2);
});

test('re-selecting current session sort on page 2 during a held delete refill stays on page 2 and refills rows 17 to 31', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/ws_a/sessions');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  const rows = Array.from({ length: 31 }, (_, index) =>
    makeSession(`sesn_sp2_${index + 1}`, `SortP2 Session ${index + 1}`, 'agent_a'),
  );
  let deletedRow16 = false;
  let page1Gets = 0;
  let page2Gets = 0;
  let resolvePage2Refill: ((response: Response) => void) | null = null;

  globalThis.fetch = ((input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname.includes(`/sessions/${rows[15].id}`) && init?.method === 'DELETE') {
      deletedRow16 = true;
      return Promise.resolve(new Response(null, { status: 204 }));
    }
    if (url.pathname.includes('/sessions')) {
      const page = url.searchParams.get('page');
      if (page === 'cursor_2') {
        page2Gets += 1;
        if (deletedRow16) {
          return new Promise<Response>((resolve) => {
            resolvePage2Refill = resolve;
          });
        }
        return Promise.resolve(Response.json({ data: rows.slice(15, 30), next_page: 'cursor_3', total_count: 31 }));
      }
      page1Gets += 1;
      return Promise.resolve(
        Response.json({
          data: rows.slice(0, 15),
          next_page: 'cursor_2',
          total_count: deletedRow16 ? 30 : 31,
        }),
      );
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

  expect(await screen.findByText('SortP2 Session 1')).toBeTruthy();
  expect(page1Gets).toBe(1);

  fireEvent.click(screen.getByRole('button', { name: 'Next page' }));
  expect(await screen.findByText('SortP2 Session 16')).toBeTruthy();
  expect(page2Gets).toBe(1);

  const row16 = screen.getByText('SortP2 Session 16').closest('tr')!;
  fireEvent.click(within(row16).getByRole('button', { name: 'More actions' }));
  fireEvent.click(await screen.findByRole('menuitem', { name: 'Delete session' }));
  fireEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Delete' }));
  await waitFor(() => expect(resolvePage2Refill).not.toBeNull());
  expect(screen.queryByText('SortP2 Session 16')).toBeNull();

  fireEvent.click(screen.getByRole('combobox', { name: 'Sort Last updated' }));
  fireEvent.click(await screen.findByRole('option', { name: 'Last updated' }));

  expect(screen.getByText('SortP2 Session 17')).toBeTruthy();
  expect(screen.queryByText('SortP2 Session 1')).toBeNull();
  expect(page1Gets).toBe(1);

  await act(async () => {
    resolvePage2Refill?.(Response.json({ data: rows.slice(16), next_page: null, total_count: 30 }));
    await Promise.resolve();
  });

  expect(await screen.findByText('SortP2 Session 31')).toBeTruthy();
  expect(screen.getByText('SortP2 Session 17')).toBeTruthy();
  expect(screen.queryByText('SortP2 Session 16')).toBeNull();
  expect(screen.queryByText('SortP2 Session 1')).toBeNull();
  expect(screen.getByRole('button', { name: 'Next page' }).hasAttribute('disabled')).toBe(true);
  expect(screen.getByRole('button', { name: 'Previous page' }).hasAttribute('disabled')).toBe(false);
  expect(page1Gets).toBe(1);
  expect(page2Gets).toBe(2);
});

test('late retired refill from unmounted list never invalidates fresh remounted Active cache', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/ws_a/deployments');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  const rows = Array.from({ length: 16 }, (_, index) =>
    makeDeployment(`depl_uf_${index + 1}`, `UnmountFresh Dep ${index + 1}`, 'agent_a'),
  );
  let activeGets = 0;
  let resolveOldRefill: ((response: Response) => void) | null = null;

  globalThis.fetch = ((input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname === `/v1/deployments/${rows[0].id}/pause` && init?.method === 'POST') {
      return Promise.resolve(Response.json({ ...rows[0], status: 'paused' }));
    }
    if (url.pathname === '/v1/deployments') {
      if (url.searchParams.get('status') === 'active') {
        activeGets += 1;
        if (activeGets === 1) {
          return Promise.resolve(Response.json({ data: rows.slice(0, 15), next_page: 'cursor_2', total_count: 16 }));
        }
        if (activeGets === 2) {
          return new Promise<Response>((resolve) => {
            resolveOldRefill = resolve;
          });
        }
        return Promise.resolve(Response.json({ data: rows.slice(1), next_page: null, total_count: 15 }));
      }
      return Promise.resolve(Response.json({ data: rows.slice(0, 15), next_page: 'cursor_2', total_count: 16 }));
    }
    return Promise.resolve(Response.json({ data: [] }));
  }) as typeof fetch;

  const firstView = render(
    <I18nProvider initialLocale="en">
      <QueryClientProvider client={client}>
        <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
          <ManagedEntitiesPage config={resourceConfigs.deployments} />
        </WorkspaceContext.Provider>
      </QueryClientProvider>
    </I18nProvider>,
  );

  expect(await screen.findByText('UnmountFresh Dep 1')).toBeTruthy();
  fireEvent.click(screen.getByRole('combobox', { name: 'Status All' }));
  fireEvent.click(await screen.findByRole('option', { name: 'Active' }));
  await waitFor(() => expect(activeGets).toBe(1));

  const row1 = screen.getByText('UnmountFresh Dep 1').closest('tr')!;
  fireEvent.click(within(row1).getByRole('button', { name: 'More actions' }));
  fireEvent.click(await screen.findByRole('menuitem', { name: 'Pause deployment' }));
  await waitFor(() => expect(resolveOldRefill).not.toBeNull());

  firstView.unmount();

  render(
    <I18nProvider initialLocale="en">
      <QueryClientProvider client={client}>
        <WorkspaceContext.Provider value={workspaceValue('org_1', 'ws_a')}>
          <ManagedEntitiesPage config={resourceConfigs.deployments} />
        </WorkspaceContext.Provider>
      </QueryClientProvider>
    </I18nProvider>,
  );

  expect(await screen.findByText('UnmountFresh Dep 1')).toBeTruthy();
  fireEvent.click(screen.getByRole('combobox', { name: 'Status All' }));
  fireEvent.click(await screen.findByRole('option', { name: 'Active' }));
  expect(await screen.findByText('UnmountFresh Dep 16')).toBeTruthy();
  expect(screen.getByRole('button', { name: 'Next page' }).hasAttribute('disabled')).toBe(true);
  expect(activeGets).toBe(3);

  await act(async () => {
    resolveOldRefill?.(Response.json({ data: rows.slice(1, 15), next_page: 'cursor_2', total_count: 16 }));
    await Promise.resolve();
  });
  await new Promise((resolve) => setTimeout(resolve, 20));

  const activePage1Query = client.getQueryCache().find({
    queryKey: managedEntitiesQueryKey('org_1', 'ws_a', 'deployments', null, {
      agentId: undefined,
      status: 'active',
    }),
    exact: true,
  });
  expect(activePage1Query?.state.isInvalidated).toBe(false);

  fireEvent.click(screen.getByRole('combobox', { name: 'Status Active' }));
  fireEvent.click(await screen.findByRole('option', { name: 'All' }));
  expect(await screen.findByText('UnmountFresh Dep 1')).toBeTruthy();

  fireEvent.click(screen.getByRole('combobox', { name: 'Status All' }));
  fireEvent.click(await screen.findByRole('option', { name: 'Active' }));
  expect(await screen.findByText('UnmountFresh Dep 16')).toBeTruthy();
  expect(activeGets).toBe(3);
});
