import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, expect, test } from 'bun:test';
import { useState } from 'react';

import { resetTestDom } from '../../../test/setup';
import { setAnthropicClientForTest } from '../../../shared/api/anthropic';
import { setConsoleRequestContext } from '../../../shared/api/client';
import { I18nProvider } from '../../../shared/i18n';
import { blankAgentTemplate, createDialogAgentConfig } from '../agentConfig';
import { AgentSkillPickerField } from '../agents/AgentSkillPickerField';
import { SessionFileResourcesField } from '../sessions/SessionFileResourcesField';
import { MemoryStoreSelectField } from './async-pickers';
import { ManagedVaultSelectField } from './vault-select-field';

const { act, cleanup, fireEvent, render, screen, waitFor } = await import('@testing-library/react');
const originalFetch = globalThis.fetch;
const clients: QueryClient[] = [];

let previousUrl = '/';

beforeEach(() => {
  previousUrl = window.location.href;
  resetTestDom('/workspaces/ws_test/sessions');
  setAnthropicClientForTest(null);
  setConsoleRequestContext({ organizationUuid: 'org_test', workspaceId: 'ws_test' });
});

afterEach(() => {
  cleanup();
  clients.splice(0).forEach((client) => client.clear());
  globalThis.fetch = originalFetch;
  setAnthropicClientForTest(null);
  setConsoleRequestContext({});
  resetTestDom(previousUrl);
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

test('SessionFileResourcesField shows search error instead of empty state when console search fails and Retry finds page-2 file', async () => {
  let consoleSearchAttempts = 0;
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname === '/v1/files') {
      return Response.json({
        data: [
          {
            id: 'file_012345678901234567890001',
            type: 'file',
            filename: 'a.txt',
            mime_type: 'text/plain',
            size_bytes: 10,
            downloadable: true,
            created_at: '2026-01-01T00:00:00Z',
          },
        ],
        has_more: true,
        last_id: 'file_012345678901234567890001',
      });
    }
    if (url.pathname === '/api/console/organizations/org_test/workspaces/ws_test/files') {
      consoleSearchAttempts += 1;
      if (consoleSearchAttempts === 1) {
        return Response.json({ error: { type: 'api_error', message: 'boom' } }, { status: 500 });
      }
      return Response.json({
        data: [
          {
            id: 'file_012345678901234567890002',
            type: 'file',
            filename: 'b.txt',
            mime_type: 'text/plain',
            size_bytes: 20,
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

  fireEvent.click(screen.getByRole('combobox', { name: 'File ID' }));
  expect(await screen.findByRole('option', { name: 'a.txt (10 B)' })).toBeTruthy();

  fireEvent.change(screen.getByRole('combobox', { name: 'Search options...' }), { target: { value: 'b.txt' } });
  const retryButton = await screen.findByRole('button', { name: 'Retry' });
  expect(screen.queryByText('No files found.')).toBeNull();

  fireEvent.click(retryButton);
  expect(await screen.findByRole('option', { name: 'b.txt (20 B)' })).toBeTruthy();
  expect(consoleSearchAttempts).toBe(2);
});

test('File and Skill pickers route 19, 20, 23, and 24-char ID queries to console search instead of exact 404 lookup', async () => {
  const fullFileId = 'file_012345678901234567890123';
  const fullSkillId = 'skill_012345678901234567890123';
  const requests: URL[] = [];

  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    requests.push(url);
    if (url.pathname === '/v1/files') {
      return Response.json({ data: [], has_more: false });
    }
    if (url.pathname === '/api/console/organizations/org_test/workspaces/ws_test/files') {
      const q = url.searchParams.get('search') ?? '';
      return Response.json({
        data: fullFileId.includes(q)
          ? [
              {
                id: fullFileId,
                type: 'file',
                filename: 'target.csv',
                mime_type: 'text/csv',
                size_bytes: 512,
                downloadable: true,
                created_at: '2026-01-01T00:00:00Z',
              },
            ]
          : [],
        next_page: null,
      });
    }
    if (url.pathname === '/v1/skills') {
      return Response.json({ data: [], next_page: null });
    }
    if (url.pathname === '/api/console/organizations/org_test/workspaces/ws_test/skills') {
      const q = url.searchParams.get('query') ?? '';
      return Response.json({
        data: fullSkillId.includes(q)
          ? [{ id: fullSkillId, display_title: 'Target Skill', latest_version: '1', source: 'custom' }]
          : [],
        total_count: fullSkillId.includes(q) ? 1 : 0,
      });
    }
    return Response.json({ error: { type: 'not_found_error', message: 'not found' } }, { status: 404 });
  }) as typeof fetch;

  function Harness() {
    const [resources, setResources] = useState([{ fileId: '', mountPath: '' }]);
    const [draft, setDraft] = useState(() => createDialogAgentConfig(blankAgentTemplate, 'en'));
    return (
      <>
        <SessionFileResourcesField resources={resources} workspaceId="ws_test" onChange={setResources} />
        <AgentSkillPickerField
          orgUuid="org_test"
          workspaceId="ws_test"
          draft={draft}
          onChange={setDraft}
          onCreateSkill={() => undefined}
        />
      </>
    );
  }

  render(
    <QueryClientProvider client={createClient()}>
      <I18nProvider initialLocale="en">
        <Harness />
      </I18nProvider>
    </QueryClientProvider>,
  );

  fireEvent.click(screen.getByRole('combobox', { name: 'File ID' }));
  const fileSearchInput = await screen.findByRole('combobox', { name: 'Search options...' });
  for (const suffixLen of [19, 20, 23, 24]) {
    const query = `file_${'012345678901234567890123'.slice(0, suffixLen)}`;
    fireEvent.change(fileSearchInput, { target: { value: query } });
    expect(await screen.findByRole('option', { name: 'target.csv (512 B)' })).toBeTruthy();
  }
  expect(requests.some((u) => u.pathname.startsWith('/v1/files/'))).toBe(false);

  fireEvent.click(screen.getByRole('combobox', { name: 'Add skill' }));
  const skillSearchInput = await screen.findByRole('combobox', { name: 'Search skills...' });
  for (const suffixLen of [19, 20, 23, 24]) {
    const query = `skill_${'012345678901234567890123'.slice(0, suffixLen)}`;
    fireEvent.change(skillSearchInput, { target: { value: query } });
    expect(await screen.findByRole('option', { name: 'Target Skill' })).toBeTruthy();
  }
  expect(requests.some((u) => u.pathname.startsWith('/v1/skills/'))).toBe(false);
});

test('single-select keyboard ArrowDown then Enter restores focus to combobox trigger button', async () => {
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname === '/v1/memory_stores') {
      return Response.json({
        data: [
          { id: 'memstore_01mock00000000000001', name: 'Alpha Memory', archived_at: null },
          { id: 'memstore_01mock00000000000002', name: 'Beta Memory', archived_at: null },
        ],
        next_page: null,
      });
    }
    return Response.json({ data: [], next_page: null });
  }) as typeof fetch;

  function Harness() {
    const [value, setValue] = useState('');
    return <MemoryStoreSelectField workspaceId="ws_test" value={value} label="Memory store" onChange={setValue} />;
  }

  render(
    <QueryClientProvider client={createClient()}>
      <I18nProvider initialLocale="en">
        <Harness />
      </I18nProvider>
    </QueryClientProvider>,
  );

  const trigger = screen.getByRole('combobox', { name: 'Memory store' });
  trigger.focus();
  fireEvent.keyDown(trigger, { key: 'ArrowDown' });
  expect(await screen.findByRole('option', { name: 'Alpha Memory' })).toBeTruthy();

  const searchInput = screen.getByRole('combobox', { name: 'Search options...' });
  const previousEvent = globalThis.Event;
  globalThis.Event = window.Event;
  try {
    fireEvent.keyDown(searchInput, { key: 'ArrowDown', code: 'ArrowDown' });
    fireEvent.keyDown(searchInput, { key: 'Enter', code: 'Enter' });
  } finally {
    globalThis.Event = previousEvent;
  }

  await waitFor(() => expect(trigger.getAttribute('aria-expanded')).toBe('false'));
  await waitFor(() => expect(document.activeElement).toBe(trigger));
});

test('AgentSkillPickerField shows Unavailable on 404 skill and preserves omitted version on sibling when removed', async () => {
  let resolveKeep: ((value: Response) => void) | null = null;
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname === '/v1/skills/skill_gone000000000000000001') {
      return Response.json({ error: { type: 'not_found_error', message: 'not found' } }, { status: 404 });
    }
    if (url.pathname === '/v1/skills/skill_keep000000000000000002') {
      return await new Promise<Response>((resolve) => {
        resolveKeep = resolve;
      });
    }
    return Response.json({ data: [], next_page: null });
  }) as typeof fetch;

  let latestSkills: Array<Record<string, unknown>> = [];
  let createdCount = 0;

  function Harness() {
    const [draft, setDraft] = useState(() => ({
      ...createDialogAgentConfig(blankAgentTemplate, 'en'),
      skills: [
        { type: 'custom', skill_id: 'skill_gone000000000000000001', version: '1' },
        { type: 'custom', skill_id: 'skill_keep000000000000000002' },
      ] as Array<Record<string, unknown>>,
    }));
    latestSkills = draft.skills;
    return (
      <AgentSkillPickerField
        orgUuid="org_test"
        workspaceId="ws_test"
        draft={draft}
        onChange={setDraft}
        onCreateSkill={() => {
          createdCount += 1;
        }}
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

  expect(screen.getByText('skill_keep000000000000000002')).toBeTruthy();
  expect(await screen.findByText('skill_gone000000000000000001 (Unavailable)')).toBeTruthy();

  fireEvent.click(screen.getByRole('button', { name: 'Remove skill_gone000000000000000001 (Unavailable)' }));
  await waitFor(() => expect(latestSkills).toEqual([{ type: 'custom', skill_id: 'skill_keep000000000000000002' }]));
  expect('version' in latestSkills[0]!).toBe(false);

  resolveKeep?.(
    Response.json({
      id: 'skill_keep000000000000000002',
      display_title: 'Keep Skill',
      latest_version: '3',
      source: 'custom',
    }),
  );
  expect(await screen.findByText('Keep Skill')).toBeTruthy();

  fireEvent.click(screen.getByRole('combobox', { name: 'Add skill' }));
  const searchInput = await screen.findByRole('combobox', { name: 'Search skills...' });
  fireEvent.change(searchInput, { target: { value: 'stale query' } });
  fireEvent.click(screen.getByRole('button', { name: 'Create skill' }));
  expect(createdCount).toBe(1);

  fireEvent.click(screen.getByRole('combobox', { name: 'Add skill' }));
  expect((await screen.findByRole('combobox', { name: 'Search skills...' })).getAttribute('value')).toBe('');
});

