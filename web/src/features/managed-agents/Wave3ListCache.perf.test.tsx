import '../../test/setup';
import { afterEach, expect, test } from 'bun:test';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { I18nProvider } from '../../shared/i18n';
import { WorkspaceContext } from '../../shared/workspaces/context';
import { defaultWorkspace } from '../../shared/workspaces/api';
import { ManagedEntitiesPage } from './resources/entities';
import { AgentsResourcePage } from './agents/AgentsResourcePage';
import { AgentConfigRenderedEditor } from './agents/create-dialog-rendered';
import { blankAgentTemplate, createDialogAgentConfig } from './agentConfig';
import { resetTestDom } from '../../test/setup';
import { resourceConfigs } from './resources/ManagedResources';

const { cleanup, fireEvent, render, screen, waitFor } = await import('@testing-library/react');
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
