import { afterEach, expect, mock, test } from 'bun:test';
import { resetTestDom } from '../../../test/setup';
import { useState, type ReactNode } from 'react';
import type { EnvironmentApiResponse } from '../types';
const { act, render, fireEvent, screen, cleanup, waitFor } = await import('@testing-library/react');
const { RouterContextProvider, createRootRoute, createRouter, createBrowserHistory } =
  await import('@tanstack/react-router');
const { QueryClient, QueryClientProvider, onlineManager } = await import('@tanstack/react-query');
const { I18nProvider } = await import('../../../shared/i18n');
const { setConsoleRequestContext } = await import('../../../shared/api/client');
const { EnvironmentForm } = await import('./form');
const { EnvironmentsPage } = await import('./EnvironmentsPage');
const { EnvironmentList } = await import('./list');
const { EnvironmentPrebuildLogs } = await import('./prebuild-logs');
const originalFetch = globalThis.fetch;
const clients: InstanceType<typeof QueryClient>[] = [];
const histories: ReturnType<typeof createBrowserHistory>[] = [];
const entity: EnvironmentApiResponse = {
  id: 'env_form',
  name: 'Tools',
  description: '',
  type: 'environment',
  state: 'active',
  scope: 'organization',
  created_at: '2026-09-20T00:00:00Z',
  updated_at: '2026-09-20T00:00:00Z',
  archived_at: null,
  metadata: {},
  config: { type: 'cloud', packages: {}, networking: { type: 'unrestricted' } },
};
const noOptions = { prebuilds_enabled: false, terminal_enabled: false, runtimes: [] };
const javaOptions = {
  prebuilds_enabled: true,
  terminal_enabled: false,
  resources: {
    defaults: { cpu: 2000, memory: 2048, disk: 10 },
    limits: { cpu: 6000, memory: 8192, disk: 10 },
  },
  runtimes: [
    {
      name: 'java',
      label: 'Java',
      category: 'language',
      default_version: '25.0.3+9',
      versions: [{ name: '8' }, { name: '11' }, { name: '17' }, { name: '21' }],
    },
    {
      name: 'gcc',
      label: 'GCC',
      category: 'language',
      default_version: '14.2.0',
      versions: [],
    },
    {
      name: 'maven',
      label: 'Maven',
      category: 'tool',
      default_version: '3.9.11',
      allow_custom_version: true,
      versions: [{ name: '3.6' }, { name: '3.8' }],
    },
  ],
};
function mount(children: ReactNode, path = '/workspaces/default/environments') {
  resetTestDom(`https://oma.duck.ai${path}`);
  setConsoleRequestContext({ workspaceId: 'default', organizationUuid: 'org_test', csrfToken: 'test-csrf' });
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  clients.push(client);
  const history = createBrowserHistory({ window });
  histories.push(history);
  const router = createRouter({ history, routeTree: createRootRoute() });
  return render(
    <QueryClientProvider client={client}>
      <RouterContextProvider router={router}>
        <I18nProvider initialLocale="en">{children}</I18nProvider>
      </RouterContextProvider>
    </QueryClientProvider>,
  );
}
afterEach(() => {
  cleanup();
  clients.splice(0).forEach((client) => client.clear());
  histories.splice(0).forEach((history) => history.destroy());
  globalThis.fetch = originalFetch;
  setConsoleRequestContext({});
});

test('creates only cloud environments through the authenticated API', async () => {
  const saved = mock();
  const requests: { body: Record<string, unknown>; headers: Headers }[] = [];
  globalThis.fetch = mock(async (_input: RequestInfo | URL, init?: RequestInit) => {
    requests.push({ body: JSON.parse(String(init?.body)), headers: new Headers(init?.headers) });
    return new Response(JSON.stringify(entity), { headers: { 'content-type': 'application/json' } });
  }) as typeof fetch;
  mount(<EnvironmentForm workspaceId="default" onSaved={saved} onCancel={() => {}} />);
  fireEvent.change(screen.getByLabelText('Name'), { target: { value: 'Local tools' } });
  expect(screen.queryByRole('radio', { name: 'Self-hosted' })).toBeNull();
  expect(screen.getByText('Cloud', { exact: true })).toBeTruthy();
  expect(screen.getByRole('radio', { name: 'Limited' })).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Create environment' }));
  await waitFor(() => expect(saved).toHaveBeenCalledTimes(1));
  expect(requests[0].body).toMatchObject({ name: 'Local tools', config: { type: 'cloud' } });
  expect(requests[0].headers.get('x-csrf-token')).toBe('test-csrf');
  expect(requests[0].headers.get('x-workspace-id')).toBe('default');
});

test('hides language versions when prebuilds are disabled', async () => {
  globalThis.fetch = mock(async () => Response.json(noOptions)) as typeof fetch;
  mount(<EnvironmentForm entity={entity} workspaceId="default" onSaved={() => {}} onCancel={() => {}} />);
  await waitFor(() => expect(globalThis.fetch).toHaveBeenCalled());
  expect(screen.queryByRole('combobox', { name: 'Java' })).toBeNull();
});

