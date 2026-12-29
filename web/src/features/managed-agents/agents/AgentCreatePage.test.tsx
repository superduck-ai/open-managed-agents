import { afterEach, expect, mock, spyOn, test } from 'bun:test';
import { useScopeConfirmation } from '../../organizations/useScopeConfirmation';
import {
  ManagedAgentsPage,
  fireEvent,
  mockAgentsApi,
  render,
  resetManagedAgentsTestState,
  resetTestDom,
  screen,
  waitFor,
  within,
} from '../ManagedAgentsPage.test-utils';

afterEach(resetManagedAgentsTestState);

test('successful agent creation navigates directly to its configuration without an intermediate list entry', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/agents/new');
  mockAgentsApi([]);
  render(<ManagedAgentsPage section="agents" />);
  const page = await screen.findByRole('main', { name: 'Create agent' });
  await within(page).findByRole('textbox', { name: 'Name' });
  const pushState = spyOn(window.history, 'pushState');
  try {
    fireEvent.click(within(page).getByRole('button', { name: 'Create agent' }));
    await waitFor(() => expect(window.location.pathname).toBe('/workspaces/default/agents/agent_created123456'));
    expect(window.location.search).toBe('?tab=config');
    expect(pushState.mock.calls.map((call) => call[2])).toEqual([
      '/workspaces/default/agents/agent_created123456?tab=config',
    ]);
  } finally {
    pushState.mockRestore();
  }
});

test('failed agent creation preserves the standalone page and edited draft', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/agents/new');
  mockAgentsApi([]);
  const baseFetch = globalThis.fetch;
  globalThis.fetch = mock(async (input, init) => {
    if (String(input).includes('/v1/agents?') && init?.method === 'POST') {
      return Response.json({ error: { message: 'Agent creation failed' } }, { status: 500 });
    }
    return baseFetch(input, init);
  }) as typeof fetch;
  render(<ManagedAgentsPage section="agents" />);
  const page = await screen.findByRole('main', { name: 'Create agent' });
  const name = within(page).getByRole('textbox', { name: 'Name' }) as HTMLInputElement;
  fireEvent.change(name, { target: { value: 'Keep this draft' } });
  fireEvent.click(within(page).getByRole('button', { name: 'Create agent' }));
  await waitFor(() => expect(page.textContent?.includes('Agent creation failed')).toBe(true));
  expect(name.value).toBe('Keep this draft');
  expect(window.location.pathname).toBe('/workspaces/default/agents/new');
  expect(within(page).getByRole('button', { name: 'Create agent' }).hasAttribute('disabled')).toBe(false);
});

test('keeps unsaved-draft guard active during pending agent creation so canceled workspace switch preserves draft and error', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/agents/new');
  mockAgentsApi([]);
  let resolveCreate!: (value: Response) => void;
  const baseFetch = globalThis.fetch;
  globalThis.fetch = mock((input, init) => {
    if (String(input).includes('/v1/agents?') && init?.method === 'POST') {
      return new Promise<Response>((resolve) => {
        resolveCreate = resolve;
      });
    }
    return baseFetch(input, init);
  }) as typeof fetch;

  const onSwitchWorkspace = mock(() => undefined);
  function Harness() {
    const confirmation = useScopeConfirmation();
    return (
      <div>
        <button type="button" onClick={() => confirmation.request(onSwitchWorkspace)}>
          Switch workspace
        </button>
        {confirmation.dialog}
        <ManagedAgentsPage section="agents" />
      </div>
    );
  }

  render(<Harness />);
  const page = await screen.findByRole('main', { name: 'Create agent' });
  const name = within(page).getByRole('textbox', { name: 'Name' }) as HTMLInputElement;
  fireEvent.change(name, { target: { value: 'Pending draft agent' } });
  fireEvent.click(within(page).getByRole('button', { name: 'Create agent' }));
  await waitFor(() => expect(resolveCreate).toBeDefined());

  fireEvent.click(screen.getByRole('button', { name: 'Switch workspace' }));
  expect(await screen.findByRole('alertdialog')).toBeTruthy();
  expect(onSwitchWorkspace).not.toHaveBeenCalled();

  fireEvent.click(screen.getByRole('button', { name: 'Keep editing' }));
  await waitFor(() => expect(screen.queryByRole('alertdialog')).toBeNull());
  expect(onSwitchWorkspace).not.toHaveBeenCalled();

  resolveCreate(Response.json({ error: { message: 'Pending create failed' } }, { status: 500 }));
  await waitFor(() => expect(page.textContent?.includes('Pending create failed')).toBe(true));
  expect(name.value).toBe('Pending draft agent');
  expect(window.location.pathname).toBe('/workspaces/default/agents/new');
});

test('direct creation routes show a page with optional sections initially collapsed', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/agents/new');
  mockAgentsApi([]);
  render(<ManagedAgentsPage section="agents" />);
  const page = await screen.findByRole('main', { name: 'Create agent' });
  expect(within(page).getByRole('link', { name: 'Agents' }).getAttribute('href')).toBe('/workspaces/default/agents');
  expect(within(page).getByRole('heading', { name: 'Create agent' })).toBeTruthy();
  expect(within(page).getByRole('combobox', { name: 'Model' })).toBeTruthy();
  expect(screen.queryByRole('dialog')).toBeNull();
  for (const section of ['Tools', 'Skills', 'Multiagent']) {
    expect(
      within(page)
        .getByRole('button', { name: `${section} (optional)` })
        .getAttribute('aria-expanded'),
    ).toBe('false');
  }
  expect(within(page).queryByRole('combobox', { name: 'Add MCP server' })).toBeNull();
  fireEvent.click(within(page).getByRole('button', { name: 'Tools (optional)' }));
  expect(within(page).getByRole('combobox', { name: 'Add MCP server' })).toBeTruthy();
  const promptInput = within(page).getByLabelText('System prompt (optional)');
  expect(within(promptInput.parentElement!).getByRole('tab', { name: 'Rendered' })).toBeTruthy();
  const stickyFooter = within(page).getByRole('button', { name: 'Create agent' }).closest('.sticky');
  expect(stickyFooter?.className).toContain('border-t-[0.5px]');
  expect(stickyFooter?.className).toContain('before:bg-gradient-to-t');
});
