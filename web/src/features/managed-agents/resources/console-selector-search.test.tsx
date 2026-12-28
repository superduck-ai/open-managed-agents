import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, expect, test } from 'bun:test';
import { useState } from 'react';

import '../../../test/setup';
import { setAnthropicClientForTest } from '../../../shared/api/anthropic';
import { setConsoleRequestContext } from '../../../shared/api/client';
import { I18nProvider } from '../../../shared/i18n';
import { blankAgentTemplate, createDialogAgentConfig } from '../agentConfig';
import { AgentSkillPickerField } from '../agents/AgentSkillPickerField';
import { SessionFileResourcesField } from '../sessions/SessionFileResourcesField';
import { MemoryStoreSelectField } from './async-pickers';
import { ManagedVaultSelectField } from './vault-select-field';

const { cleanup, fireEvent, render, screen, waitFor } = await import('@testing-library/react');
const originalFetch = globalThis.fetch;
const clients: QueryClient[] = [];

function ensureValidTestOrigin() {
  const happyWindow = window as unknown as { happyDOM?: { setURL?: (url: string) => void } };
  if (typeof happyWindow.happyDOM?.setURL === 'function') {
    happyWindow.happyDOM.setURL('https://oma.duck.ai/workspaces/ws_test/sessions');
    return;
  }
  if (!window.location.origin || window.location.origin === 'null') {
    window.history.replaceState(null, '', '/workspaces/ws_test/sessions');
  }
}

beforeEach(() => {
  ensureValidTestOrigin();
  setAnthropicClientForTest(null);
  setConsoleRequestContext({ organizationUuid: 'org_test', workspaceId: 'ws_test' });
});

afterEach(() => {
  cleanup();
  clients.splice(0).forEach((client) => client.clear());
  globalThis.fetch = originalFetch;
  setAnthropicClientForTest(null);
  setConsoleRequestContext({});
});

function createClient() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  return client;
}

test('ManagedVaultSelectField searches /api/console vaults with cursor pagination without adding search to /v1/vaults', async () => {
  const requests: URL[] = [];
  const selected: string[][] = [];
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    requests.push(url);
    if (url.pathname === '/v1/vaults') {
      return Response.json({
        data: [{ id: 'vlt_01mock0000000000000001', type: 'vault', display_name: 'Default Vault', archived_at: null }],
        next_page: null,
      });
    }
    if (url.pathname === '/api/console/organizations/org_test/workspaces/ws_test/vaults') {
      if (url.searchParams.get('page') === 'cursor_vault_2') {
        return Response.json({
          data: [
            { id: 'vlt_01mock0000000000000099', type: 'vault', display_name: 'Prod Vault Page 2', archived_at: null },
          ],
          next_page: null,
        });
      }
      return Response.json({
        data: [
          { id: 'vlt_01mock0000000000000050', type: 'vault', display_name: 'Prod Vault Page 1', archived_at: null },
        ],
        next_page: 'cursor_vault_2',
      });
    }
    return Response.json({ data: [], next_page: null });
  }) as typeof fetch;

  render(
    <QueryClientProvider client={createClient()}>
      <I18nProvider initialLocale="en">
        <ManagedVaultSelectField
          label="Credential vaults"
          workspaceId="ws_test"
          selectedIds={[]}
          onChange={(ids) => selected.push(ids)}
        />
      </I18nProvider>
    </QueryClientProvider>,
  );

  expect(requests).toHaveLength(0);
  fireEvent.click(screen.getByRole('combobox', { name: 'Credential vaults' }));
  expect(await screen.findByRole('option', { name: 'Default Vault' })).toBeTruthy();

  fireEvent.change(screen.getByRole('combobox', { name: 'Search vaults by name or exact ID' }), {
    target: { value: 'Prod' },
  });
  expect(await screen.findByRole('option', { name: 'Prod Vault Page 1' })).toBeTruthy();
  expect(screen.queryByRole('option', { name: 'Default Vault' })).toBeNull();

  fireEvent.click(await screen.findByRole('button', { name: 'Load more' }));
  const page2Option = await screen.findByRole('option', { name: 'Prod Vault Page 2' });
  fireEvent.click(page2Option);

  expect(selected).toEqual([['vlt_01mock0000000000000099']]);
  expect(requests.filter((u) => u.pathname === '/v1/vaults').every((u) => !u.searchParams.has('search'))).toBe(true);
  const consoleCalls = requests.filter(
    (u) => u.pathname === '/api/console/organizations/org_test/workspaces/ws_test/vaults',
  );
  expect(consoleCalls.map((u) => [u.searchParams.get('search'), u.searchParams.get('page')])).toEqual([
    ['Prod', null],
    ['Prod', 'cursor_vault_2'],
  ]);
});

