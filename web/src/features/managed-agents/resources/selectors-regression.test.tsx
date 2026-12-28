import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, expect, test } from 'bun:test';

import { resetTestDom } from '../../../test/setup';
import { setAnthropicClientForTest } from '../../../shared/api/anthropic';
import { I18nProvider } from '../../../shared/i18n';
import { defaultWorkspace } from '../../../shared/workspaces/api';
import { WorkspaceContext, type WorkspaceContextValue } from '../../../shared/workspaces/context';
import { EvaluationCreateDialog } from '../../evaluations/EvaluationDialogs';
import { TaskMountFields } from '../../evaluations/TaskMountFields';
import { SessionCreateDialog } from '../sessions/SessionCreateDialog';
import { DeploymentFormFields } from './deployment-form-fields';
import { initialFormValues } from './model';

const { cleanup, fireEvent, render, screen } = await import('@testing-library/react');
const originalFetch = globalThis.fetch;

afterEach(() => {
  cleanup();
  globalThis.fetch = originalFetch;
  setAnthropicClientForTest(null);
});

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
  resetTestDom('https://oma.duck.ai/workspaces/ws_test/deployments');
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname === '/v1/agents/agent_01mock000000000000000025') {
      return Response.json({ id: 'agent_01mock000000000000000025', name: 'Page2 Agent 25', archived_at: null });
    }
    if (url.pathname === '/v1/environments/env_01mock000020') {
      return Response.json({ id: 'env_01mock000020', name: 'Page2 Env 20', archived_at: null });
    }
    if (url.pathname === '/v1/vaults/vlt_01mock000020') {
      return Response.json({
        id: 'vlt_01mock000020',
        type: 'vault',
        display_name: 'Page2 Vault 20',
        archived_at: null,
      });
    }
    if (url.pathname === '/v1/vaults/vlt_01mock000030') {
      return Response.json({
        id: 'vlt_01mock000030',
        type: 'vault',
        display_name: 'Page2 Vault 30',
        archived_at: null,
      });
    }
    if (url.pathname === '/v1/memory_stores/mstr_01mock000025') {
      return Response.json({ id: 'mstr_01mock000025', name: 'Page2 Memory Store 25', archived_at: null });
    }
    return Response.json({ data: [], next_page: null });
  }) as typeof fetch;

  const values = {
    ...initialFormValues('deployments'),
    name: 'Nightly Deployment',
    agentId: 'agent_01mock000000000000000025',
    environmentId: 'env_01mock000020',
    vaultIds: ['vlt_01mock000020', 'vlt_01mock000030'],
    originalResources: [{ type: 'memory_store', memory_store_id: 'mstr_01mock000025', access: 'read_write' }],
    resourcesChanged: false,
  };

  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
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
  expect(screen.queryByText('mstr_01mock000025')).toBeNull();
});

test('SessionCreateDialog edit mode resolves read-only page-2 vault display name instead of bare ID', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/ws_test/sessions');
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname === '/v1/vaults/vlt_01mock000020') {
      return Response.json({
        id: 'vlt_01mock000020',
        type: 'vault',
        display_name: 'Page2 Secret Vault',
        archived_at: null,
      });
    }
    return Response.json({ data: [], next_page: null });
  }) as typeof fetch;

  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <I18nProvider initialLocale="en">
        <SessionCreateDialog
          title="Edit session"
          workspaceId="ws_test"
          entity={{
            id: 'sesn_01mock000001',
            type: 'session',
            title: 'Bound Session',
            agent: { id: 'agent_01', type: 'agent', version: 1 },
            environment_id: 'env_01',
            vault_ids: ['vlt_01mock000020'],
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
  expect(screen.queryByText('vlt_01mock000020')).toBeNull();
});

test('TaskMountFields renders vault display_name instead of bare ID and loads lazily on open', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/ws_test/evaluations');
  const requestedPaths: string[] = [];
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    requestedPaths.push(url.pathname);
    if (url.pathname === '/v1/vaults') {
      return Response.json({
        data: [{ id: 'vlt_01mock000001', type: 'vault', display_name: 'Alpha Production Vault', archived_at: null }],
        next_page: null,
      });
    }
    return Response.json({ data: [], next_page: null });
  }) as typeof fetch;

  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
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
  expect(screen.queryByText('vlt_01mock000001')).toBeNull();
});

test('EvaluationCreateDialog triggers zero eager list requests when opened', () => {
  resetTestDom('https://oma.duck.ai/workspaces/ws_test/evaluations');
  const requestedPaths: string[] = [];
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    requestedPaths.push(new URL(String(input), 'https://oma.duck.ai').pathname);
    return Response.json({ data: [], next_page: null });
  }) as typeof fetch;

  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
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