test('closed AgentSkillPickerField hydrates large selected sets via paginated catalog without firing per-ID detail storm', async () => {
  const requests: URL[] = [];
  const selectedIds = Array.from({ length: 25 }, (_, i) => `skill_bulk${String(i + 1).padStart(20, '0')}`);

  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    requests.push(url);
    if (url.pathname === '/v1/skills') {
      return Response.json({
        data: selectedIds.map((id, idx) => ({
          id,
          display_title: `Bulk Skill ${idx + 1}`,
          latest_version: '1',
          source: 'custom',
        })),
        next_page: null,
      });
    }
    return Response.json({ error: { type: 'not_found_error', message: 'unexpected detail call' } }, { status: 404 });
  }) as typeof fetch;

  function Harness() {
    const [draft, setDraft] = useState(() => ({
      ...createDialogAgentConfig(blankAgentTemplate, 'en'),
      skills: selectedIds.map((skillId) => ({ type: 'custom', skill_id: skillId })),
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

  expect(await screen.findByText('Bulk Skill 25')).toBeTruthy();
  expect(requests.filter((u) => u.pathname === '/v1/skills')).toHaveLength(1);
  expect(requests.filter((u) => u.pathname.startsWith('/v1/skills/'))).toHaveLength(0);
});

test('MemoryStoreSelectField displays empty state when excludeIds filters out the only matching store', async () => {
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname === '/v1/memory_stores') {
      return Response.json({
        data: [{ id: 'memstore_01mock00000000000002', name: 'Excluded Only Store', archived_at: null }],
        next_page: null,
      });
    }
    if (url.pathname === '/api/console/organizations/org_test/workspaces/ws_test/memory_stores') {
      return Response.json({
        data: [{ id: 'memstore_01mock00000000000002', name: 'Excluded Only Store', archived_at: null }],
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
          onChange={() => undefined}
        />
      </I18nProvider>
    </QueryClientProvider>,
  );

  fireEvent.click(screen.getByRole('combobox', { name: 'Memory store' }));
  expect(await screen.findByText('No memory stores found')).toBeTruthy();

  fireEvent.change(screen.getByRole('combobox', { name: 'Search options...' }), {
    target: { value: 'Excluded Only' },
  });
  expect(await screen.findByText('No memory stores found')).toBeTruthy();
});

function skillPickerElement(client: QueryClient, selectedIds: readonly string[]) {
  const draft = {
    ...createDialogAgentConfig(blankAgentTemplate, 'en'),
    skills: selectedIds.map((skillId) => ({ type: 'custom', skill_id: skillId })),
  };
  return (
    <QueryClientProvider client={client}>
      <I18nProvider initialLocale="en">
        <AgentSkillPickerField
          orgUuid="org_test"
          workspaceId="ws_test"
          draft={draft}
          onChange={() => undefined}
          onCreateSkill={() => undefined}
        />
      </I18nProvider>
    </QueryClientProvider>
  );
}

test('AgentSkillPickerField preserves page-1 names and falls back immediately without retrying failed bulk page 2 under retry: 1 client', async () => {
  const client = new QueryClient({ defaultOptions: { queries: { retry: 1 } } });
  clients.push(client);
  const detailCalls: string[] = [];
  let page2Requests = 0;
  const firstEight = Array.from({ length: 8 }, (_, idx) => `skill_bulkerr${String(idx + 1).padStart(16, '0')}`);
  const ninthId = 'skill_bulkerr0000000000000009';
  let releaseBulkPage1: ((res: Response) => void) | null = null;
  let holdBulkPage1 = false;

  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname === '/v1/skills') {
      if (url.searchParams.get('page') === 'cursor_page_2') {
        page2Requests += 1;
        return Response.json({ error: { type: 'api_error', message: 'page 2 down' } }, { status: 500 });
      }
      const response = Response.json({
        data: firstEight.map((id, idx) => ({
          id,
          display_title: `Skill ${idx + 1}`,
          latest_version: '1',
          source: 'custom',
        })),
        next_page: 'cursor_page_2',
      });
      if (holdBulkPage1) {
        return await new Promise<Response>((resolve) => {
          releaseBulkPage1 = resolve;
        });
      }
      return response;
    }
    if (url.pathname.startsWith('/v1/skills/')) {
      const id = url.pathname.slice('/v1/skills/'.length);
      detailCalls.push(id);
      const index = id === ninthId ? 9 : firstEight.indexOf(id) + 1;
      return Response.json({
        id,
        display_title: `Skill ${index}`,
        latest_version: '1',
        source: 'custom',
      });
    }
    return Response.json({ data: [], next_page: null });
  }) as typeof fetch;

  const { rerender } = render(skillPickerElement(client, firstEight));

  expect(await screen.findByText('Skill 8')).toBeTruthy();
  expect(detailCalls).toHaveLength(8);
  detailCalls.length = 0;

  holdBulkPage1 = true;
  rerender(skillPickerElement(client, [...firstEight, ninthId]));
  await waitFor(() => expect(releaseBulkPage1).not.toBeNull());
  expect(screen.getByText('Skill 1')).toBeTruthy();
  expect(screen.getByText('Skill 8')).toBeTruthy();
  expect(detailCalls).toHaveLength(0);

  releaseBulkPage1?.(
    Response.json({
      data: firstEight.map((id, idx) => ({
        id,
        display_title: `Skill ${idx + 1}`,
        latest_version: '1',
        source: 'custom',
      })),
      next_page: 'cursor_page_2',
    }),
  );

  expect(await screen.findByText('Skill 9')).toBeTruthy();
  expect(screen.getByText('Skill 1')).toBeTruthy();
  expect(page2Requests).toBe(1);
  expect(detailCalls).toEqual([ninthId]);
});

