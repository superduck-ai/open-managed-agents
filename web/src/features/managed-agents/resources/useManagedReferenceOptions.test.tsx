import { afterEach, expect, test } from 'bun:test';
import { resetTestDom } from '../../../test/setup';
import type { ReactNode } from 'react';

const { act, cleanup, renderHook, waitFor } = await import('@testing-library/react');
const { focusManager, QueryClient, QueryClientProvider } = await import('@tanstack/react-query');
const { setConsoleRequestContext } = await import('../../../shared/api/client');
const { setAnthropicClientForTest } = await import('../../../shared/api/anthropic');
const { useManagedReferenceOptions } = await import('./useManagedReferenceOptions');

const originalFetch = globalThis.fetch;
const clients: InstanceType<typeof QueryClient>[] = [];

afterEach(() => {
  cleanup();
  clients.splice(0).forEach((client) => client.clear());
  focusManager.setFocused(undefined);
  globalThis.fetch = originalFetch;
  setAnthropicClientForTest(null);
  setConsoleRequestContext({});
});

function mountReferences() {
  resetTestDom('https://oma.duck.ai/');
  setConsoleRequestContext({ workspaceId: 'workspace_test', organizationUuid: 'org_test' });
  let vaults: { id: string; display_name: string; created_at: string }[] = [];
  let failNext = false;
  globalThis.fetch = (async (input) => {
    if (failNext) {
      failNext = false;
      return new Response('{}', { status: 500, headers: { 'content-type': 'application/json' } });
    }
    const url = input instanceof Request ? input.url : String(input);
    return Response.json({ data: url.includes('/vaults') ? vaults : [], has_more: false, next_page: null });
  }) as typeof fetch;
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false, staleTime: 15_000, refetchOnWindowFocus: false } },
  });
  clients.push(client);
  const wrapper = ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={client}>{children}</QueryClientProvider>
  );
  return {
    mount: () => renderHook(() => useManagedReferenceOptions('workspace_test'), { wrapper }),
    createVault: () => {
      vaults = [{ id: 'vault_created', display_name: 'New vault', created_at: '2026-08-24T00:00:00Z' }];
    },
    failNextFetch: () => {
      failNext = true;
    },
  };
}

const createdVaultOption = { id: 'vault_created', label: 'New vault', createdAt: '2026-08-24T00:00:00Z' };

test('refreshes vault options after creating a vault in another tab', async () => {
  const { mount, createVault } = mountReferences();
  const hook = mount();
  await waitFor(() => expect(hook.result.current.loading).toBe(false));
  expect(hook.result.current.vaults).toEqual([]);
  act(() => focusManager.setFocused(false));
  createVault();
  await act(async () => focusManager.setFocused(true));
  await waitFor(() => expect(hook.result.current.vaults).toEqual([createdVaultOption]));
});

test('refreshes options when reopening the dialog while the previous cache is still fresh', async () => {
  const { mount, createVault } = mountReferences();
  const initial = mount();
  await waitFor(() => expect(initial.result.current.loading).toBe(false));
  expect(initial.result.current.vaults).toEqual([]);
  initial.unmount();
  createVault();
  const reopened = mount();
  await waitFor(() => expect(reopened.result.current.vaults).toEqual([createdVaultOption]));
});

test('keeps cached options usable when a background refresh fails', async () => {
  const { mount, createVault, failNextFetch } = mountReferences();
  createVault();
  const hook = mount();
  await waitFor(() => expect(hook.result.current.vaults).toEqual([createdVaultOption]));
  expect(hook.result.current.error).toBeNull();
  act(() => focusManager.setFocused(false));
  failNextFetch();
  await act(async () => focusManager.setFocused(true));
  await waitFor(() => expect(hook.result.current.error).toBeNull());
  expect(hook.result.current.vaults).toEqual([createdVaultOption]);
});

test('surfaces an error when the first load fails with no cached options', async () => {
  const { mount, failNextFetch } = mountReferences();
  failNextFetch();
  const hook = mount();
  await waitFor(() => expect(hook.result.current.error).toBeTruthy());
  expect(hook.result.current.vaults).toEqual([]);
});