test('MemoryStoreSelectField searches /api/console memory_stores and falls back cleanly on console search error', async () => {
  const requests: URL[] = [];
  let failConsoleSearch = false;
  let chosen = '';
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    requests.push(url);
    if (url.pathname === '/v1/memory_stores') {
      return Response.json({
        data: [
          { id: 'memstore_01mock00000000000001', name: 'Local Team Notes', archived_at: null },
          { id: 'memstore_01mock00000000000002', name: 'Excluded Store', archived_at: null },
        ],
        next_page: null,
      });
    }
    if (url.pathname === '/api/console/organizations/org_test/workspaces/ws_test/memory_stores') {
      if (failConsoleSearch) {
        return Response.json({ error: { type: 'api_error', message: 'search down' } }, { status: 500 });
      }
      return Response.json({
        data: [
          { id: 'memstore_01mock00000000000099', name: 'Remote Billing Memory', archived_at: null },
          { id: 'memstore_01mock00000000000002', name: 'Excluded Store', archived_at: null },
        ],
        next_page: null,
      });
    }
    return Response.json({ data: [], next_page: null });
  }) as typeof fetch;

  render(
    <QueryClientProvider client={createClient()}>
      <I18nProvider initialLocale="en">
        <MemoryStoreSelectField
          workspaceId="ws_test"
          value=""
          label="Memory store"
          excludeIds={['memstore_01mock00000000000002']}
          onChange={(next) => {
            chosen = next;
          }}
        />
      </I18nProvider>
    </QueryClientProvider>,
  );

  fireEvent.click(screen.getByRole('combobox', { name: 'Memory store' }));
  expect(await screen.findByRole('option', { name: 'Local Team Notes' })).toBeTruthy();
  expect(screen.queryByRole('option', { name: 'Excluded Store' })).toBeNull();

  const searchInput = screen.getByRole('combobox', { name: 'Search options...' });
  fireEvent.change(searchInput, { target: { value: 'Billing' } });
  expect(await screen.findByRole('option', { name: 'Remote Billing Memory' })).toBeTruthy();
  expect(screen.queryByRole('option', { name: 'Excluded Store' })).toBeNull();

  failConsoleSearch = true;
  fireEvent.change(searchInput, { target: { value: 'Local Team' } });
  expect(await screen.findByRole('option', { name: 'Local Team Notes' })).toBeTruthy();

  fireEvent.click(screen.getByRole('option', { name: 'Local Team Notes' }));
  expect(chosen).toBe('memstore_01mock00000000000001');
  expect(requests.filter((u) => u.pathname === '/v1/memory_stores').every((u) => !u.searchParams.has('search'))).toBe(
    true,
  );
});

test('SessionFileResourcesField avoids eager preload, searches /api/console files, and updates mount placeholder', async () => {
  const requests: URL[] = [];
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    requests.push(url);
    if (url.pathname === '/v1/files') {
      return Response.json({
        data: [
          {
            id: 'file_01mock0000000000000001',
            type: 'file',
            filename: 'first.txt',
            mime_type: 'text/plain',
            size_bytes: 128,
            downloadable: true,
            created_at: '2026-01-01T00:00:00Z',
          },
        ],
        has_more: true,
        last_id: 'file_01mock0000000000000001',
      });
    }
    if (url.pathname === '/api/console/organizations/org_test/workspaces/ws_test/files') {
      return Response.json({
        data: [
          {
            id: 'file_01mock0000000000000077',
            type: 'file',
            filename: 'quarterly_report.csv',
            mime_type: 'text/csv',
            size_bytes: 4096,
            downloadable: true,
            created_at: '2026-01-02T00:00:00Z',
          },
        ],
        next_page: null,
      });
    }
    return Response.json({ data: [], next_page: null });
  }) as typeof fetch;

  function Harness() {
    const [resources, setResources] = useState([{ fileId: '', mountPath: '' }]);
    return <SessionFileResourcesField resources={resources} workspaceId="ws_test" onChange={setResources} />;
  }

  render(
    <QueryClientProvider client={createClient()}>
      <I18nProvider initialLocale="en">
        <Harness />
      </I18nProvider>
    </QueryClientProvider>,
  );

  expect(requests).toHaveLength(0);
  fireEvent.click(screen.getByRole('combobox', { name: 'File ID' }));
  expect(await screen.findByRole('option', { name: 'first.txt (128 B)' })).toBeTruthy();

  fireEvent.change(screen.getByRole('combobox', { name: 'Search options...' }), {
    target: { value: 'quarterly' },
  });
  const matchedFile = await screen.findByRole('option', { name: 'quarterly_report.csv (4.0 KB)' });
  fireEvent.click(matchedFile);

  await waitFor(() =>
    expect(screen.getByLabelText('Mount path (optional)').getAttribute('placeholder')).toBe('quarterly_report.csv'),
  );
  expect(requests.some((u) => u.pathname === '/v1/files' && u.searchParams.get('limit') === '1000')).toBe(false);
  expect(
    requests.some(
      (u) =>
        u.pathname === '/api/console/organizations/org_test/workspaces/ws_test/files' &&
        u.searchParams.get('search') === 'quarterly',
    ),
  ).toBe(true);
});