test('AgentSkillPickerField keeps fresh 404 Unavailable on 9->1 drop and when switching back to original 9 skills', async () => {
  const client = createClient();
  const nineIds = Array.from({ length: 9 }, (_, idx) => `skill_drop404${String(idx + 1).padStart(16, '0')}`);
  const survivingId = nineIds[0]!;
  let deleted = false;

  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname === '/v1/skills') {
      return Response.json({
        data: nineIds.map((id, idx) => ({
          id,
          display_title: `Bulk Nine ${idx + 1}`,
          latest_version: '1',
          source: 'custom',
        })),
        next_page: null,
      });
    }
    if (url.pathname === `/v1/skills/${survivingId}`) {
      if (deleted) {
        return Response.json({ error: { type: 'not_found_error', message: 'gone' } }, { status: 404 });
      }
      return Response.json({ id: survivingId, display_title: 'Bulk Nine 1', latest_version: '1', source: 'custom' });
    }
    return Response.json({ data: [], next_page: null });
  }) as typeof fetch;

  const { rerender } = render(skillPickerElement(client, nineIds));

  expect(await screen.findByText('Bulk Nine 9')).toBeTruthy();

  deleted = true;
  rerender(skillPickerElement(client, [survivingId]));
  await act(async () => {
    await client.invalidateQueries({ queryKey: ['skill-picker', 'selected'] });
  });

  expect(await screen.findByText(`${survivingId} (Unavailable)`)).toBeTruthy();
  expect(screen.queryByText('Bulk Nine 1')).toBeNull();

  rerender(skillPickerElement(client, nineIds));
  expect(await screen.findByText('Bulk Nine 9')).toBeTruthy();
  expect(screen.getByText(`${survivingId} (Unavailable)`)).toBeTruthy();
  expect(screen.queryByText('Bulk Nine 1')).toBeNull();
});

