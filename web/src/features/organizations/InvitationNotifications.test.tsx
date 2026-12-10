import { afterEach, expect, mock, test } from 'bun:test';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { resetTestDom } from '../../test/setup';
import { AuthContext } from '../../shared/auth/context';
import { OrganizationContext } from '../../shared/organizations/context';
import { useScopeUnsavedChanges } from '../../shared/organizations/unsaved';
import { ThemeProvider } from '../../shared/theme/ThemeProvider';
import { I18nProvider } from '../../shared/i18n';
import { Toaster, toast } from '../../shared/ui/sonner';
import { InvitationNotifications } from './InvitationNotifications';
import { setConsoleRequestContext } from '../../shared/api/client';

const { render, cleanup, screen, fireEvent, waitFor } = await import('@testing-library/react');
const originalFetch = globalThis.fetch;
const clients: QueryClient[] = [];
afterEach(() => {
  toast.dismiss();
  cleanup();
  clients.forEach((client) => client.clear());
  globalThis.fetch = originalFetch;
  setConsoleRequestContext({});
});

function UnsavedDraftProbe({ dirty }: { dirty: boolean }) {
  useScopeUnsavedChanges(dirty);
  return null;
}

function mount(fail = false, options?: { dirty?: boolean }) {
  resetTestDom('https://oma.duck.ai/');
  setConsoleRequestContext({ csrfToken: 'csrf-test' });
  let invitations = ['Research', 'Design'].map((name, index) => ({
    id: `${index}`,
    organization_uuid: name,
    organization_name: name,
    role: 'user',
    invited_at: '2026-11-01T00:00:00Z',
    expires_at: '2026-12-01T00:00:00Z',
  }));
  const writes: string[] = [];
  const switchOrganization = mock(async () => true);
  globalThis.fetch = mock(async (input, init) => {
    const path = String(input);
    if (fail) return Response.json({ error: 'Unavailable' }, { status: 500 });
    if (init?.method === 'POST') {
      const id = path.split('/').at(-2)!;
      const action = path.split('/').at(-1)!;
      const matched = invitations.find((item) => item.id === id);
      writes.push(path);
      invitations = invitations.filter((item) => item.id !== id);
      expect(new Headers(init.headers).get('X-CSRF-Token')).toBe('csrf-test');
      return Response.json({
        id,
        status: action === 'accept' ? 'accepted' : 'declined',
        organization_uuid: matched?.organization_uuid ?? 'Research',
      });
    }
    return Response.json({ data: invitations });
  }) as typeof fetch;
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  const view = render(
    <I18nProvider initialLocale="en">
      <ThemeProvider>
        <Toaster portal={false} />
        <QueryClientProvider client={client}>
          <AuthContext.Provider
            value={{
              account: { uuid: 'account', email_address: 'a@example.com' },
              status: 'authenticated',
              refresh: async () => undefined,
              logout: async () => {},
            }}
          >
            <OrganizationContext.Provider
              value={{
                orgUuid: 'CurrentOrg',
                memberships: [],
                switching: false,
                error: null,
                switchOrganization,
                retry: async () => true,
              }}
            >
              <UnsavedDraftProbe dirty={Boolean(options?.dirty)} />
              <InvitationNotifications />
            </OrganizationContext.Provider>
          </AuthContext.Provider>
        </QueryClientProvider>
      </ThemeProvider>
    </I18nProvider>,
  );
  return { writes, client, switchOrganization, view };
}

test('invitation load failure offers retry without claiming zero pending invitations', async () => {
  mount(true);
  fireEvent.click(screen.getByRole('button', { name: 'Organization invitations' }));
  expect(await screen.findByRole('alert')).toBeTruthy();
  expect(screen.getByRole('button', { name: 'Retry' })).toBeTruthy();
  expect(screen.queryByText('No pending invitations.')).toBeNull();
});

test('viewing keeps the count; processing updates the badge through the real API contract', async () => {
  const { writes } = mount();
  fireEvent.click(await screen.findByRole('button', { name: 'Invitations, 2 pending' }));
  fireEvent.click(screen.getByRole('button', { name: /Research/ }));
  expect(await screen.findByRole('dialog')).toBeTruthy();
  expect(writes).toHaveLength(0);
  expect(document.querySelector('.console-invitation-count')?.textContent).toBe('2');
  fireEvent.click(screen.getByRole('button', { name: 'Decline' }));
  await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
  expect(writes).toEqual(['/api/invitations/0/decline']);
  expect(await screen.findByRole('button', { name: 'Invitations, 1 pending' })).toBeTruthy();
});