test('selects a language version with save-only or save-and-build and clears it back to the image default', async () => {
  const requests: { body: Record<string, unknown>; autoPrebuild: string | null }[] = [];
  globalThis.fetch = mock(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(input instanceof Request ? input.url : String(input), window.location.origin);
    if (url.pathname === '/api/console/organizations/org_test/workspaces/default/environments/options')
      return Response.json(javaOptions);
    if (init?.method === 'POST') {
      const body = JSON.parse(String(init.body));
      requests.push({ body, autoPrebuild: new Headers(init.headers).get('x-oma-auto-prebuild') });
      return Response.json({ ...entity, config: body.config });
    }
    return Response.json({ build: null });
  }) as typeof fetch;
  mount(<EnvironmentForm entity={entity} workspaceId="default" onSaved={() => {}} onCancel={() => {}} />);
  expect(await screen.findByText('GCC')).toBeTruthy();
  expect(screen.queryByRole('combobox', { name: 'GCC' })).toBeNull();
  const java = await screen.findByRole('combobox', { name: 'Java' });
  expect(java.textContent).toContain('25.0.3+9');
  fireEvent.click(java);
  fireEvent.click(await screen.findByRole('option', { name: '17' }));
  fireEvent.click(screen.getByRole('button', { name: 'Save only', exact: true }));
  await waitFor(() => expect(requests).toHaveLength(1));
  expect(requests[0].body.config).toMatchObject({ runtimes: { java: '17' } });
  expect(requests[0].autoPrebuild).toBe('false');
  await waitFor(() => expect(screen.getByRole('combobox', { name: 'Java' }).textContent).toContain('17'));
  fireEvent.click(screen.getByRole('button', { name: 'Reset Java to default' }));
  fireEvent.click(screen.getByRole('button', { name: 'Save & build', exact: true }));
  await waitFor(() => expect(requests).toHaveLength(2));
  expect(requests[1].body.config).toMatchObject({ runtimes: null });
  expect(requests[1].autoPrebuild).toBeNull();
});

test('keeps saved language versions editable when prebuilds are off', async () => {
  globalThis.fetch = mock(async (input: RequestInfo | URL) => {
    const url = new URL(input instanceof Request ? input.url : String(input), window.location.origin);
    if (url.pathname.endsWith('/options')) return Response.json({ ...javaOptions, prebuilds_enabled: false });
    return Response.json({ build: null });
  }) as typeof fetch;
  const saved = { ...entity, config: { ...entity.config, runtimes: { java: '17' } } };
  mount(<EnvironmentForm entity={saved} workspaceId="default" onSaved={() => {}} onCancel={() => {}} />);
  const java = await screen.findByRole('combobox', { name: 'Java' });
  expect(java.textContent).toContain('17');
  fireEvent.click(java);
  expect((await screen.findAllByRole('option')).map((option) => option.textContent)).toEqual([
    'Default version25.0.3+9',
    '17',
  ]);
  fireEvent.click(screen.getByRole('option', { name: /Default version/ }));
  expect(screen.getByRole('combobox', { name: 'Java' }).textContent).toContain('25.0.3+9');
});

test('supports typing a valid custom runtime version and rejects invalid custom input', async () => {
  const requests: Record<string, unknown>[] = [];
  globalThis.fetch = mock(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(input instanceof Request ? input.url : String(input), window.location.origin);
    if (url.pathname.endsWith('/options')) return Response.json(javaOptions);
    if (init?.method === 'POST') {
      const body = JSON.parse(String(init.body));
      requests.push(body);
      return Response.json({ ...entity, config: body.config });
    }
    return Response.json({ build: null });
  }) as typeof fetch;
  mount(<EnvironmentForm entity={entity} workspaceId="default" onSaved={() => {}} onCancel={() => {}} />);
  const maven = await screen.findByRole('combobox', { name: 'Maven' });
  fireEvent.click(maven);
  const input = await screen.findByLabelText('Custom Maven version');
  const apply = screen.getByRole('button', { name: 'Apply', exact: true }) as HTMLButtonElement;
  expect(apply.disabled).toBe(true);
  fireEvent.change(input, { target: { value: 'latest' } });
  expect(await screen.findByText('Enter a numeric version (e.g. 3.8.6).')).toBeTruthy();
  expect(apply.disabled).toBe(true);
  fireEvent.change(input, { target: { value: 'v3.8.6' } });
  expect(apply.disabled).toBe(false);
  fireEvent.click(apply);
  await waitFor(() => expect(screen.getByRole('combobox', { name: 'Maven' }).textContent).toContain('3.8.6'));
  fireEvent.click(screen.getByRole('button', { name: 'Save only', exact: true }));
  await waitFor(() => expect(requests).toHaveLength(1));
  expect(requests[0].config).toMatchObject({ runtimes: { maven: '3.8.6' } });
});

