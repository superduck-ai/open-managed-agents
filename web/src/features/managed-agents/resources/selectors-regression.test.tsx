import { focusManager, QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, expect, test } from 'bun:test';

import '../../../test/setup';
import { setAnthropicClientForTest } from '../../../shared/api/anthropic';
import { setConsoleRequestContext } from '../../../shared/api/client';
import { I18nProvider } from '../../../shared/i18n';
import { defaultWorkspace } from '../../../shared/workspaces/api';
import { WorkspaceContext, type WorkspaceContextValue } from '../../../shared/workspaces/context';
import { EvaluationCreateDialog } from '../../evaluations/EvaluationDialogs';
import { TaskMountFields } from '../../evaluations/TaskMountFields';
import { SessionCreateDialog } from '../sessions/SessionCreateDialog';
import { DeploymentFormFields } from './deployment-form-fields';
import { initialFormValues } from './model';
import { ManagedVaultSelectField } from './vault-select-field';

const { act, cleanup, fireEvent, render, screen, waitFor } = await import('@testing-library/react');
const originalFetch = globalThis.fetch;
const clients: QueryClient[] = [];

function ensureValidTestOrigin() {
  const happyWindow = window as unknown as { happyDOM?: { setURL?: (url: string) => void } };
  if (typeof happyWindow.happyDOM?.setURL === 'function') {
    happyWindow.happyDOM.setURL('https://oma.duck.ai/workspaces/ws_test/deployments');
    return;
  }
  if (!window.location.origin || window.location.origin === 'null') {
    window.history.replaceState(null, '', '/workspaces/ws_test/deployments');
  }
}

beforeEach(() => {
  ensureValidTestOrigin();
  setAnthropicClientForTest(null);
});

afterEach(() => {
  cleanup();
  clients.splice(0).forEach((client) => client.clear());
  focusManager.setFocused(undefined);
  globalThis.fetch = originalFetch;
  setAnthropicClientForTest(null);
  setConsoleRequestContext({});
});

function createTestQueryClient() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  return client;
}

const workspaceScope: WorkspaceContextValue = {
  orgUuid: 'org_test',
  workspaces: [defaultWorkspace],
  activeWorkspace: defaultWorkspace,
  activeWorkspaceId: 'ws_test',
  isLoading: false,
  error: null,
  selectWorkspace: () => undefined,
  createWorkspace: async () => defaultWorkspace,
  refreshWorkspaces: async () => undefined,
};

test('DeploymentFormFields edit mode resolves page-2 agent, environment, vaults, and memory store by ID', async () => {
  setConsoleRequestContext({ workspaceId: 'ws_test', organizationUuid: 'org_test' });
  const agentId = 'agent_01mock000000000000000025';
  const envId = 'env_01mock0000000000000020';
  const vault20Id = 'vlt_01mock0000000000000020';
  const vault30Id = 'vlt_01mock0000000000000030';
  const memoryId = 'memstore_01mock0000000000000025';

  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname === `/v1/agents/${agentId}`) {
      return Response.json({ id: agentId, name: 'Page2 Agent 25', archived_at: null });
    }
    if (url.pathname === `/v1/environments/${envId}`) {
      return Response.json({ id: envId, name: 'Page2 Env 20', archived_at: null });
    }
    if (url.pathname === `/v1/vaults/${vault20Id}`) {
      return Response.json({ id: vault20Id, type: 'vault', display_name: 'Page2 Vault 20', archived_at: null });
    }
    if (url.pathname === `/v1/vaults/${vault30Id}`) {
      return Response.json({ id: vault30Id, type: 'vault', display_name: 'Page2 Vault 30', archived_at: null });
    }
    if (url.pathname === `/v1/memory_stores/${memoryId}`) {
      return Response.json({ id: memoryId, name: 'Page2 Memory Store 25', archived_at: null });
    }
    return Response.json({ data: [], next_page: null });
  }) as typeof fetch;

  const values = {
    ...initialFormValues('deployments'),
    name: 'Nightly Deployment',
    agentId,
    environmentId: envId,
    vaultIds: [vault20Id, vault30Id],
    originalResources: [{ type: 'memory_store', memory_store_id: memoryId, access: 'read_write' }],
    resourcesChanged: false,
  };

  render(
    <QueryClientProvider client={createTestQueryClient()}>
      <I18nProvider initialLocale="en">
        <DeploymentFormFields values={values} workspaceId="ws_test" editing onChange={() => undefined} />
      </I18nProvider>
    </QueryClientProvider>,
  );

  expect(await screen.findByText('Page2 Agent 25')).toBeTruthy();
  expect(await screen.findByText('Page2 Env 20')).toBeTruthy();
  expect(await screen.findByText('Page2 Vault 20')).toBeTruthy();
  expect(await screen.findByText('Page2 Vault 30')).toBeTruthy();
  expect(await screen.findByText('Page2 Memory Store 25')).toBeTruthy();
  expect(screen.queryByText(memoryId)).toBeNull();
});

