import { afterEach, expect, test } from 'bun:test';
import { focusManager, QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { resetTestDom } from '../../../test/setup';
import { setAnthropicClientForTest } from '../../../shared/api/anthropic';
import { I18nProvider } from '../../../shared/i18n';
const { act, cleanup, fireEvent, render, screen, waitFor } = await import('@testing-library/react');
const { EnvironmentSelectField } = await import('./EnvironmentSelectField');

const originalFetch = globalThis.fetch;
const clients: QueryClient[] = [];

afterEach(() => {
  cleanup();
  clients.forEach((client) => client.clear());
  clients.length = 0;
  focusManager.setFocused(undefined);
  globalThis.fetch = originalFetch;
  setAnthropicClientForTest(null);
});

function jsonResponse(body: unknown, init: ResponseInit = {}) {
  return new Response(JSON.stringify(body), { ...init, headers: { 'content-type': 'application/json' } });
}

const first = {
  id: 'env_first12345678901234',
  archived_at: null,
  config: { type: 'cloud' },
  created_at: '2026-12-28T08:00:00.000Z',
  description: '',
  name: 'First environment',
  scope: 'workspace',
  state: 'active',
  type: 'environment',
  updated_at: '2026-12-28T08:00:00.000Z',
} as const;
const last = {
  ...first,
  id: 'env_last56789012345678',
  name: 'Later zebra environment',
};

function mountPicker({ defaultFirst = false, value = '' }: { defaultFirst?: boolean; value?: string } = {}) {
  resetTestDom('https://oma.duck.ai/workspaces/default/sessions');
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false, staleTime: 15_000, refetchOnWindowFocus: false } },
  });
  clients.push(client);
  const selected: string[] = [];
  render(
    <QueryClientProvider client={client}>
      <I18nProvider initialLocale="en">
        <EnvironmentSelectField
          workspaceId="default"
          label="Environment"
          value={value}
          defaultFirst={defaultFirst}
          placeholder="Select an environment"
          onChange={(id) => selected.push(id)}
        />
      </I18nProvider>
    </QueryClientProvider>,
  );
  const trigger = screen.getByRole('combobox', { name: 'Environment' });
  const open = () => fireEvent.click(trigger);
  return { selected, trigger, open };
}

test('loads later pages on scroll, deduplicates rows, and selects a later environment', async () => {
  const pages: Array<string | null> = [];
  globalThis.fetch = (async (input) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    const page = url.searchParams.get('page');
    pages.push(page);
    expect(url.searchParams.get('limit')).toBe('20');
    expect(url.searchParams.get('include_archived')).toBe('false');
    return jsonResponse(page ? { data: [first, last], next_page: null } : { data: [first], next_page: 'next' });
  }) as typeof fetch;
  const { selected, open } = mountPicker();
  open();
  await screen.findByText('First environment');
  expect(pages).toEqual([null]);
  fireEvent.scroll(document.querySelector('[data-slot="command-list"]')!);
  await screen.findByText('Later zebra environment');
  expect(pages).toEqual([null, 'next']);
  expect(screen.getAllByText('First environment')).toHaveLength(1);
  fireEvent.click(screen.getByRole('option', { name: 'Later zebra environment' }));
  expect(selected).toEqual([last.id]);
  expect(screen.queryByRole('option', { name: 'Select an environment' })).toBeNull();
});

test('searches on the server with a debounced query and hides stale results', async () => {
  const requests: Array<URL> = [];
  globalThis.fetch = (async (input) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    requests.push(url);
    const search = url.searchParams.get('search');
    if (search === last.id) return jsonResponse({ data: [last], next_page: null });
    if (search === 'Later') return jsonResponse({ data: [last], next_page: null });
    return jsonResponse({ data: [first], next_page: 'next' });
  }) as typeof fetch;
  const { open } = mountPicker();
  open();
  await screen.findByText('First environment');
  const search = screen.getByPlaceholderText('Search by name or exact ID');
  fireEvent.change(search, { target: { value: 'Later' } });
  expect(screen.queryByText('First environment')).toBeNull();
  await screen.findByText('Later zebra environment');
  expect(requests.at(-1)?.searchParams.get('search')).toBe('Later');
  expect(requests.at(-1)?.searchParams.get('page')).toBeNull();
  expect(screen.queryByRole('button', { name: 'Load more' })).toBeNull();
  fireEvent.change(search, { target: { value: last.id } });
  await waitFor(() => expect(requests.at(-1)?.searchParams.get('search')).toBe(last.id));
  await screen.findByText('Later zebra environment');
  expect(requests.at(-1)?.searchParams.get('search')).toBe(last.id);
});