test('AgentSkillPickerField prevents delayed in-flight bulk page 1 from overwriting a fresher 404 after 9->8 switch', async () => {
  const client = createClient();
  const nineIds = Array.from({ length: 9 }, (_, idx) => `skill_race404${String(idx + 1).padStart(16, '0')}`);
  const deletedId = nineIds[0]!;
  const eightIds = nineIds.slice(0, 8);
  let resolvePage1: ((res: Response) => void) | null = null;

  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname === '/v1/skills') {
      return await new Promise<Response>((resolve) => {
        resolvePage1 = resolve;
      });
    }
    if (url.pathname === `/v1/skills/${deletedId}`) {
      return Response.json({ error: { type: 'not_found_error', message: 'deleted' } }, { status: 404 });
    }
    if (url.pathname.startsWith('/v1/skills/')) {
      const id = url.pathname.slice('/v1/skills/'.length);
      return Response.json({ id, display_title: `Live ${id.slice(-2)}`, latest_version: '1', source: 'custom' });
    }
    return Response.json({ data: [], next_page: null });
  }) as typeof fetch;

  const { rerender } = render(skillPickerElement(client, nineIds));
  await waitFor(() => expect(resolvePage1).not.toBeNull());

  rerender(skillPickerElement(client, eightIds));
  expect(await screen.findByText(`${deletedId} (Unavailable)`)).toBeTruthy();

  await act(async () => {
    resolvePage1?.(
      Response.json({
        data: nineIds.map((id, idx) => ({
          id,
          display_title: `Stale Bulk ${idx + 1}`,
          latest_version: '1',
          source: 'custom',
        })),
        next_page: null,
      }),
    );
    await new Promise((resolve) => setTimeout(resolve, 20));
  });

  expect(screen.getByText(`${deletedId} (Unavailable)`)).toBeTruthy();
  expect(screen.queryByText('Stale Bulk 1')).toBeNull();
});