test('shows default resource spec, converts human-readable CPU/memory units, and enforces limits', async () => {
  const requests: Record<string, unknown>[] = [];
  globalThis.fetch = mock(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(input instanceof Request ? input.url : String(input), window.location.origin);
    if (url.pathname.endsWith('/options')) return Response.json(javaOptions);
    if (init?.method === 'POST') {
      const body = JSON.parse(String(init.body));
      requests.push(body);
      return Response.json({ ...entity, config: body.config });
    }
    return Response.json({ build: null });
  }) as typeof fetch;
  mount(<EnvironmentForm entity={entity} workspaceId="default" onSaved={() => {}} onCancel={() => {}} />);
  expect(await screen.findByText('Default: 2 vCPU / 2 GiB / 10 GiB.')).toBeTruthy();
  expect(screen.getByText('Max limits')).toBeTruthy();
  const cpu = screen.getByRole('combobox', { name: 'CPU' });
  expect(cpu.textContent).toContain('2 vCPU');
  fireEvent.click(cpu);
  const cpuInput = await screen.findByLabelText('Custom CPU (vCPU)');
  fireEvent.change(cpuInput, { target: { value: '8' } });
  expect(await screen.findByText('Must not exceed 6 vCPU.')).toBeTruthy();
  fireEvent.change(cpuInput, { target: { value: '3.5' } });
  fireEvent.click(screen.getByRole('button', { name: 'Apply', exact: true }));
  await waitFor(() => expect(screen.getByRole('combobox', { name: 'CPU' }).textContent).toContain('3.5 vCPU'));
  fireEvent.click(screen.getByRole('combobox', { name: 'Memory' }));
  fireEvent.click(await screen.findByRole('option', { name: '8 GiB' }));
  fireEvent.click(screen.getByRole('button', { name: 'Save only', exact: true }));
  await waitFor(() => expect(requests).toHaveLength(1));
  expect(requests[0].config).toMatchObject({ resources: { cpu: 3500, memory: 8192 } });
});

test('hides generic raw FAIL status on failed build banner while keeping meaningful errors visible', async () => {
  const packaged = { ...entity, config: { type: 'cloud', packages: { npm: ['is-number@7.0.0'] } } };
  globalThis.fetch = mock(async (input: RequestInfo | URL) => {
    const url = new URL(input instanceof Request ? input.url : String(input), window.location.origin);
    if (url.pathname.endsWith('/options')) return Response.json(javaOptions);
    if (url.pathname.endsWith('/work')) return Response.json({ data: [], has_more: false });
    if (url.pathname.endsWith('/prebuild'))
      return Response.json({
        build: {
          job_id: '2560',
          stage: 'image',
          state: 'failed',
          message: 'FAIL',
          active_template_source: 'default',
          can_start: true,
          can_rebuild: true,
          can_cancel: false,
          image_logs: true,
          template_logs: false,
        },
      });
    return Response.json(packaged);
  }) as typeof fetch;
  mount(<EnvironmentsPage />, '/workspaces/default/environments/env_form');
  expect(await screen.findByText('Build failed')).toBeTruthy();
  expect(screen.getByText('Build image')).toBeTruthy();
  expect(screen.queryByText('FAIL')).toBeNull();
});

test('the unified header build bar shows needs-build when saved without auto-build and defaults terminal to live debug', async () => {
  const built = { ...entity, config: { ...entity.config, runtimes: { java: '17' } } };
  globalThis.fetch = mock(async (input: RequestInfo | URL) => {
    const url = new URL(input instanceof Request ? input.url : String(input), window.location.origin);
    if (url.pathname.endsWith('/options')) return Response.json({ ...javaOptions, terminal_enabled: true });
    if (url.pathname.endsWith('/work')) return Response.json({ data: [], has_more: false });
    if (url.pathname.endsWith('/prebuild'))
      return Response.json({
        build: {
          state: 'idle',
          active_template_source: 'previous',
          can_start: true,
          can_rebuild: false,
          can_cancel: false,
          image_logs: false,
          template_logs: false,
        },
      });
    return Response.json(built);
  }) as typeof fetch;
  mount(<EnvironmentsPage />, '/workspaces/default/environments/env_form');
  expect(await screen.findByText('Needs build')).toBeTruthy();
  expect(screen.getByText('Using previous build')).toBeTruthy();
  expect(screen.getByRole('button', { name: 'Build now' })).toBeTruthy();
  expect(screen.getByRole('button', { name: 'Try & debug' })).toBeTruthy();
});

test('shows resume terminal when a retained sandbox is running on the server', async () => {
  globalThis.fetch = mock(async (input: RequestInfo | URL) => {
    const url = new URL(input instanceof Request ? input.url : String(input), window.location.origin);
    if (url.pathname.endsWith('/options')) return Response.json({ ...javaOptions, terminal_enabled: true });
    if (url.pathname.endsWith('/terminal/session'))
      return Response.json({ active: true, attached: false, mode: 'live', sandbox_id: 'sbx-keep' });
    if (url.pathname.endsWith('/work')) return Response.json({ data: [], has_more: false });
    if (url.pathname.endsWith('/prebuild')) return Response.json({ build: null });
    return Response.json(entity);
  }) as typeof fetch;
  mount(<EnvironmentsPage />, '/workspaces/default/environments/env_form');
  expect(await screen.findByRole('button', { name: 'Resume terminal' })).toBeTruthy();
});

