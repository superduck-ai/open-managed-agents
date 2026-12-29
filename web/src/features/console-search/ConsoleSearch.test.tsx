import { afterEach, expect, test } from 'bun:test';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { resetTestDom } from '../../test/setup';
import { I18nProvider } from '../../shared/i18n';
import { AuthContext } from '../../shared/auth/context';
import { WorkspaceContext } from '../../shared/workspaces/context';
import { defaultWorkspace } from '../../shared/workspaces/api';
import { ConsoleSearch } from './ConsoleSearch';

const { cleanup, fireEvent, render, screen, waitFor } = await import('@testing-library/react');
const clients: QueryClient[] = [];
afterEach(() => {
  cleanup();
  clients.forEach((client) => client.clear());
});

test('recent search records clear on workspace changes and stay cleared when returning', async () => {
  resetTestDom('https://oma.duck.ai/dashboard');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  function tree(workspaceId: string) {
    return (
      <I18nProvider initialLocale="en">
        <QueryClientProvider client={client}>
          <WorkspaceContext.Provider
            value={{
              orgUuid: 'org',
              activeWorkspaceId: workspaceId,
              activeWorkspace: { ...defaultWorkspace, id: workspaceId },
              workspaces: [defaultWorkspace],
              isLoading: false,
              error: null,
              selectWorkspace: () => {},
              createWorkspace: async () => defaultWorkspace,
              refreshWorkspaces: async () => {},
            }}
          >
            <ConsoleSearch currentPath="/dashboard" onNavigate={() => {}} />
          </WorkspaceContext.Provider>
        </QueryClientProvider>
      </I18nProvider>
    );
  }
  const view = render(tree('a'));
  fireEvent.click(screen.getByRole('button', { name: /Search console/ }));
  fireEvent.click(await screen.findByRole('option', { name: /Overview/ }));
  await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
  fireEvent.click(screen.getByRole('button', { name: /Search console/ }));
  expect(await screen.findByText('Recent')).toBeTruthy();
  view.rerender(tree('b'));
  await waitFor(() => expect(screen.queryByText('Recent')).toBeNull());
  view.rerender(tree('a'));
  expect(screen.queryByText('Recent')).toBeNull();
});

test('failed resource searches offer retry instead of an empty result', async () => {
  resetTestDom('https://oma.duck.ai/dashboard');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  const originalFetch = globalThis.fetch;
  let calls = 0;
  globalThis.fetch = (async () => {
    calls += 1;
    throw new Error('network down');
  }) as typeof fetch;
  try {
    render(
      <I18nProvider initialLocale="en">
        <QueryClientProvider client={client}>
          <AuthContext.Provider
            value={{
              account: { uuid: 'acct', email_address: 'a@example.com' },
              status: 'authenticated',
              refresh: async () => ({ account: null }),
              logout: async () => undefined,
            }}
          >
            <WorkspaceContext.Provider
              value={{
                orgUuid: 'org',
                activeWorkspaceId: 'default',
                activeWorkspace: defaultWorkspace,
                workspaces: [defaultWorkspace],
                isLoading: false,
                error: null,
                selectWorkspace: () => {},
                createWorkspace: async () => defaultWorkspace,
                refreshWorkspaces: async () => {},
              }}
            >
              <ConsoleSearch currentPath="/dashboard" onNavigate={() => {}} />
            </WorkspaceContext.Provider>
          </AuthContext.Provider>
        </QueryClientProvider>
      </I18nProvider>,
    );
    fireEvent.click(screen.getByRole('button', { name: /Search console/ }));
    fireEvent.change(screen.getByPlaceholderText(/Search console/), { target: { value: 'zzz-no-match' } });
    expect(await screen.findByRole('alert')).toBeTruthy();
    expect(screen.queryByText('No matching results.')).toBeNull();
    const before = calls;
    fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    await waitFor(() => expect(calls).toBeGreaterThan(before));
    expect(screen.queryByText('No matching results.')).toBeNull();
  } finally {
    globalThis.fetch = originalFetch;
  }
});