for (const resolveBeforeSwitchBack of [true, false]) {
  test(`AgentSkillPickerField preserves 404 across 9->1->9 when delayed page 1 resolves ${resolveBeforeSwitchBack ? 'before' : 'after'} switching back`, async () => {
    const client = createClient();
    const prefix = resolveBeforeSwitchBack ? 'skill_combobef' : 'skill_comboaft';
    const nineIds = Array.from({ length: 9 }, (_, idx) => `${prefix}${String(idx + 1).padStart(14, '0')}`);
    const deletedId = nineIds[0]!;
    let resolvePage1: ((res: Response) => void) | null = null;

    globalThis.fetch = (async (input: RequestInfo | URL) => {
      const url = new URL(String(input), 'https://oma.duck.ai');
      if (url.pathname === '/v1/skills') {
        return await new Promise<Response>((resolve) => {
          resolvePage1 = resolve;
        });
      }
      if (url.pathname === `/v1/skills/${deletedId}`) {
        return Response.json({ error: { type: 'not_found_error', message: 'deleted' } }, { status: 404 });
      }
      return Response.json({ data: [], next_page: null });
    }) as typeof fetch;

    const { rerender } = render(skillPickerElement(client, nineIds));
    await waitFor(() => expect(resolvePage1).not.toBeNull());
    await new Promise((resolve) => setTimeout(resolve, 10));

    rerender(skillPickerElement(client, [deletedId]));
    expect(await screen.findByText(`${deletedId} (Unavailable)`)).toBeTruthy();
    await new Promise((resolve) => setTimeout(resolve, 10));

    const finishPage1 = async () => {
      await act(async () => {
        resolvePage1?.(
          Response.json({
            data: nineIds.map((id, idx) => ({
              id,
              display_title: `Delayed Bulk ${idx + 1}`,
              latest_version: '1',
              source: 'custom',
            })),
            next_page: null,
          }),
        );
        await new Promise((resolve) => setTimeout(resolve, 20));
      });
    };

    if (resolveBeforeSwitchBack) {
      await finishPage1();
      rerender(skillPickerElement(client, nineIds));
    } else {
      rerender(skillPickerElement(client, nineIds));
      await finishPage1();
    }

    expect(await screen.findByText('Delayed Bulk 9')).toBeTruthy();
    expect(screen.getByText(`${deletedId} (Unavailable)`)).toBeTruthy();
    expect(screen.queryByText('Delayed Bulk 1')).toBeNull();
  });
}