test('the unified header build bar follows the unsaved draft and shows previous build fallback', async () => {
  const built = { ...entity, config: { ...entity.config, runtimes: { java: '17' } } };
  globalThis.fetch = mock(async (input: RequestInfo | URL) => {
    const url = new URL(input instanceof Request ? input.url : String(input), window.location.origin);
    if (url.pathname.endsWith('/options')) return Response.json(javaOptions);
    if (url.pathname.endsWith('/work')) return Response.json({ data: [], has_more: false });
    if (url.pathname.endsWith('/prebuild'))
      return Response.json({
        build: {
          job_id: '1',
          stage: 'image',
          state: 'failed',
          message: 'mirror returned 403',
          active_template_source: 'previous',
          can_start: false,
          can_rebuild: true,
          can_cancel: false,
          image_logs: true,
          template_logs: false,
        },
      });
    return Response.json(built);
  }) as typeof fetch;
  mount(<EnvironmentsPage />, '/workspaces/default/environments/env_form');
  await waitFor(() => expect(screen.getAllByText('Build failed')).toHaveLength(1));
  expect(screen.getByText('Using previous build')).toBeTruthy();
  expect(screen.getByRole('button', { name: 'Rebuild' })).toBeTruthy();
  fireEvent.click(await screen.findByRole('combobox', { name: 'Java' }));
  fireEvent.click(await screen.findByRole('option', { name: '21' }));
  await waitFor(() => expect(screen.getAllByText('Unsaved')).toHaveLength(1));
});

test('shows save only after edits, discards locally, and retains changes on API failure', async () => {
  globalThis.fetch = mock(
    async () =>
      new Response(JSON.stringify({ error: { message: 'environment name already exists' } }), {
        status: 409,
        headers: { 'content-type': 'application/json' },
      }),
  ) as typeof fetch;
  mount(<EnvironmentForm entity={entity} workspaceId="default" onSaved={() => {}} onCancel={() => {}} />);
  expect(screen.queryByRole('button', { name: 'Save', exact: true })).toBeNull();
  fireEvent.change(screen.getByLabelText('Name'), { target: { value: 'Renamed' } });
  fireEvent.click(screen.getByRole('button', { name: 'Discard', exact: true }));
  expect((screen.getByLabelText('Name') as HTMLInputElement).value).toBe('Tools');
  fireEvent.change(screen.getByLabelText('Name'), { target: { value: 'Conflict' } });
  fireEvent.click(screen.getByRole('button', { name: 'Save', exact: true }));
  expect(await screen.findByText('An environment with this name already exists.')).toBeTruthy();
  expect((screen.getByLabelText('Name') as HTMLInputElement).value).toBe('Conflict');
});

test('keeps the saved baseline while the parent still holds a background refresh result', async () => {
  const saved = mock();
  globalThis.fetch = mock(async () => Response.json({ ...entity, name: 'Saved draft' })) as typeof fetch;
  function Fixture() {
    const [current, setCurrent] = useState(entity);
    return (
      <>
        <button type="button" onClick={() => setCurrent({ ...entity, name: 'Background name' })}>
          Refresh record
        </button>
        <EnvironmentForm entity={current} workspaceId="default" onSaved={saved} onCancel={() => {}} />
      </>
    );
  }
  mount(<Fixture />);
  fireEvent.change(screen.getByLabelText('Name'), { target: { value: 'Saved draft' } });
  fireEvent.click(screen.getByRole('button', { name: 'Refresh record' }));
  expect(screen.getByLabelText('Name')).toHaveProperty('value', 'Saved draft');
  fireEvent.click(screen.getByRole('button', { name: 'Save', exact: true }));
  await waitFor(() => expect(saved).toHaveBeenCalledTimes(1));
  await waitFor(() => expect(screen.queryByRole('button', { name: 'Save', exact: true })).toBeNull());
  expect(screen.getByLabelText('Name')).toHaveProperty('value', 'Saved draft');
});

