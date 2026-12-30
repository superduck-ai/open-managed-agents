import { afterEach, describe, expect, test } from 'bun:test';
import { QueryClient } from '@tanstack/react-query';
import { cancelScopeRequests, getScopeSignal, setConsoleRequestContext } from '../shared/api/client';
import { listCreateAgentModels } from '../features/managed-agents/agents/create-dialog-models';
import { quickstartModelsQueryKey } from '../features/managed-agents/query-keys';
import { prefetchRouteDataForHref, resetRoutePreloadCacheForTest } from './route-preload';
import { prefetchRouteData } from './route-data-prefetch';
import {
  jsonResponse,
  mockAgentsApi,
  renderManagedAgentsPage,
  resetManagedAgentsTestState,
  resetTestDom,
  screen,
} from '../features/managed-agents/ManagedAgentsPage.test-utils';

afterEach(() => {
  resetRoutePreloadCacheForTest();
  resetManagedAgentsTestState();
  window.sessionStorage.clear();
});

describe('sidebar hover and focus route data prefetch', () => {
  test('warms exact TanStack Query cache entries for Overview, Sessions, Agents, Deployments, Environments, and Quickstart with zero duplicate fetches on mount', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/dashboard');
    setConsoleRequestContext({ organizationUuid: 'org_test', workspaceId: 'default' });
    const api = mockAgentsApi([
      {
        id: 'agent_prefetched',
        type: 'agent',
        name: 'Prefetched Agent',
        version: 1,
        description: 'Ready on hover',
        model: 'claude-sonnet-4-6',
        system: 'Be helpful.',
        mcp_servers: [],
        tools: [],
        skills: [],
        metadata: {},
        created_at: '2026-12-30T00:00:00Z',
        updated_at: '2026-12-30T00:00:00Z',
        archived_at: null,
      },
    ]);
    const baseFetch = globalThis.fetch;
    const requestedUrls: string[] = [];

    globalThis.fetch = (async (input, init) => {
      const url = String(input);
      requestedUrls.push(url);
      if (/^\/api\/organizations\/org_test\/workspaces\/default\/overview\?/.test(url)) {
        return jsonResponse({
          start_time: '2026-12-01T00:00:00Z',
          end_time: '2026-12-30T00:00:00Z',
          timezone: Intl.DateTimeFormat().resolvedOptions().timeZone,
          agent_count: 1,
          session_count: 4,
          failed_session_count: 0,
          active_agent_count: 1,
          daily: [],
          agents: [],
        });
      }
      if (/^\/api\/console\/organizations\/org_test\/workspaces\/default\/sessions\?/.test(url)) {
        return jsonResponse({
          data: [
            {
              id: 'sess_prefetched',
              type: 'session',
              title: 'Prefetched Session Row',
              status: 'idle',
              agent: 'agent_prefetched',
              environment_id: 'env_prefetched',
              created_at: '2026-12-30T00:00:00Z',
              updated_at: '2026-12-30T00:00:00Z',
              archived_at: null,
              metadata: {},
            },
          ],
          has_more: false,
          next_page: null,
        });
      }
      if (url.startsWith('/v1/deployments?')) {
        return jsonResponse({
          data: [
            {
              id: 'dep_prefetched',
              type: 'deployment',
              name: 'Prefetched Deployment Row',
              status: 'active',
              agent: 'agent_prefetched',
              environment_id: 'env_prefetched',
              schedule: { type: 'cron', cron_expression: '0 9 * * *', timezone: 'UTC' },
              created_at: '2026-12-30T00:00:00Z',
              updated_at: '2026-12-30T00:00:00Z',
              archived_at: null,
            },
          ],
          has_more: false,
          next_page: null,
        });
      }
      if (url.startsWith('/v1/environments?')) {
        return jsonResponse({
          data: [
            {
              id: 'env_prefetched',
              type: 'environment',
              name: 'Prefetched Env Row',
              archived_at: null,
              updated_at: '2026-12-30T00:00:00Z',
              config: { type: 'cloud' },
            },
          ],
          has_more: false,
          next_page: null,
        });
      }
      return baseFetch(input, init);
    }) as typeof fetch;

    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const context = {
      queryClient,
      account: { uuid: 'acct_managed_agents_test', email_address: 'managed-agents-test@example.com' },
      orgUuid: 'org_test',
      workspaceId: 'default',
    };

    await prefetchRouteData('/workspaces/default/dashboard', context);
    await prefetchRouteData('/workspaces/default/dashboard', context);
    expect(requestedUrls.filter((url) => url.includes('/overview?'))).toHaveLength(1);

    await prefetchRouteData('/workspaces/default/sessions', context);
    const sessionsRequestsBeforeMount = requestedUrls.filter((url) => url.includes('/sessions?')).length;
    const agentsLookupBeforeMount = requestedUrls.filter((url) => url.startsWith('/v1/agents?')).length;
    expect(sessionsRequestsBeforeMount).toBe(1);
    expect(agentsLookupBeforeMount).toBe(1);

    const sessionsView = renderManagedAgentsPage('sessions', 'en', { queryClient });
    expect(await screen.findByText('Prefetched Session Row')).toBeTruthy();
    await new Promise((resolve) => setTimeout(resolve, 25));
    expect(requestedUrls.filter((url) => url.includes('/sessions?'))).toHaveLength(sessionsRequestsBeforeMount);
    expect(requestedUrls.filter((url) => url.startsWith('/v1/agents?'))).toHaveLength(agentsLookupBeforeMount);
    sessionsView.unmount();

    await prefetchRouteData('/workspaces/default/agents', context);
    const agentListBeforeMount = requestedUrls.filter((url) => url.startsWith('/v1/agents?')).length;
    const agentsView = renderManagedAgentsPage('agents', 'en', { queryClient });
    expect(await screen.findByText('Prefetched Agent')).toBeTruthy();
    await new Promise((resolve) => setTimeout(resolve, 25));
    expect(requestedUrls.filter((url) => url.startsWith('/v1/agents?'))).toHaveLength(agentListBeforeMount);
    agentsView.unmount();

    await prefetchRouteData('/workspaces/default/deployments', context);
    const deploymentsBeforeMount = requestedUrls.filter((url) => url.startsWith('/v1/deployments?')).length;
    expect(deploymentsBeforeMount).toBe(1);
    const deploymentsView = renderManagedAgentsPage('deployments', 'en', { queryClient });
    expect(await screen.findByText('Prefetched Deployment Row')).toBeTruthy();
    await new Promise((resolve) => setTimeout(resolve, 25));
    expect(requestedUrls.filter((url) => url.startsWith('/v1/deployments?'))).toHaveLength(deploymentsBeforeMount);
    deploymentsView.unmount();

    await prefetchRouteData('/workspaces/default/environments', context);
    const envsBeforeMount = requestedUrls.filter((url) => url.startsWith('/v1/environments?')).length;
    expect(envsBeforeMount).toBe(1);
    const envsView = renderManagedAgentsPage('environments', 'en', { queryClient });
    expect(await screen.findByText('Prefetched Env Row')).toBeTruthy();
    await new Promise((resolve) => setTimeout(resolve, 25));
    expect(requestedUrls.filter((url) => url.startsWith('/v1/environments?'))).toHaveLength(envsBeforeMount);
    envsView.unmount();

    await prefetchRouteData('/workspaces/default/agent-quickstart', context);
    const modelsBeforeMount = requestedUrls.filter((url) => url.includes('/v1/models')).length;
    expect(modelsBeforeMount).toBe(1);
    const quickstartView = renderManagedAgentsPage('quickstart', 'en', { queryClient });
    expect(await screen.findByRole('heading', { name: 'What would you like to build?' })).toBeTruthy();
    await new Promise((resolve) => setTimeout(resolve, 25));
    expect(requestedUrls.filter((url) => url.includes('/v1/models'))).toHaveLength(modelsBeforeMount);
    quickstartView.unmount();

    expect(api.requests.filter((request) => request.method !== 'GET')).toHaveLength(0);
  });

  test('skips sidebar data prefetch when saveData is enabled', async () => {
    const originalConnection = Object.getOwnPropertyDescriptor(navigator, 'connection');
    const fetchCalls: string[] = [];
    const baseFetch = globalThis.fetch;
    globalThis.fetch = (async (input, init) => {
      fetchCalls.push(String(input));
      return baseFetch(input, init);
    }) as typeof fetch;

    try {
      Object.defineProperty(navigator, 'connection', {
        value: { saveData: true },
        configurable: true,
      });
      const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
      prefetchRouteDataForHref('/workspaces/default/sessions', {
        queryClient,
        account: { uuid: 'acct_test', email_address: 'test@example.com' },
        orgUuid: 'org_test',
        workspaceId: 'default',
      });
      await new Promise((resolve) => setTimeout(resolve, 30));
      expect(fetchCalls).toHaveLength(0);
    } finally {
      if (originalConnection) {
        Object.defineProperty(navigator, 'connection', originalConnection);
      } else {
        Reflect.deleteProperty(navigator, 'connection');
      }
      globalThis.fetch = baseFetch;
    }
  });

  test('aborts stale Agents prefetch when switching org and workspace before dynamic import resolves so zero cross-org requests are sent', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/ws_a/dashboard');
    setConsoleRequestContext({ organizationUuid: 'org_a', workspaceId: 'ws_a' });
    const capturedScopeSignal = getScopeSignal();
    const sentRequests: Array<{ url: string; org: string | null; workspace: string | null }> = [];
    const baseFetch = globalThis.fetch;
    globalThis.fetch = (async (input, init) => {
      const headers = new Headers(init?.headers ?? (input instanceof Request ? input.headers : undefined));
      sentRequests.push({
        url: String(input instanceof Request ? input.url : input),
        org: headers.get('x-organization-uuid'),
        workspace: headers.get('x-workspace-id'),
      });
      return jsonResponse({ data: [], has_more: false, next_page: null });
    }) as typeof fetch;

    try {
      const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
      const pendingPrefetch = prefetchRouteData('/workspaces/ws_a/agents', {
        queryClient,
        account: { uuid: 'acct_test', email_address: 'test@example.com' },
        orgUuid: 'org_a',
        workspaceId: 'ws_a',
        scopeSignal: capturedScopeSignal,
      });

      cancelScopeRequests();
      setConsoleRequestContext({ organizationUuid: 'org_b', workspaceId: 'ws_b' });

      await pendingPrefetch;
      await new Promise((resolve) => setTimeout(resolve, 25));
      expect(sentRequests).toHaveLength(0);

      const activeSignal = getScopeSignal();
      await prefetchRouteData('/workspaces/ws_b/agent-quickstart', {
        queryClient,
        account: { uuid: 'acct_test', email_address: 'test@example.com' },
        orgUuid: 'org_b',
        workspaceId: 'ws_b',
        scopeSignal: activeSignal,
      });
      expect(sentRequests).toHaveLength(1);
      expect(sentRequests[0].org).toBe('org_b');
      expect(sentRequests[0].workspace).toBe('ws_b');
    } finally {
      globalThis.fetch = baseFetch;
    }
  });

  test('cold model load preserves active X-Organization-UUID and shares org-scoped cache key with hover prefetch', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/ws_b/agent-quickstart');
    setConsoleRequestContext({ organizationUuid: 'org_b', workspaceId: 'ws_b' });
    const capturedHeaders: Array<{ org: string | null; workspace: string | null }> = [];
    const baseFetch = globalThis.fetch;
    globalThis.fetch = (async (input, init) => {
      const headers = new Headers(init?.headers ?? (input instanceof Request ? input.headers : undefined));
      capturedHeaders.push({
        org: headers.get('x-organization-uuid'),
        workspace: headers.get('x-workspace-id'),
      });
      return jsonResponse({ data: [{ id: 'claude-sonnet-4-6', display_name: 'Claude Sonnet 4.6' }], has_more: false });
    }) as typeof fetch;

    try {
      const coldModels = await listCreateAgentModels('ws_b');
      expect(coldModels).toHaveLength(1);
      expect(capturedHeaders).toEqual([{ org: 'org_b', workspace: 'ws_b' }]);

      const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
      await prefetchRouteData('/workspaces/ws_b/agent-quickstart', {
        queryClient,
        account: { uuid: 'acct_managed_agents_test', email_address: 'managed-agents-test@example.com' },
        orgUuid: 'org_b',
        workspaceId: 'ws_b',
      });
      expect(queryClient.getQueryData(quickstartModelsQueryKey('acct_managed_agents_test', 'org_b', 'ws_b'))).toEqual([
        { id: 'claude-sonnet-4-6', displayName: 'Claude Sonnet 4.6' },
      ]);
      expect(capturedHeaders).toHaveLength(2);
      expect(capturedHeaders[1]).toEqual({ org: 'org_b', workspace: 'ws_b' });
    } finally {
      globalThis.fetch = baseFetch;
    }
  });
});
