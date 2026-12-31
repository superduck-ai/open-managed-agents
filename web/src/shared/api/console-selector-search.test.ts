import { afterEach, expect, test } from 'bun:test';

import '../../test/setup';
import { setConsoleRequestContext } from './client';
import {
  consolePickerScopeKey,
  resolveConsoleOrganizationUuid,
  searchConsoleResourcePage,
  searchConsoleSkills,
} from './console-selector-search';

const originalFetch = globalThis.fetch;

afterEach(() => {
  globalThis.fetch = originalFetch;
  setConsoleRequestContext({});
});

test('resolveConsoleOrganizationUuid and consolePickerScopeKey prefer explicit then workspace then context org', () => {
  setConsoleRequestContext({ organizationUuid: 'org_ctx', workspaceId: 'ws_ctx' });
  expect(resolveConsoleOrganizationUuid('org_explicit', 'org_ws')).toBe('org_explicit');
  expect(resolveConsoleOrganizationUuid(undefined, 'org_ws')).toBe('org_ws');
  expect(resolveConsoleOrganizationUuid(undefined, undefined)).toBe('org_ctx');

  setConsoleRequestContext({});
  expect(resolveConsoleOrganizationUuid(undefined, undefined)).toBe('');
  expect(consolePickerScopeKey('org_a', 'ws_1')).toBe('org_a:ws_1');
  expect(consolePickerScopeKey('', 'ws_1')).toBe('ws_1');
  expect(consolePickerScopeKey('org_a', '')).toBe('');
});

test('console selector search clients hit /api/console endpoints with encoded params and workspace headers', async () => {
  setConsoleRequestContext({ organizationUuid: 'org_old', workspaceId: 'ws_old', csrfToken: 'csrf_test' });
  const calls: Array<{ url: URL; orgHeader: string | null; wsHeader: string | null }> = [];
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    const headers = new Headers(init?.headers);
    calls.push({
      url,
      orgHeader: headers.get('X-Organization-UUID'),
      wsHeader: headers.get('X-Workspace-ID'),
    });
    if (url.pathname.endsWith('/skills')) {
      return Response.json({
        data: [{ id: 'skill_1', display_title: 'Reporting', source: 'custom', latest_version: '1' }],
        total_count: 25,
        counts: { all: 25, builtin: 5, custom: 20 },
      });
    }
    return Response.json({ data: [{ id: 'item_1' }], next_page: 'cursor_2' });
  }) as typeof fetch;

  const vaults = await searchConsoleResourcePage('org/1', 'ws/2', 'vaults', {
    search: '  100%_vault\\x  ',
    page: 'cursor_1',
    limit: 20,
    includeArchived: false,
  });
  expect(vaults).toEqual({ data: [{ id: 'item_1' }], next_page: 'cursor_2' });

  const stores = await searchConsoleResourcePage('org_1', 'ws_2', 'memory_stores', {
    search: 'notes',
    limit: 20,
    includeArchived: false,
  });
  expect(stores).toEqual({ data: [{ id: 'item_1' }], next_page: 'cursor_2' });

  const files = await searchConsoleResourcePage('org_1', 'ws_2', 'files', {
    search: 'report_50%.csv',
    page: 'cur_f',
    limit: 20,
  });
  expect(files).toEqual({ data: [{ id: 'item_1' }], next_page: 'cursor_2' });

  const skills = await searchConsoleSkills('org_1', 'ws_2', {
    query: '  report  ',
    page: '20',
    limit: 20,
  });
  expect(skills).toEqual({
    data: [{ id: 'skill_1', display_title: 'Reporting', source: 'custom', latest_version: '1' }],
    next_page: '21',
  });

  expect(calls).toHaveLength(4);
  expect(calls[0]!.url.pathname).toBe('/api/console/organizations/org%2F1/workspaces/ws%2F2/vaults');
  expect(calls[0]!.url.searchParams.get('search')).toBe('100%_vault\\x');
  expect(calls[0]!.url.searchParams.get('page')).toBe('cursor_1');
  expect(calls[0]!.url.searchParams.get('limit')).toBe('20');
  expect(calls[0]!.url.searchParams.get('include_archived')).toBe('false');
  expect(calls[0]!.orgHeader).toBe('org/1');
  expect(calls[0]!.wsHeader).toBe('ws/2');

  expect(calls[1]!.url.pathname).toBe('/api/console/organizations/org_1/workspaces/ws_2/memory_stores');
  expect(calls[1]!.url.searchParams.get('search')).toBe('notes');

  expect(calls[2]!.url.pathname).toBe('/api/console/organizations/org_1/workspaces/ws_2/files');
  expect(calls[2]!.url.searchParams.get('search')).toBe('report_50%.csv');
  expect(calls[2]!.url.searchParams.get('page')).toBe('cur_f');

  expect(calls[3]!.url.pathname).toBe('/api/console/organizations/org_1/workspaces/ws_2/skills');
  expect(calls[3]!.url.searchParams.get('query')).toBe('report');
  expect(calls[3]!.url.searchParams.get('offset')).toBe('20');
  expect(calls[3]!.url.searchParams.get('limit')).toBe('20');
});

test('searchConsoleSkills returns null next_page when final offset reaches total_count', async () => {
  globalThis.fetch = (async () =>
    Response.json({
      data: [{ id: 'skill_last', display_title: 'Last Skill' }],
      total_count: 1,
    })) as typeof fetch;

  const page = await searchConsoleSkills('org_1', 'ws_1', { query: 'last', limit: 20 });
  expect(page.next_page).toBeNull();
});