test('background detail refresh preserves a draft and saving establishes the next editable baseline', async () => {
  let current = entity;
  let reads = 0;
  globalThis.fetch = mock(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(input instanceof Request ? input.url : String(input), window.location.origin);
    if (url.pathname.endsWith('/work')) return Response.json({ data: [], has_more: false });
    if (url.pathname.endsWith('/options')) return Response.json(noOptions);
    if (init?.method === 'POST') {
      current = { ...current, ...JSON.parse(String(init.body)), updated_at: '2026-09-22T00:02:00Z' };
    } else {
      reads++;
    }
    return Response.json(current);
  }) as typeof fetch;
  mount(<EnvironmentsPage />, '/workspaces/default/environments/env_form');
  await screen.findByLabelText('Name');
  fireEvent.change(screen.getByLabelText('Name'), { target: { value: 'Unsaved draft' } });

  current = { ...current, updated_at: '2026-09-22T00:01:00Z' };
  await act(async () => {
    onlineManager.setOnline(false);
    onlineManager.setOnline(true);
  });
  await waitFor(() => expect(reads).toBe(2));
  expect((screen.getByLabelText('Name') as HTMLInputElement).value).toBe('Unsaved draft');
  expect(screen.queryByText('Discard unsaved changes?')).toBeNull();

  fireEvent.click(screen.getByRole('button', { name: 'Save', exact: true }));
  await waitFor(() => expect(screen.queryByRole('button', { name: 'Save', exact: true })).toBeNull());
  await waitFor(() => expect(reads).toBe(3));
  expect((screen.getByLabelText('Name') as HTMLInputElement).value).toBe('Unsaved draft');
  fireEvent.change(screen.getByLabelText('Name'), { target: { value: 'Next draft' } });
  expect(screen.getByRole('button', { name: 'Save', exact: true })).toBeTruthy();
  current = { ...current, name: 'Server update', updated_at: '2026-09-22T00:03:00Z' };
  await act(async () => {
    onlineManager.setOnline(false);
    onlineManager.setOnline(true);
  });
  await waitFor(() => expect(reads).toBe(4));
  expect((screen.getByLabelText('Name') as HTMLInputElement).value).toBe('Next draft');
  fireEvent.click(screen.getByRole('button', { name: 'Discard', exact: true }));
  await waitFor(() => expect((screen.getByLabelText('Name') as HTMLInputElement).value).toBe('Server update'));
});

test('the terminal button follows the deployment switch and environment hosting', async () => {
  let options = { ...noOptions, terminal_enabled: true };
  globalThis.fetch = mock(async (input: RequestInfo | URL) => {
    const url = new URL(input instanceof Request ? input.url : String(input), window.location.origin);
    if (url.pathname.endsWith('/options')) return Response.json(options);
    if (url.pathname.endsWith('/work')) return Response.json({ data: [], has_more: false });
    return Response.json(entity);
  }) as typeof fetch;
  mount(<EnvironmentsPage />, '/workspaces/default/environments/env_form');
  expect(await screen.findByRole('button', { name: 'Terminal' })).toBeTruthy();
  cleanup();
  options = noOptions;
  mount(<EnvironmentsPage />, '/workspaces/default/environments/env_form');
  await screen.findByLabelText('Name');
  await waitFor(() => expect(screen.queryByRole('button', { name: 'Terminal' })).toBeNull());
});

test('archived environments cannot be edited', () => {
  mount(
    <EnvironmentForm
      entity={{ ...entity, state: 'archived', archived_at: entity.updated_at }}
      workspaceId="default"
      onSaved={() => {}}
      onCancel={() => {}}
    />,
  );
  expect((screen.getByLabelText('Name') as HTMLInputElement).readOnly).toBe(true);
  expect(screen.getByRole('radio', { name: 'Limited' }).getAttribute('aria-disabled')).toBe('true');
  expect(screen.queryByRole('button', { name: 'Add metadata' })).toBeNull();
});

test('archived detail explains its read-only state', async () => {
  globalThis.fetch = mock(async (input: RequestInfo | URL) => {
    if (String(input).includes('/work')) return Response.json({ data: [], has_more: false });
    return Response.json({ ...entity, state: 'archived', archived_at: entity.updated_at });
  }) as typeof fetch;
  mount(<EnvironmentsPage />, '/workspaces/default/environments/env_form');
  expect(await screen.findByText('Archived environment')).toBeTruthy();
  expect(screen.getByText('Archived', { exact: true })).toBeTruthy();
  expect(screen.getByText(/This environment is read-only/)).toBeTruthy();
  expect((screen.getByLabelText('Name') as HTMLInputElement).readOnly).toBe(true);
});