test('retrieves the selected environment label when it is outside the loaded list', async () => {
  globalThis.fetch = (async (input) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname === `/v1/environments/${last.id}`) return jsonResponse(last);
    return jsonResponse({ data: [first], next_page: null });
  }) as typeof fetch;
  const { trigger } = mountPicker({ value: last.id });
  await waitFor(() => expect(trigger.textContent).toContain('Later zebra environment'));
});

test('keeps the first page when loading more fails and retries the same cursor', async () => {
  let attempts = 0;
  const pages: Array<string | null> = [];
  globalThis.fetch = (async (input) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    const page = url.searchParams.get('page');
    pages.push(page);
    if (page) {
      attempts++;
      if (attempts === 1)
        return jsonResponse({ error: { type: 'invalid_request_error', message: 'Test failure' } }, { status: 400 });
      return jsonResponse({ data: [last], next_page: null });
    }
    return jsonResponse({ data: [first], next_page: 'next' });
  }) as typeof fetch;
  const { open } = mountPicker();
  open();
  await screen.findByText('First environment');
  fireEvent.click(await screen.findByRole('button', { name: 'Load more' }));
  await screen.findByRole('alert');
  expect(screen.getByText('First environment')).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
  await screen.findByText('Later zebra environment');
  expect(attempts).toBe(2);
  expect(pages).toEqual([null, 'next', 'next']);
});

test('refreshes environment options when returning from management in another tab', async () => {
  let environments = [first];
  globalThis.fetch = (async () => jsonResponse({ data: environments, next_page: null })) as typeof fetch;
  const { open } = mountPicker({ defaultFirst: true });
  open();
  await screen.findByText('First environment');
  act(() => focusManager.setFocused(false));
  environments = [last, first];
  await act(async () => focusManager.setFocused(true));
  await screen.findByText('Later zebra environment');
});

test('refreshes cached options when reopening a picker that only loads while open', async () => {
  let environments = [first];
  globalThis.fetch = (async () => jsonResponse({ data: environments, next_page: null })) as typeof fetch;
  const { open } = mountPicker();
  open();
  await screen.findByText('First environment');
  fireEvent.click(screen.getByRole('combobox', { name: 'Environment' }));
  await waitFor(() => expect(screen.queryByPlaceholderText('Search by name or exact ID')).toBeNull());
  environments = [last, first];
  open();
  await screen.findByText('Later zebra environment');
});

for (const action of ['dismiss', 'select']) {
  test(`clears the search when reopening after ${action}`, async () => {
    globalThis.fetch = (async (input) => {
      const url = new URL(String(input), 'https://oma.duck.ai');
      const search = url.searchParams.get('search');
      return jsonResponse({ data: [search ? last : first], next_page: null });
    }) as typeof fetch;
    const { selected, open } = mountPicker();
    open();
    await screen.findByText('First environment');
    fireEvent.change(screen.getByPlaceholderText('Search by name or exact ID'), { target: { value: 'Later' } });
    await screen.findByText('Later zebra environment');
    if (action === 'select') fireEvent.click(screen.getByRole('option', { name: 'Later zebra environment' }));
    else fireEvent.click(screen.getByRole('combobox', { name: 'Environment' }));
    await waitFor(() => expect(screen.queryByPlaceholderText('Search by name or exact ID')).toBeNull());
    open();
    await waitFor(() =>
      expect((screen.getByPlaceholderText('Search by name or exact ID') as HTMLInputElement).value).toBe(''),
    );
    expect(selected).toEqual(action === 'select' ? [last.id] : []);
  });
}

test('keeps the selected environment label while search results exclude it', async () => {
  globalThis.fetch = (async (input) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    const search = url.searchParams.get('search');
    if (url.pathname === `/v1/environments/${first.id}`) return jsonResponse(first);
    return jsonResponse({ data: [search ? last : first], next_page: null });
  }) as typeof fetch;
  const { open, trigger } = mountPicker({ value: first.id });
  open();
  await screen.findByRole('option', { name: 'First environment' });
  fireEvent.change(screen.getByPlaceholderText('Search by name or exact ID'), { target: { value: 'Later' } });
  await screen.findByRole('option', { name: 'Later zebra environment' });
  expect(trigger.textContent).toContain('First environment');
  expect(trigger.textContent).not.toContain(first.id);
});