test('resource rows show their kind instead of the workspace name', async () => {
  resetTestDom('https://oma.duck.ai/dashboard');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  const originalFetch = globalThis.fetch;
  const searchCalls: URL[] = [];
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname === '/api/console/organizations/org/workspaces/default/search') {
      searchCalls.push(url);
      return Response.json({ data: [{ id: 'env_1', name: '测试', type: 'environments' }] });
    }
    throw new Error(`unexpected fetch ${url.pathname}`);
  }) as typeof fetch;
  try {
    render(
      <I18nProvider initialLocale="en">
        <QueryClientProvider client={client}>
          <AuthContext.Provider
            value={{
              account: { uuid: 'acct', email_address: 'a@example.com' },
              status: 'authenticated',
              refresh: async () => ({ account: null }),
              logout: async () => undefined,
            }}
          >
            <WorkspaceContext.Provider
              value={{
                orgUuid: 'org',
                activeWorkspaceId: 'default',
                activeWorkspace: defaultWorkspace,
                workspaces: [defaultWorkspace],
                isLoading: false,
                error: null,
                selectWorkspace: () => {},
                createWorkspace: async () => defaultWorkspace,
                refreshWorkspaces: async () => {},
              }}
            >
              <ConsoleSearch currentPath="/dashboard" onNavigate={() => {}} />
            </WorkspaceContext.Provider>
          </AuthContext.Provider>
        </QueryClientProvider>
      </I18nProvider>,
    );
    fireEvent.click(screen.getByRole('button', { name: /Search console/ }));
    fireEvent.change(screen.getByPlaceholderText(/Search console/), { target: { value: '测试' } });
    const option = await screen.findByRole('option', { name: /测试/ });
    expect(option.textContent).toContain('Environments');
    expect(option.textContent).not.toContain('Default');
    expect(searchCalls).toHaveLength(1);
    expect(searchCalls[0]?.searchParams.get('q')).toBe('测试');
    fireEvent.change(screen.getByPlaceholderText(/Search console/), { target: { value: 'Environments' } });
    expect(await screen.findByRole('option', { name: /测试/ })).toBeTruthy();
    expect(searchCalls).toHaveLength(2);
    expect(searchCalls[1]?.searchParams.get('types')).toBe('environments');
  } finally {
    globalThis.fetch = originalFetch;
  }
});

test('multiword localized resource kinds filter types and preserve remaining query terms', async () => {
  resetTestDom('https://oma.duck.ai/dashboard');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  const originalFetch = globalThis.fetch;
  const searchCalls: URL[] = [];
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname === '/api/console/organizations/org/workspaces/default/search') {
      searchCalls.push(url);
      return Response.json({
        data: [{ id: 'vlt_1', name: 'Payroll', type: 'credential-vaults' }],
      });
    }
    throw new Error(`unexpected fetch ${url.pathname}`);
  }) as typeof fetch;
  try {
    render(
      <I18nProvider initialLocale="en">
        <QueryClientProvider client={client}>
          <AuthContext.Provider
            value={{
              account: { uuid: 'acct', email_address: 'a@example.com' },
              status: 'authenticated',
              refresh: async () => ({ account: null }),
              logout: async () => undefined,
            }}
          >
            <WorkspaceContext.Provider
              value={{
                orgUuid: 'org',
                activeWorkspaceId: 'default',
                activeWorkspace: defaultWorkspace,
                workspaces: [defaultWorkspace],
                isLoading: false,
                error: null,
                selectWorkspace: () => {},
                createWorkspace: async () => defaultWorkspace,
                refreshWorkspaces: async () => {},
              }}
            >
              <ConsoleSearch currentPath="/dashboard" onNavigate={() => {}} />
            </WorkspaceContext.Provider>
          </AuthContext.Provider>
        </QueryClientProvider>
      </I18nProvider>,
    );
    fireEvent.click(screen.getByRole('button', { name: /Search console/ }));
    fireEvent.change(screen.getByPlaceholderText(/Search console/), {
      target: { value: 'Credential vaults Payroll' },
    });
    const option = await screen.findByRole('option', { name: /Payroll/ });
    expect(option.textContent).toContain('Credential vaults');
    expect(searchCalls).toHaveLength(1);
    expect(searchCalls[0]?.searchParams.get('types')).toBe('credential-vaults');
    expect(searchCalls[0]?.searchParams.get('q')).toBe('Payroll');
  } finally {
    globalThis.fetch = originalFetch;
  }
});