test('invitation details focus the container and return focus to the notification button', async () => {
  const { writes } = mount();
  const trigger = await screen.findByRole('button', { name: 'Invitations, 2 pending' });
  fireEvent.click(trigger);
  fireEvent.click(screen.getByRole('button', { name: /Research/ }));
  const dialog = await screen.findByRole('dialog');
  await waitFor(() => expect(document.activeElement).toBe(dialog));
  for (const key of ['Enter', ' ']) {
    fireEvent.keyDown(dialog, { key });
    fireEvent.keyUp(dialog, { key });
  }
  expect(writes).toHaveLength(0);
  expect(screen.getByRole('button', { name: 'Accept' })).not.toBe(document.activeElement);
  fireEvent.click(screen.getByRole('button', { name: 'Close' }));
  await waitFor(() => expect(document.activeElement).toBe(trigger));
});

test('a late invitation list response cannot restore a declined invitation', async () => {
  const { client } = mount();
  const trigger = await screen.findByRole('button', { name: 'Invitations, 2 pending' });
  const originalData = client.getQueryData(['invitations', 'account']);
  let resolveOld!: (response: Response) => void;
  let processed = false;
  globalThis.fetch = mock(async (_input, init) => {
    if (init?.method === 'POST') {
      processed = true;
      return Response.json({ id: '0', status: 'declined', organization_uuid: 'Research' });
    }
    if (!processed)
      return new Promise<Response>((resolve) => {
        resolveOld = resolve;
      });
    return Response.json({ data: [] });
  }) as typeof fetch;
  fireEvent.click(trigger);
  await waitFor(() => expect(resolveOld).toBeDefined());
  fireEvent.click(screen.getByRole('button', { name: /Research/ }));
  fireEvent.click(await screen.findByRole('button', { name: 'Decline' }));
  await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
  expect(client.getQueryData(['invitations', 'account'])).toEqual({ data: [] });
  resolveOld(Response.json(originalData));
  await new Promise((resolve) => setTimeout(resolve, 30));
  expect(client.getQueryData(['invitations', 'account'])).toEqual({ data: [] });
  expect(screen.getByRole('button', { name: 'Invitations, 0 pending' })).toBeTruthy();
});

test('accepting keeps the current organization and offers a quick switch action in toast', async () => {
  const { writes, switchOrganization } = mount();
  fireEvent.click(await screen.findByRole('button', { name: 'Invitations, 2 pending' }));
  fireEvent.click(screen.getByRole('button', { name: /Research/ }));
  fireEvent.click(await screen.findByRole('button', { name: 'Accept' }));
  await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
  expect(writes).toEqual(['/api/invitations/0/accept']);
  expect(switchOrganization).not.toHaveBeenCalled();
  expect(await screen.findByText('Joined Research.')).toBeTruthy();
  fireEvent.click(await screen.findByRole('button', { name: 'Switch now' }));
  expect(switchOrganization).toHaveBeenCalledWith('Research');
});

test('quick switch action asks for confirmation when unsaved changes exist', async () => {
  const { switchOrganization } = mount(false, { dirty: true });
  fireEvent.click(await screen.findByRole('button', { name: 'Invitations, 2 pending' }));
  fireEvent.click(screen.getByRole('button', { name: /Research/ }));
  fireEvent.click(await screen.findByRole('button', { name: 'Accept' }));
  await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
  fireEvent.click(await screen.findByRole('button', { name: 'Switch now' }));
  expect(await screen.findByRole('alertdialog')).toBeTruthy();
  expect(switchOrganization).not.toHaveBeenCalled();
  fireEvent.click(screen.getByRole('button', { name: 'Discard and switch' }));
  expect(switchOrganization).toHaveBeenCalledWith('Research');
});

test('unmounting dismisses the quick switch toast', async () => {
  const { view } = mount();
  fireEvent.click(await screen.findByRole('button', { name: 'Invitations, 2 pending' }));
  fireEvent.click(screen.getByRole('button', { name: /Research/ }));
  fireEvent.click(await screen.findByRole('button', { name: 'Accept' }));
  expect(await screen.findByText('Joined Research.')).toBeTruthy();
  view.unmount();
  await waitFor(() => expect(screen.queryByText('Joined Research.')).toBeNull());
});
