import { expect, spyOn, test } from 'bun:test';
import { resetTestVisibility, setTestVisibility } from '../../test/setup';
import {
  ManagedAgentsPage,
  act,
  agentResponse,
  cleanup,
  fireEvent,
  mock,
  mockManagedResourceApi,
  render,
  renderManagedAgentsPage,
  resetTestDom,
  screen,
  addMemoryStoreResource,
  selectManagedComboboxOption,
  serverAgent,
  sessionStatusValuesFromUrl,
  sseFrame,
  streamResponse,
  waitFor,
  within,
} from './ManagedAgentsPage.test-utils';
import { managedEntityListLimit } from './api';
import { SessionNestedPanel } from './resources/detail';
import { objectRecord } from './utils';
import { SessionCreateDialog } from './sessions/SessionCreateDialog';

function requestUrl(input: RequestInfo | URL) {
  return typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
}

function requestMethod(input: RequestInfo | URL, init?: RequestInit) {
  return init?.method ?? (input instanceof Request ? input.method : 'GET');
}

function appendRowPastPage<T>(rows: T[], create: (index: number, hidden: boolean) => T) {
  const hiddenIndex = managedEntityListLimit - rows.length;
  for (let index = 0; index <= hiddenIndex; index += 1) {
    rows.push(create(index, index === hiddenIndex));
  }
}

async function confirmFirstRowAction(menuName: string, confirmName: string) {
  fireEvent.click(screen.getAllByRole('button', { name: 'More actions' })[0]);
  fireEvent.click(await screen.findByRole('menuitem', { name: menuName }));
  const dialog = await screen.findByRole('alertdialog');
  fireEvent.click(within(dialog).getByRole('button', { name: confirmName }));
}