test('search and status filters reset pagination and request only matching pages', async () => {
  const requests: URL[] = [];
  globalThis.fetch = mock(async (input: RequestInfo | URL) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    requests.push(url);
    const page = url.searchParams.get('page');
    return Response.json({
      data: [{ ...entity, name: page || url.searchParams.get('search') || url.searchParams.get('status') || 'all' }],
      next_page: page === 'c2' ? null : page === 'c1' ? 'c2' : 'c1',
    });
  }) as typeof fetch;
  mount(
    <EnvironmentList
      workspaceId="default"
      listHref="/workspaces/default/environments"
      onPreview={() => {}}
      onAction={() => {}}
    />,
  );
  await screen.findByRole('link', { name: 'all', exact: true });
  fireEvent.click(screen.getByRole('button', { name: 'Next page' }));
  await screen.findByRole('link', { name: 'c1' });
  fireEvent.click(screen.getByRole('button', { name: 'Next page' }));
  await screen.findByRole('link', { name: 'c2' });
  const search = screen.getByRole('searchbox');
  fireEvent.change(search, { target: { value: 'Needle' } });
  await screen.findByRole('link', { name: 'Needle' });
  expect(requests.at(-1)?.searchParams.get('page')).toBeNull();
  expect(requests.filter((url) => url.searchParams.get('search') === 'Needle')).toHaveLength(1);
  fireEvent.change(search, { target: { value: '' } });
  await screen.findByRole('link', { name: 'all', exact: true });
  expect((screen.getByRole('button', { name: 'Previous page' }) as HTMLButtonElement).disabled).toBe(true);
  fireEvent.click(screen.getByRole('button', { name: 'Next page' }));
  await screen.findByRole('link', { name: 'c1' });
  fireEvent.click(screen.getByRole('combobox', { name: /Status All/ }));
  fireEvent.click(await screen.findByRole('option', { name: 'Active', exact: true }));
  await screen.findByRole('link', { name: 'active', exact: true });
  expect(requests.at(-1)?.searchParams.get('page')).toBeNull();
  expect(requests.at(-1)?.searchParams.get('include_archived')).toBe('false');
  expect((screen.getByRole('button', { name: 'Previous page' }) as HTMLButtonElement).disabled).toBe(true);
  fireEvent.click(screen.getByRole('combobox', { name: /Status Active/ }));
  fireEvent.click(await screen.findByRole('option', { name: 'All', exact: true }));
  await screen.findByRole('link', { name: 'all', exact: true });
  expect((screen.getByRole('button', { name: 'Previous page' }) as HTMLButtonElement).disabled).toBe(true);
});

test('selection and name links do not open preview; clicking the row does', async () => {
  globalThis.fetch = mock(
    async () =>
      new Response(JSON.stringify({ data: [entity], next_page: null }), {
        headers: { 'content-type': 'application/json' },
      }),
  ) as typeof fetch;
  const preview = mock();
  const action = mock();
  mount(
    <EnvironmentList
      workspaceId="default"
      listHref="/workspaces/default/environments"
      onPreview={preview}
      onAction={action}
    />,
  );
  const link = await screen.findByRole('link', { name: 'Tools' });
  fireEvent.click(screen.getByRole('checkbox', { name: 'Select Tools' }));
  expect(preview).not.toHaveBeenCalled();
  expect(screen.getByText('1 selected')).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Archive', exact: true }));
  expect(action.mock.calls[0][0].entities.map((value: EnvironmentApiResponse) => value.id)).toEqual(['env_form']);
  fireEvent.click(link);
  expect(preview).not.toHaveBeenCalled();
  expect(window.location.pathname).toBe('/workspaces/default/environments/env_form');
  fireEvent.click(link.closest('tr')!);
  expect(preview).toHaveBeenCalledWith('env_form', ['env_form']);
  expect(link.getAttribute('href')).toBe('/workspaces/default/environments/env_form');
});

test('package edits replace saved build status without affecting unrelated form edits', async () => {
  const packaged = { ...entity, config: { type: 'cloud', packages: { npm: ['is-number@7.0.0'] } } };
  globalThis.fetch = mock(async (input: RequestInfo | URL) => {
    const url = new URL(input instanceof Request ? input.url : String(input), window.location.origin);
    if (url.pathname.endsWith('/options')) return Response.json(noOptions);
    if (url.pathname.endsWith('/work')) return Response.json({ data: [], has_more: false });
    if (url.pathname.endsWith('/prebuild'))
      return Response.json({
        build: {
          state: 'ready',
          stage: 'template',
          active_template_source: 'current',
          can_start: false,
          can_cancel: false,
        },
      });
    return Response.json(packaged);
  }) as typeof fetch;
  mount(<EnvironmentsPage />, '/workspaces/default/environments/env_form');
  expect(await screen.findByText('Ready')).toBeTruthy();
  fireEvent.change(screen.getByLabelText('Name'), { target: { value: 'Renamed' } });
  expect(screen.getByText('Ready')).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Remove is-number@7.0.0' }));
  expect(screen.queryByText('Ready')).toBeNull();
  expect(screen.getByText('Unsaved', { exact: true })).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Discard', exact: true }));
  expect(await screen.findByText('Ready')).toBeTruthy();
});