test('AgentSkillPickerField reuses cached catalog pages across consecutive drafts without firing per-ID detail storm', async () => {
  const client = createClient();
  const listCursors: Array<string | null> = [];
  const detailCalls: string[] = [];

  const pageItems = (pageIndex: number) =>
    Array.from({ length: 100 }, (_, offset) => {
      const globalNum = pageIndex * 100 + offset + 1;
      return {
        id: `skill_cat${String(globalNum).padStart(20, '0')}`,
        display_title: `Catalog Skill ${globalNum}`,
        latest_version: '1',
        source: 'custom',
      };
    });

  const draftAIds = pageItems(0)
    .slice(0, 9)
    .map((item) => item.id);
  const draftBIds = [1, 2, 3, 4, 5].flatMap((pageIndex) => pageItems(pageIndex).map((item) => item.id));

  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname === '/v1/skills') {
      const cursor = url.searchParams.get('page');
      listCursors.push(cursor);
      const pageIndex = cursor ? Number(cursor.replace('p', '')) : 0;
      return Response.json({
        data: pageItems(pageIndex),
        next_page: pageIndex < 5 ? `p${pageIndex + 1}` : null,
      });
    }
    if (url.pathname.startsWith('/v1/skills/')) {
      detailCalls.push(url.pathname);
    }
    return Response.json({ error: { type: 'not_found_error', message: 'unexpected' } }, { status: 404 });
  }) as typeof fetch;

  const { rerender } = render(skillPickerElement(client, draftAIds));

  expect(await screen.findByText('Catalog Skill 9')).toBeTruthy();
  expect(listCursors).toEqual([null]);
  expect(detailCalls).toEqual([]);

  listCursors.length = 0;
  rerender(skillPickerElement(client, draftBIds));

  expect(await screen.findByText('Catalog Skill 101')).toBeTruthy();
  expect(await screen.findByText('Catalog Skill 600')).toBeTruthy();
  expect(listCursors).toEqual(['p1', 'p2', 'p3', 'p4', 'p5']);
  expect(detailCalls).toEqual([]);
});