test('SessionCreateDialog edit mode resolves read-only page-2 vault display name instead of bare ID', async () => {
  setConsoleRequestContext({ workspaceId: 'ws_test', organizationUuid: 'org_test' });
  const vaultId = 'vlt_01mock0000000000000020';
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname === `/v1/vaults/${vaultId}`) {
      return Response.json({ id: vaultId, type: 'vault', display_name: 'Page2 Secret Vault', archived_at: null });
    }
    return Response.json({ data: [], next_page: null });
  }) as typeof fetch;

  render(
    <QueryClientProvider client={createTestQueryClient()}>
      <I18nProvider initialLocale="en">
        <SessionCreateDialog
          title="Edit session"
          workspaceId="ws_test"
          entity={{
            id: 'sesn_01mock0000000000000001',
            type: 'session',
            title: 'Bound Session',
            agent: { id: 'agent_01mock000000000000000001', type: 'agent', version: 1 },
            environment_id: 'env_01mock0000000000000001',
            vault_ids: [vaultId],
            status: 'idle',
            created_at: '2026-01-01T00:00:00Z',
            updated_at: '2026-01-01T00:00:00Z',
            archived_at: null,
          }}
          onClose={() => undefined}
          onSubmit={async () => undefined}
        />
      </I18nProvider>
    </QueryClientProvider>,
  );

  expect(await screen.findByText('Page2 Secret Vault')).toBeTruthy();
  expect(screen.queryByText(vaultId)).toBeNull();
});

test('SessionCreateDialog refreshes empty environment options when returning from Manage environments tab', async () => {
  setConsoleRequestContext({ workspaceId: 'ws_test', organizationUuid: 'org_test' });
  let environments: Array<{ id: string; name: string; archived_at: null }> = [];

  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname === '/v1/environments') {
      return Response.json({ data: environments, next_page: null });
    }
    return Response.json({
      data: [{ id: 'agent_01mock000000000000000001', name: 'Alpha Agent', archived_at: null }],
      next_page: null,
    });
  }) as typeof fetch;

  render(
    <QueryClientProvider client={createTestQueryClient()}>
      <I18nProvider initialLocale="en">
        <SessionCreateDialog
          title="Create session"
          workspaceId="ws_test"
          onClose={() => undefined}
          onSubmit={async () => undefined}
        />
      </I18nProvider>
    </QueryClientProvider>,
  );

  await waitFor(() =>
    expect(screen.getByRole('combobox', { name: 'Environment' }).textContent).toContain('Select an environment'),
  );

  act(() => focusManager.setFocused(false));
  environments = [{ id: 'env_01mock0000000000000099', name: 'Freshly Created Env', archived_at: null }];
  await act(async () => focusManager.setFocused(true));

  await waitFor(() =>
    expect(screen.getByRole('combobox', { name: 'Environment' }).textContent).toContain('Freshly Created Env'),
  );
});