test('superseded search keystrokes abort the previous in-flight search request', async () => {
  resetTestDom('https://oma.duck.ai/dashboard');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  const originalFetch = globalThis.fetch;
  const signals: Array<AbortSignal | null | undefined> = [];
  let resolveFirst: ((response: Response) => void) | null = null;
  globalThis.fetch = ((input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    signals.push(init?.signal);
    if (url.searchParams.get('q') === 'alpha') {
      return new Promise<Response>((resolve) => {
        resolveFirst = resolve;
      });
    }
    return Promise.resolve(Response.json({ data: [{ id: 'agent_2', name: 'Beta Agent', type: 'agents' }] }));
  }) as typeof fetch;
  try {
    render(
      <I18nProvider initialLocale="en">
        <QueryClientProvider client={client}>
          <AuthContext.Provider
            value={{
              account: { uuid: 'acct', email_address: 'a@example.com' },
              status: 'authenticated',
              refresh: async () => ({ account: null }),
              logout: async () => undefined,
            }}
          >
            <WorkspaceContext.Provider
              value={{
                orgUuid: 'org',
                activeWorkspaceId: 'default',
                activeWorkspace: defaultWorkspace,
                workspaces: [defaultWorkspace],
                isLoading: false,
                error: null,
                selectWorkspace: () => {},
                createWorkspace: async () => defaultWorkspace,
                refreshWorkspaces: async () => {},
              }}
            >
              <ConsoleSearch currentPath="/dashboard" onNavigate={() => {}} />
            </WorkspaceContext.Provider>
          </AuthContext.Provider>
        </QueryClientProvider>
      </I18nProvider>,
    );
    fireEvent.click(screen.getByRole('button', { name: /Search console/ }));
    const input = screen.getByPlaceholderText(/Search console/);
    fireEvent.change(input, { target: { value: 'alpha' } });
    await waitFor(() => expect(signals).toHaveLength(1));
    expect(signals[0]?.aborted).toBe(false);
    fireEvent.change(input, { target: { value: 'beta' } });
    expect(await screen.findByRole('option', { name: /Beta Agent/ })).toBeTruthy();
    expect(signals).toHaveLength(2);
    expect(signals[0]?.aborted).toBe(true);
    resolveFirst?.(Response.json({ data: [] }));
  } finally {
    globalThis.fetch = originalFetch;
  }
});

test('search results keep fixed rows and a single non-wrapping keyboard selection', async () => {
  resetTestDom('https://oma.duck.ai/dashboard');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  render(
    <I18nProvider initialLocale="en">
      <QueryClientProvider client={client}>
        <WorkspaceContext.Provider
          value={{
            orgUuid: 'org',
            activeWorkspaceId: 'default',
            activeWorkspace: defaultWorkspace,
            workspaces: [defaultWorkspace],
            isLoading: false,
            error: null,
            selectWorkspace: () => {},
            createWorkspace: async () => defaultWorkspace,
            refreshWorkspaces: async () => {},
          }}
        >
          <ConsoleSearch currentPath="/dashboard" onNavigate={() => {}} />
        </WorkspaceContext.Provider>
      </QueryClientProvider>
    </I18nProvider>,
  );
  fireEvent.click(screen.getByRole('button', { name: /Search console/ }));
  const options = await screen.findAllByRole('option');
  expect(options.length).toBeGreaterThan(1);
  for (const option of options) {
    expect(option.className).toContain('h-11');
    expect(option.className).toContain('min-h-11');
  }
  const input = screen.getByPlaceholderText(/Search console/);
  const selected = () => document.querySelector('[data-selected="true"]');
  fireEvent.keyDown(input, { key: 'Home' });
  expect(selected()).toBe(options[0]);
  fireEvent.keyDown(input, { key: 'ArrowUp' });
  expect(selected()).toBe(options[0]);
  fireEvent.keyDown(input, { key: 'ArrowDown' });
  expect(selected()).toBe(options[1]);
  expect(document.querySelectorAll('[data-selected="true"]').length).toBe(1);
});