test('Vault and Memory Store pickers route 23-char partial IDs to console search instead of exact 404 lookup', async () => {
  const fullVaultId = 'vlt_012345678901234567890123';
  const partialVaultId = 'vlt_01234567890123456789012';
  const fullStoreId = 'memstore_012345678901234567890123';
  const partialStoreId = 'memstore_01234567890123456789012';
  const requests: URL[] = [];

  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    requests.push(url);
    if (url.pathname === '/api/console/organizations/org_test/workspaces/ws_test/vaults') {
      const q = url.searchParams.get('search') ?? '';
      return Response.json({
        data: fullVaultId.includes(q)
          ? [{ id: fullVaultId, type: 'vault', display_name: 'Matched Vault 23', archived_at: null }]
          : [],
        next_page: null,
      });
    }
    if (url.pathname === '/api/console/organizations/org_test/workspaces/ws_test/memory_stores') {
      const q = url.searchParams.get('search') ?? '';
      return Response.json({
        data: fullStoreId.includes(q) ? [{ id: fullStoreId, name: 'Matched Store 23', archived_at: null }] : [],
        next_page: null,
      });
    }
    if (url.pathname === '/v1/vaults' || url.pathname === '/v1/memory_stores') {
      return Response.json({ data: [], next_page: null });
    }
    return Response.json({ error: { type: 'not_found_error', message: 'not found' } }, { status: 404 });
  }) as typeof fetch;

  render(
    <QueryClientProvider client={createClient()}>
      <I18nProvider initialLocale="en">
        <ManagedVaultSelectField
          label="Credential vaults"
          workspaceId="ws_test"
          selectedIds={[]}
          onChange={() => undefined}
        />
        <MemoryStoreSelectField workspaceId="ws_test" value="" label="Memory store" onChange={() => undefined} />
      </I18nProvider>
    </QueryClientProvider>,
  );

  fireEvent.click(screen.getByRole('combobox', { name: 'Credential vaults' }));
  fireEvent.change(await screen.findByRole('combobox', { name: 'Search vaults by name or exact ID' }), {
    target: { value: partialVaultId },
  });
  expect(await screen.findByRole('option', { name: 'Matched Vault 23' })).toBeTruthy();
  expect(
    requests.some((u) => u.pathname === `/v1/vaults/${partialVaultId}` || u.pathname === `/v1/vaults/${fullVaultId}`),
  ).toBe(false);

  fireEvent.click(screen.getByRole('combobox', { name: 'Memory store' }));
  fireEvent.change(await screen.findByRole('combobox', { name: 'Search options...' }), {
    target: { value: partialStoreId },
  });
  expect(await screen.findByRole('option', { name: 'Matched Store 23' })).toBeTruthy();
  expect(requests.some((u) => u.pathname.startsWith('/v1/memory_stores/'))).toBe(false);
});