test('ManagedVaultSelectField loads credential summaries for rows beyond row 8 with bounded concurrency', async () => {
  setConsoleRequestContext({ workspaceId: 'ws_test', organizationUuid: 'org_test' });
  const vaults = Array.from({ length: 20 }, (_, index) => ({
    id: `vlt_01mock00000000000000${String(index + 1).padStart(2, '0')}`,
    type: 'vault' as const,
    display_name: `Vault ${String(index + 1).padStart(2, '0')}`,
    created_at: '2026-01-01T00:00:00Z',
    updated_at: '2026-01-01T00:00:00Z',
    archived_at: null,
  }));

  let inFlight = 0;
  let peakConcurrency = 0;
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname === '/v1/vaults') {
      return Response.json({ data: vaults, next_page: null });
    }
    const credMatch = url.pathname.match(/^\/v1\/vaults\/([^/]+)\/credentials$/);
    if (credMatch) {
      inFlight += 1;
      peakConcurrency = Math.max(peakConcurrency, inFlight);
      await new Promise((resolve) => setTimeout(resolve, 2));
      inFlight -= 1;
      const num = credMatch[1]!.slice(-2);
      return Response.json({
        data: [{ id: `vcrd_${num}`, display_name: `Token ${num}`, auth: { type: 'static_bearer' }, archived_at: null }],
        next_page: null,
      });
    }
    return Response.json({ data: [], next_page: null });
  }) as typeof fetch;

  render(
    <QueryClientProvider client={createTestQueryClient()}>
      <I18nProvider initialLocale="en">
        <ManagedVaultSelectField
          label="Credential vaults"
          workspaceId="ws_test"
          selectedIds={[]}
          onChange={() => undefined}
        />
      </I18nProvider>
    </QueryClientProvider>,
  );

  fireEvent.click(screen.getByRole('combobox', { name: 'Credential vaults' }));
  expect(await screen.findByText('Token 09')).toBeTruthy();
  expect(await screen.findByText('Token 20')).toBeTruthy();
  expect(screen.queryByText('Loading...')).toBeNull();
  expect(peakConcurrency).toBeLessThanOrEqual(4);
});

test('TaskMountFields renders vault display_name instead of bare ID and loads lazily on open', async () => {
  setConsoleRequestContext({ workspaceId: 'ws_test', organizationUuid: 'org_test' });
  const requestedPaths: string[] = [];
  const vaultId = 'vlt_01mock0000000000000001';
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    requestedPaths.push(url.pathname);
    if (url.pathname === '/v1/vaults') {
      return Response.json({
        data: [{ id: vaultId, type: 'vault', display_name: 'Alpha Production Vault', archived_at: null }],
        next_page: null,
      });
    }
    return Response.json({ data: [], next_page: null });
  }) as typeof fetch;

  render(
    <QueryClientProvider client={createTestQueryClient()}>
      <I18nProvider initialLocale="en">
        <TaskMountFields
          workspaceId="ws_test"
          vaultIds={[]}
          files={[]}
          memories={[]}
          onVaultIds={() => undefined}
          onFiles={() => undefined}
          onMemories={() => undefined}
        />
      </I18nProvider>
    </QueryClientProvider>,
  );

  expect(requestedPaths).toEqual([]);
  fireEvent.click(screen.getByRole('combobox', { name: 'Credential vaults, optional' }));
  expect(await screen.findByRole('option', { name: 'Alpha Production Vault' })).toBeTruthy();
  expect(screen.queryByText(vaultId)).toBeNull();
});

test('EvaluationCreateDialog triggers zero eager list requests when opened', () => {
  setConsoleRequestContext({ workspaceId: 'ws_test', organizationUuid: 'org_test' });
  const requestedPaths: string[] = [];
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    requestedPaths.push(new URL(String(input), 'https://oma.duck.ai').pathname);
    return Response.json({ data: [], next_page: null });
  }) as typeof fetch;

  render(
    <QueryClientProvider client={createTestQueryClient()}>
      <WorkspaceContext.Provider value={workspaceScope}>
        <I18nProvider initialLocale="en">
          <EvaluationCreateDialog kind="evaluate" open onOpenChange={() => undefined} />
        </I18nProvider>
      </WorkspaceContext.Provider>
    </QueryClientProvider>,
  );

  expect(screen.getByRole('dialog')).toBeTruthy();
  expect(requestedPaths).toEqual([]);
});