export function registerManagedAgentsResourceTests() {
  test('shows session event processing time without a created_at field', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions');
    const api = mockManagedResourceApi();
    render(<SessionNestedPanel session={api.resources.sessions[0]} workspaceId="default" refreshKey={0} />);

    const eventType = await screen.findByText('session.status_running');
    const row = eventType.closest('tr');
    expect(row).not.toBeNull();
    expect(within(row!).getAllByRole('cell')[1].textContent).not.toBe('—');
    expect(screen.getByRole('columnheader', { name: 'Time' })).toBeTruthy();
  });

  test('renders managed resource rows from the real v1 resource endpoints', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions');
    const api = mockManagedResourceApi();

    const sections = [
      ['sessions', 'Session one'],
      ['deployments', 'Deployment one'],
      ['environments', 'Environment one'],
      ['credential-vaults', 'Vault one'],
      ['memory-stores', 'Memory one'],
    ] as const;

    for (const [section, rowText] of sections) {
      cleanup();
      renderManagedAgentsPage(section);
      expect(await screen.findByText(rowText)).toBeTruthy();
      expect(screen.queryByText('This local console mock keeps creation client-side for now.')).toBeNull();
      expect(screen.getByRole('button', { name: 'Previous page' }).className.includes('bg-secondary')).toBe(false);
      expect(screen.getByRole('button', { name: 'Next page' }).className.includes('bg-secondary')).toBe(false);
    }

    expect(
      api.requests.some(
        (request) =>
          request.url.startsWith('/api/console/organizations/org_test/workspaces/default/sessions?') &&
          request.method === 'GET',
      ),
    ).toBe(true);
    expect(api.requests.some((request) => request.url.startsWith('/v1/deployments?') && request.method === 'GET')).toBe(
      true,
    );
    expect(
      api.requests.some((request) => request.url.startsWith('/v1/environments?') && request.method === 'GET'),
    ).toBe(true);
    expect(api.requests.some((request) => request.url.startsWith('/v1/vaults?') && request.method === 'GET')).toBe(
      true,
    );
    expect(
      api.requests.some((request) => request.url.startsWith('/v1/memory_stores?') && request.method === 'GET'),
    ).toBe(true);
  });

  test('localizes managed resource names, statuses, row controls, and relative times in Chinese', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions');
    mockManagedResourceApi();
    renderManagedAgentsPage('sessions', 'zh-CN');

    expect(await screen.findByText('Session one')).toBeTruthy();
    expect(screen.getAllByText('运行中').length).toBeGreaterThan(0);
    expect(screen.queryByRole('checkbox', { name: '全选所有行' })).toBeNull();
    expect(screen.queryByRole('checkbox', { name: '选择 Session one' })).toBeNull();
    expect(screen.getByRole('columnheader', { name: '输入 / 输出 Token' })).toBeTruthy();
    expect(screen.getByRole('columnheader', { name: '费用' })).toBeTruthy();
    expect(screen.getByText('1.2k / 56')).toBeTruthy();
    expect(screen.getByText(/US\$0\.0123/)).toBeTruthy();
    expect(screen.getByText(/分钟前$/)).toBeTruthy();

    cleanup();
    resetTestDom('https://oma.duck.ai/workspaces/default/credential-vaults');
    renderManagedAgentsPage('credential-vaults', 'zh-CN');
    expect(await screen.findByRole('heading', { name: '凭据保险库' })).toBeTruthy();
    expect(screen.getByRole('button', { name: '创建保险库' })).toBeTruthy();

    cleanup();
    resetTestDom('https://oma.duck.ai/workspaces/default/memory-stores');
    renderManagedAgentsPage('memory-stores', 'zh-CN');
    expect(await screen.findByRole('heading', { name: '记忆存储' })).toBeTruthy();
    expect(screen.getByRole('button', { name: '创建记忆存储' })).toBeTruthy();
  });

  test('uses client-side navigation for managed resource detail links', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions');
    mockManagedResourceApi();
    const popstateHandler = mock(() => undefined);
    window.addEventListener('popstate', popstateHandler);

    try {
      renderManagedAgentsPage('sessions');

      const sessionLink = await screen.findByRole('link', { name: 'Session one' });
      expect(sessionLink.getAttribute('href')).toBe('/workspaces/default/sessions/sesn_one123456');

      fireEvent.click(sessionLink);

      expect(window.location.pathname).toBe('/workspaces/default/sessions/sesn_one123456');
      expect(popstateHandler).toHaveBeenCalledTimes(1);
    } finally {
      window.removeEventListener('popstate', popstateHandler);
    }
  });

  test('uses shared alerts for managed resource list failures', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/environments');
    mockManagedResourceApi();
    const baseFetch = globalThis.fetch;
    globalThis.fetch = mock(async (input: RequestInfo | URL, init?: RequestInit) => {
      if (requestUrl(input).startsWith('/v1/environments?') && requestMethod(input, init) === 'GET') {
        return new Response(JSON.stringify({ error: { message: 'environment list failed' } }), {
          status: 500,
          headers: { 'Content-Type': 'application/json' },
        });
      }
      return baseFetch(input, init);
    }) as typeof fetch;

    renderManagedAgentsPage('environments');

    const alert = await screen.findByRole('alert');
    expect(alert.dataset.slot).toBe('alert');
    expect(alert.textContent).toContain('environment list failed');
  });

  test.each([
    ['deployments', 'deployments', 'No deployments yet'],
    ['memory-stores', 'memory_stores', 'No memory stores yet'],
  ] as const)('does not report an empty %s list after a failed request', async (section, resource, emptyTitle) => {
    resetTestDom(`https://oma.duck.ai/workspaces/default/${section}`);
    mockManagedResourceApi();
    const fetchResource = globalThis.fetch;
    globalThis.fetch = mock(async (input: RequestInfo | URL, init?: RequestInit) => {
      if (requestUrl(input).startsWith(`/v1/${resource}?`) && requestMethod(input, init) === 'GET') {
        return Response.json({ error: { message: 'resource list unavailable' } }, { status: 500 });
      }
      return fetchResource(input, init);
    }) as typeof fetch;
    renderManagedAgentsPage(section);
    expect((await screen.findByRole('alert')).textContent).toContain('resource list unavailable');
    expect(screen.queryByText(emptyTitle)).toBeNull();
  });

  test('keeps credential load failures distinct from an empty vault', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/vaults/vlt_one123456');
    mockManagedResourceApi();
    const fetchResource = globalThis.fetch;
    globalThis.fetch = mock(async (input: RequestInfo | URL, init?: RequestInit) => {
      if (requestUrl(input).includes('/credentials?')) {
        return Response.json({ error: { message: 'Credentials unavailable' } }, { status: 503 });
      }
      return fetchResource(input, init);
    });
    renderManagedAgentsPage('credential-vaults');

    expect(await screen.findByText('Credentials unavailable')).toBeTruthy();
    expect(screen.queryByText('No credentials yet')).toBeNull();
  });

  test('keeps a single empty vault action outside the table', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/vaults/vlt_one123456');
    const api = mockManagedResourceApi();
    api.resources.vaultCredentials.vlt_one123456 = [];
    renderManagedAgentsPage('credential-vaults');

    const empty = await screen.findByText('No credentials yet');
    expect(empty.closest('[data-slot="table-container"]')).toBeNull();
    const actions = screen.getAllByRole('button', { name: 'Add credential' });
    expect(actions).toHaveLength(1);
    expect(actions.every((button) => button.closest('[data-slot="table-container"]') === null)).toBe(true);
  });

  test('uses shared vault credential row actions with confirmation dialogs', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/vaults/vlt_one123456');
    const api = mockManagedResourceApi();

    render(<ManagedAgentsPage section="credential-vaults" />);

    expect(await screen.findByRole('heading', { name: 'Vault one' })).toBeTruthy();
    const row = (await screen.findByText('Vault credential one')).closest('tr') as HTMLElement;
    expect(row).toBeTruthy();
    expect(within(row).queryByRole('button', { name: 'Edit' })).toBeNull();
    expect(within(row).queryByRole('button', { name: 'Archive' })).toBeNull();
    expect(within(row).queryByRole('button', { name: 'Delete' })).toBeNull();

    fireEvent.click(within(row).getByRole('button', { name: 'More actions' }));
    const credentialMenu = screen
      .getByRole('menuitem', { name: 'Edit' })
      .closest('[data-slot="dropdown-menu-content"]');
    expect(credentialMenu?.className).toContain('bg-popover');
    expect(credentialMenu?.className.includes('bg-secondary')).toBe(false);
    expect(screen.getByRole('menuitem', { name: 'Edit' })).toBeTruthy();
    expect(screen.getByRole('menuitem', { name: 'Archive' })).toBeTruthy();
    expect(screen.getByRole('menuitem', { name: 'Delete' })).toBeTruthy();

    fireEvent.click(screen.getByRole('menuitem', { name: 'Archive' }));
    const archiveDialog = await screen.findByRole('alertdialog', { name: /Archive credential/i });
    expect(archiveDialog.textContent).toContain('Vault credential one will be hidden from active lists.');
    fireEvent.click(within(archiveDialog).getByRole('button', { name: 'Cancel' }));
    await waitFor(() => expect(screen.queryByRole('alertdialog', { name: /Archive credential/i })).toBeNull());

    fireEvent.click(within(row).getByRole('button', { name: 'More actions' }));
    fireEvent.click(screen.getByRole('menuitem', { name: 'Delete' }));
    const deleteDialog = await screen.findByRole('alertdialog', { name: /Delete credential/i });
    expect(deleteDialog.textContent).toContain('Vault credential one will be permanently removed from this workspace.');
    fireEvent.click(within(deleteDialog).getByRole('button', { name: 'Delete' }));

    await waitFor(() =>
      expect(
        api.requests.some(
          (request) =>
            request.url === '/v1/vaults/vlt_one123456/credentials/vcrd_one123456?beta=true' &&
            request.method === 'DELETE',
        ),
      ).toBe(true),
    );
    await waitFor(() => expect(screen.queryByText('Vault credential one')).toBeNull());
  });

  test('keeps managed resource fields from inheriting the global focus ring', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/memory-stores');
    mockManagedResourceApi();
    render(<ManagedAgentsPage section="memory-stores" />);

    expect(await screen.findByText('Memory one')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Create memory store' }));

    const dialog = screen.getByRole('dialog', { name: 'Create memory store' });
    expect(within(dialog).getByLabelText('Name').className).toContain('managed-resource-field');
    expect(within(dialog).getByLabelText('Name').className).toContain('focus-visible:shadow-none');
    expect(within(dialog).getByLabelText('Description').className).toContain('managed-resource-field');
    expect(within(dialog).getByLabelText('Description').className).toContain('focus-visible:shadow-none');
    expect(within(dialog).getByRole('button', { name: 'Create memory store' })).toBeTruthy();
  });

  test('renders the new session viewer with a persistent six-tab inspector', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456');
    mockManagedResourceApi();
    const clipboardWrites: string[] = [];
    Object.defineProperty(navigator, 'clipboard', {
      configurable: true,
      value: {
        writeText: mock(async (value: string) => {
          clipboardWrites.push(value);
        }),
      },
    });

    renderManagedAgentsPage('sessions');

    const viewer = await screen.findByTestId('session-viewer');
    const page = screen.getByTestId('session-detail-page');
    const sessionHeader = screen.getByTestId('session-detail-header');
    const sessionHeaderUtilityRow = screen.getByTestId('session-detail-header-utility-row');
    expect(page.className).toContain('@container');
    expect(sessionHeader.className).toContain('@min-[640px]:px-6');
    expect(sessionHeader.className).toContain('@min-[1024px]:px-8');
    expect(sessionHeader.className).not.toContain('sm:px-');
    expect(sessionHeaderUtilityRow.className).toContain('@min-[768px]:grid-cols-[minmax(0,1fr)_auto]');
    expect(sessionHeaderUtilityRow.className).toContain('items-center');
    expect(sessionHeaderUtilityRow.className).not.toContain('md:grid-cols-');
    expect(within(sessionHeaderUtilityRow).getByRole('navigation', { name: 'Breadcrumb' })).toBeTruthy();
    expect(within(sessionHeaderUtilityRow).getByRole('button', { name: 'Actions' })).toBeTruthy();
    expect(screen.getByTestId('session-minimap-rail').className).toBe('relative');
    const inspector = within(viewer).getByTestId('session-inspector');
    const inspectorTabs = within(inspector).getByRole('tablist', { name: 'Session inspector' });
    expect(within(inspectorTabs).getByRole('tab', { name: 'Session' })).toBeTruthy();
    expect(within(inspectorTabs).getByRole('tab', { name: 'Events' })).toBeTruthy();
    expect(within(inspectorTabs).getByRole('tab', { name: 'Tools' })).toBeTruthy();
    expect(within(inspectorTabs).getByRole('tab', { name: 'Resources' })).toBeTruthy();
    expect(within(inspectorTabs).getByRole('tab', { name: 'Threads' })).toBeTruthy();
    expect(within(inspectorTabs).getByRole('tab', { name: 'Trajectory' })).toBeTruthy();
    expect(inspector.className).toContain('overflow-hidden');
    expect(inspectorTabs.className).toContain('h-8');
    expect(inspectorTabs.className).toContain('overflow-x-auto');
    expect(inspectorTabs.className).toContain('overflow-y-hidden');
    expect(within(inspector).queryByRole('button', { name: 'Inspector options' })).toBeNull();
    const overviewScrollArea = inspector.querySelector('[data-slot="scroll-area"]');
    expect(overviewScrollArea).toBeTruthy();
    expect(overviewScrollArea?.querySelector('[data-slot="scroll-area-viewport"]')).toBeTruthy();
    expect(overviewScrollArea?.querySelector('[data-slot="scroll-area-content"]')).toBeTruthy();
    expect(screen.queryByRole('tablist', { name: 'Session workspace' })).toBeNull();
    const transcriptPane = within(viewer).getByTestId('session-transcript-pane');
    expect(transcriptPane).toBeTruthy();

    const sessionToolbar = within(viewer).getByTestId('session-trace-toolbar');
    const copiedAgentText = "I'll start by unzipping the dataset, then prepare the unified CSV files.";
    expect(await within(transcriptPane).findByText(copiedAgentText)).toBeTruthy();
    fireEvent.change(within(sessionToolbar).getByLabelText('Filter events'), {
      target: { value: '/workspace/prepare.py' },
    });
    expect(within(transcriptPane).queryByText(copiedAgentText)).toBeNull();
    fireEvent.click(within(sessionToolbar).getByRole('button', { name: 'Copy all' }));
    await waitFor(() => expect(clipboardWrites.some((value) => value.includes(copiedAgentText))).toBe(true));
    expect(await screen.findByText('Full transcript copied')).toBeTruthy();

    fireEvent.click(screen.getByRole('button', { name: 'Actions' }));
    fireEvent.click(screen.getByRole('menuitem', { name: 'Copy current view' }));
    await waitFor(() => expect(clipboardWrites.length).toBe(2));
    expect(clipboardWrites.at(-1)).toContain('/workspace/prepare.py');
    expect(clipboardWrites.at(-1)).not.toContain(copiedAgentText);
    fireEvent.click(within(sessionToolbar).getByRole('button', { name: 'Clear filter' }));

    const closeInspectorButton = within(inspector).getByRole('button', { name: 'Close inspector' });
    closeInspectorButton.focus();
    fireEvent.click(closeInspectorButton);
    const inspectorViewport = inspector.closest('[data-session-trace-inspector-viewport]');
    expect(within(viewer).getByTestId('session-inspector')).toBe(inspector);
    expect(inspectorViewport?.classList.contains('hidden')).toBe(true);
    const openInspectorButton = within(viewer).getByRole('button', { name: 'Session inspector' });
    expect(document.activeElement).toBe(openInspectorButton);
    fireEvent.click(openInspectorButton);
    expect(within(viewer).getByTestId('session-inspector')).toBe(inspector);
    expect(inspectorViewport?.classList.contains('hidden')).toBe(false);
    expect(document.activeElement).toBe(closeInspectorButton);
  });

  test('renders the official session chrome and workspace layout', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456');
    window.localStorage.removeItem('oma.sessionDetail.showArchivedLanes');
    mockManagedResourceApi();

    renderManagedAgentsPage('sessions');

    const page = await screen.findByTestId('session-detail-page');
    expect(page.className).toContain('w-full');
    expect(page.className).not.toContain('mx-auto');
    expect(page.className).not.toContain('max-w-');
    const sessionHeader = screen.getByTestId('session-detail-header');
    expect(page.firstElementChild).toBe(sessionHeader);
    const breadcrumb = within(sessionHeader).getByRole('navigation', { name: 'Breadcrumb' });
    expect(breadcrumb.dataset.slot).toBe('breadcrumb');
    const sessionsLink = within(breadcrumb).getByRole('link', { name: 'Sessions' });
    expect(sessionsLink.getAttribute('href')).toBe('/workspaces/default/sessions');
    expect(sessionsLink.querySelector('svg')).toBeNull();
    expect(breadcrumb.querySelector('[data-slot="breadcrumb-page"]')?.textContent).toBe('sesn_one123456');
    const sessionHeading = screen.getByRole('heading', { name: 'Session one' });
    expect(sessionHeading).toBeTruthy();
    expect(sessionHeading.className).toContain('font-sans');
    expect(sessionHeading.className).not.toContain('font-serif');
    const headerSummary = within(sessionHeader).getByTestId('session-header-summary');
    expect(headerSummary.className).toContain('items-center');
    expect(headerSummary.className).toContain('overflow-x-auto');
    expect(headerSummary.className).not.toContain('flex-wrap');
    expect(screen.getByRole('button', { name: 'Actions' }).className).toContain('h-8');
    const statusPill = await waitFor(() => within(sessionHeader).getByText('Idle'));
    expect(statusPill.dataset.slot).toBe('badge');
    expect(statusPill.className).toContain('bg-secondary');
    const agentLink = await screen.findByRole('link', { name: 'Ecommerce Basket Analysis Agent' });
    expect(agentLink.getAttribute('href')).toBe('/workspaces/default/agents/agent_option123456');
    expect(screen.getAllByText('Ecommerce Basket Analysis Agent').length).toBeGreaterThanOrEqual(2);
    expect(screen.queryByText('1 file')).toBeNull();
    const sessionToolbar = screen.getByTestId('session-trace-toolbar');
    expect(within(sessionToolbar).queryByRole('tab', { name: 'Transcript' })).toBeNull();
    expect(within(sessionToolbar).queryByRole('tab', { name: 'Debug' })).toBeNull();
    expect(within(sessionToolbar).queryByRole('button', { name: 'All events' })).toBeNull();
    expect(screen.getByRole('button', { name: 'Copy all' }).className).toContain('size-8');
    const traceSearch = screen.getByLabelText('Filter events').closest('[data-slot="input-group"]');
    expect(traceSearch?.className).toContain('w-44');
    expect(traceSearch?.className).toContain('@min-[640px]:w-56');
    expect(traceSearch?.className).not.toContain('sm:w-56');
    expect(traceSearch?.className).not.toContain('lg:w-72');
    const sessionMinimapRail = screen.getByTestId('session-minimap-rail');
    for (const chromeRow of [sessionHeader, sessionToolbar]) {
      expect(chromeRow.className).toContain('px-4');
      expect(chromeRow.className).toContain('@min-[640px]:px-6');
      expect(chromeRow.className).toContain('@min-[1024px]:px-8');
    }
    expect(sessionToolbar.className).toContain('min-h-10');
    expect(sessionToolbar.querySelector('.overflow-x-auto')).toBeNull();
    expect(sessionMinimapRail.className).toBe('relative');
    expect(screen.getByTestId('events-minimap').className).toContain('px-8');
    expect(screen.getByTestId('events-minimap').className).toContain('overflow:clip_visible');
    const minimapViewport = screen.getByTestId('session-minimap-viewport');
    expect(minimapViewport.style.paddingTop).toBe('8px');
    expect(minimapViewport.style.paddingBottom).toBe('4px');
    const viewer = screen.getByTestId('session-viewer');
    const inspector = within(viewer).getByTestId('session-inspector');
    const inspectorTabs = within(inspector).getByRole('tablist', { name: 'Session inspector' });
    expect(within(inspectorTabs).getByRole('tab', { name: 'Session' }).getAttribute('aria-selected')).toBe('true');
    expect(within(inspectorTabs).getByRole('tab', { name: 'Events' })).toBeTruthy();
    expect(within(inspectorTabs).getByRole('tab', { name: 'Tools' })).toBeTruthy();
    expect(within(inspectorTabs).getByRole('tab', { name: 'Resources' })).toBeTruthy();
    expect(within(inspectorTabs).getByRole('tab', { name: 'Threads' })).toBeTruthy();
    expect(screen.queryByRole('tablist', { name: 'Session workspace' })).toBeNull();
    expect(within(inspector).getByText('Environment')).toBeTruthy();
    expect(within(inspector).getByText('Option environment')).toBeTruthy();
    expect(within(inspector).getByText('Vault one')).toBeTruthy();
    expect(screen.getByRole('textbox', { name: 'Message' })).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Send message' })).toBeTruthy();
    const messageComposer = screen.getByTestId('session-message-composer');
    expect(messageComposer.className).not.toContain('border-t');
    expect(messageComposer.querySelector('[data-slot="input-group"]')).toBeTruthy();
    expect(screen.getByTestId('session-message-composer-column').className).toContain('max-w-[720px]');
    expect(messageComposer.textContent).not.toContain('Enter to send');
    expect(screen.getByTestId('events-tab')).toBeTruthy();
    expect(screen.getByTestId('events-tab').dataset.slot).toBeUndefined();
    expect(screen.getByTestId('events-tab').hasAttribute('data-session-workspace-card')).toBe(false);
    expect(screen.getByTestId('events-tab').className).toContain('h-full');
    expect(screen.getByTestId('events-tab').className).not.toContain('bg-secondary');
    expect(screen.getByTestId('events-tab').closest('[data-slot="tabs-content"]')).toBeNull();
    expect(screen.getByTestId('session-trace-shell').className).not.toContain('bg-card');
    expect(screen.getByTestId('session-trace-shell').className).toContain('flex-1');
    expect(screen.getByTestId('session-trace-shell').className).not.toContain('dvh');
    const traceListPane = screen.getByTestId('session-trace-list-pane');
    expect(traceListPane.className).toContain('overflow-x-hidden');
    expect(traceListPane.className).toContain('px-4');
    expect(traceListPane.getAttribute('tabindex')).toBe('0');
    expect((await screen.findByTestId('session-trace-column')).className).toContain('max-w-[720px]');
    expect(screen.queryByTestId('session-trace-detail')).toBeNull();
    expect(screen.getByTestId('events-minimap')).toBeTruthy();
    const laneTabStrip = screen.getByTestId('lane-tab-strip');
    expect(laneTabStrip).toBeTruthy();
    expect(laneTabStrip.className).toContain('px-4');
    const laneTabList = within(laneTabStrip).getByRole('tablist', { name: 'Session threads' });
    const laneTabScroller = laneTabList.closest('.overflow-x-auto');
    expect(laneTabList.dataset.slot).toBe('tabs-list');
    expect(laneTabScroller?.classList.contains('scrollbar-none')).toBe(true);
    expect(laneTabScroller?.classList.contains('subtle-scrollbar')).toBe(false);
    expect(screen.getByRole('tab', { name: 'reporter' })).toBeTruthy();
    expect(screen.getByRole('tab', { name: 'analyst' })).toBeTruthy();
    expect(screen.getByRole('tab', { name: 'forecaster' })).toBeTruthy();
    expect(screen.getByRole('tab', { name: 'reporter' }).dataset.slot).toBe('tabs-trigger');
    expect(screen.getByRole('tab', { name: 'reporter' }).getAttribute('title')).toBeNull();
    expect(screen.getByRole('button', { name: '+1 archived' })).toBeTruthy();
    expect(screen.getByRole('button', { name: '+1 archived' }).dataset.slot).toBe('toggle');
    expect(screen.queryByRole('tab', { name: 'archived' })).toBeNull();
    expect(screen.queryByRole('tab', { name: /sthr_orp/ })).toBeNull();
  });

  test('renders transcript rows and opens event details in the inspector', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456');
    window.localStorage.removeItem('oma.sessionDetail.showArchivedLanes');
    mockManagedResourceApi();
    renderManagedAgentsPage('sessions');

    expect(
      await screen.findByText("I'll start by unzipping the dataset, then prepare the unified CSV files."),
    ).toBeTruthy();
    const agentPrepareRow = document.querySelector(
      '[data-event-id^="evt_agent_prepare-"][data-entry-kind="message"]',
    ) as HTMLElement;
    expect(agentPrepareRow.querySelector('p')?.closest('button')).toBeNull();
    const agentPrepareIteration = agentPrepareRow.closest('[data-transcript-iteration]') as HTMLElement;
    expect(agentPrepareIteration?.textContent).toContain('18.2k');
    expect(agentPrepareIteration?.textContent).toContain('425');
    expect(screen.getAllByText('Bash').length).toBeGreaterThanOrEqual(2);
    expect(screen.getByText('Write')).toBeTruthy();
    expect(document.querySelector('[data-entry-kind="tool_call"]')).toBeTruthy();
    expect(document.querySelector('[data-entry-kind="tool_batch"]')).toBeTruthy();
    const toolBatchRow = document.querySelector('[data-entry-kind="tool_batch"]') as HTMLElement;
    expect(toolBatchRow.querySelector('[data-transcript-tool-row]')).toBeTruthy();
    expect(within(toolBatchRow).queryByText('Tool')).toBeNull();
    expect(within(toolBatchRow).queryByText('Tools')).toBeNull();
    expect(within(toolBatchRow).getByText('Read')).toBeTruthy();
    expect(within(toolBatchRow).getByText('Glob')).toBeTruthy();
    expect(toolBatchRow?.textContent).not.toContain('2 tool calls');
    expect(screen.getByText('Queued warmup request')).toBeTruthy();
    const queuedRow = document.querySelector(
      '[data-event-id^="evt_user_queued-"][data-entry-kind="message"]',
    ) as HTMLElement;
    expect(queuedRow).toBeTruthy();
    expect(within(queuedRow).getByText('Queued')).toBeTruthy();
    expect(queuedRow.textContent).toContain('Queued warmup request');
    expect(within(queuedRow).queryByText('Generating')).toBeNull();
    expect(screen.getAllByTestId('session-meta-strip').length).toBeGreaterThan(0);
    expect(screen.getByText('unzip /mnt/session/uploads/orders.zip -d /workspace/data/')).toBeTruthy();
    const unzipRow = document.querySelector(
      '[data-event-id^="evt_tool_unzip-"][data-display-kind="command"]',
    ) as HTMLElement;
    expect(unzipRow?.textContent).toContain('unzip /mnt/session/uploads/orders.zip -d /workspace/data/');
    const compactToolRow = unzipRow.querySelector('[data-transcript-tool-row]');
    expect(compactToolRow?.className).toContain('h-6');
    expect(compactToolRow?.className).toContain('rounded-md');
    expect(within(unzipRow).getByText('Bash')).toBeTruthy();
    expect(unzipRow?.textContent).not.toContain('805 / 0');
    expect(screen.getByText('Result')).toBeTruthy();
    expect(screen.queryByText('Archive extracted.')).toBeNull();
    fireEvent.click(screen.getByText('unzip /mnt/session/uploads/orders.zip -d /workspace/data/'));
    const toolDetail = await screen.findByTestId('session-trace-detail');
    expect(toolDetail.getAttribute('data-placement')).toBe('side');
    expect(toolDetail.className).not.toContain('bg-secondary');
    expect(toolDetail.className).not.toContain('min-h-[420px]');
    expect(screen.getByRole('tab', { name: 'Events' }).getAttribute('aria-selected')).toBe('true');
    expect(toolDetail.textContent).toContain('agent.tool_use');
    expect(toolDetail.textContent).toContain('unzip /mnt/session/uploads/orders.zip -d /workspace/data/');
    fireEvent.click(within(toolDetail).getByRole('button', { name: 'Close detail panel' }));
    const transcriptPane = within(screen.getByTestId('session-transcript-pane'));
    expect(transcriptPane.getByText('/workspace/prepare.py')).toBeTruthy();
    expect(transcriptPane.getByText('cd /workspace && python3 prepare.py')).toBeTruthy();
    expect(screen.getAllByText('Subagent').length).toBeGreaterThanOrEqual(1);
    const coordinatorSubagentSentRow = document.querySelector(
      '[data-event-id^="evt_thread_message_sent-"]',
    ) as HTMLElement;
    expect(coordinatorSubagentSentRow?.textContent).toContain('reporter');
    expect(within(coordinatorSubagentSentRow).getByText('Subagent')).toBeTruthy();
    const coordinatorSubagentRow = document.querySelector(
      '[data-event-id^="evt_thread_message_received-"]',
    ) as HTMLElement;
    expect(coordinatorSubagentRow?.textContent).toContain('reporter');
    expect(coordinatorSubagentRow?.textContent).not.toContain('sthr_reporter123456');
    expect(document.querySelector('[data-event-id^="evt_subagent_reporter-"]')).toBeNull();
    expect(document.querySelector('[data-event-id^="evt_subagent_analyst-"]')).toBeNull();
    expect(document.querySelector('[data-event-id^="evt_subagent_forecaster-"]')).toBeNull();
    expect(transcriptPane.queryByText('Reporter is summarizing order cohorts.')).toBeNull();
    expect(screen.queryByText('{"command":"unzip /mnt/session/uploads/orders.zip -d /workspace/data/"}')).toBeNull();
    const resultPreview = transcriptPane.getByText(/^Verification with/);
    const resultRow = resultPreview.closest('[data-slot="toggle"]');
    expect(resultRow?.className).toContain('h-9');
    expect(resultPreview.className).toContain('truncate');
    const resultBadge = within(resultRow as HTMLElement).getByText('Result').parentElement;
    expect(resultBadge?.className).toContain('h-5');
    expect(resultBadge?.className).toContain('bg-accent');
    expect(resultBadge?.className).toContain('text-muted-foreground');
    expect(resultBadge?.className).not.toContain('bg-foreground');
    expect(resultRow?.textContent).toContain('Verification with');
    expect(resultRow?.textContent).toContain('…');
    expect(resultRow?.textContent).not.toContain('Japanese (ja)');
    fireEvent.click(resultPreview);
    const resultDetail = await screen.findByTestId('session-trace-detail');
    expect(within(resultDetail).getByTestId('session-trace-code-block')).toBeTruthy();
    expect(resultDetail.textContent).toContain('Verification with');
    expect(resultDetail.textContent).toContain('Japanese (ja)');
    fireEvent.click(within(resultDetail).getByRole('button', { name: 'Close detail panel' }));
  });

  test('loads archived lanes and switches the visible transcript lane', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456');
    window.localStorage.removeItem('oma.sessionDetail.showArchivedLanes');
    const api = mockManagedResourceApi();
    renderManagedAgentsPage('sessions');

    await screen.findByText('Data Analysis Task - orders');
    const sessionToolbar = screen.getByTestId('session-trace-toolbar');
    const transcriptPane = within(screen.getByTestId('session-transcript-pane'));

    await waitFor(() =>
      expect(api.requests.some((request) => request.url === '/v1/sessions/sesn_one123456?beta=true')).toBe(true),
    );
    const fileRequests = api.requests.filter((request) => request.url.startsWith('/v1/files?'));
    expect(fileRequests.length).toBeGreaterThan(0);
    for (const request of fileRequests) {
      expect(new URL(request.url, 'https://oma.duck.ai').searchParams.get('scope_id')).toBe('sesn_one123456');
      expect(request.headers['x-workspace-id']).toBe('default');
    }
    expect(api.requests.some((request) => request.url.startsWith('/v1/sessions/sesn_one123456/resources?'))).toBe(
      false,
    );
    expect(api.requests.some((request) => request.url.startsWith('/v1/sessions/sesn_one123456/threads?'))).toBe(true);
    expect(api.requests.some((request) => request.url.startsWith('/v1/sessions/sesn_one123456/events?'))).toBe(true);
    expect(
      api.requests.some((request) =>
        request.url.startsWith('/v1/sessions/sesn_one123456/threads/sthr_reporter123456/events?'),
      ),
    ).toBe(true);
    expect(
      api.requests.some((request) =>
        request.url.startsWith('/v1/sessions/sesn_one123456/threads/sthr_archived123456/events?'),
      ),
    ).toBe(false);

    fireEvent.click(screen.getByRole('button', { name: '+1 archived' }));
    await waitFor(() => expect(new URL(window.location.href).searchParams.get('archived_lanes')).toBe('true'));
    expect(await screen.findByRole('tab', { name: 'archived' })).toBeTruthy();
    await waitFor(() =>
      expect(
        api.requests.some((request) =>
          request.url.startsWith('/v1/sessions/sesn_one123456/threads/sthr_archived123456/events?'),
        ),
      ).toBe(true),
    );
    fireEvent.click(screen.getByRole('tab', { name: 'archived' }));
    await waitFor(() => expect(new URL(window.location.href).searchParams.get('lane')).toBe('sthr_archived123456'));
    await waitFor(() => {
      const archivedRow = document.querySelector('[data-event-id^="evt_archived-"]') as HTMLElement | null;
      expect(archivedRow?.textContent).toContain('Archived thread details.');
    });
    fireEvent.click(screen.getByRole('tab', { name: 'Orchestrator' }));
    await waitFor(() => expect(new URL(window.location.href).searchParams.get('lane')).toBeNull());

    fireEvent.change(within(sessionToolbar).getByLabelText('Filter events'), { target: { value: 'unzip' } });
    expect(
      transcriptPane.getByText("I'll start by unzipping the dataset, then prepare the unified CSV files."),
    ).toBeTruthy();
    expect(transcriptPane.queryByText('Reporter is summarizing order cohorts.')).toBeNull();
    fireEvent.click(within(sessionToolbar).getByRole('button', { name: 'Clear filter' }));
    const visibleToolRows = () => Array.from(document.querySelectorAll<HTMLElement>('[data-entry-kind="tool_call"]'));
    expect(visibleToolRows().some((row) => row.textContent?.includes('Weather Service'))).toBe(false);

    fireEvent.click(screen.getByRole('tab', { name: 'reporter' }));
    await waitFor(() => expect(new URL(window.location.href).searchParams.get('lane')).toBe('sthr_reporter123456'));
    const reporterSubagentRow = document.querySelector('[data-event-id^="evt_subagent_reporter-"]') as HTMLElement;
    expect(reporterSubagentRow?.textContent).toContain('reporter');
    expect(transcriptPane.getByText('Reporter is summarizing order cohorts.')).toBeTruthy();
    expect(visibleToolRows().some((row) => row.textContent?.includes('Weather Service'))).toBe(true);
    expect(transcriptPane.queryByText('Analyst is calculating basket lift.')).toBeNull();

    fireEvent.click(screen.getByRole('tab', { name: 'forecaster' }));
    expect(transcriptPane.getByText('Forecaster is projecting reorder risk.')).toBeTruthy();
    expect(transcriptPane.queryByText('Reporter is summarizing order cohorts.')).toBeNull();

    fireEvent.click(screen.getByRole('tab', { name: 'reporter' }));
    expect(screen.getAllByText('Reporter is summarizing order cohorts.').length).toBeGreaterThanOrEqual(1);
    expect(screen.getByRole('tab', { name: 'reporter' }).getAttribute('aria-selected')).toBe('true');
    const reporterAgentRow = document.querySelector(
      '[data-event-id^="evt_reporter-"][data-entry-kind="message"]',
    ) as HTMLElement;
    const reporterIteration = reporterAgentRow.closest('[data-transcript-iteration]') as HTMLElement;
    expect(reporterIteration?.textContent).toContain('7.2k');
    expect(reporterIteration?.textContent).toContain('168');
    expect(transcriptPane.queryByText('7223 input → 168 output')).toBeNull();
    expect(document.querySelector('[data-event-id^="evt_reporter_span-"][data-display-kind="metric"]')).toBeNull();
  });

  test('inspects lane events and exposes session actions', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456');
    window.localStorage.removeItem('oma.sessionDetail.showArchivedLanes');
    mockManagedResourceApi();
    const clipboardWrites: string[] = [];
    Object.defineProperty(navigator, 'clipboard', {
      configurable: true,
      value: {
        writeText: mock(async (value: string) => {
          clipboardWrites.push(value);
        }),
      },
    });
    renderManagedAgentsPage('sessions');

    await screen.findByText('Data Analysis Task - orders');
    const inspector = screen.getByTestId('session-inspector');
    const transcriptPane = within(screen.getByTestId('session-transcript-pane'));
    fireEvent.click(screen.getByRole('tab', { name: 'reporter' }));
    await waitFor(() => expect(new URL(window.location.href).searchParams.get('lane')).toBe('sthr_reporter123456'));

    fireEvent.click(within(inspector).getByRole('tab', { name: 'Events' }));
    expect(within(inspector).queryByRole('button', { name: 'All events' })).toBeNull();
    const inspectorEventsHeader = within(inspector).getByTestId('session-inspector-events-header');
    expect(inspectorEventsHeader.textContent).toContain('Event');
    expect(inspectorEventsHeader.textContent).toContain('Preview');
    expect(inspectorEventsHeader.textContent).toContain('Time');
    const modelEventRow = inspector.querySelector<HTMLElement>('[data-event-id="evt_reporter_span"]');
    expect(modelEventRow?.textContent).toContain('span.model_request_end');
    const reporterEventRow = () => inspector.querySelector<HTMLElement>('[data-event-id="evt_reporter"]');
    expect(reporterEventRow()).toBeTruthy();
    fireEvent.click(reporterEventRow() as HTMLElement);
    const debugDetail = await screen.findByTestId('session-trace-detail');
    expect(debugDetail.textContent).toContain('"type": "agent.message"');
    expect(within(debugDetail).getByRole('tab', { name: 'Deltas' }).getAttribute('aria-disabled')).toBe('true');
    expect(
      within(debugDetail).getByLabelText(
        'Deltas are only captured for messages streamed live in this browser tab — they are not stored in history.',
      ).tabIndex,
    ).toBe(0);
    const debugSearchParams = new URL(window.location.href).searchParams;
    expect(debugSearchParams.get('segment')).toBeNull();
    expect(debugSearchParams.get('event')).toBe('evt_reporter');
    const selectedReporterRow = document.querySelector(
      '[data-event-id^="evt_reporter-"][data-entry-kind="message"]',
    ) as HTMLElement;
    expect(selectedReporterRow.querySelector('button')).toBeTruthy();
    expect(selectedReporterRow.querySelector('[data-transcript-message-body]')?.className).toContain(
      '!bg-session-selected',
    );
    expect(
      selectedReporterRow.querySelector('[data-transcript-message-body]')?.classList.contains('ring-foreground'),
    ).toBe(false);
    expect(new URL(window.location.href).searchParams.get('event')).toBe('evt_reporter');
    fireEvent.click(within(debugDetail).getByRole('button', { name: 'Close detail panel' }));
    fireEvent.click(reporterEventRow() as HTMLElement);
    const detail = await screen.findByTestId('session-trace-detail');
    expect(detail.getAttribute('data-placement')).toBe('side');
    expect(within(detail).getByTestId('session-trace-code-block').textContent).toContain('sthr_reporter123456');
    fireEvent.click(within(detail).getByRole('button', { name: 'Close detail panel' }));

    fireEvent.click(reporterEventRow() as HTMLElement);
    expect((await screen.findByTestId('session-trace-detail')).getAttribute('data-placement')).toBe('side');
    fireEvent.pointerDown(screen.getByTestId('session-trace-list-pane'));
    expect(screen.getByTestId('session-trace-detail')).toBeTruthy();
    fireEvent.keyDown(document, { key: 'Escape' });
    await waitFor(() => expect(screen.queryByTestId('session-trace-detail')).toBeNull());
    fireEvent.keyDown(screen.getByTestId('session-trace-list-pane'), { key: 'Home' });
    expect(await screen.findByTestId('session-trace-detail')).toBeTruthy();
    fireEvent.keyDown(document, { key: 'Escape' });

    fireEvent.click(screen.getByRole('tab', { name: 'analyst' }));
    expect(transcriptPane.queryByText(/session\.thread_status_running/)).toBeNull();
    expect(transcriptPane.queryByText(/sevt_thread_running/)).toBeNull();
    const analystThinkingRow = document.querySelector(
      '[data-event-id^="evt_analyst_thinking-"][data-display-kind="thinking"]',
    ) as HTMLElement;
    expect(analystThinkingRow).toBeTruthy();
    expect(analystThinkingRow.textContent).toContain('Thought');
    expect(transcriptPane.queryByText('Reviewing basket pair frequencies.')).toBeNull();
    fireEvent.click(analystThinkingRow);
    const thinkingDetail = await screen.findByTestId('session-trace-detail');
    expect(thinkingDetail.getAttribute('data-placement')).toBe('side');
    expect(thinkingDetail.textContent).toContain('Reviewing basket pair frequencies.');
    fireEvent.click(screen.getByRole('tab', { name: 'reporter' }));

    fireEvent.click(screen.getByRole('button', { name: 'Copy all' }));
    await waitFor(() =>
      expect(clipboardWrites.some((value) => value.includes('Reporter is summarizing order cohorts.'))).toBe(true),
    );

    fireEvent.click(screen.getByRole('button', { name: 'Actions' }));
    expect(screen.getByRole('menuitem', { name: 'Refresh' })).toBeTruthy();
    expect(screen.getByRole('menuitem', { name: 'Copy session ID' })).toBeTruthy();
    expect(screen.getByRole('menuitem', { name: 'Copy current view' })).toBeTruthy();
    expect(screen.getByRole('menuitem', { name: 'Archive' })).toBeTruthy();
    expect(screen.getByRole('menuitem', { name: 'Delete' })).toBeTruthy();

    fireEvent.click(screen.getByRole('menuitem', { name: 'Copy session ID' }));
    await waitFor(() => expect(clipboardWrites).toContain('sesn_one123456'));

    fireEvent.click(screen.getByRole('button', { name: 'Actions' }));
    fireEvent.click(screen.getByRole('menuitem', { name: 'Delete' }));
    const deleteDialog = await screen.findByRole('alertdialog', { name: /Delete session/i });
    expect(deleteDialog.textContent).toContain('Session one will be permanently removed from this workspace.');
    fireEvent.click(within(deleteDialog).getByRole('button', { name: 'Cancel' }));
    await waitFor(() => expect(screen.queryByRole('alertdialog', { name: /Delete session/i })).toBeNull());
  });

  test('opens the session trajectory tab for the active lane without listing trajectories', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456');
    const api = mockManagedResourceApi();
    renderManagedAgentsPage('sessions');
    fireEvent.click(await screen.findByRole('tab', { name: 'Trajectory' }));
    const panel = await screen.findByRole('tabpanel');
    expect(await within(panel).findByRole('heading', { name: /^Trajectory/ })).toBeTruthy();
    expect(within(panel).queryByRole('button', { name: 'Back' })).toBeNull();
    expect(panel.textContent).not.toContain('cse_');
    expect(api.requests.some((request) => request.url.includes('/observability/trajectories?'))).toBe(false);
    expect(new URL(window.location.href).searchParams.get('inspector')).toBe('trajectory');
  });

  test('sends messages and exposes session context through the six-tab inspector', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456');
    const api = mockManagedResourceApi({
      agent: {
        version: 3,
        tools: [
          {
            type: 'agent_toolset_20260401',
            default_config: { permission_policy: { type: 'always_ask' } },
          },
        ],
      },
    });
    renderManagedAgentsPage('sessions');

    const composer = await screen.findByRole('textbox', { name: 'Message' });
    fireEvent.change(composer, { target: { value: 'Summarize the mounted orders file.' } });
    fireEvent.keyDown(composer, { key: 'Enter', shiftKey: false });
    await waitFor(() =>
      expect(
        api.requests.some(
          (request) =>
            request.url === '/v1/sessions/sesn_one123456/events?beta=true' &&
            request.method === 'POST' &&
            request.body?.events?.[0]?.type === 'user.message',
        ),
      ).toBe(true),
    );
    await waitFor(() => expect((composer as HTMLTextAreaElement).value).toBe(''));

    fireEvent.click(screen.getByRole('button', { name: 'Stop session' }));
    await waitFor(() =>
      expect(
        api.requests.some(
          (request) =>
            request.url === '/v1/sessions/sesn_one123456/events?beta=true' &&
            request.method === 'POST' &&
            request.body?.events?.[0]?.type === 'user.interrupt',
        ),
      ).toBe(true),
    );

    const inspector = screen.getByTestId('session-inspector');
    const inspectorTabs = within(inspector).getByRole('tablist', { name: 'Session inspector' });
    fireEvent.click(within(inspectorTabs).getByRole('tab', { name: 'Resources' }));
    const resourcesFilter = within(inspector).getByLabelText('Filter resources');
    expect(resourcesFilter.closest('[data-slot="input-group"]')).toBeTruthy();
    expect(within(inspector).getByRole('columnheader', { name: 'Path' })).toBeTruthy();
    expect(within(inspector).getByRole('columnheader', { name: 'Size' })).toBeTruthy();
    expect(screen.getByText('/uploads/orders.zip')).toBeTruthy();
    expect(
      api.requests.some(
        (request) => request.url === '/v1/files/file_orders123456?beta=true' && request.method === 'GET',
      ),
    ).toBe(true);
    const fileRequests = api.requests.filter((request) => request.url.startsWith('/v1/files?'));
    expect(fileRequests.length).toBeGreaterThan(0);
    for (const request of fileRequests) {
      expect(new URL(request.url, 'https://oma.duck.ai').searchParams.get('scope_id')).toBe('sesn_one123456');
      expect(request.headers['x-workspace-id']).toBe('default');
    }
    expect(
      api.requests.some(
        (request) => request.url.startsWith('/v1/sessions/sesn_one123456/resources?') && request.method === 'GET',
      ),
    ).toBe(false);

    fireEvent.click(within(inspectorTabs).getByRole('tab', { name: 'Session' }));
    const inspectorEntityLinks = [
      within(inspector).getByRole('link', { name: 'Ecommerce Basket Analysis Agent' }),
      within(inspector).getByRole('link', { name: 'Option environment' }),
      within(inspector).getByRole('link', { name: 'Vault one' }),
    ];
    inspectorEntityLinks.forEach((link) => {
      expect(link.classList.contains('underline')).toBe(true);
      expect(link.className).toContain('focus-visible:ring');
    });

    fireEvent.click(within(inspectorTabs).getByRole('tab', { name: 'Tools' }));
    await selectManagedComboboxOption(inspector, 'Scope', 'Current thread');
    expect(within(inspector).getByRole('columnheader', { name: 'Permission' })).toBeTruthy();
    const bashToolRow = within(inspector).getByText('bash').closest('tr');
    expect(bashToolRow).toBeTruthy();
    const bashToolCells = within(bashToolRow as HTMLTableRowElement).getAllByRole('cell');
    expect(bashToolCells[1]?.textContent).toBe('Always ask');
    expect(bashToolCells[2]?.textContent).toBe('2');
    expect(bashToolCells[3]?.textContent).toBe('0');
    expect(bashToolCells[4]?.textContent).toBe('4.0s');
    expect(inspector.textContent).toContain('11 tools, 5 used, 6 calls');
    expect(within(inspector).getByText('Overview')).toBeTruthy();
    expect(within(inspector).getByText('Total time in tools')).toBeTruthy();

    fireEvent.click(within(inspectorTabs).getByRole('tab', { name: 'Threads' }));
    expect(within(inspector).getByRole('columnheader', { name: 'Context' })).toBeTruthy();
    expect(within(inspector).getByText('Context usage')).toBeTruthy();
  });

  test('shows memory store snapshot name and id in the session resources table', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456');
    const api = mockManagedResourceApi();
    api.resources.sessions[0].resources.push({
      id: 'sesrsc_memory123456',
      type: 'memory_store',
      created_at: new Date().toISOString(),
      name: 'Attach snapshot store',
      memory_store_id: 'memstore_one123456',
      mount_path: '/mnt/memory/test',
    });
    renderManagedAgentsPage('sessions');

    const inspector = await screen.findByTestId('session-inspector');
    const inspectorTabs = within(inspector).getByRole('tablist', { name: 'Session inspector' });
    fireEvent.click(within(inspectorTabs).getByRole('tab', { name: 'Resources' }));
    expect(await screen.findByText('Attach snapshot store')).toBeTruthy();
    expect(screen.getByText('memstore_one123456')).toBeTruthy();
    expect(screen.getByText('/mnt/memory/test')).toBeTruthy();
  });

  test('refreshes session resources after sending and when the Resources tab is clicked', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456');
    const api = mockManagedResourceApi();
    api.resources.sessions[0].status = 'idle';
    api.resources.sessionThreads = [];
    api.resources.sessionEvents = [
      {
        id: 'evt_message_before_send',
        type: 'user.message',
        created_at: new Date(Date.now() - 2_000).toISOString(),
        content: [{ type: 'text', text: 'Existing message.' }],
      },
      {
        id: 'evt_idle_before_send',
        type: 'session.status_idle',
        created_at: new Date(Date.now() - 1_000).toISOString(),
      },
    ];
    const staleEvents = api.resources.sessionEvents.map((event) => ({
      ...event,
      processed_at: event.created_at,
    }));
    const fetchSessionEvents = globalThis.fetch;
    let staleReadAfterPost = false;
    globalThis.fetch = mock(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = requestUrl(input);
      const method = requestMethod(input, init);
      if (url === '/v1/sessions/sesn_one123456/events?beta=true' && method === 'POST') {
        const response = await fetchSessionEvents(input, init);
        staleReadAfterPost = true;
        const now = new Date().toISOString();
        api.resources.sessions[0].resources.push({
          id: 'sesrsc_report123456',
          type: 'file',
          created_at: now,
          file_id: 'file_report123456',
          mount_path: '/outputs/report.csv',
        });
        return response;
      }
      if (staleReadAfterPost && url.startsWith('/v1/sessions/sesn_one123456/events?') && method === 'GET') {
        staleReadAfterPost = false;
        return new Response(
          JSON.stringify({
            data: staleEvents,
            next_page: null,
          }),
          { headers: { 'Content-Type': 'application/json' } },
        );
      }
      return fetchSessionEvents(input, init);
    }) as typeof fetch;

    try {
      renderManagedAgentsPage('sessions');

      expect(await screen.findByText('Existing message.')).toBeTruthy();
      const sessionURL = '/v1/sessions/sesn_one123456?beta=true';
      const initialSessionRequestCount = api.requests.filter((request) => request.url === sessionURL).length;
      const composer = await screen.findByRole('textbox', { name: 'Message' });
      fireEvent.change(composer, { target: { value: 'Render this message immediately.' } });
      fireEvent.keyDown(composer, { key: 'Enter', shiftKey: false });

      await waitFor(() => expect((composer as HTMLTextAreaElement).value).toBe(''));
      expect(await screen.findByText('Render this message immediately.')).toBeTruthy();
      await waitFor(() =>
        expect(api.requests.filter((request) => request.url === sessionURL).length).toBeGreaterThan(
          initialSessionRequestCount,
        ),
      );
      const beforeResourcesRequestCount = api.requests.filter((request) => request.url === sessionURL).length;
      const inspector = screen.getByTestId('session-inspector');
      const inspectorTabs = within(inspector).getByRole('tablist', { name: 'Session inspector' });
      fireEvent.click(within(inspectorTabs).getByRole('tab', { name: 'Resources' }));
      expect(await screen.findByText('/outputs/report.csv')).toBeTruthy();
      await waitFor(() =>
        expect(api.requests.filter((request) => request.url === sessionURL).length).toBeGreaterThan(
          beforeResourcesRequestCount,
        ),
      );
      const fileRequests = api.requests.filter((request) => request.url.startsWith('/v1/files?'));
      expect(fileRequests.length).toBeGreaterThan(0);
      for (const request of fileRequests) {
        expect(new URL(request.url, 'https://oma.duck.ai').searchParams.get('scope_id')).toBe('sesn_one123456');
        expect(request.headers['x-workspace-id']).toBe('default');
      }
    } finally {
      globalThis.fetch = fetchSessionEvents;
    }
  });

  test('preserves live session state and reports Get Session failures when refreshing resources', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456');
    const api = mockManagedResourceApi();
    api.resources.sessionEvents = api.resources.sessionEvents.filter((event) => event.type !== 'session.status_idle');
    const baseFetch = globalThis.fetch;
    let failResourceRefresh = false;
    globalThis.fetch = mock(async (input: RequestInfo | URL, init?: RequestInit) => {
      if (
        failResourceRefresh &&
        requestUrl(input) === '/v1/sessions/sesn_one123456?beta=true' &&
        requestMethod(input, init) === 'GET'
      ) {
        return new Response(JSON.stringify({ error: { message: 'resource refresh failed' } }), {
          status: 500,
          headers: { 'Content-Type': 'application/json' },
        });
      }
      return baseFetch(input, init);
    }) as typeof fetch;

    try {
      renderManagedAgentsPage('sessions');

      expect((await screen.findAllByText('Running')).length).toBeGreaterThan(0);
      api.resources.sessions[0].status = 'idle';
      api.resources.sessions[0].resources.push({
        id: 'sesrsc_new_output123456',
        type: 'file',
        created_at: new Date().toISOString(),
        file_id: 'file_new_output123456',
        mount_path: '/outputs/new-output.txt',
      });
      const resourcesTab = screen.getByRole('tab', { name: /Resources/ });
      fireEvent.click(resourcesTab);

      expect(await screen.findByText('/outputs/new-output.txt')).toBeTruthy();
      expect(screen.getAllByText('Running').length).toBeGreaterThan(0);

      failResourceRefresh = true;
      fireEvent.click(resourcesTab);
      expect(await screen.findByText('resource refresh failed')).toBeTruthy();
    } finally {
      globalThis.fetch = baseFetch;
    }
  });

  test('renders transcript idle gaps with the Claude-style neutral separator', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456');
    window.localStorage.removeItem('oma.sessionDetail.showArchivedLanes');
    const api = mockManagedResourceApi();
    const base = Date.now() - 180_000;
    api.resources.sessionThreads = [
      {
        id: 'sthr_idle_gap_worker123456',
        type: 'session_thread',
        role: 'worker',
        parent_thread_id: 'sthr_orchestrator123456',
        archived_at: null,
        created_at: new Date(base + 1_000).toISOString(),
        updated_at: new Date(base + 88_000).toISOString(),
      },
    ];
    api.resources.sessionEvents = [
      {
        id: 'evt_idle_gap_user_before',
        type: 'user.message',
        created_at: new Date(base).toISOString(),
        content: [{ type: 'text', text: 'Start the idle gap fixture.' }],
      },
      {
        id: 'evt_idle_gap_agent_before',
        type: 'agent.message',
        created_at: new Date(base + 2_000).toISOString(),
        content: [{ type: 'text', text: 'I will pause before continuing.' }],
      },
      {
        id: 'evt_idle_gap_idle',
        type: 'session.status_idle',
        created_at: new Date(base + 4_000).toISOString(),
      },
      {
        id: 'evt_idle_gap_running',
        type: 'session.status_running',
        created_at: new Date(base + 86_000).toISOString(),
      },
      {
        id: 'evt_idle_gap_user_after',
        type: 'user.message',
        created_at: new Date(base + 88_000).toISOString(),
        content: [{ type: 'text', text: 'Continue after the idle gap.' }],
      },
    ];

    renderManagedAgentsPage('sessions');

    expect(await screen.findByText('Continue after the idle gap.')).toBeTruthy();
    const idleGapRow = document.querySelector('[data-entry-kind="idle_gap"]') as HTMLElement;
    expect(idleGapRow).toBeTruthy();
    expect(idleGapRow.getAttribute('aria-label')).toContain('Session idle for');
    expect(idleGapRow.querySelector('[data-idle-gap-stripes]')).toBeNull();
    expect(idleGapRow.querySelector('time')).toBeTruthy();
    expect(idleGapRow.querySelectorAll('.border-t-\\[0\\.5px\\]')).toHaveLength(2);
    const minimap = screen.getByTestId('events-minimap');
    const minimapRows = minimap.querySelectorAll<HTMLElement>('[data-lane-index]');
    expect(minimapRows.length).toBe(2);
    expect(minimapRows[0].querySelector('[data-timeline-tick-type="status_idle"]')).toBeNull();
    const idleWindow = minimapRows[0].querySelector<HTMLElement>('[data-minimap-idle-window]');
    expect(idleWindow).toBeTruthy();
    expect(Number.parseFloat(idleWindow!.style.width)).toBeGreaterThan(0);
  });

  test('restores the session detail lane from the URL query', async () => {
    resetTestDom(
      'https://oma.duck.ai/workspaces/default/sessions/sesn_one123456?lane=sthr_reporter123456&event=evt_reporter',
    );
    window.localStorage.removeItem('oma.sessionDetail.showArchivedLanes');
    mockManagedResourceApi();

    renderManagedAgentsPage('sessions');

    expect(await screen.findByTestId('session-detail-page')).toBeTruthy();
    await waitFor(() =>
      expect(screen.getByRole('tab', { name: 'reporter' }).getAttribute('aria-selected')).toBe('true'),
    );
    expect(screen.getAllByText('Reporter is summarizing order cohorts.').length).toBeGreaterThan(0);
    expect(new URL(window.location.href).searchParams.get('lane')).toBe('sthr_reporter123456');
    expect(new URL(window.location.href).searchParams.get('event')).toBe('evt_reporter');
  });

  test('uses shared alerts for missing sessions and failed session mutations', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_missing123456');
    mockManagedResourceApi();
    renderManagedAgentsPage('sessions');

    expect(await screen.findByRole('heading', { name: 'Session not found' })).toBeTruthy();
    expect(screen.getByText(/Session sesn_missing123456 was not found/)).toBeTruthy();
    expect(screen.getByRole('link', { name: 'Back to sessions' }).getAttribute('href')).toBe(
      '/workspaces/default/sessions',
    );
    expect(screen.queryByRole('alert')).toBeNull();

    cleanup();
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456');
    mockManagedResourceApi();
    const baseFetch = globalThis.fetch;
    globalThis.fetch = mock(async (input: RequestInfo | URL, init?: RequestInit) => {
      if (requestUrl(input) === '/v1/sessions/sesn_one123456?beta=true' && requestMethod(input, init) === 'DELETE') {
        return new Response(JSON.stringify({ error: { message: 'forced delete failure' } }), {
          status: 500,
          headers: { 'Content-Type': 'application/json' },
        });
      }
      return baseFetch(input, init);
    }) as typeof fetch;

    renderManagedAgentsPage('sessions');

    expect(await screen.findByRole('heading', { name: 'Session one' })).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Actions' }));
    fireEvent.click(screen.getByRole('menuitem', { name: 'Delete' }));
    fireEvent.click(
      within(await screen.findByRole('alertdialog', { name: /Delete session/i })).getByRole('button', {
        name: 'Delete',
      }),
    );

    const mutationAlert = await screen.findByRole('alert');
    expect(mutationAlert.dataset.slot).toBe('alert');
    expect(mutationAlert.textContent).toContain('forced delete failure');
  });

  test('folds tool confirmations into transcript tool rows while keeping Inspector audit events', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456');
    const api = mockManagedResourceApi();
    api.resources.sessions[0].status = 'idle';
    api.resources.sessionThreads = [
      {
        id: 'sthr_root_worker123456',
        type: 'session_thread',
        role: 'orchestrator',
        parent_thread_id: null,
        archived_at: null,
        created_at: new Date(Date.now() - 45_000).toISOString(),
        updated_at: new Date().toISOString(),
      },
    ];
    api.resources.sessionThreadEvents = {};
    const base = Date.now() - 60_000;
    api.resources.sessionEvents = [
      {
        id: 'evt_user_tool_permissions',
        type: 'user.message',
        created_at: new Date(base).toISOString(),
        content: [{ type: 'text', text: 'Check tool permissions' }],
      },
      {
        id: 'evt_tool_wait',
        type: 'agent.tool_use',
        created_at: new Date(base + 1_000).toISOString(),
        name: 'Bash',
        evaluated_permission: 'ask',
        input: { command: 'npm test -- --watch=false' },
      },
      {
        id: 'evt_tool_policy_object_wait',
        type: 'agent.tool_use',
        created_at: new Date(base + 1_500).toISOString(),
        name: 'Bash',
        status: 'running',
        permission_policy: { type: 'always_ask' },
        input: { command: 'echo permission policy' },
      },
      {
        id: 'evt_tool_allow',
        type: 'agent.tool_use',
        created_at: new Date(base + 2_000).toISOString(),
        name: 'Bash',
        evaluated_permission: 'always_ask',
        input: { command: 'npm run build' },
      },
      {
        id: 'evt_tool_allow_confirmation',
        type: 'user.tool_confirmation',
        session_thread_id: 'sthr_root_worker123456',
        created_at: new Date(base + 2_500).toISOString(),
        tool_use_id: 'evt_tool_allow',
        result: 'allow',
      },
      {
        id: 'evt_tool_allow_result',
        type: 'agent.tool_result',
        created_at: new Date(base + 2_750).toISOString(),
        tool_use_id: 'evt_tool_allow',
        content: 'Build completed',
      },
      {
        id: 'evt_tool_denied',
        type: 'agent.mcp_tool_use',
        created_at: new Date(base + 3_000).toISOString(),
        name: 'mcp__github__search_repositories',
        evaluated_permission: 'ask',
        input: { query: 'private repository scan' },
      },
      {
        id: 'evt_tool_requires_action_details_wait',
        type: 'agent.mcp_tool_use',
        created_at: new Date(base + 3_250).toISOString(),
        name: 'mcp__weather_service__get_weather',
        requires_action_details: { type: 'requires_action' },
        input: { location: 'Beijing' },
      },
      {
        id: 'evt_tool_deny_confirmation',
        type: 'user.tool_confirmation',
        created_at: new Date(base + 3_500).toISOString(),
        tool_use_id: 'evt_tool_denied',
        result: 'deny',
        deny_message: 'Needs owner approval',
      },
      {
        id: 'evt_tool_batch_read',
        type: 'agent.tool_use',
        created_at: new Date(base + 4_000).toISOString(),
        name: 'Read',
        bracket_id: 'bracket_mixed_tools',
        input: { file_path: '/workspace/a.md' },
      },
      {
        id: 'evt_agent_batch_message',
        type: 'agent.message',
        created_at: new Date(base + 4_200).toISOString(),
        bracket_id: 'bracket_mixed_tools',
        content: [{ type: 'text', text: 'I will inspect both files before editing.' }],
      },
      {
        id: 'evt_tool_batch_glob',
        type: 'agent.tool_use',
        created_at: new Date(base + 4_400).toISOString(),
        name: 'Glob',
        bracket_id: 'bracket_mixed_tools',
        input: { pattern: '*.md' },
      },
      {
        id: 'evt_session_idle_permissions',
        type: 'session.status_idle',
        created_at: new Date(base + 5_000).toISOString(),
      },
    ];

    renderManagedAgentsPage('sessions');

    expect(await screen.findByTestId('session-detail-page')).toBeTruthy();
    expect(await screen.findByText('npm test -- --watch=false')).toBeTruthy();
    expect(screen.queryByTestId('session-tool-approval-card')).toBeNull();
    expect(screen.queryByTestId('session-questionnaire-card')).toBeNull();
    const singleLaneMinimap = screen.getByTestId('events-minimap');
    expect(singleLaneMinimap.querySelectorAll('[data-lane-index]').length).toBe(0);
    const singleLaneTrack = singleLaneMinimap.querySelector<HTMLElement>('[data-minimap-track-state="active"]');
    expect(singleLaneTrack).toBeTruthy();
    expect(singleLaneTrack?.className).toContain('h-7');
    expect(singleLaneTrack?.className).toContain('rounded');
    expect(singleLaneTrack?.querySelectorAll('[data-timeline-tick-id]').length).toBeGreaterThan(2);
    const waitingRow = document.querySelector(
      '[data-event-id^="evt_tool_wait-"][data-entry-kind="tool_call"]',
    ) as HTMLElement;
    const policyObjectWaitingRow = document.querySelector(
      '[data-event-id^="evt_tool_policy_object_wait-"][data-entry-kind="tool_call"]',
    ) as HTMLElement;
    const allowedRow = document.querySelector(
      '[data-event-id^="evt_tool_allow-"][data-entry-kind="tool_call"]',
    ) as HTMLElement;
    const deniedRow = document.querySelector(
      '[data-event-id^="evt_tool_denied-"][data-entry-kind="tool_call"]',
    ) as HTMLElement;
    const requiresActionWaitingRow = document.querySelector(
      '[data-event-id^="evt_tool_requires_action_details_wait-"][data-entry-kind="tool_call"]',
    ) as HTMLElement;
    const batchRow = document.querySelector('[data-entry-kind="tool_batch"]') as HTMLElement;

    expect(waitingRow.textContent).toContain('Awaiting approval');
    expect(policyObjectWaitingRow.textContent).toContain('echo permission policy');
    expect(policyObjectWaitingRow.textContent).toContain('Awaiting approval');
    expect(allowedRow.textContent).toContain('npm run build');
    expect(allowedRow.textContent).not.toContain('Awaiting approval');
    expect(deniedRow.textContent).toContain('Denied');
    expect(deniedRow.textContent).toContain(' Github  Search Repositories');
    expect(requiresActionWaitingRow.textContent).toContain('Beijing');
    expect(requiresActionWaitingRow.textContent).toContain('Awaiting approval');
    expect(screen.queryByText('Needs owner approval')).toBeNull();
    expect(batchRow.textContent).toContain('Read');
    expect(batchRow.textContent).toContain('Glob');
    expect(screen.getByText('I will inspect both files before editing.')).toBeTruthy();
    expect(document.querySelector('[data-event-id^="evt_tool_batch_read-"][data-entry-kind="tool_call"]')).toBeTruthy();
    expect(document.querySelector('[data-event-id^="evt_tool_batch_glob-"][data-entry-kind="tool_call"]')).toBeTruthy();

    fireEvent.click(deniedRow.querySelector('[data-transcript-header]') as HTMLElement);
    const deniedDetail = await screen.findByTestId('session-trace-detail');
    expect(deniedDetail.textContent).toContain('agent.mcp_tool_use');
    expect(deniedDetail.textContent).toContain('private repository scan');

    fireEvent.click(screen.getByRole('tab', { name: 'Events' }));
    const confirmationEventRow = document.querySelector('[data-event-id="evt_tool_deny_confirmation"]') as HTMLElement;
    expect(confirmationEventRow).toBeTruthy();
    expect(confirmationEventRow.textContent).toContain('user.tool_confirmation');
    fireEvent.click(confirmationEventRow);
    expect((await screen.findByTestId('session-trace-detail')).textContent).toContain('Needs owner approval');
  });

  test('keeps subagent tool confirmations on the originating lane', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456');
    const api = mockManagedResourceApi();
    api.resources.sessions[0].status = 'idle';
    const base = Date.now() - 60_000;
    api.resources.sessionThreads = [
      {
        id: 'sthr_reporter123456',
        type: 'session_thread',
        role: 'reporter',
        parent_thread_id: 'sthr_orchestrator123456',
        archived_at: null,
        created_at: new Date(Date.now() - 45_000).toISOString(),
        updated_at: new Date().toISOString(),
      },
    ];
    api.resources.sessionThreadEvents = {
      sthr_reporter123456: [
        {
          id: 'evt_reporter_shared_permission_child',
          type: 'agent.mcp_tool_use',
          tool_use_id: 'toolu_shared_permission',
          created_at: new Date(base + 2_000).toISOString(),
          name: 'mcp__weather_service__get_forecast',
          evaluated_permission: 'ask',
          input: { location: 'Paris' },
        },
      ],
    };
    api.resources.sessionEvents = [
      {
        id: 'evt_subagent_approval_user',
        type: 'user.message',
        created_at: new Date(base).toISOString(),
        content: [{ type: 'text', text: 'Check lane-scoped approvals' }],
      },
      {
        id: 'evt_main_shared_permission',
        type: 'agent.mcp_tool_use',
        tool_use_id: 'toolu_shared_permission',
        created_at: new Date(base + 1_000).toISOString(),
        name: 'mcp__filesystem__write_file',
        evaluated_permission: 'ask',
        input: { path: '/workspace/main.txt' },
      },
      {
        id: 'evt_reporter_shared_permission',
        type: 'agent.mcp_tool_use',
        session_thread_id: 'sthr_reporter123456',
        tool_use_id: 'toolu_shared_permission',
        created_at: new Date(base + 2_000).toISOString(),
        name: 'mcp__weather_service__get_forecast',
        evaluated_permission: 'ask',
        input: { location: 'Paris' },
      },
      {
        id: 'evt_reporter_shared_confirmation',
        type: 'user.tool_confirmation',
        session_thread_id: 'sthr_reporter123456',
        tool_use_id: 'evt_reporter_shared_permission',
        created_at: new Date(base + 2_500).toISOString(),
        result: 'deny',
        deny_message: 'Reporter cannot call external weather',
      },
      {
        id: 'evt_subagent_approval_idle',
        type: 'session.status_idle',
        created_at: new Date(base + 3_000).toISOString(),
        stop_reason: { type: 'requires_action', event_ids: ['evt_main_shared_permission'] },
      },
    ];

    renderManagedAgentsPage('sessions');

    expect(await screen.findByTestId('session-detail-page')).toBeTruthy();
    let mainRow: HTMLElement | null = null;
    await waitFor(() => {
      mainRow = document.querySelector<HTMLElement>(
        '[data-event-id^="evt_main_shared_permission-"][data-entry-kind="tool_call"]',
      );
      expect(mainRow).toBeTruthy();
    });
    expect(mainRow?.textContent).toContain('/workspace/main.txt');
    expect(mainRow?.textContent).toContain('Awaiting approval');
    expect(await screen.findByTestId('session-tool-approval-card')).toBeTruthy();
    expect((screen.getByLabelText('Message') as HTMLTextAreaElement).disabled).toBe(true);
    expect(screen.queryByText('Paris')).toBeNull();
    expect(screen.queryByText('Reporter cannot call external weather')).toBeNull();

    fireEvent.click(screen.getByRole('tab', { name: 'reporter' }));
    await waitFor(() => expect(new URL(window.location.href).searchParams.get('lane')).toBe('sthr_reporter123456'));
    let reporterRow: HTMLElement | null = null;
    await waitFor(() => {
      reporterRow =
        Array.from(document.querySelectorAll<HTMLElement>('[data-entry-kind="tool_call"]')).find((row) =>
          row.textContent?.includes('Paris'),
        ) ?? null;
      expect(reporterRow).toBeTruthy();
    });
    expect(reporterRow?.textContent).toContain('Paris');
    expect(reporterRow?.textContent).toContain('Denied');
    expect(screen.queryByTestId('session-tool-approval-card')).toBeNull();
    expect(screen.queryByTestId('tool-allow-button')).toBeNull();
    expect(screen.queryByTestId('tool-deny-button')).toBeNull();
    expect((screen.getByLabelText('Message') as HTMLTextAreaElement).disabled).toBe(true);
    expect(
      Array.from(document.querySelectorAll<HTMLElement>('[data-entry-kind="tool_call"]')).filter((row) =>
        row.textContent?.includes('Paris'),
      ).length,
    ).toBe(1);
    expect(screen.queryByText('/workspace/main.txt')).toBeNull();
    expect(screen.queryByText('Reporter cannot call external weather')).toBeNull();

    fireEvent.click(reporterRow?.querySelector('[data-transcript-header]') as HTMLElement);
    const reporterDetail = await screen.findByTestId('session-trace-detail');
    expect(reporterDetail.textContent).toContain('agent.mcp_tool_use');
    expect(reporterDetail.textContent).toContain('Paris');

    fireEvent.click(screen.getByRole('tab', { name: 'Events' }));
    const confirmationEventRow = document.querySelector(
      '[data-event-id="evt_reporter_shared_confirmation"]',
    ) as HTMLElement;
    expect(confirmationEventRow).toBeTruthy();
    expect(confirmationEventRow.textContent).toContain('user.tool_confirmation');
    fireEvent.click(confirmationEventRow);
    expect((await screen.findByTestId('session-trace-detail')).textContent).toContain(
      'Reporter cannot call external weather',
    );
    fireEvent.click(screen.getByRole('tab', { name: 'Orchestrator' }));
    expect((await screen.findByTestId('session-tool-approval-card')).textContent).toContain('/workspace/main.txt');
    expect((screen.getByLabelText('Message') as HTMLTextAreaElement).disabled).toBe(true);
  });

  test('allows approving and denying tool permissions from the transcript tool body and disables composer', async () => {
    for (const result of ['allow', 'deny'] as const) {
      cleanup();
      resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456');
      const api = mockManagedResourceApi();
      api.resources.sessions[0].status = 'idle';
      const base = Date.now() - 60_000;
      api.resources.sessionEvents = [
        {
          id: 'evt_user_action_msg',
          type: 'user.message',
          created_at: new Date(base).toISOString(),
          content: [{ type: 'text', text: 'Please write file' }],
        },
        {
          id: 'evt_tool_write_ask',
          type: 'agent.tool_use',
          created_at: new Date(base + 1_000).toISOString(),
          name: 'Write',
          evaluated_permission: 'ask',
          input: { file_path: '/workspace/demo.ts', content: 'console.log("hello");' },
        },
        {
          id: 'evt_tool_write_idle',
          type: 'session.status_idle',
          created_at: new Date(base + 1_001).toISOString(),
          stop_reason: { type: 'requires_action', event_ids: ['evt_tool_write_ask'] },
        },
      ];

      renderManagedAgentsPage('sessions');

      expect(await screen.findByTestId('session-detail-page')).toBeTruthy();
      const approval = await screen.findByTestId('session-tool-approval-card');
      expect(approval.closest('[data-slot="collapsible-content"]')).toBeNull();
      expect(approval.closest('[data-testid="session-pending-action"]')).toBeTruthy();
      expect(approval.closest('[data-entry-kind="tool_call"]')).toBeNull();
      expect((screen.getByLabelText('Message') as HTMLTextAreaElement).disabled).toBe(true);

      fireEvent.change(screen.getByRole('searchbox', { name: 'Filter events' }), {
        target: { value: 'no matching event' },
      });
      expect(await screen.findByText('No events match the current filters.')).toBeTruthy();
      expect(screen.getByTestId('session-tool-approval-card')).toBeTruthy();
      fireEvent.click(screen.getByRole('button', { name: 'Clear filter' }));

      fireEvent.click(screen.getByTestId(result === 'allow' ? 'tool-allow-button' : 'tool-deny-button'));

      await waitFor(() => {
        const confirmationEvent = api.resources.sessionEvents.find(
          (event) =>
            event.type === 'user.tool_confirmation' &&
            event.tool_use_id === 'evt_tool_write_ask' &&
            event.result === result,
        );
        expect(confirmationEvent).toBeTruthy();
      });
      await waitFor(() => expect(screen.queryByTestId('session-tool-approval-card')).toBeNull());
    }
  });

  test('renders AskUserQuestion questionnaire in session detail and sends answers with question ids', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456');
    const api = mockManagedResourceApi();
    api.resources.sessions[0].status = 'idle';
    const base = Date.now() - 60_000;
    api.resources.sessionEvents = [
      {
        id: 'evt_user_ask_start',
        type: 'user.message',
        created_at: new Date(base).toISOString(),
        content: [{ type: 'text', text: 'Ask me a question' }],
      },
      {
        id: 'evt_tool_ask_question',
        type: 'agent.custom_tool_use',
        created_at: new Date(base + 1_000).toISOString(),
        name: 'AskUserQuestion',
        input: {
          questions: [
            {
              id: 'color',
              header: 'Color',
              question: 'Which verification color should I use?',
              options: [
                { label: 'Blue', description: 'Sky blue' },
                { label: 'Green', description: 'Grass green' },
              ],
              multi_select: false,
            },
          ],
        },
      },
      {
        id: 'evt_tool_ask_idle',
        type: 'session.status_idle',
        created_at: new Date(base + 1_001).toISOString(),
        stop_reason: { type: 'requires_action', event_ids: ['evt_tool_ask_question'] },
      },
    ];

    renderManagedAgentsPage('sessions');

    expect(await screen.findByTestId('session-detail-page')).toBeTruthy();
    const questionnaire = await screen.findByTestId('session-questionnaire-card');
    expect(questionnaire.closest('[data-slot="collapsible-content"]')).toBeNull();
    expect(questionnaire.closest('[data-testid="session-pending-action"]')).toBeTruthy();
    expect((screen.getByLabelText('Message') as HTMLTextAreaElement).disabled).toBe(true);
    expect(screen.getByText('Which verification color should I use?')).toBeTruthy();
    expect(screen.getByText('Blue')).toBeTruthy();
    expect(screen.getByText('Green')).toBeTruthy();

    fireEvent.click(screen.getByRole('button', { name: 'Close inspector' }));
    const blueOption = await within(questionnaire).findByRole('radio', { name: /Blue/ });
    fireEvent.click(blueOption);

    const confirmButton = await screen.findByRole('button', { name: 'Confirm' });
    expect(confirmButton).toBeTruthy();
    fireEvent.click(confirmButton);

    await waitFor(() => {
      const resultEvent = api.resources.sessionEvents.find(
        (event) => event.type === 'user.custom_tool_result' && event.custom_tool_use_id === 'evt_tool_ask_question',
      );
      expect(resultEvent).toBeTruthy();
      expect(resultEvent?.is_error).toBe(false);
      const content = objectRecord(Array.isArray(resultEvent?.content) ? resultEvent.content[0] : null);
      expect(JSON.parse(String(content.text))).toEqual({
        answers: [{ id: 'color', selected: ['Blue'] }],
      });
    });
    await waitFor(() => expect(screen.queryByTestId('session-questionnaire-card')).toBeNull());

    cleanup();
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456');
    const denyApi = mockManagedResourceApi();
    denyApi.resources.sessions[0].status = 'idle';
    denyApi.resources.sessionEvents = structuredClone(api.resources.sessionEvents).filter(
      (event) => event.type !== 'user.custom_tool_result',
    );
    renderManagedAgentsPage('sessions');
    expect(await screen.findByTestId('session-questionnaire-card')).toBeTruthy();
    fireEvent.click(screen.getByTestId('questionnaire-deny-button'));
    await waitFor(() => {
      const resultEvent = denyApi.resources.sessionEvents.find(
        (event) => event.type === 'user.custom_tool_result' && event.custom_tool_use_id === 'evt_tool_ask_question',
      );
      expect(resultEvent).toBeTruthy();
      expect(resultEvent?.is_error).toBe(true);
      expect(resultEvent?.content).toBeUndefined();
    });
  });

  test('keeps transcript tool batches scoped to each lane', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456');
    const api = mockManagedResourceApi();
    api.resources.sessions[0].status = 'idle';
    api.resources.sessionThreads = [
      {
        id: 'sthr_reporter123456',
        type: 'session_thread',
        role: 'reporter',
        parent_thread_id: 'sthr_orchestrator123456',
        archived_at: null,
        created_at: new Date(Date.now() - 45_000).toISOString(),
        updated_at: new Date().toISOString(),
      },
    ];
    api.resources.sessionThreadEvents = {};
    const base = Date.now() - 60_000;
    api.resources.sessionEvents = [
      {
        id: 'evt_lane_batch_user',
        type: 'user.message',
        created_at: new Date(base).toISOString(),
        content: [{ type: 'text', text: 'Compare lane scoped tool batches' }],
      },
      {
        id: 'evt_lane_batch_main_tool',
        type: 'agent.tool_use',
        bracket_id: 'span_shared_lane_batch',
        created_at: new Date(base + 1_000).toISOString(),
        name: 'Read',
        input: { file_path: '/workspace/main.json' },
      },
      {
        id: 'evt_lane_batch_reporter_tool',
        type: 'agent.tool_use',
        session_thread_id: 'sthr_reporter123456',
        bracket_id: 'span_shared_lane_batch',
        created_at: new Date(base + 1_100).toISOString(),
        name: 'Bash',
        input: { command: 'echo reporter lane' },
      },
      {
        id: 'evt_lane_batch_idle',
        type: 'session.status_idle',
        created_at: new Date(base + 3_000).toISOString(),
      },
    ];

    renderManagedAgentsPage('sessions');

    expect(await screen.findByTestId('session-detail-page')).toBeTruthy();
    await waitFor(() => {
      const mainToolRow = document.querySelector<HTMLElement>(
        '[data-event-id^="evt_lane_batch_main_tool-"][data-entry-kind="tool_call"]',
      );
      expect(mainToolRow?.textContent).toContain('/workspace/main.json');
    });
    expect(document.querySelector('[data-entry-kind="tool_batch"]')).toBeNull();
    expect(screen.queryByText('echo reporter lane')).toBeNull();

    fireEvent.click(screen.getByRole('tab', { name: 'reporter' }));
    await waitFor(() => expect(new URL(window.location.href).searchParams.get('lane')).toBe('sthr_reporter123456'));
    await waitFor(() => {
      const reporterToolRow = document.querySelector<HTMLElement>(
        '[data-event-id^="evt_lane_batch_reporter_tool-"][data-entry-kind="tool_call"]',
      );
      expect(reporterToolRow?.textContent).toContain('echo reporter lane');
    });
    expect(document.querySelector('[data-entry-kind="tool_batch"]')).toBeNull();
    expect(screen.queryByText('/workspace/main.json')).toBeNull();
  });

  test('streams only the active child while keeping the primary stream open', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456');
    const api = mockManagedResourceApi();
    api.resources.sessions[0].status = 'running';
    api.resources.sessions[0].updated_at = new Date().toISOString();
    api.resources.sessionEvents = api.resources.sessionEvents.filter((event) => event.type !== 'session.status_idle');

    renderManagedAgentsPage('sessions');

    expect(await screen.findByTestId('session-detail-page')).toBeTruthy();
    await waitFor(() =>
      expect(api.requests.some((request) => request.url.startsWith('/v1/sessions/sesn_one123456/events/stream?'))).toBe(
        true,
      ),
    );
    await waitFor(() =>
      expect(api.requests.some((request) => request.url.startsWith('/v1/sessions/sesn_one123456/events?'))).toBe(true),
    );
    await waitFor(() =>
      expect(
        api.requests.some((request) =>
          request.url.startsWith('/v1/sessions/sesn_one123456/threads/sthr_reporter123456/events?'),
        ),
      ).toBe(true),
    );
    const urls = api.requests.map((request) => request.url);
    expect(urls.findIndex((url) => url.startsWith('/v1/sessions/sesn_one123456/events/stream?'))).toBeLessThan(
      urls.findIndex((url) => url.startsWith('/v1/sessions/sesn_one123456/events?')),
    );
    expect(urls.filter((url) => url.includes('/stream?'))).toHaveLength(1);

    fireEvent.click(screen.getByRole('tab', { name: 'reporter' }));
    await waitFor(() =>
      expect(api.requests.some((request) => request.url.includes('/threads/sthr_reporter123456/stream?'))).toBe(true),
    );
    fireEvent.click(screen.getByRole('tab', { name: 'analyst' }));
    await waitFor(() =>
      expect(api.requests.some((request) => request.url.includes('/threads/sthr_analyst123456/stream?'))).toBe(true),
    );
    fireEvent.click(screen.getByRole('tab', { name: 'Orchestrator' }));
    expect(api.requests.filter((request) => request.url.includes('/stream?'))).toHaveLength(3);
  });

  test('Refresh rescans events while a live session stream stays open', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456');
    const api = mockManagedResourceApi();
    api.resources.sessions[0].status = 'running';
    const fetchResource = globalThis.fetch;
    globalThis.fetch = mock(async (input: RequestInfo | URL, init?: RequestInit) => {
      if (requestUrl(input).includes('/stream?')) {
        return new Response(
          new ReadableStream({
            start(stream) {
              init?.signal?.addEventListener('abort', () => stream.close(), { once: true });
            },
          }),
          { headers: { 'Content-Type': 'text/event-stream' } },
        );
      }
      return fetchResource(input, init);
    });

    renderManagedAgentsPage('sessions');
    await screen.findByTestId('session-detail-page');
    const eventRequests = () =>
      api.requests.filter((request) => request.url.startsWith('/v1/sessions/sesn_one123456/events?')).length;
    await waitFor(() => expect(eventRequests()).toBeGreaterThan(0));
    const beforeRefresh = eventRequests();

    fireEvent.click(screen.getByRole('button', { name: 'Actions' }));
    fireEvent.click(screen.getByRole('menuitem', { name: 'Refresh' }));

    await waitFor(() => expect(eventRequests()).toBeGreaterThan(beforeRefresh));
  });

  test('keeps the primary session stream open when running metadata has completed history', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456');
    const api = mockManagedResourceApi();
    api.resources.sessions[0].status = 'running';
    api.resources.sessions[0].updated_at = new Date().toISOString();

    renderManagedAgentsPage('sessions');

    expect(await screen.findByTestId('session-detail-page')).toBeTruthy();
    await waitFor(() =>
      expect(api.requests.some((request) => request.url.startsWith('/v1/sessions/sesn_one123456/events?'))).toBe(true),
    );
    await waitFor(() =>
      expect(
        api.requests.some((request) =>
          request.url.startsWith('/v1/sessions/sesn_one123456/threads/sthr_reporter123456/events?'),
        ),
      ).toBe(true),
    );
    await waitFor(() =>
      expect(api.requests.some((request) => request.url.startsWith('/v1/sessions/sesn_one123456/events/stream?'))).toBe(
        true,
      ),
    );
  });

  test('keeps the primary session stream open after an idle session detail loads', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456');
    const api = mockManagedResourceApi();
    api.resources.sessions[0].status = 'idle';
    api.resources.sessions[0].updated_at = new Date(Date.now() - 40_000).toISOString();
    const fetchSessionEvents = globalThis.fetch;
    globalThis.fetch = mock(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = requestUrl(input);
      const response = await fetchSessionEvents(input, init);
      if (url.startsWith('/v1/sessions/sesn_one123456/events/stream?') && requestMethod(input, init) === 'GET') {
        const createdAt = new Date().toISOString();
        return streamResponse(
          [
            sseFrame('session.status_running', {
              id: 'evt_idle_live_running',
              type: 'session.status_running',
              created_at: createdAt,
            }),
            sseFrame('agent.message', {
              id: 'evt_idle_live_agent',
              type: 'agent.message',
              created_at: createdAt,
              processed_at: createdAt,
              content: [{ type: 'text', text: 'Agent reply arrived live.' }],
            }),
            sseFrame('session.status_idle', {
              id: 'evt_idle_live_idle',
              type: 'session.status_idle',
              created_at: createdAt,
            }),
          ].join(''),
        );
      }
      return response;
    });

    renderManagedAgentsPage('sessions');

    expect(await screen.findByTestId('session-detail-page')).toBeTruthy();
    await waitFor(() =>
      expect(api.requests.some((request) => request.url.startsWith('/v1/sessions/sesn_one123456/events?'))).toBe(true),
    );
    await waitFor(() =>
      expect(
        api.requests.some((request) =>
          request.url.startsWith('/v1/sessions/sesn_one123456/threads/sthr_reporter123456/events?'),
        ),
      ).toBe(true),
    );
    await waitFor(() =>
      expect(api.requests.some((request) => request.url.startsWith('/v1/sessions/sesn_one123456/events/stream?'))).toBe(
        true,
      ),
    );
    expect(await screen.findByText('Agent reply arrived live.')).toBeTruthy();
  });

  test('does not poll session threads every 5s while idle and performs a single catch-up sync on visible return', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456');
    const api = mockManagedResourceApi();
    api.resources.sessions[0].status = 'idle';
    const originalSetInterval = window.setInterval;
    const threadIntervals = new Set<number>();
    const setIntervalSpy = spyOn(window, 'setInterval').mockImplementation((handler, delay, ...args) => {
      const id = originalSetInterval(handler, delay, ...args);
      if (delay === 5000) threadIntervals.add(id);
      return id;
    });

    try {
      renderManagedAgentsPage('sessions');
      expect(await screen.findByTestId('session-detail-page')).toBeTruthy();
      const threadRequests = () =>
        api.requests.filter((request) => request.url.startsWith('/v1/sessions/sesn_one123456/threads?')).length;
      await waitFor(() => expect(threadRequests()).toBe(1));
      expect(threadIntervals.size).toBe(0);

      await act(async () => setTestVisibility('hidden'));
      await new Promise((resolve) => setTimeout(resolve, 20));
      expect(threadRequests()).toBe(1);

      await act(async () => setTestVisibility('visible'));
      await waitFor(() => expect(threadRequests()).toBe(2));
      expect(threadIntervals.size).toBe(0);
    } finally {
      setIntervalSpy.mockRestore();
      resetTestVisibility();
    }
  });

  test('polls session threads every 5s while running and visible, pausing when hidden and catching up on return', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456');
    const api = mockManagedResourceApi();
    api.resources.sessions[0].status = 'running';
    api.resources.sessionEvents = [
      {
        id: 'evt_running_only',
        type: 'session.status_running',
        created_at: new Date().toISOString(),
        processed_at: new Date().toISOString(),
      },
    ];
    const originalSetInterval = window.setInterval;
    const originalClearInterval = window.clearInterval;
    let nextIntervalId = 90_000;
    const activeThreadIntervals = new Map<number, () => void>();
    const setIntervalSpy = spyOn(window, 'setInterval').mockImplementation((handler, delay, ...args) => {
      if (delay === 5000 && typeof handler === 'function') {
        const id = ++nextIntervalId;
        activeThreadIntervals.set(id, () => handler(...args));
        return id;
      }
      return originalSetInterval(handler, delay, ...args);
    });
    const clearIntervalSpy = spyOn(window, 'clearInterval').mockImplementation((id) => {
      if (typeof id === 'number' && activeThreadIntervals.delete(id)) return;
      originalClearInterval(id);
    });

    try {
      renderManagedAgentsPage('sessions');
      expect(await screen.findByTestId('session-detail-page')).toBeTruthy();
      const threadRequests = () =>
        api.requests.filter((request) => request.url.startsWith('/v1/sessions/sesn_one123456/threads?')).length;
      await waitFor(() => expect(threadRequests()).toBe(1));
      await waitFor(() => expect(activeThreadIntervals.size).toBe(1));

      const [pollCallback] = activeThreadIntervals.values();
      await act(async () => pollCallback());
      await waitFor(() => expect(threadRequests()).toBe(2));

      await act(async () => setTestVisibility('hidden'));
      await waitFor(() => expect(activeThreadIntervals.size).toBe(0));

      await act(async () => setTestVisibility('visible'));
      await waitFor(() => expect(threadRequests()).toBe(3));
      await waitFor(() => expect(activeThreadIntervals.size).toBe(1));
    } finally {
      setIntervalSpy.mockRestore();
      clearIntervalSpy.mockRestore();
      resetTestVisibility();
    }
  });

  for (const [eventType, statusLabel] of [
    ['session.status_idle', 'Idle'],
    ['session.status_terminated', 'Terminated'],
  ] as const) {
    test(`preserves visibility-return thread catch-up when history transitions the session to ${statusLabel} first`, async () => {
      resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456');
      const api = mockManagedResourceApi();
      api.resources.sessions[0].status = 'running';
      api.resources.sessionEvents = [
        {
          id: 'evt_running_initial',
          type: 'session.status_running',
          created_at: new Date().toISOString(),
          processed_at: new Date().toISOString(),
        },
      ];
      let threadCallCount = 0;
      let resolveDelayedCatchUp: ((response: Response) => void) | undefined;
      const baseFetch = globalThis.fetch;
      globalThis.fetch = mock(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = requestUrl(input);
        if (url.startsWith('/v1/sessions/sesn_one123456/threads?') && requestMethod(input, init) === 'GET') {
          threadCallCount += 1;
          if (threadCallCount === 2) {
            return new Promise<Response>((resolve) => {
              resolveDelayedCatchUp = resolve;
            });
          }
        }
        return baseFetch(input, init);
      });

      try {
        renderManagedAgentsPage('sessions');
        expect(await screen.findByTestId('session-detail-page')).toBeTruthy();
        await waitFor(() => expect(threadCallCount).toBe(1));

        await act(async () => setTestVisibility('hidden'));
        api.resources.sessionEvents = [
          ...api.resources.sessionEvents,
          {
            id: `evt_finished_${statusLabel.toLowerCase()}`,
            type: eventType,
            created_at: new Date().toISOString(),
            processed_at: new Date().toISOString(),
          },
        ];
        await act(async () => setTestVisibility('visible'));

        await waitFor(() => expect(threadCallCount).toBe(2));
        await waitFor(() => expect(screen.getAllByText(statusLabel).length).toBeGreaterThan(0));

        const delayedThread = {
          id: 'sthr_created_hidden',
          type: 'session_thread',
          name: 'delayed-helper',
          parent_thread_id: 'sthr_primary123456',
          created_at: new Date().toISOString(),
          updated_at: new Date().toISOString(),
          status: 'idle',
        };
        await act(async () => {
          resolveDelayedCatchUp?.(
            Response.json({
              data: [...api.resources.sessionThreads, delayedThread],
              next_page: null,
            }),
          );
        });

        expect(await screen.findByRole('tab', { name: 'delayed-helper' })).toBeTruthy();
      } finally {
        resetTestVisibility();
      }
    });
  }

  test('follows a pre-hide in-flight thread list request with a fresh fetch on visibility return for an idle session', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456');
    const api = mockManagedResourceApi();
    api.resources.sessions[0].status = 'idle';
    let threadCallCount = 0;
    let resolveInitialThreads: ((response: Response) => void) | undefined;
    const baseFetch = globalThis.fetch;
    globalThis.fetch = mock(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = requestUrl(input);
      if (url.startsWith('/v1/sessions/sesn_one123456/threads?') && requestMethod(input, init) === 'GET') {
        threadCallCount += 1;
        if (threadCallCount === 1) {
          return new Promise<Response>((resolve) => {
            resolveInitialThreads = resolve;
          });
        }
        return Response.json({
          data: [
            ...api.resources.sessionThreads,
            {
              id: 'sthr_post_return',
              type: 'session_thread',
              name: 'fresh-helper',
              parent_thread_id: 'sthr_primary123456',
              created_at: new Date().toISOString(),
              updated_at: new Date().toISOString(),
              status: 'idle',
            },
          ],
          next_page: null,
        });
      }
      return baseFetch(input, init);
    });

    try {
      renderManagedAgentsPage('sessions');
      expect(await screen.findByTestId('session-detail-page')).toBeTruthy();
      await waitFor(() => expect(threadCallCount).toBe(1));

      await act(async () => setTestVisibility('hidden'));
      await act(async () => setTestVisibility('visible'));

      await act(async () => {
        resolveInitialThreads?.(Response.json({ data: [], next_page: null }));
      });

      await waitFor(() => expect(threadCallCount).toBe(2));
      expect(await screen.findByRole('tab', { name: 'fresh-helper' })).toBeTruthy();
    } finally {
      resetTestVisibility();
    }
  });

  test('cancels pending 600ms delayed thread refresh timeout when the tab hides right after a thread event', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456');
    const api = mockManagedResourceApi();
    api.resources.sessions[0].status = 'running';
    api.resources.sessionEvents = [
      {
        id: 'evt_running_initial',
        type: 'session.status_running',
        created_at: new Date().toISOString(),
        processed_at: new Date().toISOString(),
      },
    ];
    let emitStreamEvent: ((chunk: string) => void) | undefined;
    const baseFetch = globalThis.fetch;
    globalThis.fetch = mock(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = requestUrl(input);
      if (url.startsWith('/v1/sessions/sesn_one123456/events/stream?') && requestMethod(input, init) === 'GET') {
        return new Response(
          new ReadableStream({
            start(controller) {
              const encoder = new TextEncoder();
              controller.enqueue(encoder.encode(': connected\n\n'));
              emitStreamEvent = (chunk: string) => controller.enqueue(encoder.encode(chunk));
              init?.signal?.addEventListener('abort', () => controller.close(), { once: true });
            },
          }),
          { headers: { 'Content-Type': 'text/event-stream' } },
        );
      }
      return baseFetch(input, init);
    });

    const originalSetTimeout = window.setTimeout;
    const originalClearTimeout = window.clearTimeout;
    const activeDelayedRefreshes = new Set<number>();
    let nextTimerId = 70_000;
    const setTimeoutSpy = spyOn(window, 'setTimeout').mockImplementation((handler, delay, ...args) => {
      if (delay === 600 && typeof handler === 'function') {
        const id = ++nextTimerId;
        activeDelayedRefreshes.add(id);
        return id;
      }
      return originalSetTimeout(handler, delay, ...args);
    });
    const clearTimeoutSpy = spyOn(window, 'clearTimeout').mockImplementation((id) => {
      if (typeof id === 'number' && activeDelayedRefreshes.delete(id)) return;
      originalClearTimeout(id);
    });

    try {
      renderManagedAgentsPage('sessions');
      expect(await screen.findByTestId('session-detail-page')).toBeTruthy();
      await waitFor(() => expect(emitStreamEvent).toBeDefined());

      await act(async () => {
        emitStreamEvent?.(
          sseFrame('session.thread_created', {
            id: 'evt_thread_created',
            type: 'session.thread_created',
            created_at: new Date().toISOString(),
            processed_at: new Date().toISOString(),
          }),
        );
      });
      await waitFor(() => expect(activeDelayedRefreshes.size).toBe(1));

      await act(async () => setTestVisibility('hidden'));
      await waitFor(() => expect(activeDelayedRefreshes.size).toBe(0));
    } finally {
      setTimeoutSpy.mockRestore();
      clearTimeoutSpy.mockRestore();
      resetTestVisibility();
    }
  });

  test('requests a fresh thread snapshot when the 600ms timed refresh fires while an older thread request is still in flight', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456');
    const api = mockManagedResourceApi();
    api.resources.sessions[0].status = 'running';
    api.resources.sessionEvents = [
      {
        id: 'evt_running_initial',
        type: 'session.status_running',
        created_at: new Date().toISOString(),
        processed_at: new Date().toISOString(),
      },
    ];
    let emitStreamEvent: ((chunk: string) => void) | undefined;
    let threadCallCount = 0;
    let resolveVisibilityThreads: ((response: Response) => void) | undefined;
    const baseFetch = globalThis.fetch;
    globalThis.fetch = mock(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = requestUrl(input);
      if (url.startsWith('/v1/sessions/sesn_one123456/events/stream?') && requestMethod(input, init) === 'GET') {
        return new Response(
          new ReadableStream({
            start(controller) {
              const encoder = new TextEncoder();
              controller.enqueue(encoder.encode(': connected\n\n'));
              emitStreamEvent = (chunk: string) => controller.enqueue(encoder.encode(chunk));
              init?.signal?.addEventListener('abort', () => controller.close(), { once: true });
            },
          }),
          { headers: { 'Content-Type': 'text/event-stream' } },
        );
      }
      if (url.startsWith('/v1/sessions/sesn_one123456/threads?') && requestMethod(input, init) === 'GET') {
        threadCallCount += 1;
        if (threadCallCount === 2) {
          return new Promise<Response>((resolve) => {
            resolveVisibilityThreads = resolve;
          });
        }
        if (threadCallCount === 3) {
          return Response.json({
            data: [
              ...api.resources.sessionThreads,
              {
                id: 'sthr_timed_fresh',
                type: 'session_thread',
                name: 'timed-helper',
                parent_thread_id: 'sthr_primary123456',
                created_at: new Date().toISOString(),
                updated_at: new Date().toISOString(),
                status: 'idle',
              },
            ],
            next_page: null,
          });
        }
      }
      return baseFetch(input, init);
    });

    const originalSetTimeout = window.setTimeout;
    const delayedRefreshCallbacks: Array<() => void> = [];
    const setTimeoutSpy = spyOn(window, 'setTimeout').mockImplementation((handler, delay, ...args) => {
      if (delay === 600 && typeof handler === 'function') {
        delayedRefreshCallbacks.push(handler as () => void);
        return (71_000 + delayedRefreshCallbacks.length) as unknown as ReturnType<typeof window.setTimeout>;
      }
      return originalSetTimeout(handler, delay, ...args);
    });

    try {
      renderManagedAgentsPage('sessions');
      expect(await screen.findByTestId('session-detail-page')).toBeTruthy();
      await waitFor(() => expect(threadCallCount).toBe(1));

      await act(async () => setTestVisibility('hidden'));
      await act(async () => setTestVisibility('visible'));
      await waitFor(() => expect(threadCallCount).toBe(2));
      await waitFor(() => expect(emitStreamEvent).toBeDefined());

      await act(async () => {
        emitStreamEvent?.(
          sseFrame('session.thread_created', {
            id: 'evt_timed_thread_created',
            type: 'session.thread_created',
            created_at: new Date().toISOString(),
            processed_at: new Date().toISOString(),
          }),
        );
        emitStreamEvent?.(
          sseFrame('session.status_idle', {
            id: 'evt_timed_idle',
            type: 'session.status_idle',
            created_at: new Date().toISOString(),
            processed_at: new Date().toISOString(),
          }),
        );
      });
      await waitFor(() => expect(delayedRefreshCallbacks).toHaveLength(1));

      await act(async () => {
        delayedRefreshCallbacks[0]?.();
      });
      await act(async () => {
        resolveVisibilityThreads?.(Response.json({ data: api.resources.sessionThreads, next_page: null }));
      });

      await waitFor(() => expect(threadCallCount).toBe(3));
      expect(await screen.findByRole('tab', { name: 'timed-helper' })).toBeTruthy();
    } finally {
      setTimeoutSpy.mockRestore();
      resetTestVisibility();
    }
  });

  test('surfaces a visibility-return thread catch-up 503 warning and clears it after refreshing the session', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456');
    const api = mockManagedResourceApi();
    api.resources.sessions[0].status = 'idle';
    let threadCallCount = 0;
    const baseFetch = globalThis.fetch;
    globalThis.fetch = mock(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = requestUrl(input);
      if (url.startsWith('/v1/sessions/sesn_one123456/threads?') && requestMethod(input, init) === 'GET') {
        threadCallCount += 1;
        if (threadCallCount === 2) {
          return new Response(JSON.stringify({ error: { message: 'Temporary threads outage' } }), {
            status: 503,
            headers: { 'Content-Type': 'application/json' },
          });
        }
        if (threadCallCount === 3) {
          return Response.json({
            data: [
              ...api.resources.sessionThreads,
              {
                id: 'sthr_recovered_child',
                type: 'session_thread',
                name: 'recovered-helper',
                parent_thread_id: 'sthr_primary123456',
                created_at: new Date().toISOString(),
                updated_at: new Date().toISOString(),
                status: 'idle',
              },
            ],
            next_page: null,
          });
        }
      }
      return baseFetch(input, init);
    });

    try {
      renderManagedAgentsPage('sessions');
      expect(await screen.findByTestId('session-detail-page')).toBeTruthy();
      await waitFor(() => expect(threadCallCount).toBe(1));

      await act(async () => setTestVisibility('hidden'));
      await act(async () => setTestVisibility('visible'));

      await waitFor(() => expect(threadCallCount).toBe(2));
      expect(await screen.findByText(/Temporary threads outage/)).toBeTruthy();

      fireEvent.click(screen.getByRole('button', { name: 'Actions' }));
      fireEvent.click(screen.getByRole('menuitem', { name: 'Refresh' }));

      await waitFor(() => expect(threadCallCount).toBe(3));
      expect(await screen.findByRole('tab', { name: 'recovered-helper' })).toBeTruthy();
      await waitFor(() => expect(screen.queryByText(/Temporary threads outage/)).toBeNull());
    } finally {
      resetTestVisibility();
    }
  });

  test('schedules a fresh thread refresh when reconciled history reveals a child created between return list and SSE subscribe', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456');
    const api = mockManagedResourceApi();
    api.resources.sessions[0].status = 'running';
    api.resources.sessionEvents = [
      {
        id: 'evt_running_initial',
        type: 'session.status_running',
        created_at: new Date().toISOString(),
        processed_at: new Date().toISOString(),
      },
    ];
    let threadCallCount = 0;
    let streamCount = 0;
    let releaseReturnStream: (() => void) | undefined;
    const baseFetch = globalThis.fetch;
    globalThis.fetch = mock(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = requestUrl(input);
      if (url.startsWith('/v1/sessions/sesn_one123456/events/stream?') && requestMethod(input, init) === 'GET') {
        streamCount += 1;
        if (streamCount === 2) {
          await new Promise<void>((resolve) => {
            releaseReturnStream = resolve;
          });
        }
        return new Response(
          new ReadableStream({
            start(controller) {
              controller.enqueue(new TextEncoder().encode(': connected\n\n'));
              init?.signal?.addEventListener('abort', () => controller.close(), { once: true });
            },
          }),
          { headers: { 'Content-Type': 'text/event-stream' } },
        );
      }
      if (url.startsWith('/v1/sessions/sesn_one123456/threads?') && requestMethod(input, init) === 'GET') {
        threadCallCount += 1;
        if (threadCallCount <= 2) {
          return Response.json({ data: api.resources.sessionThreads, next_page: null });
        }
        return Response.json({
          data: [
            ...api.resources.sessionThreads,
            {
              id: 'sthr_gap_child',
              type: 'session_thread',
              name: 'gap-helper',
              parent_thread_id: 'sthr_primary123456',
              created_at: new Date().toISOString(),
              updated_at: new Date().toISOString(),
              status: 'idle',
            },
          ],
          next_page: null,
        });
      }
      return baseFetch(input, init);
    });

    const originalSetTimeout = window.setTimeout;
    const delayedRefreshCallbacks: Array<() => void> = [];
    const setTimeoutSpy = spyOn(window, 'setTimeout').mockImplementation((handler, delay, ...args) => {
      if (delay === 600 && typeof handler === 'function') {
        delayedRefreshCallbacks.push(handler as () => void);
        return (72_000 + delayedRefreshCallbacks.length) as unknown as ReturnType<typeof window.setTimeout>;
      }
      return originalSetTimeout(handler, delay, ...args);
    });

    try {
      renderManagedAgentsPage('sessions');
      expect(await screen.findByTestId('session-detail-page')).toBeTruthy();
      await waitFor(() => expect(threadCallCount).toBe(1));

      await act(async () => setTestVisibility('hidden'));
      await act(async () => setTestVisibility('visible'));
      await waitFor(() => expect(threadCallCount).toBe(2));
      await waitFor(() => expect(releaseReturnStream).toBeDefined());

      api.resources.sessionEvents = [
        ...api.resources.sessionEvents,
        {
          id: 'evt_gap_child_created',
          type: 'session.thread_created',
          session_thread_id: 'sthr_gap_child',
          agent_name: 'gap-helper',
          created_at: new Date().toISOString(),
          processed_at: new Date().toISOString(),
        },
        {
          id: 'evt_gap_idle',
          type: 'session.status_idle',
          created_at: new Date().toISOString(),
          processed_at: new Date().toISOString(),
        },
      ];
      await act(async () => releaseReturnStream?.());

      await waitFor(() => expect(screen.getAllByText('Idle').length).toBeGreaterThan(0));
      await waitFor(() => expect(delayedRefreshCallbacks).toHaveLength(1));

      await act(async () => delayedRefreshCallbacks[0]?.());
      await waitFor(() => expect(threadCallCount).toBe(3));
      expect(await screen.findByRole('tab', { name: 'gap-helper' })).toBeTruthy();
    } finally {
      setTimeoutSpy.mockRestore();
      resetTestVisibility();
    }
  });

  test('surfaces a 503 warning from the 600ms timed thread refresh and clears a prior return failure on timed recovery', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456');
    const api = mockManagedResourceApi();
    api.resources.sessions[0].status = 'running';
    api.resources.sessionEvents = [
      {
        id: 'evt_running_initial',
        type: 'session.status_running',
        created_at: new Date().toISOString(),
        processed_at: new Date().toISOString(),
      },
    ];
    let emitStreamEvent: ((chunk: string) => void) | undefined;
    let threadCallCount = 0;
    const baseFetch = globalThis.fetch;
    globalThis.fetch = mock(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = requestUrl(input);
      if (url.startsWith('/v1/sessions/sesn_one123456/events/stream?') && requestMethod(input, init) === 'GET') {
        return new Response(
          new ReadableStream({
            start(controller) {
              const encoder = new TextEncoder();
              controller.enqueue(encoder.encode(': connected\n\n'));
              emitStreamEvent = (chunk: string) => controller.enqueue(encoder.encode(chunk));
              init?.signal?.addEventListener('abort', () => controller.close(), { once: true });
            },
          }),
          { headers: { 'Content-Type': 'text/event-stream' } },
        );
      }
      if (url.startsWith('/v1/sessions/sesn_one123456/threads?') && requestMethod(input, init) === 'GET') {
        threadCallCount += 1;
        if (threadCallCount === 2) {
          return new Response(JSON.stringify({ error: { message: 'Timed threads outage' } }), {
            status: 503,
            headers: { 'Content-Type': 'application/json' },
          });
        }
        if (threadCallCount === 3) {
          return new Response(JSON.stringify({ error: { message: 'Return threads outage' } }), {
            status: 503,
            headers: { 'Content-Type': 'application/json' },
          });
        }
        if (threadCallCount === 4) {
          return Response.json({
            data: [
              ...api.resources.sessionThreads,
              {
                id: 'sthr_timed_recovered',
                type: 'session_thread',
                name: 'timed-recovered',
                parent_thread_id: 'sthr_primary123456',
                created_at: new Date().toISOString(),
                updated_at: new Date().toISOString(),
                status: 'idle',
              },
            ],
            next_page: null,
          });
        }
      }
      return baseFetch(input, init);
    });

    const originalSetTimeout = window.setTimeout;
    const delayedRefreshCallbacks: Array<() => void> = [];
    const setTimeoutSpy = spyOn(window, 'setTimeout').mockImplementation((handler, delay, ...args) => {
      if (delay === 600 && typeof handler === 'function') {
        delayedRefreshCallbacks.push(handler as () => void);
        return (73_000 + delayedRefreshCallbacks.length) as unknown as ReturnType<typeof window.setTimeout>;
      }
      return originalSetTimeout(handler, delay, ...args);
    });

    try {
      renderManagedAgentsPage('sessions');
      expect(await screen.findByTestId('session-detail-page')).toBeTruthy();
      await waitFor(() => expect(threadCallCount).toBe(1));
      await waitFor(() => expect(emitStreamEvent).toBeDefined());

      await act(async () => {
        emitStreamEvent?.(
          sseFrame('session.thread_created', {
            id: 'evt_timed_err',
            type: 'session.thread_created',
            created_at: new Date().toISOString(),
            processed_at: new Date().toISOString(),
          }),
        );
      });
      await waitFor(() => expect(delayedRefreshCallbacks).toHaveLength(1));
      await act(async () => delayedRefreshCallbacks[0]?.());
      await waitFor(() => expect(threadCallCount).toBe(2));
      expect(await screen.findByText(/Timed threads outage/)).toBeTruthy();

      await act(async () => setTestVisibility('hidden'));
      await act(async () => setTestVisibility('visible'));
      await waitFor(() => expect(threadCallCount).toBe(3));
      expect(await screen.findByText(/Return threads outage/)).toBeTruthy();

      await act(async () => {
        emitStreamEvent?.(
          sseFrame('session.thread_created', {
            id: 'evt_timed_recover',
            type: 'session.thread_created',
            created_at: new Date().toISOString(),
            processed_at: new Date().toISOString(),
          }),
        );
      });
      await waitFor(() => expect(delayedRefreshCallbacks).toHaveLength(2));
      await act(async () => delayedRefreshCallbacks[1]?.());
      await waitFor(() => expect(threadCallCount).toBe(4));
      expect(await screen.findByRole('tab', { name: 'timed-recovered' })).toBeTruthy();
      await waitFor(() => expect(screen.queryByText(/Return threads outage/)).toBeNull());
    } finally {
      setTimeoutSpy.mockRestore();
      resetTestVisibility();
    }
  });

  test('re-schedules history-discovered child refresh after hide cancels the 600ms timer on a terminated session', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456');
    const api = mockManagedResourceApi();
    api.resources.sessions[0].status = 'running';
    api.resources.sessionEvents = [
      {
        id: 'evt_running_initial',
        type: 'session.status_running',
        created_at: new Date().toISOString(),
        processed_at: new Date().toISOString(),
      },
    ];
    let threadCallCount = 0;
    let streamCount = 0;
    let releaseReturnStream: (() => void) | undefined;
    const baseFetch = globalThis.fetch;
    globalThis.fetch = mock(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = requestUrl(input);
      if (url.startsWith('/v1/sessions/sesn_one123456/events/stream?') && requestMethod(input, init) === 'GET') {
        streamCount += 1;
        if (streamCount === 2) {
          await new Promise<void>((resolve) => {
            releaseReturnStream = resolve;
          });
        }
        return new Response(
          new ReadableStream({
            start(controller) {
              controller.enqueue(new TextEncoder().encode(': connected\n\n'));
              init?.signal?.addEventListener('abort', () => controller.close(), { once: true });
            },
          }),
          { headers: { 'Content-Type': 'text/event-stream' } },
        );
      }
      if (url.startsWith('/v1/sessions/sesn_one123456/threads?') && requestMethod(input, init) === 'GET') {
        threadCallCount += 1;
        if (threadCallCount <= 2) {
          return Response.json({ data: api.resources.sessionThreads, next_page: null });
        }
        return Response.json({
          data: [
            ...api.resources.sessionThreads,
            {
              id: 'sthr_term_child',
              type: 'session_thread',
              name: 'term-helper',
              parent_thread_id: 'sthr_primary123456',
              created_at: new Date().toISOString(),
              updated_at: new Date().toISOString(),
              status: 'terminated',
            },
          ],
          next_page: null,
        });
      }
      return baseFetch(input, init);
    });

    const originalSetTimeout = window.setTimeout;
    const originalClearTimeout = window.clearTimeout;
    const activeTimers = new Map<number, () => void>();
    let nextTimerId = 74_000;
    const setTimeoutSpy = spyOn(window, 'setTimeout').mockImplementation((handler, delay, ...args) => {
      if (delay === 600 && typeof handler === 'function') {
        const id = ++nextTimerId;
        activeTimers.set(id, handler as () => void);
        return id as unknown as ReturnType<typeof window.setTimeout>;
      }
      return originalSetTimeout(handler, delay, ...args);
    });
    const clearTimeoutSpy = spyOn(window, 'clearTimeout').mockImplementation((id) => {
      if (typeof id === 'number' && activeTimers.delete(id)) return;
      originalClearTimeout(id);
    });

    try {
      renderManagedAgentsPage('sessions');
      expect(await screen.findByTestId('session-detail-page')).toBeTruthy();
      await waitFor(() => expect(threadCallCount).toBe(1));

      await act(async () => setTestVisibility('hidden'));
      await act(async () => setTestVisibility('visible'));
      await waitFor(() => expect(threadCallCount).toBe(2));
      await waitFor(() => expect(releaseReturnStream).toBeDefined());

      api.resources.sessionEvents = [
        ...api.resources.sessionEvents,
        {
          id: 'evt_term_child_created',
          type: 'session.thread_created',
          session_thread_id: 'sthr_term_child',
          agent_name: 'term-helper',
          created_at: new Date().toISOString(),
          processed_at: new Date().toISOString(),
        },
        {
          id: 'evt_session_terminated',
          type: 'session.status_terminated',
          created_at: new Date().toISOString(),
          processed_at: new Date().toISOString(),
        },
      ];
      await act(async () => releaseReturnStream?.());

      await waitFor(() => expect(screen.getAllByText('Terminated').length).toBeGreaterThan(0));
      await waitFor(() => expect(activeTimers.size).toBe(1));

      await act(async () => setTestVisibility('hidden'));
      await waitFor(() => expect(activeTimers.size).toBe(0));

      await act(async () => setTestVisibility('visible'));
      await waitFor(() => expect(activeTimers.size).toBe(1));

      const retryCallback = Array.from(activeTimers.values())[0];
      activeTimers.clear();
      await act(async () => retryCallback?.());

      await waitFor(() => expect(threadCallCount).toBe(3));
      expect(await screen.findByRole('tab', { name: 'term-helper' })).toBeTruthy();
    } finally {
      setTimeoutSpy.mockRestore();
      clearTimeoutSpy.mockRestore();
      resetTestVisibility();
    }
  });

  test('reconciles a selected child status termination from history and closes the child SSE stream', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456?lane=sthr_reporter123456');
    const api = mockManagedResourceApi();
    api.resources.sessions[0].status = 'running';
    api.resources.sessionThreads = api.resources.sessionThreads.map((thread) =>
      thread.id === 'sthr_reporter123456' ? { ...thread, status: 'running' } : thread,
    );
    api.resources.sessionEvents = [
      {
        id: 'evt_running_initial',
        type: 'session.status_running',
        created_at: new Date().toISOString(),
        processed_at: new Date().toISOString(),
      },
    ];
    let threadCallCount = 0;
    let primaryStreamCount = 0;
    let releaseReturnPrimaryStream: (() => void) | undefined;
    let activeChildStreams = 0;
    let totalChildStreams = 0;
    const baseFetch = globalThis.fetch;
    globalThis.fetch = mock(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = requestUrl(input);
      if (url.startsWith('/v1/sessions/sesn_one123456/events/stream?') && requestMethod(input, init) === 'GET') {
        primaryStreamCount += 1;
        if (primaryStreamCount === 2) {
          await new Promise<void>((resolve) => {
            releaseReturnPrimaryStream = resolve;
          });
        }
        return new Response(
          new ReadableStream({
            start(controller) {
              controller.enqueue(new TextEncoder().encode(': connected\n\n'));
              init?.signal?.addEventListener('abort', () => controller.close(), { once: true });
            },
          }),
          { headers: { 'Content-Type': 'text/event-stream' } },
        );
      }
      if (
        url.startsWith('/v1/sessions/sesn_one123456/threads/sthr_reporter123456/stream?') &&
        requestMethod(input, init) === 'GET'
      ) {
        totalChildStreams += 1;
        activeChildStreams += 1;
        return new Response(
          new ReadableStream({
            start(controller) {
              controller.enqueue(new TextEncoder().encode(': connected\n\n'));
              init?.signal?.addEventListener(
                'abort',
                () => {
                  activeChildStreams -= 1;
                  controller.close();
                },
                { once: true },
              );
            },
          }),
          { headers: { 'Content-Type': 'text/event-stream' } },
        );
      }
      if (url.startsWith('/v1/sessions/sesn_one123456/threads?') && requestMethod(input, init) === 'GET') {
        threadCallCount += 1;
        if (threadCallCount <= 2) {
          return Response.json({ data: api.resources.sessionThreads, next_page: null });
        }
        return Response.json({
          data: api.resources.sessionThreads.map((thread) =>
            thread.id === 'sthr_reporter123456' ? { ...thread, status: 'terminated' } : thread,
          ),
          next_page: null,
        });
      }
      return baseFetch(input, init);
    });

    const originalSetTimeout = window.setTimeout;
    const delayedRefreshCallbacks: Array<() => void> = [];
    const setTimeoutSpy = spyOn(window, 'setTimeout').mockImplementation((handler, delay, ...args) => {
      if (delay === 600 && typeof handler === 'function') {
        delayedRefreshCallbacks.push(handler as () => void);
        return (75_000 + delayedRefreshCallbacks.length) as unknown as ReturnType<typeof window.setTimeout>;
      }
      return originalSetTimeout(handler, delay, ...args);
    });

    try {
      renderManagedAgentsPage('sessions');
      expect(await screen.findByTestId('session-detail-page')).toBeTruthy();
      await waitFor(() => expect(threadCallCount).toBe(1));
      await waitFor(() => expect(totalChildStreams).toBe(1));
      expect(activeChildStreams).toBe(1);

      await act(async () => setTestVisibility('hidden'));
      await waitFor(() => expect(activeChildStreams).toBe(0));

      await act(async () => setTestVisibility('visible'));
      await waitFor(() => expect(threadCallCount).toBe(2));
      await waitFor(() => expect(totalChildStreams).toBe(2));
      expect(activeChildStreams).toBe(1);
      await waitFor(() => expect(releaseReturnPrimaryStream).toBeDefined());

      api.resources.sessionEvents = [
        ...api.resources.sessionEvents,
        {
          id: 'evt_reporter_terminated',
          type: 'session.thread_status_terminated',
          session_thread_id: 'sthr_reporter123456',
          created_at: new Date().toISOString(),
          processed_at: new Date().toISOString(),
        },
        {
          id: 'evt_parent_idle',
          type: 'session.status_idle',
          created_at: new Date().toISOString(),
          processed_at: new Date().toISOString(),
        },
      ];
      await act(async () => releaseReturnPrimaryStream?.());

      await waitFor(() => expect(screen.getAllByText('Idle').length).toBeGreaterThan(0));
      await waitFor(() => expect(delayedRefreshCallbacks).toHaveLength(1));

      await act(async () => delayedRefreshCallbacks[0]?.());
      await waitFor(() => expect(threadCallCount).toBe(3));
      await waitFor(() => expect(activeChildStreams).toBe(0));
    } finally {
      setTimeoutSpy.mockRestore();
      resetTestVisibility();
    }
  });

  test('reconciles child termination from primary history despite a cached older child running copy and runs final child history read', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456?lane=sthr_reporter123456');
    const api = mockManagedResourceApi();
    api.resources.sessions[0].status = 'running';
    api.resources.sessionThreads = api.resources.sessionThreads.map((thread) =>
      thread.id === 'sthr_reporter123456' ? { ...thread, status: 'running' } : thread,
    );
    const createdAt = new Date().toISOString();
    api.resources.sessionEvents = [
      { id: 'evt_running_initial', type: 'session.status_running', created_at: createdAt, processed_at: createdAt },
      {
        id: 'sevt_run_1',
        type: 'session.thread_status_running',
        session_thread_id: 'sthr_reporter123456',
        created_at: createdAt,
        processed_at: createdAt,
      },
    ];
    let threadCallCount = 0;
    let primaryStreamCount = 0;
    let releaseReturnPrimaryStream: (() => void) | undefined;
    let activeChildStreams = 0;
    let childHistoryCalls = 0;
    let childTerminatedInThreads = false;
    const baseFetch = globalThis.fetch;
    globalThis.fetch = mock(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = requestUrl(input);
      if (url.startsWith('/v1/sessions/sesn_one123456/events/stream?') && requestMethod(input, init) === 'GET') {
        primaryStreamCount += 1;
        if (primaryStreamCount === 2) {
          await new Promise<void>((resolve) => {
            releaseReturnPrimaryStream = resolve;
          });
        }
        return new Response(
          new ReadableStream({
            start(controller) {
              controller.enqueue(new TextEncoder().encode(': connected\n\n'));
              init?.signal?.addEventListener('abort', () => controller.close(), { once: true });
            },
          }),
          { headers: { 'Content-Type': 'text/event-stream' } },
        );
      }
      if (
        url.startsWith('/v1/sessions/sesn_one123456/threads/sthr_reporter123456/stream?') &&
        requestMethod(input, init) === 'GET'
      ) {
        activeChildStreams += 1;
        return new Response(
          new ReadableStream({
            start(controller) {
              controller.enqueue(new TextEncoder().encode(': connected\n\n'));
              init?.signal?.addEventListener(
                'abort',
                () => {
                  activeChildStreams -= 1;
                  controller.close();
                },
                { once: true },
              );
            },
          }),
          { headers: { 'Content-Type': 'text/event-stream' } },
        );
      }
      if (
        url.startsWith('/v1/sessions/sesn_one123456/threads/sthr_reporter123456/events?') &&
        requestMethod(input, init) === 'GET'
      ) {
        childHistoryCalls += 1;
        if (!childTerminatedInThreads) {
          return Response.json({
            data: [
              {
                id: 'sevt_run_1_thread',
                original_event_id: 'sevt_run_1',
                type: 'session.thread_status_running',
                session_thread_id: 'sthr_reporter123456',
                created_at: createdAt,
                processed_at: createdAt,
              },
            ],
            next_page: null,
          });
        }
        return Response.json({
          data: [
            {
              id: 'sevt_run_1_thread',
              original_event_id: 'sevt_run_1',
              type: 'session.thread_status_running',
              session_thread_id: 'sthr_reporter123456',
              created_at: createdAt,
              processed_at: createdAt,
            },
            {
              id: 'sevt_final_child_msg',
              type: 'agent.message',
              session_thread_id: 'sthr_reporter123456',
              content: [{ type: 'text', text: 'Final reporter output after termination.' }],
              created_at: createdAt,
              processed_at: createdAt,
            },
          ],
          next_page: null,
        });
      }
      if (url.startsWith('/v1/sessions/sesn_one123456/threads?') && requestMethod(input, init) === 'GET') {
        threadCallCount += 1;
        if (threadCallCount <= 2) {
          return Response.json({ data: api.resources.sessionThreads, next_page: null });
        }
        childTerminatedInThreads = true;
        return Response.json({
          data: api.resources.sessionThreads.map((thread) =>
            thread.id === 'sthr_reporter123456' ? { ...thread, status: 'terminated' } : thread,
          ),
          next_page: null,
        });
      }
      return baseFetch(input, init);
    });

    const originalSetTimeout = window.setTimeout;
    const delayedRefreshCallbacks: Array<() => void> = [];
    const setTimeoutSpy = spyOn(window, 'setTimeout').mockImplementation((handler, delay, ...args) => {
      if (delay === 600 && typeof handler === 'function') {
        delayedRefreshCallbacks.push(handler as () => void);
        return (76_000 + delayedRefreshCallbacks.length) as unknown as ReturnType<typeof window.setTimeout>;
      }
      return originalSetTimeout(handler, delay, ...args);
    });

    try {
      renderManagedAgentsPage('sessions');
      expect(await screen.findByTestId('session-detail-page')).toBeTruthy();
      await waitFor(() => expect(threadCallCount).toBe(1));
      await waitFor(() => expect(childHistoryCalls).toBe(1));
      expect(activeChildStreams).toBe(1);

      await act(async () => setTestVisibility('hidden'));
      await waitFor(() => expect(activeChildStreams).toBe(0));

      await act(async () => setTestVisibility('visible'));
      await waitFor(() => expect(threadCallCount).toBe(2));
      await waitFor(() => expect(childHistoryCalls).toBe(2));
      await waitFor(() => expect(releaseReturnPrimaryStream).toBeDefined());

      api.resources.sessionEvents = [
        ...api.resources.sessionEvents,
        {
          id: 'sevt_term_1_primary',
          original_event_id: 'sevt_term_1',
          type: 'session.thread_status_terminated',
          session_thread_id: 'sthr_reporter123456',
          created_at: createdAt,
          processed_at: createdAt,
        },
        { id: 'evt_parent_idle', type: 'session.status_idle', created_at: createdAt, processed_at: createdAt },
      ];
      await act(async () => releaseReturnPrimaryStream?.());

      await waitFor(() => expect(screen.getAllByText('Idle').length).toBeGreaterThan(0));
      await waitFor(() => expect(delayedRefreshCallbacks).toHaveLength(1));

      await act(async () => delayedRefreshCallbacks[0]?.());
      await waitFor(() => expect(threadCallCount).toBe(3));
      await waitFor(() => expect(activeChildStreams).toBe(0));
      await waitFor(() => expect(childHistoryCalls).toBe(3));
      expect(await screen.findByText('Final reporter output after termination.')).toBeTruthy();
    } finally {
      setTimeoutSpy.mockRestore();
      resetTestVisibility();
    }
  });

  test('reconciles a second distinct child idle event after an idle-running-idle cycle with a delayed reconnect', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456');
    const api = mockManagedResourceApi();
    api.resources.sessions[0].status = 'running';
    api.resources.sessionThreads = api.resources.sessionThreads.map((thread) =>
      thread.id === 'sthr_reporter123456' ? { ...thread, status: 'running' } : thread,
    );
    const createdAt = new Date().toISOString();
    api.resources.sessionEvents = [
      { id: 'evt_running_initial', type: 'session.status_running', created_at: createdAt, processed_at: createdAt },
      {
        id: 'sevt_idle_1',
        type: 'session.thread_status_idle',
        session_thread_id: 'sthr_reporter123456',
        created_at: createdAt,
        processed_at: createdAt,
      },
    ];
    let threadCallCount = 0;
    let primaryStreamCount = 0;
    let releaseDelayedReconnect: (() => void) | undefined;
    const baseFetch = globalThis.fetch;
    globalThis.fetch = mock(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = requestUrl(input);
      if (url.startsWith('/v1/sessions/sesn_one123456/events/stream?') && requestMethod(input, init) === 'GET') {
        primaryStreamCount += 1;
        if (primaryStreamCount === 2) {
          await new Promise<void>((resolve) => {
            releaseDelayedReconnect = resolve;
          });
        }
        return new Response(
          new ReadableStream({
            start(controller) {
              controller.enqueue(new TextEncoder().encode(': connected\n\n'));
              init?.signal?.addEventListener('abort', () => controller.close(), { once: true });
            },
          }),
          { headers: { 'Content-Type': 'text/event-stream' } },
        );
      }
      if (url.startsWith('/v1/sessions/sesn_one123456/threads?') && requestMethod(input, init) === 'GET') {
        threadCallCount += 1;
        if (threadCallCount <= 3) {
          return Response.json({ data: api.resources.sessionThreads, next_page: null });
        }
        return Response.json({
          data: api.resources.sessionThreads.map((thread) =>
            thread.id === 'sthr_reporter123456' ? { ...thread, status: 'idle' } : thread,
          ),
          next_page: null,
        });
      }
      return baseFetch(input, init);
    });

    const originalSetTimeout = window.setTimeout;
    const delayedRefreshCallbacks: Array<() => void> = [];
    const setTimeoutSpy = spyOn(window, 'setTimeout').mockImplementation((handler, delay, ...args) => {
      if (delay === 600 && typeof handler === 'function') {
        delayedRefreshCallbacks.push(handler as () => void);
        return (77_000 + delayedRefreshCallbacks.length) as unknown as ReturnType<typeof window.setTimeout>;
      }
      return originalSetTimeout(handler, delay, ...args);
    });

    try {
      renderManagedAgentsPage('sessions');
      expect(await screen.findByTestId('session-detail-page')).toBeTruthy();
      await waitFor(() => expect(threadCallCount).toBe(1));
      await waitFor(() => expect(delayedRefreshCallbacks).toHaveLength(1));

      await act(async () => delayedRefreshCallbacks[0]?.());
      await waitFor(() => expect(threadCallCount).toBe(2));

      await act(async () => setTestVisibility('hidden'));
      await act(async () => setTestVisibility('visible'));
      await waitFor(() => expect(threadCallCount).toBe(3));
      await waitFor(() => expect(releaseDelayedReconnect).toBeDefined());

      api.resources.sessionEvents = [
        ...api.resources.sessionEvents,
        {
          id: 'sevt_running_2',
          type: 'session.thread_status_running',
          session_thread_id: 'sthr_reporter123456',
          created_at: createdAt,
          processed_at: createdAt,
        },
        {
          id: 'sevt_idle_2',
          type: 'session.thread_status_idle',
          session_thread_id: 'sthr_reporter123456',
          created_at: createdAt,
          processed_at: createdAt,
        },
        { id: 'evt_parent_idle_2', type: 'session.status_idle', created_at: createdAt, processed_at: createdAt },
      ];
      await act(async () => releaseDelayedReconnect?.());

      await waitFor(() => expect(screen.getAllByText('Idle').length).toBeGreaterThan(0));
      await waitFor(() => expect(delayedRefreshCallbacks).toHaveLength(2));

      await act(async () => delayedRefreshCallbacks[1]?.());
      await waitFor(() => expect(threadCallCount).toBe(4));
      await new Promise((resolve) => originalSetTimeout(resolve, 20));
      expect(delayedRefreshCallbacks).toHaveLength(2);
    } finally {
      setTimeoutSpy.mockRestore();
      resetTestVisibility();
    }
  });

  test('does not subscribe to session streams after a terminated session detail loads', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456');
    const api = mockManagedResourceApi();
    api.resources.sessions[0].status = 'terminated';
    api.resources.sessions[0].updated_at = new Date(Date.now() - 40_000).toISOString();

    renderManagedAgentsPage('sessions');

    expect(await screen.findByTestId('session-detail-page')).toBeTruthy();
    await waitFor(() =>
      expect(api.requests.some((request) => request.url.startsWith('/v1/sessions/sesn_one123456/events?'))).toBe(true),
    );
    await waitFor(() =>
      expect(
        api.requests.some((request) =>
          request.url.startsWith('/v1/sessions/sesn_one123456/threads/sthr_reporter123456/events?'),
        ),
      ).toBe(true),
    );
    expect(api.requests.some((request) => request.url.includes('/stream?'))).toBe(false);
  });

  test('keeps deleted session metadata terminal when cached history is stale', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456');
    const api = mockManagedResourceApi();
    api.resources.sessions[0].status = 'deleted';
    api.resources.sessions[0].archived_at = null;

    renderManagedAgentsPage('sessions');

    expect(await screen.findByTestId('session-detail-page')).toBeTruthy();
    await waitFor(() =>
      expect(api.requests.some((request) => request.url.startsWith('/v1/sessions/sesn_one123456/events?'))).toBe(true),
    );
    expect(api.requests.some((request) => request.url.includes('/stream?'))).toBe(false);
    expect((screen.getByRole('textbox', { name: 'Message' }) as HTMLTextAreaElement).disabled).toBe(true);
  });

  test('allows a cached deleted event to archive terminated session metadata', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456');
    const api = mockManagedResourceApi();
    api.resources.sessions[0].status = 'terminated';
    api.resources.sessions[0].archived_at = null;
    api.resources.sessionEvents.push({
      id: 'evt_session_deleted',
      type: 'session.deleted',
      created_at: new Date(Date.now() + 1000).toISOString(),
    });

    renderManagedAgentsPage('sessions');

    expect(await screen.findByTestId('session-detail-page')).toBeTruthy();
    expect(await screen.findByText('Archived')).toBeTruthy();
  });

  test('renders session detail controls in Chinese', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions/sesn_one123456');
    mockManagedResourceApi();
    renderManagedAgentsPage('sessions', 'zh-CN');

    expect(await screen.findByTestId('session-detail-page')).toBeTruthy();
    expect(screen.getByRole('link', { name: '会话' })).toBeTruthy();
    expect((await screen.findAllByText('空闲')).length).toBeGreaterThan(0);
    const inspectorTabs = screen.getByRole('tablist', { name: '会话检查器' });
    expect(within(inspectorTabs).getByRole('tab', { name: '会话' })).toBeTruthy();
    expect(within(inspectorTabs).getByRole('tab', { name: '事件' })).toBeTruthy();
    expect(within(inspectorTabs).getByRole('tab', { name: '工具' })).toBeTruthy();
    expect(within(inspectorTabs).getByRole('tab', { name: '资源' })).toBeTruthy();
    expect(within(inspectorTabs).getByRole('tab', { name: '线程' })).toBeTruthy();
    expect(screen.queryByRole('tab', { name: '转录' })).toBeNull();
    expect(screen.queryByRole('tab', { name: '调试' })).toBeNull();
    expect(screen.queryByRole('button', { name: '全部事件' })).toBeNull();
    fireEvent.click(within(inspectorTabs).getByRole('tab', { name: '事件' }));
    expect(screen.queryByRole('button', { name: '全部事件' })).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: '关闭检查器' }));
    expect(screen.getByRole('textbox', { name: '消息' })).toBeTruthy();
    expect(screen.getByRole('button', { name: '复制全部' })).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: '操作' }));
    expect(screen.getByRole('menuitem', { name: '刷新' })).toBeTruthy();
    expect(screen.getByRole('menuitem', { name: '复制会话 ID' })).toBeTruthy();
    expect(screen.getByRole('menuitem', { name: '复制当前视图' })).toBeTruthy();
  });

  test('renders vault details in natural Chinese', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/vaults/vlt_one123456');
    mockManagedResourceApi();
    renderManagedAgentsPage('credential-vaults', 'zh-CN');

    expect(await screen.findByRole('heading', { name: 'Vault one' })).toBeTruthy();
    expect(screen.getByRole('link', { name: '凭据保险库' })).toBeTruthy();
    expect(screen.getAllByRole('button', { name: '添加凭据' }).length).toBeGreaterThan(0);
    await screen.findByText('Vault credential one');
    expect(screen.getByPlaceholderText('按名称或 ID 查找凭据')).toBeTruthy();
    expect(screen.getByRole('columnheader', { name: '认证' })).toBeTruthy();
    expect(screen.queryByRole('heading', { name: '概览' })).toBeNull();
    expect(screen.queryByText('供关联此保险库的 Agent 使用的凭据。')).toBeNull();
  });

  test('renders CMA-style vault credential detail chrome', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/vaults/vlt_one123456');
    mockManagedResourceApi();
    renderManagedAgentsPage('credential-vaults');

    const heading = await screen.findByRole('heading', { name: 'Vault one' });
    const header = heading.closest('header') as HTMLElement;
    expect(within(header).getByText('Active')).toBeTruthy();
    expect(within(header).getByText('vlt_one123456')).toBeTruthy();
    expect(within(header).getByRole('button', { name: 'Add credential' })).toBeTruthy();
    expect(screen.queryByRole('heading', { name: 'Overview' })).toBeNull();
    await screen.findByText('Vault credential one');
    expect(screen.getByPlaceholderText('Find credential by name or ID')).toBeTruthy();
    expect(screen.queryByRole('combobox', { name: 'Status All' })).toBeNull();
    expect(screen.getByRole('columnheader', { name: 'Auth' })).toBeTruthy();
    expect(screen.getByRole('columnheader', { name: 'Updated' })).toBeTruthy();
    expect(await screen.findByText('Vault credential one')).toBeTruthy();
  });

  test('renders memory store details in natural Chinese', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/memory-stores/memstore_one123456?memory=mem_one123456');
    mockManagedResourceApi();
    renderManagedAgentsPage('memory-stores', 'zh-CN');

    expect(await screen.findByRole('heading', { name: 'Memory one' })).toBeTruthy();
    expect(screen.getByRole('link', { name: '记忆存储' })).toBeTruthy();
    expect(screen.getByRole('button', { name: '添加记忆' })).toBeTruthy();
    expect(await screen.findByRole('tablist', { name: '查看模式' })).toBeTruthy();
    expect(screen.getByRole('tab', { name: '预览' })).toBeTruthy();
  });

  test('renders the official memory store selection column', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/memory-stores');
    mockManagedResourceApi();
    render(<ManagedAgentsPage section="memory-stores" />);

    expect(await screen.findByText('Memory one')).toBeTruthy();
    const selectAll = screen.getByRole('checkbox', { name: 'Select all rows' });
    const selectRow = screen.getByRole('checkbox', { name: 'Select Memory one' });

    expect(selectAll.getAttribute('aria-checked')).toBe('false');
    expect(selectRow.getAttribute('aria-checked')).toBe('false');
    fireEvent.click(selectRow);
    expect(selectRow.getAttribute('aria-checked')).toBe('true');
    expect(selectAll.getAttribute('aria-checked')).toBe('true');
  });

  test('renders the official-style memory store detail workspace', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/memory-stores/memstore_one123456?memory=mem_one123456');
    const api = mockManagedResourceApi();
    render(<ManagedAgentsPage section="memory-stores" />);

    expect(await screen.findByRole('heading', { name: 'Memory one' })).toBeTruthy();
    const breadcrumb = screen.getByRole('navigation', { name: 'Breadcrumb' });
    expect(breadcrumb.dataset.slot).toBe('breadcrumb');
    expect(within(breadcrumb).getByRole('link', { name: 'Memory stores' }).getAttribute('href')).toBe(
      '/workspaces/default/memory-stores',
    );
    expect(breadcrumb.querySelector('[data-slot="breadcrumb-page"]')?.textContent).toBe('Memory one');
    expect(screen.queryByRole('heading', { name: 'Overview' })).toBeNull();
    expect(screen.getByRole('button', { name: 'Add memory' })).toBeTruthy();
    const workspaceCard = screen.getByText('Memories').closest('[data-slot="card"]') as HTMLElement | null;
    expect(workspaceCard).toBeTruthy();
    const workspaceCardContent = workspaceCard?.querySelector('[data-slot="card-content"]') as HTMLElement | null;
    expect(workspaceCardContent?.className).toContain('lg:grid-cols-[280px_minmax(0,1fr)]');
    await waitFor(() =>
      expect(
        api.requests.some(
          (request) =>
            request.url ===
              '/v1/memory_stores/memstore_one123456/memories?beta=true&path_prefix=%2F&depth=1&limit=100&order_by=path' &&
            request.method === 'GET',
        ),
      ).toBe(true),
    );

    expect(screen.getByRole('heading', { name: '/project/brief.md' })).toBeTruthy();
    await waitFor(() =>
      expect(
        api.requests.some(
          (request) =>
            request.url === '/v1/memory_stores/memstore_one123456/memories/mem_one123456?beta=true&view=full' &&
            request.method === 'GET',
        ),
      ).toBe(true),
    );
    expect(await screen.findByText('Remember the release plan.')).toBeTruthy();
    expect(screen.queryByText(/localeCompare/)).toBeNull();
    const viewModeTabs = screen.getByRole('tablist', { name: 'View mode' });
    expect(viewModeTabs).toBeTruthy();
    expect(viewModeTabs.dataset.slot).toBe('tabs-list');
    expect(viewModeTabs.className.includes('bg-secondary')).toBe(false);
    expect(screen.getByRole('tab', { name: 'Preview' })).toBeTruthy();
    expect(screen.getByRole('tab', { name: 'Source' })).toBeTruthy();

    fireEvent.click(screen.getByRole('tab', { name: 'Source' }));
    expect(screen.getByRole('tab', { name: 'Source' }).getAttribute('aria-selected')).toBe('true');
    const sourceBlock = screen.getByText('Remember the release plan.');
    expect(sourceBlock.tagName).toBe('PRE');
    expect(sourceBlock.className).not.toContain('border');
    expect(sourceBlock.className).not.toContain('bg-secondary');

    fireEvent.click(screen.getByRole('button', { name: 'More actions' }));
    const memoryActionMenu = screen
      .getByRole('menuitem', { name: 'Download' })
      .closest('[data-slot="dropdown-menu-content"]');
    expect(memoryActionMenu?.className).toContain('bg-popover');
    expect(memoryActionMenu?.className.includes('bg-secondary')).toBe(false);
    expect(screen.getByRole('menuitem', { name: 'Download' })).toBeTruthy();
    expect(screen.getByRole('menuitem', { name: 'Delete' })).toBeTruthy();
    expect(screen.queryByRole('menuitem', { name: 'Copy ID' })).toBeNull();
    fireEvent.keyDown(document, { key: 'Escape' });

    fireEvent.click(screen.getByRole('button', { name: 'Edit' }));
    const editor = screen.getByRole('textbox', { name: 'Memory content' }) as HTMLTextAreaElement;
    expect(editor.value).toBe('Remember the release plan.');
    expect(editor.dataset.slot).toBe('textarea');
    expect(editor.className.includes('bg-secondary')).toBe(false);
    fireEvent.change(editor, { target: { value: 'Updated release memory.' } });
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() =>
      expect(
        api.requests.some(
          (request) =>
            request.url === '/v1/memory_stores/memstore_one123456/memories/mem_one123456?beta=true&view=full' &&
            request.method === 'POST',
        ),
      ).toBe(true),
    );
    const updateRequest = api.requests.find(
      (request) =>
        request.url === '/v1/memory_stores/memstore_one123456/memories/mem_one123456?beta=true&view=full' &&
        request.method === 'POST',
    );
    expect(updateRequest?.body?.path).toBe('/project/brief.md');
    expect(updateRequest?.body?.content).toBe('Updated release memory.');
    expect(await screen.findByText('Updated release memory.')).toBeTruthy();

    fireEvent.click(screen.getByRole('button', { name: 'Add memory' }));
    const dialog = screen.getByRole('dialog', { name: 'Add memory' });
    fireEvent.change(within(dialog).getByLabelText('Path'), { target: { value: '/notes/new.md' } });
    fireEvent.change(within(dialog).getByLabelText('Content'), { target: { value: 'New memory content' } });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Add memory' }));

    await waitFor(() =>
      expect(
        api.requests.some(
          (request) =>
            request.url === '/v1/memory_stores/memstore_one123456/memories?beta=true&view=full' &&
            request.method === 'POST',
        ),
      ).toBe(true),
    );
    const createRequest = api.requests.find(
      (request) =>
        request.url === '/v1/memory_stores/memstore_one123456/memories?beta=true&view=full' &&
        request.method === 'POST',
    );
    expect(createRequest?.body?.path).toBe('/notes/new.md');
    expect(createRequest?.body?.content).toBe('New memory content');
  });

  test('uses the shared delete confirmation dialog for memory detail items', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/memory-stores/memstore_one123456?memory=mem_one123456');
    const api = mockManagedResourceApi();
    render(<ManagedAgentsPage section="memory-stores" />);

    expect(await screen.findByRole('heading', { name: 'Memory one' })).toBeTruthy();
    expect(await screen.findByRole('heading', { name: '/project/brief.md' })).toBeTruthy();

    fireEvent.click(screen.getByRole('button', { name: 'More actions' }));
    fireEvent.click(screen.getByRole('menuitem', { name: 'Delete' }));

    const deleteDialog = await screen.findByRole('alertdialog', { name: /Delete memory/i });
    expect(deleteDialog.textContent).toContain('/project/brief.md will be permanently removed from this workspace.');
    fireEvent.click(within(deleteDialog).getByRole('button', { name: 'Delete' }));

    await waitFor(() =>
      expect(
        api.requests.some(
          (request) =>
            request.url === '/v1/memory_stores/memstore_one123456/memories/mem_one123456?beta=true' &&
            request.method === 'DELETE',
        ),
      ).toBe(true),
    );
    expect(await screen.findByText('Select a memory')).toBeTruthy();
  });

  test('renders and expands the official memory store directory tree', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/memory-stores/memstore_one123456');
    const api = mockManagedResourceApi();
    render(<ManagedAgentsPage section="memory-stores" />);

    expect(await screen.findByRole('heading', { name: 'Memory one' })).toBeTruthy();
    expect(await screen.findByText('Select a memory')).toBeTruthy();
    expect(screen.getByText('Choose a file from the tree to view its contents.')).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Expand all' })).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Expand folder aaa' })).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Expand folder cccc' })).toBeTruthy();

    fireEvent.click(screen.getByRole('button', { name: 'Expand folder aaa' }));
    await waitFor(() =>
      expect(
        api.requests.some(
          (request) =>
            request.url ===
              '/v1/memory_stores/memstore_one123456/memories?beta=true&path_prefix=%2Faaa%2F&depth=1&limit=100&order_by=path' &&
            request.method === 'GET',
        ),
      ).toBe(true),
    );
    expect(await screen.findByRole('button', { name: 'bbbb 4 B' })).toBeTruthy();
    expect(screen.getByText('Choose a file from the tree to view its contents.')).toBeTruthy();

    fireEvent.click(screen.getByRole('button', { name: 'bbbb 4 B' }));
    await waitFor(() =>
      expect(
        api.requests.some(
          (request) =>
            request.url === '/v1/memory_stores/memstore_one123456/memories/mem_nested123456?beta=true&view=full' &&
            request.method === 'GET',
        ),
      ).toBe(true),
    );
    expect(await screen.findByRole('heading', { name: '/aaa/bbbb' })).toBeTruthy();
    expect(screen.getByText('aaaa')).toBeTruthy();

    fireEvent.click(screen.getByRole('button', { name: 'Expand all' }));
    await waitFor(() =>
      expect(
        api.requests.some(
          (request) =>
            request.url ===
              '/v1/memory_stores/memstore_one123456/memories?beta=true&path_prefix=%2Fcccc%2Fdddd%2Fccc%2F&depth=1&limit=100&order_by=path' &&
            request.method === 'GET',
        ),
      ).toBe(true),
    );
    expect(await screen.findByRole('button', { name: 'Collapse all' })).toBeTruthy();
    expect(screen.getByRole('button', { name: 'xxxx 4 B' })).toBeTruthy();

    const rootListUrl =
      '/v1/memory_stores/memstore_one123456/memories?beta=true&path_prefix=%2F&depth=1&limit=100&order_by=path';
    const rootListRequestsBeforeSave = api.requests.filter(
      (request) => request.url === rootListUrl && request.method === 'GET',
    ).length;
    fireEvent.click(screen.getByRole('button', { name: 'Edit' }));
    const editor = screen.getByRole('textbox', { name: 'Memory content' });
    fireEvent.change(editor, { target: { value: 'updated nested memory' } });
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));

    await waitFor(() =>
      expect(
        api.requests.some(
          (request) =>
            request.url === '/v1/memory_stores/memstore_one123456/memories/mem_nested123456?beta=true&view=full' &&
            request.method === 'POST',
        ),
      ).toBe(true),
    );
    expect(api.requests.filter((request) => request.url === rootListUrl && request.method === 'GET')).toHaveLength(
      rootListRequestsBeforeSave,
    );
    expect(screen.getByRole('button', { name: 'Collapse folder aaa' })).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Collapse folder cccc' })).toBeTruthy();
    expect(screen.getByRole('button', { name: 'xxxx 4 B' })).toBeTruthy();
    expect(await screen.findByText('updated nested memory')).toBeTruthy();
  });

  test('removes a draft file resource before creating a session', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions');
    const api = mockManagedResourceApi();
    renderManagedAgentsPage('sessions');

    expect(await screen.findByText('Session one')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Create session' }));

    const dialog = screen.getByRole('dialog', { name: 'Create session' });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Add resource' }));
    fireEvent.click(screen.getByRole('menuitem', { name: 'File' }));
    expect(within(dialog).getByLabelText('File ID')).toBeTruthy();

    fireEvent.click(within(dialog).getByRole('button', { name: 'Remove file resource 1' }));
    expect(within(dialog).queryByLabelText('File ID')).toBeNull();

    await waitFor(() =>
      expect(within(dialog).getByRole('combobox', { name: 'Agent' }).textContent).toContain('Option agent'),
    );
    await waitFor(() =>
      expect(within(dialog).getByRole('combobox', { name: 'Environment' }).textContent).toContain('Environment one'),
    );
    fireEvent.click(within(dialog).getByRole('button', { name: 'Create session' }));

    await waitFor(() =>
      expect(
        api.requests.some((request) => request.url === '/v1/sessions?beta=true' && request.method === 'POST'),
      ).toBe(true),
    );
    const createRequest = api.requests.find(
      (request) => request.url === '/v1/sessions?beta=true' && request.method === 'POST',
    );
    expect(createRequest?.body?.resources).toEqual([]);
  });

  test('adds a memory store from the same resource menu as files', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions');
    mockManagedResourceApi();
    renderManagedAgentsPage('sessions');

    expect(await screen.findByText('Session one')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Create session' }));
    const dialog = screen.getByRole('dialog', { name: 'Create session' });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Add resource' }));
    expect(screen.getByRole('menuitem', { name: 'File' })).toBeTruthy();
    expect(screen.getByRole('menuitem', { name: 'Memory store' })).toBeTruthy();
    fireEvent.click(screen.getByRole('menuitem', { name: 'Memory store' }));
    expect(within(dialog).getByRole('combobox', { name: 'Memory store' })).toBeTruthy();
    expect(within(dialog).getByRole('combobox', { name: 'Access' })).toBeTruthy();
    expect(within(dialog).getByLabelText('Instructions (optional)')).toBeTruthy();
    expect((within(dialog).getByLabelText('Instructions (optional)') as HTMLInputElement).placeholder).toBe(
      'Tell the agent what this store contains and when to use it.',
    );
    expect(within(dialog).queryByRole('radio', { name: 'Read only' })).toBeNull();
  });

  test('loads memory stores beyond the first list page into the session attach picker', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions');
    const now = new Date().toISOString();
    const api = mockManagedResourceApi({ memoryStoresPageSize: 5 });
    for (let index = 2; index <= 6; index += 1) {
      api.resources.memoryStores.push({
        id: `memstore_${index}23456789012`,
        archived_at: null,
        created_at: now,
        description: `Memory ${index}`,
        name: `Memory ${index}`,
        type: 'memory_store',
        updated_at: now,
      });
    }
    renderManagedAgentsPage('sessions');

    expect(await screen.findByText('Session one')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Create session' }));
    const dialog = screen.getByRole('dialog', { name: 'Create session' });
    fireEvent.change(within(dialog).getByLabelText(/Title/), { target: { value: 'Paged memory session' } });
    await waitFor(() =>
      expect(within(dialog).getByRole('combobox', { name: 'Agent' }).textContent).toContain('Option agent'),
    );
    fireEvent.click(within(dialog).getByRole('button', { name: 'Add resource' }));
    fireEvent.click(screen.getByRole('menuitem', { name: 'Memory store' }));
    fireEvent.click(await waitFor(() => within(dialog).getByRole('combobox', { name: 'Memory store' })));
    fireEvent.click(await screen.findByRole('button', { name: 'Load more' }));
    fireEvent.click(await screen.findByRole('option', { name: 'Memory 6' }));
    fireEvent.click(within(dialog).getByRole('button', { name: 'Create session' }));

    await waitFor(() =>
      expect(
        api.requests.some((request) => request.url === '/v1/sessions?beta=true' && request.method === 'POST'),
      ).toBe(true),
    );
    const createRequest = api.requests.find(
      (request) => request.url === '/v1/sessions?beta=true' && request.method === 'POST',
    );
    expect(createRequest?.body?.resources).toEqual([
      {
        type: 'memory_store',
        memory_store_id: 'memstore_623456789012',
        access: 'read_write',
      },
    ]);
    expect(
      api.requests.filter((request) => request.url.startsWith('/v1/memory_stores?') && request.method === 'GET').length,
    ).toBeGreaterThan(1);
  });

  test('stays on the session list when creating a session fails', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions');
    mockManagedResourceApi();
    const baseFetch = globalThis.fetch;
    globalThis.fetch = mock(async (input: RequestInfo | URL, init?: RequestInit) => {
      if (requestUrl(input) === '/v1/sessions?beta=true' && requestMethod(input, init) === 'POST') {
        return new Response(JSON.stringify({ error: { message: 'session create failed' } }), {
          status: 500,
          headers: { 'Content-Type': 'application/json' },
        });
      }
      return baseFetch(input, init);
    }) as typeof fetch;
    renderManagedAgentsPage('sessions');

    expect(await screen.findByRole('heading', { name: 'Sessions' })).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Create session' }));
    const dialog = screen.getByRole('dialog', { name: 'Create session' });
    await waitFor(() =>
      expect(within(dialog).getByRole('combobox', { name: 'Agent' }).textContent).toContain('Option agent'),
    );
    fireEvent.click(within(dialog).getByRole('button', { name: 'Create session' }));

    expect(await within(dialog).findByText('session create failed')).toBeTruthy();
    expect(window.location.pathname).toBe('/workspaces/default/sessions');
    expect(screen.getByRole('dialog', { name: 'Create session' })).toBeTruthy();
    expect(screen.getByRole('heading', { hidden: true, name: 'Sessions' })).toBeTruthy();
  });

  test('finds an exact session ID outside the current page and previews a row without navigating', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions');
    const api = mockManagedResourceApi();
    appendRowPastPage(api.resources.sessions, (index, hidden) => ({
      ...api.resources.sessions[0],
      id: `sesn_page${index}`,
      title: hidden ? 'Session beyond first page' : `Session page ${index}`,
    }));
    const remote = api.resources.sessions.at(-1)!;
    renderManagedAgentsPage('sessions');
    await screen.findByText('Session one');
    const headers = screen.getAllByRole('columnheader').map((header) => header.textContent);
    expect(headers.slice(0, 8)).toEqual([
      'ID',
      'Name',
      'Status',
      'Agent',
      'Cost',
      'Tokens in / out',
      'Created',
      'Updated',
    ]);
    const table = screen.getByTestId('session-list-table');
    expect(table.className).toContain('table-auto');
    const columnHeaders = screen.getAllByRole('columnheader');
    expect(columnHeaders[4].className).toContain('px-2.5');
    expect(columnHeaders[5].className).toContain('px-2.5');
    expect(columnHeaders[6].className).toContain('px-2.5');
    expect(columnHeaders[7].className).toContain('px-2.5');
    expect(screen.queryByText(remote.title)).toBeNull();
    fireEvent.change(screen.getByRole('searchbox'), { target: { value: remote.id } });
    await screen.findByText(remote.title);
    expect(api.requests.some((request) => request.url.startsWith(`/v1/sessions/${remote.id}?`))).toBe(true);
    const row = screen.getByText(remote.title).closest('tr')!;
    fireEvent.click(within(row).getByRole('cell', { name: 'Running' }));
    expect(await screen.findByRole('dialog', { name: remote.title })).toBeTruthy();
    expect(window.location.pathname).toBe('/workspaces/default/sessions');
  });

  test('keeps SVG controls and portaled actions out of the session row preview', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions');
    mockManagedResourceApi();
    renderManagedAgentsPage('sessions');
    const row = (await screen.findByText('Session one')).closest('tr')!;
    const agentIcon = row.querySelector('a[href*="/agents/"] svg')!;
    agentIcon.closest('a')!.addEventListener('click', (event) => event.preventDefault());
    fireEvent(agentIcon, new window.MouseEvent('click', { bubbles: true, ctrlKey: true, cancelable: true }));
    expect(screen.queryByRole('dialog')).toBeNull();
    expect(window.location.pathname).toBe('/workspaces/default/sessions');
    fireEvent.click(within(row).getByRole('button', { name: 'Copy sesn_one123456' }).querySelector('svg')!);
    expect(screen.queryByRole('dialog')).toBeNull();
    fireEvent.click(within(row).getByRole('button', { name: 'More actions' }).querySelector('svg')!);
    expect(screen.getByRole('menuitem', { name: 'Edit session' })).toBeTruthy();
    expect(screen.queryByRole('dialog')).toBeNull();
    fireEvent.click(screen.getByRole('menuitem', { name: 'Edit session' }));
    const dialog = await screen.findByRole('dialog', { name: 'Edit session' });
    expect(screen.queryByRole('dialog', { name: 'Session one' })).toBeNull();
    expect(within(dialog).queryByRole('combobox')).toBeNull();
    expect(within(dialog).queryByRole('button', { name: 'Add resource' })).toBeNull();
    fireEvent.click(within(dialog).getByRole('button', { name: 'Cancel' }));
  });

  test('shows attached vaults as read-only when editing a session and omits vault_ids from the update', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions');
    const api = mockManagedResourceApi();
    renderManagedAgentsPage('sessions');
    const row = (await screen.findByText('Session one')).closest('tr')!;
    fireEvent.click(within(row).getByRole('button', { name: 'More actions' }));
    fireEvent.click(screen.getByRole('menuitem', { name: 'Edit session' }));
    const dialog = await screen.findByRole('dialog', { name: 'Edit session' });
    expect(await within(dialog).findByText('Vault one')).toBeTruthy();
    expect(within(dialog).queryByRole('combobox', { name: /Credential vaults/ })).toBeNull();
    expect(within(dialog).queryByRole('button', { name: 'Add vault' })).toBeNull();
    expect(within(dialog).queryByRole('button', { name: 'Remove Vault one' })).toBeNull();
    expect(within(dialog).queryByRole('checkbox')).toBeNull();
    fireEvent.click(within(dialog).getByRole('button', { name: "Why vaults can't be changed" }));
    expect(
      await screen.findByText(
        "Vaults are attached when the session is created and can't be changed afterward. Create a new session to use a different vault.",
      ),
    ).toBeTruthy();
    fireEvent.change(within(dialog).getByLabelText(/Title/), { target: { value: 'Renamed session' } });
    await waitFor(() =>
      expect((within(dialog).getByRole('button', { name: 'Save' }) as HTMLButtonElement).disabled).toBe(false),
    );
    await act(async () => fireEvent.submit(dialog.querySelector('form')!));
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    const updateRequest = api.requests.find(
      (request) => request.method === 'POST' && request.url.startsWith('/v1/sessions/sesn_one123456'),
    );
    expect(updateRequest?.body).toEqual({ title: 'Renamed session' });
  });

  test.each([
    { title: 'Session one', field: /Title/, value: '', expected: { title: null } },
    { title: 'Before emoji', field: /Title/, value: '🐥'.repeat(300), expected: { title: '🐥'.repeat(300) } },
    { title: '  Existing title  ', field: /Budget/, value: '', expected: { budget: null } },
    {
      title: '',
      field: /Budget/,
      value: '5',
      expected: { budget: { type: 'limit', max_list_cost: { amount: '500', currency: 'USD' } } },
    },
  ])('submits only the edited field on a session with title "$title"', async ({ title, field, value, expected }) => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions');
    const api = mockManagedResourceApi();
    Object.assign(api.resources.sessions[0], {
      title,
      budget: { type: 'limit', max_list_cost: { amount: '1000', currency: 'USD' } },
      resources: [{ type: 'github_repository', url: 'https://github.com/org/repo' }],
    });
    renderManagedAgentsPage('sessions');
    fireEvent.click(await screen.findByRole('button', { name: 'More actions' }));
    fireEvent.click(await screen.findByRole('menuitem', { name: 'Edit session' }));
    const dialog = await screen.findByRole('dialog', { name: 'Edit session' });
    expect((within(dialog).getByLabelText(/Title/) as HTMLInputElement).value).toBe(title);
    expect((within(dialog).getByRole('button', { name: 'Save' }) as HTMLButtonElement).disabled).toBe(true);
    fireEvent.change(within(dialog).getByLabelText(field), { target: { value } });
    await act(async () => fireEvent.submit(dialog.querySelector('form')!));
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    const request = api.requests.find(
      ({ method, url }) => method === 'POST' && url.startsWith('/v1/sessions/sesn_one123456'),
    );
    expect(request?.body).toEqual(expected);
  });

  test('renaming a session omits a budget restored to its original amount', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions');
    const api = mockManagedResourceApi();
    api.resources.sessions[0].budget = { type: 'limit', max_list_cost: { amount: '1000', currency: 'USD' } };
    renderManagedAgentsPage('sessions');
    const row = (await screen.findByText('Session one')).closest('tr')!;
    fireEvent.click(within(row).getByRole('button', { name: 'More actions' }));
    fireEvent.click(await screen.findByRole('menuitem', { name: 'Edit session' }));
    const dialog = await screen.findByRole('dialog', { name: 'Edit session' });
    const budget = within(dialog).getByLabelText(/Budget/);
    fireEvent.change(budget, { target: { value: '8' } });
    fireEvent.change(budget, { target: { value: '10.00' } });
    expect((within(dialog).getByRole('button', { name: 'Save' }) as HTMLButtonElement).disabled).toBe(true);
    fireEvent.change(within(dialog).getByLabelText(/Title/), { target: { value: 'New title' } });
    await act(async () => fireEvent.submit(dialog.querySelector('form')!));
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    const request = api.requests.find(({ method, url }) => method === 'POST' && url.startsWith('/v1/sessions/'));
    expect(request?.body).toEqual({ title: 'New title' });
  });

  test.each([
    ['agent update must be an object', '会话创建后，只能修改 Agent 的工具和 MCP 服务器配置。'],
    ['session must be idle to update the agent', '请在会话空闲时修改 Agent 配置。'],
  ])('keeps the title draft and localizes a rejected session edit in Chinese: %s', async (detail, translated) => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions');
    mockManagedResourceApi();
    const baseFetch = globalThis.fetch;
    globalThis.fetch = (input, init) => {
      if (requestUrl(input).includes('/v1/sessions/sesn_one123456?') && requestMethod(input, init) === 'POST') {
        return Promise.resolve(
          Response.json({ error: { type: 'invalid_request_error', message: detail } }, { status: 400 }),
        );
      }
      return baseFetch(input, init);
    };
    renderManagedAgentsPage('sessions', 'zh-CN');
    const row = (await screen.findByText('Session one')).closest('tr')!;
    fireEvent.click(within(row).getByRole('button', { name: '更多操作' }));
    fireEvent.click(await screen.findByRole('menuitem', { name: '编辑会话' }));
    const dialog = await screen.findByRole('dialog', { name: '编辑会话' });
    const title = within(dialog).getByLabelText(/标题/);
    fireEvent.change(title, { target: { value: '新标题' } });
    await act(async () => fireEvent.submit(dialog.querySelector('form')!));
    expect(await within(dialog).findByText(translated)).toBeTruthy();
    expect(within(dialog).queryByText(detail)).toBeNull();
    expect(within(dialog).getByDisplayValue('新标题')).toBeTruthy();
  });

  test('disables editing on a terminated session before archival', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions');
    const api = mockManagedResourceApi();
    api.resources.sessions[0].status = 'terminated';
    renderManagedAgentsPage('sessions');
    fireEvent.click(await screen.findByRole('combobox', { name: 'Status Active' }));
    fireEvent.click(screen.getByRole('option', { name: 'Terminated' }));
    fireEvent.click(await screen.findByRole('button', { name: 'More actions' }));
    expect((await screen.findByRole('menuitem', { name: 'Edit session' })).getAttribute('aria-disabled')).toBe('true');
  });

  test('synchronizes exact session ID results after editing, archiving, and deleting', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions');
    const api = mockManagedResourceApi();
    appendRowPastPage(api.resources.sessions, (index, hidden) => ({
      ...api.resources.sessions[0],
      id: `sesn_mutation${index}`,
      vault_ids: [],
      resources: [],
      title: hidden ? 'Remote mutation session' : `Session mutation ${index}`,
    }));
    const remote = api.resources.sessions.at(-1)!;
    renderManagedAgentsPage('sessions');
    await screen.findByText('Session one');
    fireEvent.change(screen.getByRole('searchbox'), { target: { value: remote.id } });
    await screen.findByText(remote.title);
    fireEvent.click(screen.getByRole('button', { name: 'More actions' }));
    fireEvent.click(screen.getByRole('menuitem', { name: 'Edit session' }));
    const dialog = await screen.findByRole('dialog', { name: 'Edit session' });
    fireEvent.change(within(dialog).getByLabelText(/Title/), { target: { value: 'Updated remote session' } });
    await waitFor(() =>
      expect((within(dialog).getByRole('button', { name: 'Save' }) as HTMLButtonElement).disabled).toBe(false),
    );
    await act(async () => fireEvent.submit(dialog.querySelector('form')!));
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    expect(await screen.findByText('Updated remote session')).toBeTruthy();
    expect(screen.queryByText(remote.title)).toBeNull();
    expect(api.resources.sessions.at(-1)!.title).toBe('Updated remote session');
    fireEvent.click(screen.getByRole('button', { name: 'More actions' }));
    fireEvent.click(await screen.findByRole('menuitem', { name: 'Archive session' }));
    const archiveConfirmation = await screen.findByRole('alertdialog');
    await act(async () => fireEvent.click(within(archiveConfirmation).getByRole('button', { name: 'Archive' })));
    expect(await screen.findByText('Archived')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'More actions' }));
    expect(screen.getByRole('menuitem', { name: 'Edit session' }).getAttribute('aria-disabled')).toBe('true');
    expect(screen.getByRole('menuitem', { name: 'Archive session' }).getAttribute('aria-disabled')).toBe('true');
    expect(screen.getByRole('menuitem', { name: 'View session' })).toBeTruthy();
    fireEvent.click(screen.getByRole('menuitem', { name: 'Delete session' }));
    const confirmation = await screen.findByRole('alertdialog');
    await act(async () => fireEvent.click(within(confirmation).getByRole('button', { name: 'Delete' })));
    await waitFor(() => expect(screen.queryByText('Updated remote session')).toBeNull());
    expect(await screen.findByText('No matching sessions')).toBeTruthy();
    expect((screen.getByRole('searchbox') as HTMLInputElement).value).toBe(remote.id);
  });

  test('resets the session list filters from an empty search result', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions');
    mockManagedResourceApi();
    renderManagedAgentsPage('sessions');
    await screen.findByText('Session one');
    fireEvent.change(screen.getByRole('searchbox'), { target: { value: 'no matching title' } });
    expect(screen.getByText('No matching sessions')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Reset filters' }));
    expect(await screen.findByText('Session one')).toBeTruthy();
    expect((screen.getByRole('searchbox') as HTMLInputElement).value).toBe('');
  });

  test('keeps session creation open and submits only once while the request is pending', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions');
    mockManagedResourceApi();
    let resolveSubmit: () => void = () => {};
    const pending = new Promise<void>((resolve) => {
      resolveSubmit = resolve;
    });
    const onSubmit = mock(async () => pending);
    const onClose = mock(() => {});
    render(<SessionCreateDialog title="Create session" workspaceId="default" onSubmit={onSubmit} onClose={onClose} />);
    const dialog = screen.getByRole('dialog', { name: 'Create session' });
    await waitFor(() =>
      expect((within(dialog).getByRole('button', { name: 'Create session' }) as HTMLButtonElement).disabled).toBe(
        false,
      ),
    );
    const titleInput = within(dialog).getByLabelText(/Title/);
    expect(titleInput.getAttribute('maxlength')).toBeNull();
    fireEvent.change(titleInput, { target: { value: '🐥'.repeat(501) } });
    expect(titleInput.getAttribute('aria-invalid')).toBe('true');
    expect((within(dialog).getByRole('button', { name: 'Create session' }) as HTMLButtonElement).disabled).toBe(true);
    fireEvent.change(titleInput, { target: { value: '🐥'.repeat(300) } });
    expect(
      within(dialog)
        .getByRole('link', { name: /Manage environments/ })
        .getAttribute('target'),
    ).toBe('_blank');
    const form = within(dialog).getByTestId('session-create-form');
    fireEvent.submit(form);
    fireEvent.submit(form);
    expect(onSubmit).toHaveBeenCalledTimes(1);
    expect((within(dialog).getByRole('button', { name: 'Close' }) as HTMLButtonElement).disabled).toBe(true);
    fireEvent.click(within(dialog).getByRole('button', { name: 'Close' }));
    expect(onClose).not.toHaveBeenCalled();
    resolveSubmit();
    await waitFor(() => expect(within(dialog).getByRole('button', { name: 'Create session' })).toBeTruthy());
  });

  test('previews a session in a sheet and opens its conversation without changing the list on preview', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions');
    const api = mockManagedResourceApi();
    renderManagedAgentsPage('sessions');
    await screen.findByText('Session one');
    fireEvent.click(screen.getAllByRole('button', { name: 'Quick view' })[0]);
    const preview = await screen.findByRole('dialog', { name: 'Session one' });
    expect(window.location.pathname).toBe('/workspaces/default/sessions');
    expect(within(preview).getByRole('heading', { name: 'Conversation preview' })).toBeTruthy();
    await within(preview).findByText('你好，世界');
    expect(within(preview).getByRole('button', { name: `Copy ${api.resources.sessions[0].id}` }).textContent).toContain(
      api.resources.sessions[0].id,
    );
    fireEvent.click(within(preview).getByRole('button', { name: 'Open conversation' }));
    await waitFor(() =>
      expect(window.location.pathname).toBe(`/workspaces/default/sessions/${api.resources.sessions[0].id}`),
    );
    expect(new URLSearchParams(window.location.search).get('interactive')).toBe('true');
    expect(screen.queryByRole('dialog')).toBeNull();
  });

  test('opens the created session detail after the list create succeeds', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions');
    mockManagedResourceApi();
    renderManagedAgentsPage('sessions');

    expect(await screen.findByRole('heading', { name: 'Sessions' })).toBeTruthy();
    expect(await screen.findByText('Session one')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Create session' }));
    const dialog = screen.getByRole('dialog', { name: 'Create session' });
    fireEvent.change(within(dialog).getByLabelText(/Title/), { target: { value: 'Opened session' } });
    await waitFor(() =>
      expect(within(dialog).getByRole('combobox', { name: 'Agent' }).textContent).toContain('Option agent'),
    );
    fireEvent.click(within(dialog).getByRole('button', { name: 'Create session' }));

    await waitFor(() => expect(window.location.pathname).toBe('/workspaces/default/sessions/sesn_created123456'));
    expect(new URLSearchParams(window.location.search).get('interactive')).toBe('true');
    expect(screen.queryByRole('dialog', { name: 'Create session' })).toBeNull();
    expect(screen.queryByRole('heading', { name: 'Sessions' })).toBeNull();
    expect(await screen.findByRole('heading', { name: 'Opened session' })).toBeTruthy();
  });

  test('creates a session with selected agent and environment references', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions');
    const api = mockManagedResourceApi();
    renderManagedAgentsPage('sessions');

    expect(await screen.findByText('Session one')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Create session' }));

    const dialog = screen.getByRole('dialog', { name: 'Create session' });
    fireEvent.change(within(dialog).getByLabelText(/Title/), { target: { value: 'Console session' } });
    expect(within(dialog).getByText('Mount files, Git repositories, or memory stores into the session.')).toBeTruthy();
    fireEvent.click(within(dialog).getByRole('button', { name: 'Add resource' }));
    fireEvent.click(screen.getByRole('menuitem', { name: 'File' }));
    const createSessionButton = within(dialog).getByRole('button', { name: 'Create session' });
    const fileIdInput = within(dialog).getByRole('combobox', { name: 'File ID' });
    const mountPathInput = within(dialog).getByLabelText('Mount path (optional)');
    expect(fileIdInput.hasAttribute('required')).toBe(true);
    expect(mountPathInput.hasAttribute('required')).toBe(false);
    expect(within(dialog).getByText('/mnt/session/uploads/').classList.contains('text-foreground')).toBe(true);
    expect(createSessionButton.hasAttribute('disabled')).toBe(true);

    await waitFor(() =>
      expect(api.requests.some((request) => request.url === '/v1/files?beta=true&limit=1000')).toBe(true),
    );
    fireEvent.keyDown(fileIdInput, { key: 'ArrowDown' });
    expect(await screen.findByRole('option', { name: 'input.txt (108 B)' })).toBeTruthy();
    expect(screen.getByRole('option', { name: 'image.png (251 KB)' })).toBeTruthy();
    expect(screen.getByRole('option', { name: 'NL2SQL report.md (30 KB)' })).toBeTruthy();
    expect(fileIdInput.classList.contains('pl-3')).toBe(true);
    expect(fileIdInput.closest('[data-slot="card"]')?.classList.contains('mx-px')).toBe(true);
    expect(fileIdInput.closest('[data-slot="input-group"]')?.hasAttribute('data-popup-open')).toBe(true);
    expect(document.querySelector('[data-slot="combobox-empty"]')?.classList.contains('empty:p-0')).toBe(true);
    fireEvent.change(fileIdInput, { target: { value: 'file_image' } });
    expect(screen.getByRole('option', { name: 'image.png (251 KB)' })).toBeTruthy();
    expect(screen.queryByRole('option', { name: 'input.txt (108 B)' })).toBeNull();
    fireEvent.change(fileIdInput, { target: { value: 'input' } });
    fireEvent.click(await screen.findByRole('option', { name: 'input.txt (108 B)' }));
    expect(mountPathInput.getAttribute('placeholder')).toBe('input.txt');
    await waitFor(() =>
      expect(within(dialog).getByRole('combobox', { name: 'Agent' }).textContent).toContain('Option agent'),
    );
    await selectManagedComboboxOption(dialog, 'Environment', 'Option environment');
    expect(createSessionButton.hasAttribute('disabled')).toBe(false);
    fireEvent.change(mountPathInput, {
      target: { value: '/workspace/input.txt' },
    });
    expect(createSessionButton.hasAttribute('disabled')).toBe(true);

    fireEvent.change(mountPathInput, {
      target: { value: 'input.txt' },
    });
    expect(createSessionButton.hasAttribute('disabled')).toBe(false);
    fireEvent.change(mountPathInput, { target: { value: '   ' } });
    expect(mountPathInput.getAttribute('aria-invalid')).toBe('false');
    expect(createSessionButton.hasAttribute('disabled')).toBe(false);
    expect(within(dialog).getByText('Files are mounted in the container under /mnt/session/uploads/.')).toBeTruthy();
    expect(within(dialog).getByRole('link', { name: 'Manage files' }).getAttribute('href')).toBe(
      '/workspaces/default/files',
    );
    expect(within(dialog).getByRole('combobox', { name: 'Environment' }).textContent).toContain('Option environment');

    fireEvent.click(within(dialog).getByRole('button', { name: 'Create session' }));

    await waitFor(() =>
      expect(
        api.requests.some((request) => request.url === '/v1/sessions?beta=true' && request.method === 'POST'),
      ).toBe(true),
    );
    const createRequest = api.requests.find(
      (request) => request.url === '/v1/sessions?beta=true' && request.method === 'POST',
    );
    expect(createRequest?.body?.title).toBe('Console session');
    expect(createRequest?.body?.agent).toBe('agent_option123456');
    expect(createRequest?.body?.environment_id).toBe('env_option123456');
    expect(createRequest?.body?.resources).toEqual([
      {
        type: 'file',
        file_id: 'file_input123456',
      },
    ]);
    expect(createRequest?.headers['x-workspace-id']).toBe('default');
  });

  test('creates a session with CMA-style vault picker and credential summary', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions');
    const api = mockManagedResourceApi();
    renderManagedAgentsPage('sessions');

    expect(await screen.findByText('Session one')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Create session' }));

    const dialog = screen.getByRole('dialog', { name: 'Create session' });
    await waitFor(() =>
      expect(within(dialog).getByRole('combobox', { name: 'Agent' }).textContent).toContain('Option agent'),
    );
    expect(api.requests.some((request) => /\/v1\/vaults\/[^/?]+\/credentials\?beta=true/.test(request.url))).toBe(
      false,
    );
    expect(
      within(dialog)
        .getByRole('link', { name: /Manage credential vaults/ })
        .getAttribute('href'),
    ).toBe('/workspaces/default/vaults');
    expect(within(dialog).getByRole('combobox', { name: /Credential vaults/ }).textContent).toContain('Add vault');
    await selectManagedComboboxOption(dialog, /Credential vaults/, /Vault one/);
    await waitFor(() =>
      expect(api.requests.some((request) => /\/v1\/vaults\/[^/?]+\/credentials\?beta=true/.test(request.url))).toBe(
        true,
      ),
    );
    expect(await screen.findByText('Vault credential one')).toBeTruthy();
    expect(within(dialog).getByRole('button', { name: 'Remove Vault one' })).toBeTruthy();
    const createButton = within(dialog).getByRole('button', { name: 'Create session' });
    expect(createButton.hasAttribute('disabled')).toBe(true);
    const vaultAck = within(dialog).getByRole('checkbox', {
      name: /I own or am authorized to use this vault/,
    });
    expect(within(dialog).getByText(/I understand this means this agent can assume the identity/)).toBeTruthy();
    fireEvent.click(vaultAck);
    await waitFor(() => expect(createButton.hasAttribute('disabled')).toBe(false));

    fireEvent.click(createButton);
    await waitFor(() =>
      expect(
        api.requests.some((request) => request.url === '/v1/sessions?beta=true' && request.method === 'POST'),
      ).toBe(true),
    );
    const createRequest = api.requests.find(
      (request) => request.url === '/v1/sessions?beta=true' && request.method === 'POST',
    );
    expect(createRequest?.body?.vault_ids).toEqual(['vlt_one123456']);
  });

  test('resets vault authorization when the selected vault set changes', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions');
    mockManagedResourceApi();
    renderManagedAgentsPage('sessions');

    expect(await screen.findByText('Session one')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Create session' }));

    const dialog = screen.getByRole('dialog', { name: 'Create session' });
    await waitFor(() =>
      expect(within(dialog).getByRole('combobox', { name: 'Agent' }).textContent).toContain('Option agent'),
    );
    await selectManagedComboboxOption(dialog, /Credential vaults/, /Vault one/);
    const createButton = within(dialog).getByRole('button', { name: 'Create session' });
    const vaultAck = within(dialog).getByRole('checkbox', {
      name: /I own or am authorized to use this vault/,
    });
    fireEvent.click(vaultAck);
    await waitFor(() => expect(createButton.hasAttribute('disabled')).toBe(false));
    expect((vaultAck as HTMLButtonElement).getAttribute('aria-checked') ?? vaultAck.getAttribute('data-state')).toMatch(
      /true|checked/,
    );

    await selectManagedComboboxOption(dialog, /Credential vaults/, /Vault two/);
    await waitFor(() => expect(createButton.hasAttribute('disabled')).toBe(true));
    expect((vaultAck as HTMLButtonElement).getAttribute('aria-checked') ?? vaultAck.getAttribute('data-state')).toMatch(
      /false|unchecked/,
    );
    expect(within(dialog).getByRole('button', { name: 'Remove Vault one' })).toBeTruthy();
    expect(within(dialog).getByRole('button', { name: 'Remove Vault two' })).toBeTruthy();
  });

  test('validates graphical and custom schedules before submitting the cron payload', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/deployments');
    const api = mockManagedResourceApi();
    render(<ManagedAgentsPage section="deployments" />);
    await screen.findByText('Deployment one');
    fireEvent.click(screen.getByRole('button', { name: 'Create deployment' }));
    const dialog = screen.getByRole('dialog', { name: 'Create deployment' });
    fireEvent.change(within(dialog).getByLabelText('Name'), { target: { value: 'Scheduled triage' } });
    await selectManagedComboboxOption(dialog, 'Agent', 'Option agent');
    await selectManagedComboboxOption(dialog, 'Environment', 'Option environment');
    fireEvent.change(within(dialog).getByLabelText('Initial message'), { target: { value: 'Summarize tickets.' } });
    fireEvent.click(within(dialog).getByRole('tab', { name: 'Scheduled' }));
    expect(within(dialog).getByText('Next 5 runs')).toBeTruthy();
    expect(dialog.querySelectorAll('time')).toHaveLength(5);
    await selectManagedComboboxOption(dialog, 'Frequency', 'Weekly');
    await selectManagedComboboxOption(dialog, 'On', 'Friday');
    fireEvent.click(within(dialog).getByLabelText('At'));
    const timePicker = await screen.findByRole('dialog', { name: 'Choose time' });
    await selectManagedComboboxOption(timePicker, 'Hour (24h)', '16');
    await selectManagedComboboxOption(timePicker, 'Minute', '30');
    fireEvent.click(within(timePicker).getByRole('button', { name: 'Done' }));
    expect(within(dialog).getByText('30 16 * * 5')).toBeTruthy();
    fireEvent.click(within(dialog).getByRole('button', { name: 'Edit cron' }));
    fireEvent.change(within(dialog).getByLabelText('Cron expression'), { target: { value: 'invalid' } });
    expect(within(dialog).getByRole('alert').textContent).toContain('five-field');
    expect(within(dialog).getByRole('button', { name: 'Create deployment' }).hasAttribute('disabled')).toBe(true);
    fireEvent.change(within(dialog).getByLabelText('Cron expression'), { target: { value: '*/15 9-17 * * 1-5' } });
    fireEvent.click(within(dialog).getByRole('tab', { name: 'Manual' }));
    fireEvent.click(within(dialog).getByRole('tab', { name: 'Scheduled' }));
    expect(within(dialog).getByLabelText('Cron expression').getAttribute('value')).toBe('*/15 9-17 * * 1-5');
    fireEvent.click(within(dialog).getByRole('button', { name: 'Create deployment' }));
    await waitFor(() =>
      expect(
        api.requests.some((request) => request.url === '/v1/deployments?beta=true' && request.method === 'POST'),
      ).toBe(true),
    );
    const request = api.requests.find(
      (request) => request.url === '/v1/deployments?beta=true' && request.method === 'POST',
    );
    expect(request?.body?.schedule).toEqual({
      type: 'cron',
      expression: '*/15 9-17 * * 1-5',
      timezone: Intl.DateTimeFormat().resolvedOptions().timeZone,
    });
  });

  test('renders the official-style create deployment dialog and submits deployment payload', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/deployments');
    const api = mockManagedResourceApi();
    render(<ManagedAgentsPage section="deployments" />);

    expect(await screen.findByText('Deployment one')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Create deployment' }));

    const dialog = screen.getByRole('dialog', { name: 'Create deployment' });
    expect(dialog.dataset.slot).toBe('dialog-content');
    expect(dialog.className.includes('bg-secondary')).toBe(false);
    expect(dialog.className.includes('bg-popover')).toBe(true);
    expect(within(dialog).queryByText('Deploy an agent with a trigger, environment, and credentials.')).toBeNull();
    expect(within(dialog).queryByLabelText('Description')).toBeNull();
    expect(within(dialog).getByRole('button', { name: 'Cancel' }).hasAttribute('disabled')).toBe(false);
    expect(within(dialog).getByRole('link', { name: 'Manage agents (opens in new tab)' }).getAttribute('href')).toBe(
      '/workspaces/default/agents',
    );
    expect(within(dialog).queryByRole('button', { name: 'Resource' })).toBeNull();

    await waitFor(() =>
      expect(within(dialog).getByRole('combobox', { name: 'Agent' }).textContent).toContain('Select an agent'),
    );

    fireEvent.change(within(dialog).getByLabelText('Name'), { target: { value: 'Nightly inbox triage' } });
    await selectManagedComboboxOption(dialog, 'Agent', 'Option agent');
    fireEvent.change(within(dialog).getByLabelText('Initial message'), {
      target: { value: 'Summarize support tickets.' },
    });
    await selectManagedComboboxOption(dialog, 'Environment', 'Option environment');
    await selectManagedComboboxOption(dialog, /Credential vaults/, /Vault one/);
    await addMemoryStoreResource(dialog, 'Memory one');
    expect(within(dialog).getByRole('tab', { name: 'Manual' }).getAttribute('aria-selected')).toBe('true');
    fireEvent.click(within(dialog).getByRole('button', { name: 'Create deployment' }));

    await waitFor(() =>
      expect(
        api.requests.some((request) => request.url === '/v1/deployments?beta=true' && request.method === 'POST'),
      ).toBe(true),
    );
    const createRequest = api.requests.find(
      (request) => request.url === '/v1/deployments?beta=true' && request.method === 'POST',
    );
    expect(createRequest?.body?.name).toBe('Nightly inbox triage');
    expect(createRequest?.body?.agent).toBe('agent_option123456');
    expect(createRequest?.body?.environment_id).toBe('env_option123456');
    expect(createRequest?.body?.vault_ids).toEqual(['vlt_one123456']);
    expect(createRequest?.body?.resources).toEqual([
      { type: 'memory_store', memory_store_id: 'memstore_one123456', access: 'read_write' },
    ]);
    expect(createRequest?.body?.initial_events).toEqual([
      {
        type: 'user.message',
        content: [{ type: 'text', text: 'Summarize support tickets.' }],
      },
    ]);
    expect(createRequest?.body?.schedule).toBeNull();
  });

  test('blocks session submit when memory instructions exceed 4096 code points', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions');
    const api = mockManagedResourceApi();
    renderManagedAgentsPage('sessions');

    expect(await screen.findByText('Session one')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Create session' }));
    const dialog = screen.getByRole('dialog', { name: 'Create session' });
    await waitFor(() =>
      expect(within(dialog).getByRole('combobox', { name: 'Agent' }).textContent).toContain('Option agent'),
    );
    await addMemoryStoreResource(dialog, 'Memory one');
    fireEvent.change(within(dialog).getByLabelText('Instructions (optional)'), { target: { value: 'a'.repeat(4097) } });
    expect((within(dialog).getByRole('button', { name: 'Create session' }) as HTMLButtonElement).disabled).toBe(true);
    fireEvent.click(within(dialog).getByRole('button', { name: 'Create session' }));
    expect(api.requests.some((request) => request.url === '/v1/sessions?beta=true' && request.method === 'POST')).toBe(
      false,
    );
  });

  test('creates a session with a read/write memory store and instructions', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions');
    const api = mockManagedResourceApi();
    renderManagedAgentsPage('sessions');

    expect(await screen.findByText('Session one')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Create session' }));
    const dialog = screen.getByRole('dialog', { name: 'Create session' });
    fireEvent.change(within(dialog).getByLabelText(/Title/), { target: { value: 'Memory session' } });
    await waitFor(() =>
      expect(within(dialog).getByRole('combobox', { name: 'Agent' }).textContent).toContain('Option agent'),
    );
    await addMemoryStoreResource(dialog, 'Memory one');
    fireEvent.change(within(dialog).getByLabelText('Instructions (optional)'), { target: { value: '有新偏好就更新' } });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Create session' }));

    await waitFor(() =>
      expect(
        api.requests.some((request) => request.url === '/v1/sessions?beta=true' && request.method === 'POST'),
      ).toBe(true),
    );
    const createRequest = api.requests.find(
      (request) => request.url === '/v1/sessions?beta=true' && request.method === 'POST',
    );
    expect(createRequest?.body?.resources).toEqual([
      {
        type: 'memory_store',
        memory_store_id: 'memstore_one123456',
        access: 'read_write',
        instructions: '有新偏好就更新',
      },
    ]);
    expect(JSON.stringify(createRequest?.body?.resources)).not.toContain('mount_path');
  });

  test('submits exactly 500 instruction code points and read-only access on a deployment', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/deployments');
    const api = mockManagedResourceApi();
    render(<ManagedAgentsPage section="deployments" />);

    expect(await screen.findByText('Deployment one')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Create deployment' }));
    const dialog = screen.getByRole('dialog', { name: 'Create deployment' });
    fireEvent.change(within(dialog).getByLabelText('Name'), { target: { value: 'Memory deployment' } });
    await selectManagedComboboxOption(dialog, 'Agent', 'Option agent');
    fireEvent.change(within(dialog).getByLabelText('Initial message'), { target: { value: 'Run with memory.' } });
    await selectManagedComboboxOption(dialog, 'Environment', 'Option environment');
    await addMemoryStoreResource(dialog, 'Memory one');
    fireEvent.click(within(dialog).getByRole('tab', { name: 'Manual' }));
    const instructions = 'a'.repeat(4096);
    fireEvent.change(within(dialog).getByLabelText('Instructions (optional)'), { target: { value: instructions } });
    await selectManagedComboboxOption(dialog, 'Access', 'Read only');
    fireEvent.click(within(dialog).getByRole('button', { name: 'Create deployment' }));

    await waitFor(() =>
      expect(
        api.requests.some((request) => request.url === '/v1/deployments?beta=true' && request.method === 'POST'),
      ).toBe(true),
    );
    const createRequest = api.requests.find(
      (request) => request.url === '/v1/deployments?beta=true' && request.method === 'POST',
    );
    expect(createRequest?.body?.resources).toEqual([
      {
        type: 'memory_store',
        memory_store_id: 'memstore_one123456',
        access: 'read_only',
        instructions,
      },
    ]);
  });

  test('creates a deployment without memory resources when no store is selected', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/deployments');
    const api = mockManagedResourceApi();
    render(<ManagedAgentsPage section="deployments" />);

    expect(await screen.findByText('Deployment one')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Create deployment' }));
    const dialog = screen.getByRole('dialog', { name: 'Create deployment' });
    fireEvent.change(within(dialog).getByLabelText('Name'), { target: { value: 'No memory deployment' } });
    await selectManagedComboboxOption(dialog, 'Agent', 'Option agent');
    fireEvent.change(within(dialog).getByLabelText('Initial message'), { target: { value: 'No store attached.' } });
    await selectManagedComboboxOption(dialog, 'Environment', 'Option environment');
    fireEvent.click(within(dialog).getByRole('tab', { name: 'Manual' }));
    fireEvent.click(within(dialog).getByRole('button', { name: 'Create deployment' }));

    await waitFor(() =>
      expect(
        api.requests.some((request) => request.url === '/v1/deployments?beta=true' && request.method === 'POST'),
      ).toBe(true),
    );
    const createRequest = api.requests.find(
      (request) => request.url === '/v1/deployments?beta=true' && request.method === 'POST',
    );
    expect(createRequest?.body?.resources).toEqual([]);
  });

  test('does not write back server memory fields when saving an edited deployment', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/deployments/dep_one123456');
    const api = mockManagedResourceApi();
    api.resources.deployments[0] = {
      ...api.resources.deployments[0],
      initial_events: [{ type: 'user.message', content: [{ type: 'text', text: 'Summarize updates.' }] }],
      resources: [
        {
          type: 'memory_store',
          memory_store_id: 'memstore_one123456',
          access: 'read_write',
          instructions: 'keep',
          mount_path: '/mnt/memory/user-preferences',
          name: 'snapshot name',
          description: 'snapshot description',
        },
      ],
    };
    render(<ManagedAgentsPage section="deployments" />);

    expect(await screen.findByRole('heading', { name: 'Deployment one' })).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Edit' }));
    const dialog = await screen.findByRole('dialog', { name: 'Edit deployment' });
    const save = within(dialog).getByRole('button', { name: 'Save changes' });
    await waitFor(() => expect(save.hasAttribute('disabled')).toBe(false));
    fireEvent.click(save);

    await waitFor(() =>
      expect(
        api.requests.some(
          (request) => request.url === '/v1/deployments/dep_one123456?beta=true' && request.method === 'POST',
        ),
      ).toBe(true),
    );
    const updateRequest = api.requests.find(
      (request) => request.url === '/v1/deployments/dep_one123456?beta=true' && request.method === 'POST',
    );
    expect(updateRequest?.body).not.toHaveProperty('resources');
  });

  test('hides platform MEMORY.md from the memory store tree', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/memory-stores/memstore_one123456?memory=mem_one123456');
    const api = mockManagedResourceApi();
    api.resources.memories.unshift({
      id: 'mem_platform123456',
      content: 'platform policy',
      content_sha256: 'memory-hash-platform',
      content_size_bytes: 15,
      created_at: new Date().toISOString(),
      memory_store_id: 'memstore_one123456',
      memory_version_id: 'memver_platform123456',
      path: '/MEMORY.md',
      type: 'memory',
      updated_at: new Date().toISOString(),
    });
    render(<ManagedAgentsPage section="memory-stores" />);

    expect(await screen.findByRole('heading', { name: 'Memory one' })).toBeTruthy();
    expect(await screen.findByRole('heading', { name: '/project/brief.md' })).toBeTruthy();
    expect(screen.queryByText('MEMORY.md')).toBeNull();
    expect(screen.queryByRole('button', { name: /MEMORY\.md/ })).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Add memory' }));
    const dialog = screen.getByRole('dialog', { name: 'Add memory' });
    fireEvent.change(within(dialog).getByLabelText('Path'), { target: { value: '/MEMORY.md' } });
    fireEvent.change(within(dialog).getByLabelText('Content'), { target: { value: 'should not submit' } });
    expect((within(dialog).getByRole('button', { name: 'Add memory' }) as HTMLButtonElement).disabled).toBe(true);
  });

  test('opens deployment agent and status filters and refetches the list with the selected values', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/deployments');
    const api = mockManagedResourceApi();
    const now = new Date().toISOString();
    api.resources.agents.push({
      ...serverAgent,
      archived_at: null,
      created_at: now,
      description: null,
      mcp_servers: [],
      metadata: {},
      multiagent: null,
      skills: [],
      system: null,
      tools: [],
      updated_at: now,
      version: 1,
    });
    api.resources.deployments.push(
      {
        id: 'dep_paused123456',
        agent: { type: 'agent', id: 'agent_server123456', version: 1 },
        agent_id: 'agent_server123456',
        archived_at: null,
        created_at: now,
        description: 'Paused deployment',
        environment_id: 'env_option123456',
        name: 'Paused deployment',
        paused_reason: { type: 'manual' },
        schedule: null,
        status: 'paused',
        type: 'deployment',
        updated_at: now,
        vault_ids: [],
      },
      {
        id: 'dep_archived123456',
        agent: { type: 'agent', id: 'agent_option123456', version: 1 },
        agent_id: 'agent_option123456',
        archived_at: now,
        created_at: now,
        description: 'Archived deployment',
        environment_id: 'env_option123456',
        name: 'Archived deployment',
        paused_reason: null,
        schedule: null,
        status: 'active',
        type: 'deployment',
        updated_at: now,
        vault_ids: [],
      },
    );

    render(<ManagedAgentsPage section="deployments" />);

    expect(await screen.findByText('Deployment one')).toBeTruthy();
    expect(await screen.findByText('Paused deployment')).toBeTruthy();
    expect(await screen.findByText('Archived deployment')).toBeTruthy();
    expect(
      api.requests.some(
        (request) =>
          request.url === `/v1/deployments?beta=true&limit=${managedEntityListLimit}&include_archived=true` &&
          request.method === 'GET',
      ),
    ).toBe(true);

    fireEvent.click(screen.getByRole('combobox', { name: 'Status All' }));
    fireEvent.click(screen.getByRole('option', { name: 'Paused' }));

    await waitFor(() => {
      const latestRequest = api.requests
        .filter((request) => request.url.startsWith('/v1/deployments?') && request.method === 'GET')
        .at(-1);
      expect(latestRequest).toBeTruthy();
      const params = new URL(latestRequest!.url, 'https://oma.duck.ai').searchParams;
      expect(params.get('status')).toBe('paused');
      expect(params.get('include_archived')).toBeNull();
    });
    expect(await screen.findByText('Paused deployment')).toBeTruthy();
    expect(screen.queryByText('Deployment one')).toBeNull();
    expect(screen.queryByText('Archived deployment')).toBeNull();

    fireEvent.click(screen.getByRole('combobox', { name: 'Status Paused' }));
    fireEvent.click(screen.getByRole('option', { name: 'All' }));

    await waitFor(() => {
      const latestRequest = api.requests
        .filter((request) => request.url.startsWith('/v1/deployments?') && request.method === 'GET')
        .at(-1);
      expect(latestRequest).toBeTruthy();
      const params = new URL(latestRequest!.url, 'https://oma.duck.ai').searchParams;
      expect(params.get('status')).toBeNull();
      expect(params.get('include_archived')).toBe('true');
    });

    fireEvent.click(screen.getByRole('combobox', { name: 'Agent All' }));
    fireEvent.click(await screen.findByRole('option', { name: 'Server agent' }));

    await waitFor(() => {
      const latestRequest = api.requests
        .filter((request) => request.url.startsWith('/v1/deployments?') && request.method === 'GET')
        .at(-1);
      expect(latestRequest).toBeTruthy();
      const params = new URL(latestRequest!.url, 'https://oma.duck.ai').searchParams;
      expect(params.get('agent_id')).toBe('agent_server123456');
      expect(params.get('include_archived')).toBe('true');
    });
    expect(await screen.findByText('Paused deployment')).toBeTruthy();
    expect(screen.queryByText('Deployment one')).toBeNull();
    expect(screen.queryByText('Archived deployment')).toBeNull();
  });

  test('opens environment status filters and refetches the list with the selected values', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/environments');
    const api = mockManagedResourceApi();
    const archivedAt = new Date().toISOString();
    api.resources.environments.push({
      id: 'env_archived123456',
      archived_at: archivedAt,
      config: { type: 'cloud' },
      created_at: archivedAt,
      description: 'Archived environment',
      name: 'Archived environment',
      scope: 'workspace',
      state: 'archived',
      type: 'environment',
      updated_at: archivedAt,
    });

    renderManagedAgentsPage('environments');

    expect(await screen.findByText('Environment one')).toBeTruthy();
    expect(await screen.findByText('Archived environment')).toBeTruthy();
    await waitFor(() => {
      const latestRequest = api.requests
        .filter((request) => request.url.startsWith('/v1/environments?') && request.method === 'GET')
        .at(-1);
      expect(latestRequest).toBeTruthy();
      const params = new URL(latestRequest!.url, 'https://oma.duck.ai').searchParams;
      expect(params.get('include_archived')).toBe('true');
    });

    fireEvent.click(screen.getByRole('combobox', { name: 'Status All' }));
    const statusMenu = screen.getByRole('option', { name: 'All' }).closest('[data-slot="select-content"]');
    expect(statusMenu?.className).toContain('bg-popover');
    expect(statusMenu?.className.includes('bg-secondary')).toBe(false);
    expect(screen.getByRole('option', { name: 'All' })).toBeTruthy();
    expect(screen.getByRole('option', { name: 'Active' })).toBeTruthy();
    fireEvent.click(screen.getByRole('option', { name: 'Active' }));

    await waitFor(() => {
      const latestRequest = api.requests
        .filter((request) => request.url.startsWith('/v1/environments?') && request.method === 'GET')
        .at(-1);
      expect(latestRequest).toBeTruthy();
      const params = new URL(latestRequest!.url, 'https://oma.duck.ai').searchParams;
      expect(params.get('include_archived')).toBe('false');
    });
    expect(await screen.findByText('Environment one')).toBeTruthy();
    expect(screen.queryByText('Archived environment')).toBeNull();
  });

  test('uses shared popover chrome for deployment filters and row actions', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/deployments');
    mockManagedResourceApi();

    render(<ManagedAgentsPage section="deployments" />);

    expect(await screen.findByText('Deployment one')).toBeTruthy();

    fireEvent.click(screen.getByRole('combobox', { name: 'Status All' }));
    const filterMenu = screen.getByRole('option', { name: 'All' }).closest('[data-slot="select-content"]');
    expect(filterMenu?.className).toContain('bg-popover');
    expect(filterMenu?.className.includes('bg-secondary')).toBe(false);

    fireEvent.click(screen.getByRole('button', { name: 'More actions' }));
    const actionMenu = screen.getByRole('menuitem', { name: 'Copy ID' }).closest('[data-slot="dropdown-menu-content"]');
    expect(actionMenu?.className).toContain('bg-popover');
    expect(actionMenu?.className.includes('bg-secondary')).toBe(false);
  });

  test('opens session created, agent, deployment, and status filters and refetches the list with the selected values', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions');
    const api = mockManagedResourceApi();
    const archivedAt = new Date(Date.now() - 45 * 24 * 60 * 60 * 1000).toISOString();
    api.resources.agents.push(agentResponse(serverAgent));
    api.resources.sessions.push({
      id: 'sesn_server123456',
      agent: { type: 'agent', id: serverAgent.id, version: 1 },
      archived_at: archivedAt,
      created_at: archivedAt,
      deployment_id: 'dep_server123456',
      environment_id: 'env_option123456',
      status: 'terminated',
      title: 'Server session',
      type: 'session',
      updated_at: archivedAt,
      vault_ids: [],
    });

    renderManagedAgentsPage('sessions');

    expect(await screen.findByText('Session one')).toBeTruthy();
    expect(screen.getByRole('columnheader', { name: 'Updated' })).toBeTruthy();
    expect(screen.getByRole('combobox', { name: 'Created All time' })).toBeTruthy();
    expect(screen.getByRole('combobox', { name: 'Agent All' })).toBeTruthy();
    expect(screen.getByRole('combobox', { name: /deployment All/i })).toBeTruthy();
    expect(screen.getByRole('combobox', { name: 'Status Active' })).toBeTruthy();
    expect(screen.getByRole('combobox', { name: 'Sort Last updated' })).toBeTruthy();
    const isConsoleSessionList = (url: string) =>
      url.startsWith('/api/console/organizations/org_test/workspaces/default/sessions?');
    await waitFor(() => {
      const latestRequest = api.requests
        .filter((request) => isConsoleSessionList(request.url) && request.method === 'GET')
        .at(-1);
      expect(latestRequest).toBeTruthy();
      expect(sessionStatusValuesFromUrl(latestRequest!.url)).toEqual(['idle', 'rescheduling', 'running']);
      const params = new URL(latestRequest!.url, 'https://oma.duck.ai').searchParams;
      expect(params.get('include_archived')).toBe('false');
      expect(params.get('sort_by')).toBe('updated_at');
    });

    fireEvent.click(screen.getByRole('combobox', { name: 'Status Active' }));
    fireEvent.click(screen.getByRole('option', { name: 'Terminated' }));

    await waitFor(() => {
      const latestRequest = api.requests
        .filter((request) => isConsoleSessionList(request.url) && request.method === 'GET')
        .at(-1);
      expect(latestRequest).toBeTruthy();
      expect(sessionStatusValuesFromUrl(latestRequest!.url)).toEqual(['terminated']);
      expect(new URL(latestRequest!.url, 'https://oma.duck.ai').searchParams.get('include_archived')).toBe('true');
    });
    expect(await screen.findByText('Server session')).toBeTruthy();
    expect(screen.queryByText('Session one')).toBeNull();

    fireEvent.click(screen.getByRole('combobox', { name: 'Agent All' }));
    fireEvent.click(await screen.findByRole('option', { name: 'Server agent' }));

    await waitFor(() => {
      const latestRequest = api.requests
        .filter((request) => isConsoleSessionList(request.url) && request.method === 'GET')
        .at(-1);
      expect(latestRequest).toBeTruthy();
      const params = new URL(latestRequest!.url, 'https://oma.duck.ai').searchParams;
      expect(params.get('agent_id')).toBe('agent_server123456');
      expect(params.get('include_archived')).toBe('true');
    });

    fireEvent.click(screen.getByRole('combobox', { name: /deployment All/i }));
    fireEvent.click(screen.getByRole('option', { name: 'dep_server123456' }));

    await waitFor(() => {
      const latestRequest = api.requests
        .filter((request) => isConsoleSessionList(request.url) && request.method === 'GET')
        .at(-1);
      expect(latestRequest).toBeTruthy();
      const params = new URL(latestRequest!.url, 'https://oma.duck.ai').searchParams;
      expect(params.get('deployment_id')).toBe('dep_server123456');
    });

    fireEvent.click(screen.getByRole('combobox', { name: 'Created All time' }));
    fireEvent.click(screen.getByRole('option', { name: 'Last 30 days' }));

    await waitFor(() => {
      const latestRequest = api.requests
        .filter((request) => isConsoleSessionList(request.url) && request.method === 'GET')
        .at(-1);
      expect(latestRequest).toBeTruthy();
      const params = new URL(latestRequest!.url, 'https://oma.duck.ai').searchParams;
      expect(params.get('created_at[gte]')).toBeTruthy();
      expect(params.get('created_at[lte]')).toBeTruthy();
    });
    await waitFor(() => expect(screen.queryByText('Server session')).toBeNull());
  });

  test('defaults console sessions sort to updated_at and resets pagination when switching to created_at', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions');
    const api = mockManagedResourceApi();
    const baseTime = Date.now() - 2 * 60 * 60 * 1000;
    api.resources.sessions = Array.from({ length: 16 }, (_, index) => ({
      id: `sesn_sort_${String(index + 1).padStart(2, '0')}`,
      agent: { type: 'agent', id: 'agent_option123456', version: 1 },
      archived_at: null,
      created_at: new Date(baseTime + index * 60_000).toISOString(),
      environment_id: 'env_option123456',
      resources: [],
      status: 'idle',
      title: `Sorted session ${index + 1}`,
      type: 'session',
      updated_at: new Date(baseTime + (index === 0 ? 100 * 60_000 : index * 60_000)).toISOString(),
      vault_ids: [],
    }));

    renderManagedAgentsPage('sessions');

    expect(await screen.findByText('Sorted session 1')).toBeTruthy();
    const rowsBefore = screen.getAllByRole('row').slice(1);
    expect(rowsBefore[0]?.textContent).toContain('Sorted session 1');

    fireEvent.click(screen.getByRole('button', { name: 'Next page' }));
    await waitFor(() => {
      const latest = api.requests
        .filter(
          (request) =>
            request.url.startsWith('/api/console/organizations/org_test/workspaces/default/sessions?') &&
            request.method === 'GET',
        )
        .at(-1);
      expect(new URL(latest!.url, 'https://oma.duck.ai').searchParams.get('page')).toBeTruthy();
    });

    fireEvent.click(screen.getByRole('combobox', { name: 'Sort Last updated' }));
    fireEvent.click(screen.getByRole('option', { name: 'Created' }));

    await waitFor(() => {
      const latest = api.requests
        .filter(
          (request) =>
            request.url.startsWith('/api/console/organizations/org_test/workspaces/default/sessions?') &&
            request.method === 'GET',
        )
        .at(-1);
      const params = new URL(latest!.url, 'https://oma.duck.ai').searchParams;
      expect(params.get('sort_by')).toBe('created_at');
      expect(params.get('page')).toBeNull();
    });
    const rowsAfter = screen.getAllByRole('row').slice(1);
    expect(rowsAfter[0]?.textContent).toContain('Sorted session 16');
  });

  test('localizes session updated column and sort control in Chinese', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions');
    mockManagedResourceApi();
    renderManagedAgentsPage('sessions', 'zh-CN');

    expect(await screen.findByText('Session one')).toBeTruthy();
    expect(screen.getByRole('columnheader', { name: '创建时间' })).toBeTruthy();
    expect(screen.getByRole('columnheader', { name: '更新时间' })).toBeTruthy();
    expect(screen.getByRole('combobox', { name: '排序 更新时间' })).toBeTruthy();
    expect(screen.getByText(/分钟前$/)).toBeTruthy();
    expect(screen.getByText('刚刚')).toBeTruthy();
  });

  test('ignores a delayed delete refill response after switching session sort', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions');
    const api = mockManagedResourceApi();
    const baseTime = Date.now() - 2 * 60 * 60 * 1000;
    api.resources.sessions = Array.from({ length: 16 }, (_, index) => ({
      id: `sesn_race_${String(index + 1).padStart(2, '0')}`,
      agent: { type: 'agent', id: 'agent_option123456', version: 1 },
      archived_at: null,
      created_at: new Date(baseTime + index * 60_000).toISOString(),
      environment_id: 'env_option123456',
      resources: [],
      status: 'idle',
      title: `Race session ${index + 1}`,
      type: 'session',
      updated_at: new Date(baseTime + (index === 0 ? 100 * 60_000 : index * 60_000)).toISOString(),
      vault_ids: [],
    }));
    const baseFetch = globalThis.fetch;
    let deleted = false;
    let releaseStaleRefill: (() => void) | undefined;
    const seenConsolePages: Array<{ sortBy: string | null; page: string | null }> = [];
    globalThis.fetch = (input, init) => {
      const url = requestUrl(input);
      const method = requestMethod(input, init);
      if (url.startsWith('/v1/sessions/') && method === 'DELETE') {
        deleted = true;
        return baseFetch(input, init);
      }
      if (url.startsWith('/api/console/organizations/org_test/workspaces/default/sessions?') && method === 'GET') {
        const params = new URL(url, 'https://oma.duck.ai').searchParams;
        const sortBy = params.get('sort_by');
        seenConsolePages.push({ sortBy, page: params.get('page') });
        if (deleted && sortBy === 'updated_at' && !releaseStaleRefill) {
          return new Promise<Response>((resolve) => {
            releaseStaleRefill = () =>
              resolve(
                Response.json({
                  data: [
                    {
                      ...api.resources.sessions[0],
                      id: 'sesn_stale_refill',
                      title: 'Stale updated refill',
                    },
                  ],
                  next_page: 'updated_cursor_stale',
                }),
              );
          });
        }
        if (sortBy === 'created_at' && !params.get('page')) {
          return Promise.resolve(
            Response.json({
              data: [
                {
                  ...api.resources.sessions[api.resources.sessions.length - 1],
                  id: 'sesn_created_fresh',
                  title: 'Fresh created first',
                },
              ],
              next_page: 'created_cursor_fresh',
            }),
          );
        }
      }
      return baseFetch(input, init);
    };

    renderManagedAgentsPage('sessions');
    expect(await screen.findByText('Race session 1')).toBeTruthy();

    fireEvent.click(
      within(screen.getByText('Race session 1').closest('tr')!).getByRole('button', { name: 'More actions' }),
    );
    fireEvent.click(await screen.findByRole('menuitem', { name: 'Delete session' }));
    fireEvent.click(await screen.findByRole('button', { name: 'Delete' }));
    await waitFor(() => expect(releaseStaleRefill).toBeDefined());

    fireEvent.click(screen.getByRole('combobox', { name: 'Sort Last updated' }));
    fireEvent.click(screen.getByRole('option', { name: 'Created' }));
    expect(await screen.findByText('Fresh created first')).toBeTruthy();

    await act(async () => {
      releaseStaleRefill?.();
      await Promise.resolve();
    });
    expect(screen.getByText('Fresh created first')).toBeTruthy();
    expect(screen.queryByText('Stale updated refill')).toBeNull();

    fireEvent.click(screen.getByRole('button', { name: 'Next page' }));
    await waitFor(() =>
      expect(seenConsolePages.at(-1)).toEqual({ sortBy: 'created_at', page: 'created_cursor_fresh' }),
    );
  });

  test('keeps an in-flight delete refill when re-selecting the active session sort', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions');
    const api = mockManagedResourceApi();
    const baseTime = Date.now() - 60 * 60 * 1000;
    const sessionA = {
      id: 'sesn_same_sort_a',
      agent: { type: 'agent' as const, id: 'agent_option123456', version: 1 },
      archived_at: null,
      created_at: new Date(baseTime + 2 * 60_000).toISOString(),
      environment_id: 'env_option123456',
      resources: [],
      status: 'idle' as const,
      title: 'Same sort A',
      type: 'session' as const,
      updated_at: new Date(baseTime + 2 * 60_000).toISOString(),
      vault_ids: [],
    };
    const sessionB = {
      ...sessionA,
      id: 'sesn_same_sort_b',
      created_at: new Date(baseTime + 60_000).toISOString(),
      title: 'Same sort refilled row',
      updated_at: new Date(baseTime + 60_000).toISOString(),
    };
    api.resources.sessions = [sessionA];
    const baseFetch = globalThis.fetch;
    let deleted = false;
    let releaseRefill: (() => void) | undefined;
    globalThis.fetch = (input, init) => {
      const url = requestUrl(input);
      const method = requestMethod(input, init);
      if (url.startsWith('/v1/sessions/') && method === 'DELETE') {
        deleted = true;
        return baseFetch(input, init);
      }
      if (
        url.startsWith('/api/console/organizations/org_test/workspaces/default/sessions?') &&
        method === 'GET' &&
        deleted &&
        !releaseRefill
      ) {
        return new Promise<Response>((resolve) => {
          releaseRefill = () =>
            resolve(
              Response.json({
                data: [sessionB],
                next_page: 'updated_cursor_refilled',
              }),
            );
        });
      }
      return baseFetch(input, init);
    };

    renderManagedAgentsPage('sessions');
    expect(await screen.findByText('Same sort A')).toBeTruthy();

    fireEvent.click(
      within(screen.getByText('Same sort A').closest('tr')!).getByRole('button', { name: 'More actions' }),
    );
    fireEvent.click(await screen.findByRole('menuitem', { name: 'Delete session' }));
    fireEvent.click(await screen.findByRole('button', { name: 'Delete' }));
    await waitFor(() => expect(releaseRefill).toBeDefined());

    fireEvent.click(screen.getByRole('combobox', { name: 'Sort Last updated' }));
    fireEvent.click(screen.getByRole('option', { name: 'Last updated' }));

    await act(async () => {
      releaseRefill?.();
      await new Promise((resolve) => setTimeout(resolve, 0));
    });
    expect(screen.getByText('Same sort refilled row')).toBeTruthy();
  });

  test.each([
    { label: 'succeeds', secondRefillFails: false },
    { label: 'fails with 500', secondRefillFails: true },
  ])(
    'keeps both deleted rows removed when a second delete refill $label before the first refill resolves',
    async ({ secondRefillFails }) => {
      resetTestDom('https://oma.duck.ai/workspaces/default/sessions');
      const api = mockManagedResourceApi();
      const baseTime = Date.now() - 60 * 60 * 1000;
      const sessionA = {
        id: 'sesn_del_a',
        agent: { type: 'agent' as const, id: 'agent_option123456', version: 1 },
        archived_at: null,
        created_at: new Date(baseTime + 3 * 60_000).toISOString(),
        environment_id: 'env_option123456',
        resources: [],
        status: 'idle' as const,
        title: 'Delete A',
        type: 'session' as const,
        updated_at: new Date(baseTime + 3 * 60_000).toISOString(),
        vault_ids: [],
      };
      const sessionB = {
        ...sessionA,
        id: 'sesn_del_b',
        created_at: new Date(baseTime + 2 * 60_000).toISOString(),
        title: 'Delete B',
        updated_at: new Date(baseTime + 2 * 60_000).toISOString(),
      };
      const sessionC = {
        ...sessionA,
        id: 'sesn_del_c',
        created_at: new Date(baseTime + 60_000).toISOString(),
        title: 'Delete C',
        updated_at: new Date(baseTime + 60_000).toISOString(),
      };
      api.resources.sessions = [sessionA, sessionB, sessionC];
      const baseFetch = globalThis.fetch;
      let deleteCount = 0;
      let releaseRefillA: (() => void) | undefined;
      let releaseRefillB: (() => void) | undefined;
      const seenConsolePages: Array<{ sortBy: string | null; page: string | null }> = [];
      globalThis.fetch = (input, init) => {
        const url = requestUrl(input);
        const method = requestMethod(input, init);
        if (url.startsWith('/v1/sessions/') && method === 'DELETE') {
          deleteCount += 1;
          return baseFetch(input, init);
        }
        if (url.startsWith('/api/console/organizations/org_test/workspaces/default/sessions?') && method === 'GET') {
          const params = new URL(url, 'https://oma.duck.ai').searchParams;
          seenConsolePages.push({ sortBy: params.get('sort_by'), page: params.get('page') });
          if (deleteCount === 0 && !params.get('page')) {
            return Promise.resolve(
              Response.json({
                data: [sessionA, sessionB, sessionC],
                next_page: 'cursor_initial',
              }),
            );
          }
          if (deleteCount === 1 && !releaseRefillA) {
            return new Promise<Response>((resolve) => {
              releaseRefillA = () =>
                resolve(
                  Response.json({
                    data: [sessionB, sessionC],
                    next_page: 'cursor_after_a',
                  }),
                );
            });
          }
          if (deleteCount === 2 && !releaseRefillB) {
            return new Promise<Response>((resolve) => {
              releaseRefillB = () =>
                resolve(
                  secondRefillFails
                    ? new Response(JSON.stringify({ error: { message: 'Temporary list failure' } }), {
                        status: 500,
                        headers: { 'content-type': 'application/json' },
                      })
                    : Response.json({
                        data: [sessionC],
                        next_page: 'cursor_after_b',
                      }),
                );
            });
          }
        }
        return baseFetch(input, init);
      };

      renderManagedAgentsPage('sessions');
      expect(await screen.findByText('Delete A')).toBeTruthy();
      expect(screen.getByText('Delete B')).toBeTruthy();
      expect(screen.getByText('Delete C')).toBeTruthy();

      fireEvent.click(
        within(screen.getByText('Delete A').closest('tr')!).getByRole('button', { name: 'More actions' }),
      );
      fireEvent.click(await screen.findByRole('menuitem', { name: 'Delete session' }));
      fireEvent.click(await screen.findByRole('button', { name: 'Delete' }));
      await waitFor(() => expect(releaseRefillA).toBeDefined());
      expect(screen.queryByText('Delete A')).toBeNull();

      fireEvent.click(
        within(screen.getByText('Delete B').closest('tr')!).getByRole('button', { name: 'More actions' }),
      );
      fireEvent.click(await screen.findByRole('menuitem', { name: 'Delete session' }));
      fireEvent.click(await screen.findByRole('button', { name: 'Delete' }));
      await waitFor(() => expect(releaseRefillB).toBeDefined());
      expect(screen.queryByText('Delete B')).toBeNull();

      await act(async () => {
        releaseRefillB?.();
        await new Promise((resolve) => setTimeout(resolve, 0));
      });
      expect(screen.getByText('Delete C')).toBeTruthy();
      expect(screen.queryByText('Delete A')).toBeNull();
      expect(screen.queryByText('Delete B')).toBeNull();

      await act(async () => {
        releaseRefillA?.();
        await new Promise((resolve) => setTimeout(resolve, 0));
      });
      expect(screen.getByText('Delete C')).toBeTruthy();
      expect(screen.queryByText('Delete A')).toBeNull();
      expect(screen.queryByText('Delete B')).toBeNull();

      if (!secondRefillFails) {
        fireEvent.click(screen.getByRole('button', { name: 'Next page' }));
        await waitFor(() => expect(seenConsolePages.at(-1)).toEqual({ sortBy: 'updated_at', page: 'cursor_after_b' }));
      }
    },
  );

  test('resets to page 1 when title refresh moves the only page 2 session above the cursor', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions');
    const api = mockManagedResourceApi();
    const now = Date.now();
    api.resources.sessions = Array.from({ length: 16 }, (_, index) => ({
      id: `sesn_title_move_${String(index + 1).padStart(2, '0')}`,
      agent: { type: 'agent', id: 'agent_option123456', version: 1 },
      archived_at: null,
      created_at: new Date(now - (index + 1) * 60_000).toISOString(),
      environment_id: 'env_option123456',
      resources: [],
      status: 'running',
      title: index === 15 ? null : `Titled session ${index + 1}`,
      type: 'session',
      updated_at: new Date(now - (index + 1) * 60_000).toISOString(),
      vault_ids: [],
    }));
    const baseFetch = globalThis.fetch;
    let movedToPageOne = false;
    globalThis.fetch = (input, init) => {
      const url = requestUrl(input);
      if (
        url.startsWith('/api/console/organizations/org_test/workspaces/default/sessions?') &&
        requestMethod(input, init) === 'GET'
      ) {
        const params = new URL(url, 'https://oma.duck.ai').searchParams;
        if (movedToPageOne && params.get('page')) {
          return Promise.resolve(Response.json({ data: [], next_page: null }));
        }
      }
      return baseFetch(input, init);
    };

    renderManagedAgentsPage('sessions');
    expect(await screen.findByText('Titled session 1')).toBeTruthy();

    fireEvent.click(screen.getByRole('button', { name: 'Next page' }));
    expect(await screen.findByText('sesn_title_move_16')).toBeTruthy();

    movedToPageOne = true;
    api.resources.sessions[15] = {
      ...api.resources.sessions[15],
      title: 'Auto titled session',
      updated_at: new Date(now + 60_000).toISOString(),
    };
    await act(async () => {
      document.dispatchEvent(new window.Event('visibilitychange'));
    });

    expect(await screen.findByText('Auto titled session')).toBeTruthy();
    expect(screen.queryByText('No sessions yet')).toBeNull();
    expect(screen.queryByText('No matching sessions')).toBeNull();
  });

  test('archives and deletes resources from row action menus', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/environments');
    const api = mockManagedResourceApi();
    renderManagedAgentsPage('environments');

    expect(await screen.findByText('Environment one')).toBeTruthy();
    fireEvent.click(screen.getByRole('combobox', { name: 'Status All' }));
    fireEvent.click(screen.getByRole('option', { name: 'Active' }));
    await waitFor(() => expect(screen.queryByRole('option', { name: 'Active' })).toBeNull());
    await confirmFirstRowAction('Archive', 'Archive');

    await waitFor(() =>
      expect(api.requests.some((request) => request.url === '/v1/environments/env_one123456/archive?beta=true')).toBe(
        true,
      ),
    );
    await waitFor(() => expect(screen.queryByText('Environment one')).toBeNull());

    cleanup();
    render(<ManagedAgentsPage section="memory-stores" />);
    expect(await screen.findByText('Memory one')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'More actions' }));
    fireEvent.click(screen.getByRole('menuitem', { name: 'Delete memory store' }));
    fireEvent.click(screen.getByRole('button', { name: 'Delete' }));

    await waitFor(() =>
      expect(
        api.requests.some(
          (request) => request.url === '/v1/memory_stores/memstore_one123456?beta=true' && request.method === 'DELETE',
        ),
      ).toBe(true),
    );
    await waitFor(() => expect(screen.queryByText('Memory one')).toBeNull());
  });

  test('shows the next session after deleting one when more than a page exists', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions');
    const api = mockManagedResourceApi();
    appendRowPastPage(api.resources.sessions, (index, hidden) => ({
      ...api.resources.sessions[0],
      id: `sesn_extra_${index}`,
      title: hidden ? 'Session overflow' : `Session extra ${index}`,
      status: 'idle',
    }));
    renderManagedAgentsPage('sessions');

    expect(await screen.findByText('Session one')).toBeTruthy();
    expect(screen.queryByText('Session overflow')).toBeNull();
    await confirmFirstRowAction('Delete session', 'Delete');

    expect(await screen.findByText('Session overflow')).toBeTruthy();
    expect(screen.queryByText('Session one')).toBeNull();
  });

  test('returns to the previous session page after deleting the last row on the last page', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions');
    const api = mockManagedResourceApi();
    appendRowPastPage(api.resources.sessions, (index, hidden) => ({
      ...api.resources.sessions[0],
      id: `sesn_extra_${index}`,
      title: hidden ? 'Session overflow' : `Session extra ${index}`,
      status: 'idle',
    }));
    renderManagedAgentsPage('sessions');

    expect(await screen.findByText('Session one')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Next page' }));
    expect(await screen.findByText('Session overflow')).toBeTruthy();
    await confirmFirstRowAction('Delete session', 'Delete');

    expect(await screen.findByText('Session one')).toBeTruthy();
    expect(screen.queryByText('Session overflow')).toBeNull();
  });

  test('keeps a successful session delete when the refill request fails', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/sessions');
    const api = mockManagedResourceApi();
    renderManagedAgentsPage('sessions');

    expect(await screen.findByText('Session one')).toBeTruthy();
    api.resources.failSessionList = true;
    await confirmFirstRowAction('Delete session', 'Delete');

    expect(await screen.findByText('Session deleted')).toBeTruthy();
    await waitFor(() => expect(screen.queryByText('Session one')).toBeNull());
    expect(screen.getByRole('alert').textContent).toContain('list failed');
  });

  test('shows the next deployment after archiving one when more than a page exists', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/deployments');
    const api = mockManagedResourceApi();
    appendRowPastPage(api.resources.deployments, (index, hidden) => ({
      ...api.resources.deployments[0],
      id: `dep_extra_${index}`,
      name: hidden ? 'Deployment overflow' : `Deployment extra ${index}`,
      status: 'active',
    }));
    render(<ManagedAgentsPage section="deployments" />);

    expect(await screen.findByText('Deployment one')).toBeTruthy();
    expect(screen.queryByText('Deployment overflow')).toBeNull();
    fireEvent.click(screen.getByRole('combobox', { name: 'Status All' }));
    fireEvent.click(screen.getByRole('option', { name: 'Active' }));
    expect(await screen.findByText('Deployment one')).toBeTruthy();
    expect(screen.queryByText('Deployment overflow')).toBeNull();
    await confirmFirstRowAction('Archive deployment', 'Archive');

    expect(await screen.findByText('Deployment overflow')).toBeTruthy();
    expect(screen.queryByText('Deployment one')).toBeNull();
  });

  test('shows the next environment after deleting one when more than a page exists', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/environments');
    const api = mockManagedResourceApi();
    appendRowPastPage(api.resources.environments, (index, hidden) => ({
      ...api.resources.environments[0],
      id: `env_extra_${index}`,
      name: hidden ? 'Environment overflow' : `Environment extra ${index}`,
    }));
    renderManagedAgentsPage('environments');

    expect(await screen.findByText('Environment one')).toBeTruthy();
    expect(screen.queryByText('Environment overflow')).toBeNull();
    await confirmFirstRowAction('Delete', 'Delete');

    expect(await screen.findByText('Environment overflow')).toBeTruthy();
    expect(screen.queryByText('Environment one')).toBeNull();
  });

  test('shows the next vault after deleting one when more than a page exists', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/vaults');
    const api = mockManagedResourceApi();
    appendRowPastPage(api.resources.vaults, (index, hidden) => ({
      ...api.resources.vaults[0],
      id: `vlt_extra_${index}`,
      display_name: hidden ? 'Vault overflow' : `Vault extra ${index}`,
    }));
    render(<ManagedAgentsPage section="credential-vaults" />);

    expect(await screen.findByText('Vault one')).toBeTruthy();
    expect(screen.queryByText('Vault overflow')).toBeNull();
    await confirmFirstRowAction('Delete vault', 'Delete');

    expect(await screen.findByText('Vault overflow')).toBeTruthy();
    expect(screen.queryByText('Vault one')).toBeNull();
  });

  test('shows the next memory store after deleting one when more than a page exists', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/memory-stores');
    const api = mockManagedResourceApi();
    appendRowPastPage(api.resources.memoryStores, (index, hidden) => ({
      ...api.resources.memoryStores[0],
      id: `memstore_extra_${index}`,
      name: hidden ? 'Memory overflow' : `Memory extra ${index}`,
    }));
    render(<ManagedAgentsPage section="memory-stores" />);

    expect(await screen.findByText('Memory one')).toBeTruthy();
    expect(screen.queryByText('Memory overflow')).toBeNull();
    await confirmFirstRowAction('Delete memory store', 'Delete');

    expect(await screen.findByText('Memory overflow')).toBeTruthy();
    expect(screen.queryByText('Memory one')).toBeNull();
  });

  test('uses the shared delete confirmation dialog on environment detail pages', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/environments/env_one123456');
    mockManagedResourceApi();
    renderManagedAgentsPage('environments');

    const detailHeader = (await screen.findByRole('heading', { name: 'Environment one' })).closest(
      'header',
    ) as HTMLElement;
    expect(within(detailHeader).getByText('Cloud')).toBeTruthy();
    expect(within(detailHeader).queryByText('Active')).toBeNull();
    const breadcrumb = screen.getByRole('navigation', { name: 'Breadcrumb' });
    expect(breadcrumb.dataset.slot).toBe('breadcrumb');
    expect(within(breadcrumb).getByRole('link', { name: 'Environments' }).getAttribute('href')).toBe(
      '/workspaces/default/environments',
    );
    expect(breadcrumb.querySelector('[data-slot="breadcrumb-page"]')?.textContent).toBe('Environment one');
    expect(screen.getByRole('heading', { name: 'General' })).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'More actions' }));
    const detailActionMenu = screen
      .getByRole('menuitem', { name: 'Archive' })
      .closest('[data-slot="dropdown-menu-content"]');
    expect(detailActionMenu?.className).toContain('bg-popover');
    expect(detailActionMenu?.className.includes('bg-secondary')).toBe(false);
    fireEvent.click(screen.getByRole('menuitem', { name: 'Delete' }));

    const deleteDialog = await screen.findByRole('alertdialog', { name: /Delete.*environment/i });
    expect(deleteDialog.textContent).toContain(
      'This will permanently delete the selected environments. This action cannot be undone.',
    );
    fireEvent.click(within(deleteDialog).getByRole('button', { name: 'Cancel' }));
    await waitFor(() => expect(screen.queryByRole('alertdialog', { name: /Delete.*environment/i })).toBeNull());
  });

  test('groups environment inline editor sections without nested cards', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/environments/env_one123456');
    mockManagedResourceApi();
    renderManagedAgentsPage('environments');

    expect(await screen.findByRole('heading', { name: 'Environment one' })).toBeTruthy();
    for (const name of ['General', 'Networking', 'Packages', 'Metadata']) {
      const section = screen.getByRole('heading', { name }).closest('section');
      expect(section).toBeTruthy();
      expect(section?.querySelector('[data-slot="card"]')).toBeNull();
    }
    expect(screen.getByRole('radiogroup', { name: 'Network access' })).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Remove httpx==1.0.0' })).toBeTruthy();
    expect(screen.getByRole('textbox', { name: 'Metadata key 1' }).className).not.toContain('bg-secondary');
    expect(screen.getByRole('textbox', { name: 'Metadata value 1' }).className).not.toContain('bg-secondary');
  });

  test('localizes environment details, work states, and relative times in Chinese', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/environments/env_one123456');
    const { resources } = mockManagedResourceApi();
    resources.environments[0].scope = 'organization';
    renderManagedAgentsPage('environments', 'zh-CN');

    expect(await screen.findByRole('heading', { name: 'Environment one' })).toBeTruthy();
    expect(screen.getByRole('link', { name: '环境' })).toBeTruthy();
    expect(screen.getByRole('heading', { name: '基本信息' })).toBeTruthy();
    expect(screen.getByRole('heading', { name: '网络访问' })).toBeTruthy();
    expect(screen.getByRole('heading', { name: '软件包' })).toBeTruthy();
    expect(screen.getByRole('heading', { name: '元数据' })).toBeTruthy();
    expect(screen.getByText('组织')).toBeTruthy();
    expect(screen.queryByText('organization')).toBeNull();
    expect(screen.queryByText(/lowercase/i)).toBeNull();
    expect(await screen.findByRole('heading', { name: '工作队列' })).toBeTruthy();
    for (const status of ['排队中', '启动中', '运行中', '停止中', '已停止', '失败']) {
      expect(screen.getByText(status)).toBeTruthy();
    }
    expect(screen.getByText('未知状态（awaiting_review）')).toBeTruthy();
    expect(document.body.textContent).toMatch(/分钟前|现在/);
  });

  test('uses the English fallback for unknown environment work statuses', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/environments/env_one123456');
    mockManagedResourceApi();
    renderManagedAgentsPage('environments');

    expect(await screen.findByText('Unknown status (awaiting_review)')).toBeTruthy();
  });

  test('submits normalized Environment updates only once', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/environments/env_one123456');
    const api = mockManagedResourceApi();
    renderManagedAgentsPage('environments');

    expect(await screen.findByRole('heading', { name: 'Environment one' })).toBeTruthy();
    const nameInput = screen.getByRole('textbox', { name: 'Name' });
    fireEvent.click(screen.getByRole('button', { name: 'Add metadata entry' }));
    fireEvent.change(nameInput, { target: { value: 'Environment Updated' } });
    fireEvent.click(screen.getByRole('button', { name: 'Add Python packages' }));
    const packageInput = screen.getByRole('textbox', { name: 'Python packages to add' });
    fireEvent.change(packageInput, { target: { value: 'httpx==2.0.0' } });
    fireEvent.keyDown(packageInput, { key: 'Enter', code: 'Enter' });
    await waitFor(() => expect(screen.queryByRole('textbox', { name: 'Python packages to add' })).toBeNull());
    fireEvent.click(screen.getByRole('button', { name: 'Remove httpx==1.0.0' }));
    fireEvent.change(screen.getByRole('textbox', { name: 'Metadata key 2' }), { target: { value: 'Team' } });
    fireEvent.change(screen.getByRole('textbox', { name: 'Metadata value 2' }), { target: { value: 'Runtime' } });
    const addMetadataButton = screen.getByRole('button', { name: 'Add metadata entry' });
    for (let index = 0; index < 14; index += 1) {
      fireEvent.click(addMetadataButton);
    }
    expect((addMetadataButton as HTMLButtonElement).disabled).toBe(true);

    const form = screen.getByRole('button', { name: 'Save' }).closest('form') as HTMLFormElement;
    fireEvent.submit(form);
    expect((screen.getByRole('button', { name: 'Discard' }) as HTMLButtonElement).disabled).toBe(true);
    fireEvent.submit(form);
    expect(await screen.findByRole('heading', { name: 'Environment Updated' })).toBeTruthy();
    const updateRequests = api.requests.filter(
      (request) => request.url === '/v1/environments/env_one123456?beta=true' && request.method === 'POST',
    );
    expect(updateRequests).toHaveLength(1);
    expect(updateRequests[0]?.body?.metadata).toEqual({ Team: 'Runtime' });
    expect(updateRequests[0]?.body?.config).toMatchObject({
      type: 'cloud',
      networking: { type: 'unrestricted' },
      packages: { pip: ['httpx==2.0.0'] },
    });
    expect(screen.queryByRole('button', { name: 'Save' })).toBeNull();
    expect(window.dispatchEvent(new window.Event('beforeunload', { cancelable: true }))).toBe(true);
  });

  test('deletes removed environment metadata with backend PATCH semantics', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/environments/env_one123456');
    const api = mockManagedResourceApi();
    renderManagedAgentsPage('environments');

    expect(await screen.findByRole('heading', { name: 'Environment one' })).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Add metadata entry' }));
    fireEvent.change(screen.getByRole('textbox', { name: 'Metadata key 2' }), { target: { value: 'Team' } });
    fireEvent.change(screen.getByRole('textbox', { name: 'Metadata value 2' }), { target: { value: 'Runtime' } });
    fireEvent.click(screen.getByRole('button', { name: 'Remove Owner' }));
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));

    expect(await screen.findByRole('heading', { name: 'Metadata' })).toBeTruthy();
    const updateRequest = api.requests.find(
      (request) => request.url === '/v1/environments/env_one123456?beta=true' && request.method === 'POST',
    );
    expect(updateRequest?.body?.metadata).toEqual({ Owner: null, Team: 'Runtime' });
    const metadataSection = screen.getByRole('heading', { name: 'Metadata' }).closest('section');
    expect(
      (within(metadataSection as HTMLElement).getByRole('textbox', { name: 'Metadata key 1' }) as HTMLInputElement)
        .value,
    ).toBe('Team');
    expect(
      (within(metadataSection as HTMLElement).getByRole('textbox', { name: 'Metadata value 1' }) as HTMLInputElement)
        .value,
    ).toBe('Runtime');
    expect(metadataSection?.textContent).not.toContain('Owner');
    expect(metadataSection?.textContent).not.toContain('Platform');
  });

  test('preserves unchanged empty Environment metadata by omitting it from the PATCH', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/environments/env_one123456');
    const api = mockManagedResourceApi();
    api.resources.environments[0] = {
      ...api.resources.environments[0],
      metadata: { Flag: '', Owner: 'Platform' },
    };
    renderManagedAgentsPage('environments');

    expect(await screen.findByRole('heading', { name: 'Environment one' })).toBeTruthy();
    fireEvent.change(screen.getByRole('textbox', { name: 'Name' }), {
      target: { value: 'Environment with flag' },
    });
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));

    expect(await screen.findByRole('heading', { name: 'Environment with flag' })).toBeTruthy();
    const updateRequest = api.requests.find(
      (request) => request.url === '/v1/environments/env_one123456?beta=true' && request.method === 'POST',
    );
    expect(updateRequest?.body?.metadata).toEqual({});
    expect(api.resources.environments[0]?.metadata).toEqual({ Flag: '', Owner: 'Platform' });
    const metadataSection = screen.getByRole('heading', { name: 'Metadata' }).closest('section');
    expect(
      (within(metadataSection as HTMLElement).getByRole('textbox', { name: 'Metadata key 1' }) as HTMLInputElement)
        .value,
    ).toBe('Flag');
  });

  test('preserves Metadata key whitespace as part of PATCH identity', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/environments/env_one123456');
    const api = mockManagedResourceApi();
    api.resources.environments[0] = {
      ...api.resources.environments[0],
      metadata: { ' FOO': 'left' },
    };
    renderManagedAgentsPage('environments');

    expect(await screen.findByRole('heading', { name: 'Environment one' })).toBeTruthy();
    fireEvent.change(screen.getByRole('textbox', { name: 'Metadata value 1' }), { target: { value: 'updated' } });
    fireEvent.click(screen.getByRole('button', { name: 'Add metadata entry' }));
    fireEvent.change(screen.getByRole('textbox', { name: 'Metadata key 2' }), { target: { value: 'FOO' } });
    fireEvent.change(screen.getByRole('textbox', { name: 'Metadata value 2' }), { target: { value: 'right' } });
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));

    expect(await screen.findByRole('heading', { name: 'Metadata' })).toBeTruthy();
    const updateRequest = api.requests.find(
      (request) => request.url === '/v1/environments/env_one123456?beta=true' && request.method === 'POST',
    );
    expect(updateRequest?.body?.metadata).toEqual({ ' FOO': 'updated', FOO: 'right' });
    expect(api.resources.environments[0]?.metadata).toEqual({ ' FOO': 'updated', FOO: 'right' });
  });

  test('allows payload-equivalent Environment edits to navigate without confirmation', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/environments/env_one123456');
    mockManagedResourceApi();
    renderManagedAgentsPage('environments');

    expect(await screen.findByRole('heading', { name: 'Environment one' })).toBeTruthy();
    const nameInput = screen.getByRole('textbox', { name: 'Name' }) as HTMLInputElement;
    fireEvent.change(nameInput, { target: { value: `  ${nameInput.value}  ` } });
    fireEvent.click(screen.getByRole('button', { name: 'Add metadata entry' }));
    expect(screen.queryByRole('button', { name: 'Save' })).toBeNull();
    fireEvent.click(screen.getByRole('link', { name: 'Environments' }));
    await waitFor(() => expect(window.location.pathname).toBe('/workspaces/default/environments'));
    expect(screen.queryByRole('alertdialog', { name: 'Discard unsaved changes?' })).toBeNull();
    expect(await screen.findByText('Environment one')).toBeTruthy();
  });

  test('exits environment editing after archiving from the detail page', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/environments/env_one123456');
    const api = mockManagedResourceApi();
    renderManagedAgentsPage('environments');

    expect(await screen.findByRole('heading', { name: 'Environment one' })).toBeTruthy();
    fireEvent.change(screen.getByRole('textbox', { name: 'Name' }), {
      target: { value: 'Environment changed' },
    });
    fireEvent.click(screen.getByRole('button', { name: 'More actions' }));
    fireEvent.click(screen.getByRole('menuitem', { name: 'Archive' }));
    fireEvent.click(screen.getByRole('button', { name: 'Archive' }));

    await waitFor(() =>
      expect(api.requests.some((request) => request.url === '/v1/environments/env_one123456/archive?beta=true')).toBe(
        true,
      ),
    );
    expect(
      await screen.findByText(
        'This environment is read-only. Its configuration and work queue remain available for reference.',
      ),
    ).toBeTruthy();
    expect((screen.getByRole('textbox', { name: 'Name' }) as HTMLInputElement).readOnly).toBe(true);
    expect(screen.queryByRole('button', { name: 'Save' })).toBeNull();
  });

  test('renders archived environments as localized read-only details', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/environments/env_one123456');
    const api = mockManagedResourceApi();
    api.resources.environments[0] = {
      ...api.resources.environments[0],
      archived_at: new Date().toISOString(),
      state: 'archived',
    };
    renderManagedAgentsPage('environments', 'zh-CN');

    expect(await screen.findByText('此环境为只读状态。其配置和工作队列仍可供查看。')).toBeTruthy();
    expect((screen.getByRole('textbox', { name: '名称' }) as HTMLInputElement).readOnly).toBe(true);
    expect(screen.getByRole('heading', { name: '网络访问' })).toBeTruthy();
    expect(screen.getByRole('heading', { name: '软件包' })).toBeTruthy();
    expect(screen.getByRole('heading', { name: '元数据' })).toBeTruthy();
    expect(await screen.findByRole('heading', { name: '工作队列' })).toBeTruthy();
    expect(screen.queryByText(/Snapshot|Version|Diff|Rollback/i)).toBeNull();

    fireEvent.click(screen.getByRole('button', { name: '更多操作' }));
    expect((screen.getByRole('menuitem', { name: '删除' }) as HTMLElement).getAttribute('aria-disabled')).not.toBe(
      'true',
    );
    fireEvent.click(screen.getByRole('menuitem', { name: '删除' }));
    const deleteDialog = await screen.findByRole('alertdialog', { name: /删除.*环境/ });
    fireEvent.click(within(deleteDialog).getByRole('button', { name: '删除' }));
    await waitFor(() =>
      expect(
        api.requests.some(
          (request) => request.url === '/v1/environments/env_one123456?beta=true' && request.method === 'DELETE',
        ),
      ).toBe(true),
    );
  });

  test('leaves environment creation without confirmation for payload-equivalent description whitespace', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/environments');
    mockManagedResourceApi();
    renderManagedAgentsPage('environments');

    expect(await screen.findByText('Environment one')).toBeTruthy();
    fireEvent.click(screen.getByRole('link', { name: 'Create environment' }));
    await screen.findByRole('heading', { name: 'Create environment' });
    fireEvent.change(screen.getByRole('textbox', { name: 'Description (optional)' }), { target: { value: '   ' } });
    fireEvent.click(screen.getByRole('button', { name: 'Cancel' }));

    await waitFor(() => expect(window.location.pathname).toBe('/workspaces/default/environments'));
    expect(screen.queryByRole('alertdialog', { name: 'Discard unsaved changes?' })).toBeNull();
    expect(await screen.findByText('Environment one')).toBeTruthy();
  });

  test('localizes environment creation and submits its default network policy only once', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/environments');
    const api = mockManagedResourceApi();
    renderManagedAgentsPage('environments', 'zh-CN');

    expect(await screen.findByText('Environment one')).toBeTruthy();
    expect(screen.getAllByText('云端').length).toBeGreaterThan(0);
    expect(screen.getByRole('columnheader', { name: '更新时间' })).toBeTruthy();
    fireEvent.click(screen.getByRole('link', { name: '创建环境' }));
    await screen.findByRole('heading', { name: '创建环境' });
    const dialog = screen.getByRole('button', { name: '创建环境' }).closest('form') as HTMLFormElement;
    fireEvent.change(within(dialog).getByRole('textbox', { name: '名称' }), { target: { value: '中文环境' } });
    fireEvent.change(within(dialog).getByRole('textbox', { name: '描述 （可选）' }), { target: { value: '用于测试' } });
    expect(within(dialog).getByText('云端')).toBeTruthy();
    expect(within(dialog).getByRole('heading', { name: '网络访问' })).toBeTruthy();
    expect(within(dialog).getByRole('heading', { name: '软件包' })).toBeTruthy();
    expect(within(dialog).getByRole('heading', { name: '元数据' })).toBeTruthy();
    fireEvent.click(within(dialog).getByRole('button', { name: '取消' }));
    const discardDialog = await screen.findByRole('alertdialog', { name: '放弃未保存的更改？' });
    fireEvent.click(within(discardDialog).getByRole('button', { name: '继续编辑' }));

    const form = within(dialog).getByRole('button', { name: '创建环境' }).closest('form') as HTMLFormElement;
    fireEvent.submit(form);
    fireEvent.submit(form);
    await waitFor(() =>
      expect(
        api.requests.filter((request) => request.url === '/v1/environments?beta=true' && request.method === 'POST'),
      ).toHaveLength(1),
    );
    const request = api.requests.find((item) => item.url === '/v1/environments?beta=true' && item.method === 'POST');
    expect(request?.body).toMatchObject({
      name: '中文环境',
      description: '用于测试',
      metadata: {},
      config: {
        type: 'cloud',
        networking: { type: 'unrestricted' },
        packages: { type: 'packages', apt: [], cargo: [], gem: [], go: [], npm: [], pip: [] },
      },
    });
  });

  test('runs and pauses deployments from the official-style action menu', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/deployments');
    const api = mockManagedResourceApi();
    render(<ManagedAgentsPage section="deployments" />);

    expect(await screen.findByText('Deployment one')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'More actions' }));
    fireEvent.click(await screen.findByRole('menuitem', { name: 'Run deployment' }));

    await waitFor(() =>
      expect(api.requests.some((request) => request.url === '/v1/deployments/dep_one123456/run?beta=true')).toBe(true),
    );

    fireEvent.click(screen.getByRole('button', { name: 'More actions' }));
    fireEvent.click(await screen.findByRole('menuitem', { name: 'Pause deployment' }));

    await waitFor(() =>
      expect(api.requests.some((request) => request.url === '/v1/deployments/dep_one123456/pause?beta=true')).toBe(
        true,
      ),
    );
  });

  test('renders scheduled deployment runs from the official trigger context', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/deployments/dep_one123456');
    const api = mockManagedResourceApi();
    api.resources.deployments[0].schedule = { type: 'cron', cron_expression: '0 * * * *' };

    render(<ManagedAgentsPage section="deployments" />);

    const row = await screen.findByRole('row', { name: /drun_sch/ });
    expect(within(row).getAllByRole('cell')[2].textContent).toBe('Scheduled');
  });

  test('shows dreaming as unavailable without a permanent loading claim', () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/dreams');
    render(<ManagedAgentsPage section="dreams" />);

    expect(screen.getByRole('heading', { name: 'Dreaming' })).toBeTruthy();
    expect(screen.getByText('Dreaming is not connected.')).toBeTruthy();
    expect(screen.queryByText('Captured Dreaming assets are loading.')).toBeNull();
    expect(screen.queryByRole('progressbar')).toBeNull();
  });
}