test('packages support the Add button and Enter while preserving version syntax and IME input', async () => {
  mount(<EnvironmentForm workspaceId="default" onSaved={() => {}} onCancel={() => {}} />);
  fireEvent.click(screen.getByRole('button', { name: 'Add Python pip' }));
  fireEvent.click(screen.getByRole('button', { name: 'Add Python packages' }));
  const input = await screen.findByLabelText('Python packages to add');
  const add = screen.getByRole('button', { name: 'Add', exact: true });
  expect((add as HTMLButtonElement).disabled).toBe(true);
  fireEvent.change(input, { target: { value: 'pyfiglet==1.0.4' } });
  fireEvent.click(add);
  expect(screen.getByRole('button', { name: 'Remove pyfiglet==1.0.4' })).toBeTruthy();

  fireEvent.click(screen.getByRole('button', { name: 'Add Python packages' }));
  const nextInput = await screen.findByLabelText('Python packages to add');
  fireEvent.change(nextInput, { target: { value: 'pandas==2.2.0' } });
  fireEvent.keyDown(nextInput, { key: 'Enter', isComposing: true });
  expect(screen.queryByRole('button', { name: 'Remove pandas==2.2.0' })).toBeNull();
  fireEvent.keyDown(nextInput, { key: 'Enter' });
  expect(screen.getByRole('button', { name: 'Remove pandas==2.2.0' })).toBeTruthy();
});

test('opening logs drains pages, strips split ANSI colors, and preserves literal text', async () => {
  const packaged = { ...entity, config: { type: 'cloud', packages: { npm: ['is-number@7.0.0'] } } };
  const requests: URL[] = [];
  globalThis.fetch = mock(async (input: RequestInfo | URL) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    requests.push(url);
    if (url.pathname.endsWith('/options')) return Response.json(noOptions);
    if (url.pathname.endsWith('/work')) return Response.json({ data: [], has_more: false });
    if (url.pathname.endsWith('/logs'))
      return Response.json(
        url.searchParams.get('cursor') === 'next'
          ? { text: '196m\nfinished pyfiglet==1.0.4\u001b[39m', next_cursor: '', complete: true }
          : { text: '<script>literal log</script>\u001b[38;5;', next_cursor: 'next', complete: false },
      );
    if (url.pathname.endsWith('/prebuild'))
      return Response.json({
        build: {
          job_id: '9007199254740993',
          state: 'running',
          stage: 'image',
          can_start: false,
          can_cancel: false,
          image_logs: true,
          template_logs: false,
        },
      });
    return Response.json(packaged);
  }) as typeof fetch;
  mount(<EnvironmentsPage />, '/workspaces/default/environments/env_form');
  await screen.findByText('Building');
  expect(requests.some((url) => url.pathname.endsWith('/logs'))).toBe(false);
  fireEvent.click(screen.getByRole('button', { name: 'Logs' }));
  expect(screen.queryByRole('button', { name: 'Cancel', exact: true })).toBeNull();
  expect((await screen.findByText(/finished/)).textContent).toBe(
    '<script>literal log</script>\nfinished pyfiglet==1.0.4',
  );
  const logs = requests.filter((url) => url.pathname.endsWith('/logs'));
  expect(logs.map((url) => url.searchParams.get('cursor'))).toEqual(['', 'next']);
  for (const url of logs) {
    expect(url.searchParams.get('stage')).toBe('image');
    expect(url.searchParams.get('job_id')).toBe('9007199254740993');
  }
  expect(document.querySelector('script')).toBeNull();
});

test('logs wait at the live tail and automatically read the final failure', async () => {
  const cursors: string[] = [];
  globalThis.fetch = mock(async (input: RequestInfo | URL) => {
    cursors.push(new URL(String(input), 'https://oma.duck.ai').searchParams.get('cursor') || '');
    return Response.json(
      cursors.length === 1
        ? { text: 'Starting build\n', next_cursor: 'tail', complete: false }
        : cursors.length === 2
          ? { text: '', next_cursor: 'tail', complete: false }
          : { text: 'ERROR: Invalid requirement', next_cursor: '', complete: true },
    );
  }) as typeof fetch;
  mount(<EnvironmentPrebuildLogs environmentId="env_form" workspaceId="default" jobId="42" stage="image" />);
  await waitFor(() => expect(cursors).toEqual(['', 'tail']));
  await new Promise((resolve) => setTimeout(resolve, 100));
  expect(cursors).toEqual(['', 'tail']);
  expect(await screen.findByText(/ERROR: Invalid requirement/, {}, { timeout: 4000 })).toBeTruthy();
  expect(cursors).toEqual(['', 'tail', 'tail']);
  expect(screen.queryByRole('button')).toBeNull();
});

test('an expired log cursor reloads from the beginning and replaces cached output', async () => {
  const cursors: string[] = [];
  globalThis.fetch = mock(async (input: RequestInfo | URL) => {
    cursors.push(new URL(String(input), 'https://oma.duck.ai').searchParams.get('cursor') || '');
    if (cursors.length === 2)
      return Response.json(
        { error: { type: 'conflict_error', message: 'Build log changed; reload logs from the beginning' } },
        { status: 409 },
      );
    return Response.json(
      cursors.length === 1
        ? { text: 'Old log content', next_cursor: 'oversized', complete: false }
        : { text: 'Replacement log content', next_cursor: '', complete: true },
    );
  }) as typeof fetch;
  mount(<EnvironmentPrebuildLogs environmentId="env_form" workspaceId="default" jobId="42" stage="image" />);
  expect(await screen.findByRole('alert')).toBeTruthy();
  expect(screen.getByText('Old log content')).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Reload from beginning' }));
  expect(await screen.findByText('Replacement log content')).toBeTruthy();
  expect(screen.queryByText('Old log content')).toBeNull();
  expect(cursors).toEqual(['', 'oversized', '']);
});

