import type { ReactNode } from 'react';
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
    fireEvent.change(await screen.findByPlaceholderText(/Search console/), { target: { value: 'zzz-no-match' } });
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
  let environmentCalls = 0;
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    if (String(input).includes('/environments')) {
      environmentCalls += 1;
      return Response.json({ data: [{ id: 'env_1', name: '测试' }] });
    }
    return Response.json({ data: [] });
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
    fireEvent.change(await screen.findByPlaceholderText(/Search console/), { target: { value: '测试' } });
    const option = await screen.findByRole('option', { name: /测试/ });
    expect(option.textContent).toContain('Environments');
    expect(option.textContent).not.toContain('Default');
    fireEvent.change(screen.getByPlaceholderText(/Search console/), { target: { value: 'Environments' } });
    expect(await screen.findByRole('option', { name: /测试/ })).toBeTruthy();
    expect(environmentCalls).toBe(1);
  } finally {
    globalThis.fetch = originalFetch;
  }
});

function renderConsoleSearch(client: QueryClient, extra?: ReactNode) {
  return render(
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
          {extra}
        </WorkspaceContext.Provider>
      </QueryClientProvider>
    </I18nProvider>,
  );
}

test('search results keep fixed rows and a single non-wrapping keyboard selection', async () => {
  resetTestDom('https://oma.duck.ai/dashboard');
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  renderConsoleSearch(client);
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

async function withMockNavigator(
  overrides: { userAgentData?: { platform?: string }; platform?: string; userAgent?: string },
  fn: () => Promise<void> | void,
) {
  const keys = ['userAgentData', 'platform', 'userAgent'] as const;
  const descriptors = keys.map((key) => [key, Object.getOwnPropertyDescriptor(navigator, key)] as const);
  try {
    for (const key of keys) {
      if (key in overrides) {
        Object.defineProperty(navigator, key, { configurable: true, value: overrides[key] });
      }
    }
    await fn();
  } finally {
    for (const [key, descriptor] of descriptors) {
      if (descriptor) {
        Object.defineProperty(navigator, key, descriptor);
      } else {
        delete (navigator as unknown as Record<string, unknown>)[key];
      }
    }
  }
}

function dispatchKeyDown(target: EventTarget, init: KeyboardEventInit) {
  const event = new window.KeyboardEvent('keydown', { bubbles: true, cancelable: true, ...init });
  fireEvent(target, event);
  return event;
}

function renderSearchWithEditors(client: QueryClient) {
  return renderConsoleSearch(
    client,
    <>
      <input aria-label="Text input" />
      <textarea aria-label="Text area" />
    </>,
  );
}

test('macOS ignores Ctrl+K, extra modifiers, and IME composition while toggling with Command+K and closing on Escape', async () => {
  await withMockNavigator({ userAgentData: { platform: 'macOS' }, platform: 'MacIntel' }, async () => {
    resetTestDom('/dashboard');
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    clients.push(client);
    renderSearchWithEditors(client);

    const trigger = screen.getByRole('button', { name: /Search console/ });
    expect(trigger.querySelector('kbd')?.textContent).toBe('⌘ K');

    const input = screen.getByLabelText('Text input');
    const textarea = screen.getByLabelText('Text area');

    for (const target of [window, input, textarea]) {
      const ctrlEvent = dispatchKeyDown(target, { key: 'k', ctrlKey: true });
      expect(ctrlEvent.defaultPrevented).toBe(false);
      expect(screen.queryByRole('dialog')).toBeNull();
    }

    for (const ignored of [
      { key: 'k', metaKey: true, shiftKey: true },
      { key: 'k', metaKey: true, altKey: true },
      { key: 'k', metaKey: true, ctrlKey: true },
      { key: 'k', metaKey: true, isComposing: true },
    ]) {
      const event = dispatchKeyDown(window, ignored);
      expect(event.defaultPrevented).toBe(false);
      expect(screen.queryByRole('dialog')).toBeNull();
    }

    const openEvent = dispatchKeyDown(window, { key: 'k', metaKey: true });
    expect(openEvent.defaultPrevented).toBe(true);
    expect(await screen.findByRole('dialog')).toBeTruthy();

    const options = await screen.findAllByRole('option');
    expect(options.length).toBeGreaterThan(1);
    const searchInput = screen.getByPlaceholderText(/Search console/);
    const selected = () => document.querySelector('[data-selected="true"]');
    dispatchKeyDown(searchInput, { key: 'Home' });
    dispatchKeyDown(searchInput, { key: 'ArrowDown' });
    expect(selected()).toBe(options[1]);

    const ctrlOnWindowWhileOpen = dispatchKeyDown(window, { key: 'k', ctrlKey: true });
    expect(ctrlOnWindowWhileOpen.defaultPrevented).toBe(false);
    expect(screen.getByRole('dialog')).toBeTruthy();
    expect(selected()).toBe(options[1]);

    for (const ignoredInInput of [
      { key: 'k', ctrlKey: true },
      { key: 'k', ctrlKey: true, metaKey: true },
      { key: 'k', ctrlKey: true, altKey: true },
    ]) {
      const event = dispatchKeyDown(searchInput, ignoredInInput);
      expect(event.defaultPrevented).toBe(false);
      expect(screen.getByRole('dialog')).toBeTruthy();
      expect(selected()).toBe(options[1]);
    }

    dispatchKeyDown(searchInput, { key: 'ArrowUp' });
    expect(selected()).toBe(options[0]);
    dispatchKeyDown(searchInput, { key: 'ArrowDown' });
    expect(selected()).toBe(options[1]);

    const repeatEvent = dispatchKeyDown(searchInput, { key: 'k', metaKey: true, repeat: true });
    expect(repeatEvent.defaultPrevented).toBe(true);
    expect(screen.getByRole('dialog')).toBeTruthy();
    expect(selected()).toBe(options[1]);

    const closeEvent = dispatchKeyDown(window, { key: 'k', metaKey: true });
    expect(closeEvent.defaultPrevented).toBe(true);
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());

    dispatchKeyDown(window, { key: 'k', metaKey: true });
    expect(await screen.findByRole('dialog')).toBeTruthy();
    dispatchKeyDown(screen.getByPlaceholderText(/Search console/), { key: 'Escape' });
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
  });
});

test('non-macOS ignores Meta+K, extra modifiers, and IME composition while toggling with Ctrl+K', async () => {
  await withMockNavigator({ userAgentData: { platform: 'Windows' }, platform: 'Win32' }, async () => {
    resetTestDom('/dashboard');
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    clients.push(client);
    renderSearchWithEditors(client);

    const trigger = screen.getByRole('button', { name: /Search console/ });
    expect(trigger.querySelector('kbd')?.textContent).toBe('Ctrl K');

    for (const ignored of [
      { key: 'k', metaKey: true },
      { key: 'k', ctrlKey: true, shiftKey: true },
      { key: 'k', ctrlKey: true, altKey: true },
      { key: 'k', ctrlKey: true, metaKey: true },
      { key: 'k', ctrlKey: true, isComposing: true },
    ]) {
      const event = dispatchKeyDown(window, ignored);
      expect(event.defaultPrevented).toBe(false);
      expect(screen.queryByRole('dialog')).toBeNull();
    }

    const openEvent = dispatchKeyDown(window, { key: 'k', ctrlKey: true });
    expect(openEvent.defaultPrevented).toBe(true);
    expect(await screen.findByRole('dialog')).toBeTruthy();

    const options = await screen.findAllByRole('option');
    expect(options.length).toBeGreaterThan(1);
    const searchInput = screen.getByPlaceholderText(/Search console/);
    const selected = () => document.querySelector('[data-selected="true"]');
    dispatchKeyDown(searchInput, { key: 'Home' });
    dispatchKeyDown(searchInput, { key: 'ArrowDown' });
    expect(selected()).toBe(options[1]);

    const metaInsideModal = dispatchKeyDown(searchInput, { key: 'k', metaKey: true });
    expect(metaInsideModal.defaultPrevented).toBe(false);
    expect(screen.getByRole('dialog')).toBeTruthy();
    expect(selected()).toBe(options[1]);

    const repeatEvent = dispatchKeyDown(searchInput, { key: 'k', ctrlKey: true, repeat: true });
    expect(repeatEvent.defaultPrevented).toBe(true);
    expect(screen.getByRole('dialog')).toBeTruthy();
    expect(selected()).toBe(options[1]);

    const closeEvent = dispatchKeyDown(searchInput, { key: 'k', ctrlKey: true });
    expect(closeEvent.defaultPrevented).toBe(true);
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
  });
});