test('AgentSkillPickerField loads lazily on open, searches /api/console skills with offset pagination, and resolves selected pills', async () => {
  const requests: URL[] = [];
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    requests.push(url);
    if (url.pathname === '/v1/skills/skill_01existing000000000001') {
      return Response.json({
        id: 'skill_01existing000000000001',
        display_title: 'Existing Custom Skill',
        latest_version: '2',
        source: 'custom',
      });
    }
    if (url.pathname === '/v1/skills') {
      return Response.json({
        data: [
          { id: 'skill_01page1000000000000001', display_title: 'Page 1 Skill', latest_version: '1', source: 'custom' },
        ],
        next_page: null,
      });
    }
    if (url.pathname === '/api/console/organizations/org_test/workspaces/ws_test/skills') {
      if (url.searchParams.get('offset') === '1') {
        return Response.json({
          data: [
            {
              id: 'skill_01remote000000000002',
              display_title: 'Remote Analytics 2',
              latest_version: '1',
              source: 'anthropic',
            },
          ],
          total_count: 2,
          counts: { all: 2, builtin: 1, custom: 1 },
        });
      }
      return Response.json({
        data: [
          {
            id: 'skill_01remote000000000001',
            display_title: 'Remote Analytics 1',
            latest_version: '1',
            source: 'custom',
          },
        ],
        total_count: 2,
        counts: { all: 2, builtin: 1, custom: 1 },
      });
    }
    return Response.json({ data: [], next_page: null });
  }) as typeof fetch;

  function Harness() {
    const [draft, setDraft] = useState(() => ({
      ...createDialogAgentConfig(blankAgentTemplate, 'en'),
      skills: [{ type: 'custom' as const, skill_id: 'skill_01existing000000000001', version: 'latest' }],
    }));
    return (
      <AgentSkillPickerField
        orgUuid="org_test"
        workspaceId="ws_test"
        draft={draft}
        onChange={setDraft}
        onCreateSkill={() => undefined}
      />
    );
  }

  render(
    <QueryClientProvider client={createClient()}>
      <I18nProvider initialLocale="en">
        <Harness />
      </I18nProvider>
    </QueryClientProvider>,
  );

  expect(await screen.findByText('Existing Custom Skill')).toBeTruthy();
  expect(requests.some((u) => u.pathname === '/v1/skills')).toBe(false);

  fireEvent.click(screen.getByRole('combobox', { name: 'Add skill' }));
  expect(await screen.findByRole('option', { name: 'Page 1 Skill' })).toBeTruthy();

  fireEvent.change(screen.getByRole('combobox', { name: 'Search skills...' }), {
    target: { value: 'Analytics' },
  });
  expect(await screen.findByRole('option', { name: 'Remote Analytics 1' })).toBeTruthy();

  fireEvent.click(await screen.findByRole('button', { name: 'Load more' }));
  const remote2 = await screen.findByRole('option', { name: 'Remote Analytics 2' });
  fireEvent.click(remote2);

  expect(await screen.findByRole('button', { name: 'Remove Remote Analytics 2' })).toBeTruthy();
  const skillConsoleCalls = requests.filter(
    (u) => u.pathname === '/api/console/organizations/org_test/workspaces/ws_test/skills',
  );
  expect(skillConsoleCalls.map((u) => [u.searchParams.get('query'), u.searchParams.get('offset')])).toEqual([
    ['Analytics', '0'],
    ['Analytics', '1'],
  ]);
});