test('a log download failure retains output and retries the same cursor', async () => {
  const cursors: string[] = [];
  globalThis.fetch = mock(async (input: RequestInfo | URL) => {
    cursors.push(new URL(String(input), 'https://oma.duck.ai').searchParams.get('cursor') || '');
    if (cursors.length === 2) return Response.json({ error: { message: 'unavailable' } }, { status: 502 });
    return Response.json(
      cursors.length === 1
        ? { text: 'Starting build\n', next_cursor: 'tail', complete: false }
        : { text: 'Final failure log', next_cursor: '', complete: true },
    );
  }) as typeof fetch;
  mount(<EnvironmentPrebuildLogs environmentId="env_form" workspaceId="default" jobId="42" stage="image" />);
  expect(await screen.findByRole('alert')).toBeTruthy();
  expect(screen.getByText('Starting build')).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
  expect(await screen.findByText(/Final failure log/)).toBeTruthy();
  expect(cursors).toEqual(['', 'tail', 'tail']);
});

test('failed cancel refreshes the job ID before the next cancellation', async () => {
  const packaged = { ...entity, config: { type: 'cloud', packages: { npm: ['is-number@7.0.0'] } } };
  let jobId = '9007199254740993';
  const cancellations: unknown[] = [];
  globalThis.fetch = mock(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname.endsWith('/options')) return Response.json(noOptions);
    if (url.pathname.endsWith('/work')) return Response.json({ data: [], has_more: false });
    if (init?.method === 'POST') {
      cancellations.push(JSON.parse(String(init.body)));
      jobId = '9007199254740994';
      if (cancellations.length === 1) return Response.json({ error: { message: 'stale job' } }, { status: 409 });
      return new Response(null, { status: 202 });
    }
    if (url.pathname.endsWith('/prebuild'))
      return Response.json({
        build: { job_id: jobId, state: 'running', stage: 'image', can_start: false, can_cancel: true },
      });
    return Response.json(packaged);
  }) as typeof fetch;
  mount(<EnvironmentsPage />, '/workspaces/default/environments/env_form');
  fireEvent.click(await screen.findByRole('button', { name: 'Details' }));
  const cancelButtons = screen.getAllByRole('button', { name: 'Cancel', exact: true });
  fireEvent.click(cancelButtons.at(-1)!);
  expect(await screen.findByText('Could not complete the request. Try again.')).toBeTruthy();
  await waitFor(() =>
    expect((screen.getAllByRole('button', { name: 'Cancel', exact: true }).at(-1) as HTMLButtonElement).disabled).toBe(
      false,
    ),
  );
  fireEvent.click(screen.getAllByRole('button', { name: 'Cancel', exact: true }).at(-1)!);
  await waitFor(() => expect(cancellations).toEqual([{ job_id: '9007199254740993' }, { job_id: '9007199254740994' }]));
  await waitFor(() => expect(screen.queryByText('Could not complete the request. Try again.')).toBeNull());
});

test('template failures show the actual error even without template logs', async () => {
  const packaged = { ...entity, config: { type: 'cloud', packages: { npm: ['is-number'] } } };
  const message = 'MANIFEST_UNKNOWN: the previous image no longer exists';
  globalThis.fetch = mock(async (input: RequestInfo | URL) => {
    const url = new URL(String(input), 'https://oma.duck.ai');
    if (url.pathname.endsWith('/options')) return Response.json(noOptions);
    if (url.pathname.endsWith('/work')) return Response.json({ data: [], has_more: false });
    if (url.pathname.endsWith('/logs')) return Response.json({ text: 'image build logs', complete: true });
    if (url.pathname.endsWith('/prebuild'))
      return Response.json({
        build: {
          job_id: '42',
          stage: 'template',
          state: 'failed',
          message,
          can_start: true,
          image_logs: true,
          template_logs: false,
        },
      });
    return Response.json(packaged);
  }) as typeof fetch;
  mount(<EnvironmentsPage />, '/workspaces/default/environments/env_form');
  fireEvent.click(await screen.findByRole('button', { name: 'Logs' }));
  expect((await screen.findByText(message, { selector: 'pre' })).tagName).toBe('PRE');
  expect(screen.queryByRole('alert')).toBeNull();
  expect(screen.getByRole('button', { name: /Build template/ }).getAttribute('aria-pressed')).toBe('true');
  fireEvent.click(screen.getByRole('button', { name: /Build image/ }));
  expect(await screen.findByText('image build logs')).toBeTruthy();
  expect(screen.queryByText(message, { selector: 'pre' })).toBeNull();
  fireEvent.click(screen.getByRole('button', { name: /Build template/ }));
  expect(screen.getByText(message, { selector: 'pre' }).tagName).toBe('PRE');
});
