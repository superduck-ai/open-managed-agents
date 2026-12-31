import { afterEach, expect, test } from 'bun:test';
import '../../../test/setup';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { I18nProvider } from '../../../shared/i18n';
import type { Workspace } from '../../../shared/workspaces/api';
import { AddWorkspaceMemberDialog } from './AddWorkspaceMemberDialog';

const { cleanup, fireEvent, render, screen, waitFor } = await import('@testing-library/react');
afterEach(cleanup);

const researchWorkspace: Workspace = {
  id: 'wrkspc_sample',
  external_id: 'wrkspc_sample',
  type: 'workspace',
  name: 'Research',
  is_default: false,
};

const prodWorkspace: Workspace = {
  id: 'wrkspc_prod',
  external_id: 'wrkspc_prod',
  type: 'workspace',
  name: 'Production',
  is_default: false,
};

test('respects controlled open, blocks pending dismissal and can reopen after cancellation', async () => {
  const client = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity, retry: false } } });
  client.setQueryData(['console', 'workspace-member-candidates', 'org_sample', 'wrkspc_sample'], []);
  let closed = 0;
  const view = (open: boolean, pending: boolean) => (
    <QueryClientProvider client={client}>
      <I18nProvider initialLocale="en">
        <AddWorkspaceMemberDialog
          orgUuid="org_sample"
          workspaces={[researchWorkspace]}
          initialWorkspaceId="wrkspc_sample"
          open={open}
          pending={pending}
          onClose={() => {
            closed++;
          }}
          onAdd={() => {}}
        />
      </I18nProvider>
    </QueryClientProvider>
  );
  const rendered = render(view(false, false));
  expect(screen.queryByRole('dialog')).toBeNull();
  rendered.rerender(view(true, true));
  const dialog = await screen.findByRole('dialog');
  expect(screen.getByRole('button', { name: 'Close' }).hasAttribute('disabled')).toBe(true);
  fireEvent.keyDown(dialog, { key: 'Escape', code: 'Escape' });
  expect(closed).toBe(0);
  rendered.rerender(view(true, false));
  fireEvent.click(screen.getByRole('button', { name: 'Close' }));
  await waitFor(() => expect(closed).toBe(1));
  rendered.rerender(view(false, false));
  rendered.rerender(view(true, false));
  expect(await screen.findByRole('dialog')).toBeTruthy();
});

test('selects workspace and candidate without exposing workspace role selector', async () => {
  const client = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity, retry: false } } });
  client.setQueryData(
    ['console', 'workspace-member-candidates', 'org_sample', 'wrkspc_sample'],
    [{ user_id: 'candidate_one', name: 'Research User', email: 'first@example.test' }],
  );
  client.setQueryData(
    ['console', 'workspace-member-candidates', 'org_sample', 'wrkspc_prod'],
    [{ user_id: 'candidate_two', name: 'Prod User', email: 'second@example.test' }],
  );
  const selected: Array<[string, string]> = [];
  render(
    <QueryClientProvider client={client}>
      <I18nProvider initialLocale="en">
        <AddWorkspaceMemberDialog
          orgUuid="org_sample"
          workspaces={[researchWorkspace, prodWorkspace]}
          open
          pending={false}
          onClose={() => {}}
          onAdd={(workspaceId, userId) => selected.push([workspaceId, userId])}
        />
      </I18nProvider>
    </QueryClientProvider>,
  );
  expect(screen.queryByRole('combobox', { name: 'Role', exact: true })).toBeNull();
  fireEvent.click(screen.getByRole('combobox', { name: 'Workspace', exact: true }));
  fireEvent.click(await screen.findByRole('option', { name: 'Production' }));
  expect(screen.getByRole('combobox', { name: 'Member', exact: true }).textContent).toContain('Select');
  fireEvent.click(screen.getByRole('combobox', { name: 'Member', exact: true }));
  fireEvent.click(await screen.findByRole('option', { name: 'Prod User (second@example.test)' }));
  fireEvent.click(screen.getByRole('button', { name: 'Add to Workspace' }));
  expect(selected).toEqual([['wrkspc_prod', 'candidate_two']]);
});

test('keeps unavailable candidate controls disabled and leaves cancellation available', async () => {
  const client = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity, retry: false } } });
  client.setQueryData(['console', 'workspace-member-candidates', 'org_sample', 'wrkspc_sample'], []);
  let closed = 0;
  render(
    <QueryClientProvider client={client}>
      <I18nProvider initialLocale="en">
        <AddWorkspaceMemberDialog
          orgUuid="org_sample"
          workspaces={[researchWorkspace]}
          open
          pending={false}
          onClose={() => {
            closed++;
          }}
          onAdd={() => {
            throw new Error('Unavailable candidate must not be submitted');
          }}
        />
      </I18nProvider>
    </QueryClientProvider>,
  );
  expect(screen.getByRole('combobox', { name: 'Member', exact: true }).hasAttribute('disabled')).toBe(true);
  expect(screen.getByRole('button', { name: 'Add to Workspace' }).hasAttribute('disabled')).toBe(true);
  fireEvent.click(screen.getByRole('button', { name: 'Cancel' }));
  await waitFor(() => expect(closed).toBe(1));
});

test('preserves selected workspace and member when workspaces array reference refreshes while open', async () => {
  const client = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity, retry: false } } });
  client.setQueryData(['console', 'workspace-member-candidates', 'org_sample', 'wrkspc_sample'], []);
  client.setQueryData(
    ['console', 'workspace-member-candidates', 'org_sample', 'wrkspc_prod'],
    [{ user_id: 'candidate_two', name: 'Prod User', email: 'second@example.test' }],
  );
  const submitted: [string, string][] = [];
  const view = render(
    <QueryClientProvider client={client}>
      <I18nProvider initialLocale="en">
        <AddWorkspaceMemberDialog
          orgUuid="org_sample"
          workspaces={[researchWorkspace, prodWorkspace]}
          open
          pending={false}
          onClose={() => {}}
          onAdd={(workspaceId, userId) => submitted.push([workspaceId, userId])}
        />
      </I18nProvider>
    </QueryClientProvider>,
  );
  fireEvent.click(screen.getByRole('combobox', { name: 'Workspace', exact: true }));
  fireEvent.click(await screen.findByRole('option', { name: 'Production' }));
  fireEvent.click(screen.getByRole('combobox', { name: 'Member', exact: true }));
  fireEvent.click(await screen.findByRole('option', { name: 'Prod User (second@example.test)' }));

  view.rerender(
    <QueryClientProvider client={client}>
      <I18nProvider initialLocale="en">
        <AddWorkspaceMemberDialog
          orgUuid="org_sample"
          workspaces={[{ ...researchWorkspace }, { ...prodWorkspace }]}
          open
          pending={false}
          onClose={() => {}}
          onAdd={(workspaceId, userId) => submitted.push([workspaceId, userId])}
        />
      </I18nProvider>
    </QueryClientProvider>,
  );

  fireEvent.click(screen.getByRole('button', { name: 'Add to Workspace' }));
  expect(submitted).toEqual([['wrkspc_prod', 'candidate_two']]);
});
