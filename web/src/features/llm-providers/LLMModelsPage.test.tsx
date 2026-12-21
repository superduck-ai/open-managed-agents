import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import {
  RouterContextProvider,
  createBrowserHistory,
  createRootRoute,
  createRoute,
  createRouter,
} from '@tanstack/react-router';
import { afterEach, describe, expect, mock, spyOn, test } from 'bun:test';
import { useEffect, type ReactNode } from 'react';
import { AuthContext, type AuthContextValue } from '../../shared/auth/context';
import { I18nProvider } from '../../shared/i18n';
import type { Locale } from '../../shared/i18n';
import { toast, Toaster } from '../../shared/ui/sonner';
import { defaultWorkspace } from '../../shared/workspaces/api';
import { WorkspaceContext, type WorkspaceContextValue } from '../../shared/workspaces/context';
import { resetTestDom } from '../../test/setup';
import { LLMModelsPage } from './LLMModelsPage';
import type { LLMModel, LLMProvider } from './api';

const testingLibrary = await import('@testing-library/react');
const { act, cleanup, fireEvent, render, screen, waitFor, within } = testingLibrary;

const originalFetch = globalThis.fetch;

afterEach(() => {
  cleanup();
  toast.dismiss();
  globalThis.fetch = originalFetch;
  window.localStorage.clear();
  window.sessionStorage.clear();
});

describe('LLM models page', () => {
  test('late model check does not return to the previous workspace', async () => {
    const returnTo = '/workspaces/default/agent-quickstart?mode=api';
    resetTestDom(`https://oma.duck.ai/settings/llm?returnTo=${encodeURIComponent(returnTo)}`);
    mockProvidersApi();
    const baseFetch = globalThis.fetch;
    let resolveModels!: (response: Response) => void;
    const modelsResponse = new Promise<Response>((resolve) => {
      resolveModels = resolve;
    });
    let modelReads = 0;
    globalThis.fetch = (async (input, init) => {
      if (String(input).includes('/v1/models')) {
        modelReads++;
        return modelsResponse;
      }
      return baseFetch(input, init);
    }) as typeof fetch;
    const assign = spyOn(window.location, 'assign').mockImplementation(() => undefined);
    try {
      const view = renderPage();
      await screen.findByText('No providers yet');
      await createProvider('Setup', 'https://model.example.test', 'test-key', ['test-model']);
      await waitFor(() => expect(modelReads).toBe(1));
      view.switchScope('org_test', 'other');
      await act(async () => {
        resolveModels(jsonResponse({ data: [{ id: 'test-model' }], has_more: false }));
      });
      expect(assign).not.toHaveBeenCalled();
    } finally {
      assign.mockRestore();
    }
  });

  test('workspace switch preserves drafts and the shared catalog while organization switch resets them', async () => {
    resetTestDom('https://oma.duck.ai/settings/llm');
    const api = mockProvidersApi([], { organizationProvider: organizationProvider() });
    const view = renderPage('en', 'user');
    fireEvent.click(await screen.findByRole('button', { name: 'Add provider', exact: true }));
    fireEvent.click(screen.getByRole('tab', { name: 'Custom model API' }));
    fireEvent.change(screen.getByLabelText('Provider ID'), { target: { value: 'unsaved' } });
    const reads = api.requests.filter((request) => request.url.endsWith('/llm_providers')).length;
    view.switchScope('org_test', 'other');
    expect(screen.getByLabelText('Provider ID')).toHaveProperty('value', 'unsaved');
    expect(api.requests.filter((request) => request.url.endsWith('/llm_providers'))).toHaveLength(reads);
    view.switchScope('different-org', 'other');
    expect(screen.queryByRole('dialog')).toBeNull();
    await waitFor(() =>
      expect(
        api.requests.some((request) => request.url === '/api/console/organizations/different-org/llm_providers'),
      ).toBe(true),
    );
  });

  test.each(['user', 'admin'])('server denies management of another creator even for client role %s', async (role) => {
    resetTestDom('https://oma.duck.ai/settings/llm');
    const provider = {
      ...organizationProvider(),
      created_by: { account_uuid: 'other', name: 'Alice' },
      can_manage: false,
    };
    const api = mockProvidersApi(['new-model'], { organizationProvider: provider });
    renderPage('en', role);
    fireEvent.click(await screen.findByRole('button', { name: provider.name, exact: true }));
    expect(screen.getByText('Created by Alice')).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Edit' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Delete' })).toBeNull();
    fireEvent.change(screen.getByLabelText('Search models'), { target: { value: 'new-model' } });
    expect(screen.queryByRole('button', { name: /Add new-model/ })).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Refresh model list' }));
    await waitFor(() => expect(api.requests.filter((request) => request.method === 'GET')).toHaveLength(2));
    expect(api.requests.every((request) => request.method === 'GET' && !request.url.includes('/workspaces/'))).toBe(
      true,
    );
    expect(screen.getByRole('button', { name: 'Add provider' })).toBeTruthy();
    expect(screen.queryByRole('navigation', { name: 'Model scope' })).toBeNull();
  });

  test.each([null, { account_uuid: 'deleted', name: '' }])(
    'displays explicit missing creator labels',
    async (creator) => {
      resetTestDom('https://oma.duck.ai/settings/llm');
      mockProvidersApi([], {
        organizationProvider: { ...organizationProvider(), created_by: creator, can_manage: false },
      });
      renderPage('en', 'user');
      expect(
        await screen.findByText(creator ? 'Created by Unavailable user' : 'Created by Legacy / system configuration'),
      ).toBeTruthy();
      fireEvent.click(screen.getByRole('button', { name: 'Organization default', exact: true }));
      expect(screen.queryByRole('button', { name: 'Edit' })).toBeNull();
    },
  );

  test.each(['owner', 'organization administrator'])('%s can manage according to server permission', async (actor) => {
    resetTestDom('https://oma.duck.ai/settings/llm');
    const provider = {
      ...organizationProvider(),
      created_by: actor === 'owner' ? { account_uuid: 'acct_test', name: 'Me' } : null,
      can_manage: true,
    };
    mockProvidersApi([], { organizationProvider: provider });
    renderPage('en', actor === 'owner' ? 'user' : 'admin');
    fireEvent.click(await screen.findByRole('button', { name: provider.name, exact: true }));
    expect(screen.getByRole('button', { name: 'Edit' })).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Delete' })).toBeTruthy();
  });

  test('refresh synchronizes only manageable connections and refetches the shared list', async () => {
    resetTestDom('https://oma.duck.ai/settings/llm');
    const mine = { ...organizationProvider(), id: 'mine', slug: 'mine', name: 'Mine' };
    const other = { ...organizationProvider(), id: 'other', slug: 'other', name: 'Other', can_manage: false };
    const api = mockProvidersApi(['new-model'], { organizationProviders: [mine, other] });
    renderPage('en', 'user');
    await screen.findByRole('button', { name: 'Mine', exact: true });
    fireEvent.click(screen.getByRole('button', { name: 'Refresh model list' }));
    await waitFor(() => expect(api.requests.filter((request) => request.method === 'GET')).toHaveLength(2));
    expect(api.requests.filter((request) => request.method === 'POST').map((request) => request.url)).toEqual([
      '/api/console/organizations/org_test/llm_providers/mine/models/sync',
    ]);
  });

  test.each(['create', 'edit', 'cancel-create', 'remount-create'])(
    'invalidates a pending quickstart return after reopening the provider form: %s',
    async (action) => {
      const returnTo = '/workspaces/default/agent-quickstart?mode=api';
      resetTestDom(`https://oma.duck.ai/workspaces/default/llm-models?returnTo=${encodeURIComponent(returnTo)}`);
      mockProvidersApi();
      const baseFetch = globalThis.fetch;
      let resolveModels: ((response: Response) => void) | undefined;
      const modelsResponse = new Promise<Response>((resolve) => {
        resolveModels = resolve;
      });
      let modelReads = 0;
      globalThis.fetch = (async (input, init) => {
        if (String(input).includes('/v1/models')) {
          modelReads++;
          return modelsResponse;
        }
        return baseFetch(input, init);
      }) as typeof fetch;
      const assign = spyOn(window.location, 'assign').mockImplementation(() => undefined);
      try {
        renderPage();
        await screen.findByText('No providers yet');
        await createProvider('Setup', 'https://model.example.test', 'test-key', ['test-model']);
        await waitFor(() => expect(modelReads).toBe(1));
        if (action === 'remount-create') {
          cleanup();
          renderPage();
          await screen.findByRole('button', { name: 'Add provider', exact: true });
        }
        if (action === 'edit') {
          fireEvent.click(screen.getByRole('button', { name: 'Setup', exact: true }));
          fireEvent.click(await screen.findByRole('button', { name: 'Edit', exact: true }));
        } else {
          fireEvent.click(screen.getByRole('button', { name: 'Add provider', exact: true }));
          fireEvent.click(screen.getByRole('tab', { name: 'Custom model API' }));
        }
        const dialog = screen.getByRole('dialog', { name: action === 'edit' ? 'Edit provider' : 'Add provider' });
        const name = within(dialog).getByLabelText('Display name');
        fireEvent.change(name, { target: { value: 'Unsaved provider draft' } });
        if (action === 'cancel-create') {
          fireEvent.click(within(dialog).getByRole('button', { name: 'Cancel', exact: true }));
          await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
        }
        await act(async () => {
          resolveModels!(jsonResponse({ data: [{ id: 'test-model' }], has_more: false }));
        });
        expect(assign).not.toHaveBeenCalled();
        if (action !== 'cancel-create') {
          expect(screen.getByRole('dialog')).toBe(dialog);
          expect(name).toHaveProperty('value', 'Unsaved provider draft');
        }
      } finally {
        assign.mockRestore();
      }
    },
  );

  test.each([false, true])('quickstart setup returns only after usable models exist: %s', async (available) => {
    const returnTo = '/workspaces/default/agent-quickstart?mode=api';
    resetTestDom(`https://oma.duck.ai/workspaces/default/llm-models?returnTo=${encodeURIComponent(returnTo)}`);
    mockProvidersApi();
    const baseFetch = globalThis.fetch;
    let modelReads = 0;
    globalThis.fetch = (async (input, init) => {
      if (String(input).includes('/v1/models')) {
        modelReads++;
        return jsonResponse({ data: available ? [{ id: 'test-model' }] : [], has_more: false });
      }
      return baseFetch(input, init);
    }) as typeof fetch;
    const assign = spyOn(window.location, 'assign').mockImplementation(() => undefined);
    try {
      renderPage();
      await screen.findByText('No providers yet');
      await createProvider('Setup', 'https://model.example.test', 'test-key', ['test-model']);
      await waitFor(() => expect(modelReads).toBe(1));
      if (available) expect(assign).toHaveBeenCalledWith(returnTo);
      else expect(assign).not.toHaveBeenCalled();
    } finally {
      assign.mockRestore();
    }
  });

  test.each(['context', 'output', 'image', 'whitespace'])(
    'rejects a model row with %s settings and no Model ID',
    async (setting) => {
      resetTestDom('https://oma.duck.ai/settings/llm');
      const api = mockProvidersApi([], { organizationProvider: organizationProvider() });
      renderPage('en', 'admin', 'organization');
      fireEvent.click(await screen.findByRole('button', { name: 'Organization default' }));
      fireEvent.click(screen.getByRole('button', { name: 'Edit' }));
      const dialog = screen.getByRole('dialog', { name: 'Edit provider' });
      fireEvent.change(within(dialog).getByLabelText('Model ID 1'), {
        target: { value: setting === 'whitespace' ? '   ' : '' },
      });
      fireEvent.click(within(dialog).getByRole('button', { name: 'Model parameters 1' }));
      if (setting === 'image') fireEvent.click(within(dialog).getByRole('checkbox', { name: 'Image' }));
      else
        fireEvent.change(
          within(dialog).getByLabelText(setting === 'output' ? 'Maximum output tokens 1' : 'Context window 1'),
          { target: { value: '32K' } },
        );
      fireEvent.click(within(dialog).getByRole('button', { name: 'Save' }));
      expect(within(dialog).getByText('Model ID is required when model parameters are configured.')).toBeTruthy();
      expect(api.requests.filter((request) => request.method === 'PUT')).toHaveLength(0);
    },
  );

  test('allows an untouched empty model placeholder', async () => {
    resetTestDom('https://oma.duck.ai/settings/llm');
    const provider = organizationProvider();
    provider.models = [];
    const api = mockProvidersApi([], { organizationProvider: provider });
    renderPage('en', 'admin', 'organization');
    fireEvent.click(await screen.findByRole('button', { name: 'Organization default' }));
    fireEvent.click(screen.getByRole('button', { name: 'Edit' }));
    const dialog = screen.getByRole('dialog', { name: 'Edit provider' });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Add model' }));
    fireEvent.click(within(dialog).getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    expect(api.requests.findLast((request) => request.method === 'PUT')?.body?.models).toEqual([]);
  });

  test('preserves expanded model parameters when removing an earlier row and editing the model ID', async () => {
    resetTestDom('https://oma.duck.ai/settings/llm');
    const provider = organizationProvider();
    provider.models = [{ id: 'first' }, { id: 'second', context_window: 1000000 }];
    mockProvidersApi([], { organizationProvider: provider });
    renderPage('en', 'admin', 'organization');
    fireEvent.click(await screen.findByRole('button', { name: provider.name, exact: true }));
    fireEvent.click(screen.getByRole('button', { name: 'Edit' }));
    const dialog = screen.getByRole('dialog', { name: 'Edit provider' });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Model parameters 2' }));
    fireEvent.click(within(dialog).getAllByRole('button', { name: 'Remove model' })[0]!);
    expect(within(dialog).getByLabelText('Model ID 1').getAttribute('value')).toBe('second');
    expect(within(dialog).getByRole('button', { name: 'Model parameters 1' }).getAttribute('aria-expanded')).toBe(
      'true',
    );
    expect(within(dialog).getByLabelText('Context window 1').getAttribute('value')).toBe('1000000');
    fireEvent.change(within(dialog).getByLabelText('Model ID 1'), { target: { value: 'renamed' } });
    expect(within(dialog).getByRole('button', { name: 'Model parameters 1' }).getAttribute('aria-expanded')).toBe(
      'true',
    );
  });

  test('edits and reloads the context window for an individual organization model', async () => {
    resetTestDom('https://oma.duck.ai/settings/llm');
    const api = mockProvidersApi([], { organizationProvider: organizationProvider() });
    renderPage('en', 'admin', 'organization');
    fireEvent.click(await screen.findByRole('button', { name: 'Organization default' }));
    fireEvent.click(screen.getByRole('button', { name: 'Edit' }));
    let dialog = screen.getByRole('dialog', { name: 'Edit provider' });
    expect(within(dialog).queryByLabelText('Provider ID')).toBeNull();
    fireEvent.click(within(dialog).getByRole('button', { name: 'Model parameters 1' }));
    expect(within(dialog).getByRole('checkbox', { name: 'Text' }).getAttribute('aria-checked')).toBe('true');
    expect(within(dialog).getByRole('checkbox', { name: 'Text' }).getAttribute('aria-disabled') === 'true').toBe(true);
    expect(within(dialog).getByRole('checkbox', { name: 'Image' }).getAttribute('aria-checked')).toBe('false');
    fireEvent.click(within(dialog).getByRole('checkbox', { name: 'Image' }));
    await waitFor(() =>
      expect(within(dialog).getByRole('checkbox', { name: 'Image' }).getAttribute('aria-checked')).toBe('true'),
    );
    fireEvent.change(within(dialog).getByLabelText('Maximum output tokens 1'), { target: { value: '128K' } });
    fireEvent.change(within(dialog).getByLabelText('Context window 1'), { target: { value: '1M' } });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    expect(api.requests.findLast((request) => request.method === 'PUT')?.body?.models).toEqual([
      { id: 'shared-model', context_window: 1000000, max_output_tokens: 128000, input_modalities: ['text', 'image'] },
    ]);
    fireEvent.click(screen.getByRole('button', { name: 'Edit' }));
    dialog = screen.getByRole('dialog', { name: 'Edit provider' });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Model parameters 1' }));
    expect((within(dialog).getByLabelText('Context window 1') as HTMLInputElement).value).toBe('1000000');
    expect((within(dialog).getByLabelText('Maximum output tokens 1') as HTMLInputElement).value).toBe('128000');
    expect(within(dialog).getByRole('checkbox', { name: 'Image' }).getAttribute('aria-checked')).toBe('true');
    fireEvent.click(within(dialog).getByRole('checkbox', { name: 'Text' }));
    await waitFor(() =>
      expect(within(dialog).getByRole('checkbox', { name: 'Image' }).getAttribute('aria-disabled') === 'true').toBe(
        true,
      ),
    );
    fireEvent.change(within(dialog).getByLabelText('Context window 1'), { target: { value: '-1' } });
    const writes = api.requests.filter((request) => request.method === 'PUT').length;
    fireEvent.click(within(dialog).getByRole('button', { name: 'Save' }));
    expect(
      await within(dialog).findByText('Token limits must be positive integers; K and M suffixes are supported.'),
    ).toBeTruthy();
    expect(api.requests.filter((request) => request.method === 'PUT')).toHaveLength(writes);
  });

  test.each(['organization', 'workspace'] as const)(
    'fetches available models using saved %s credentials without saving the draft',
    async (scope) => {
      resetTestDom(
        scope === 'organization'
          ? 'https://oma.duck.ai/settings/llm'
          : 'https://oma.duck.ai/workspaces/default/llm-models',
      );
      const provider = organizationProvider();
      if (scope === 'workspace') {
        provider.id = 'workspace-provider';
        provider.name = 'Workspace gateway';
        provider.slug = 'gateway';
      }
      const api = mockProvidersApi(
        ['shared-model', 'new-model'],
        scope === 'organization' ? { organizationProvider: provider } : { initialProviders: [provider] },
      );
      renderPage('en', 'admin', scope);
      fireEvent.click(await screen.findByRole('button', { name: provider.name, exact: true }));
      fireEvent.click(screen.getByRole('button', { name: 'Edit', exact: true }));
      const dialog = screen.getByRole('dialog', { name: 'Edit provider' });
      fireEvent.click(within(dialog).getByRole('button', { name: 'Model parameters 1' }));
      fireEvent.change(within(dialog).getByLabelText('Context window 1'), { target: { value: '1M' } });
      fireEvent.click(within(dialog).getByRole('button', { name: 'Get available models' }));
      fireEvent.click(await screen.findByRole('button', { name: 'Add selected models' }));
      await waitFor(() =>
        expect(
          within(dialog)
            .getAllByRole('textbox')
            .some((input) => (input as HTMLInputElement).value === 'new-model'),
        ).toBe(true),
      );
      expect((within(dialog).getByLabelText('Context window 1') as HTMLInputElement).value).toBe('1M');
      expect(
        api.requests.some(
          (request) =>
            request.url.endsWith('/models/preview') && request.method === 'POST' && request.body === undefined,
        ),
      ).toBe(true);
      expect(api.requests.some((request) => request.method === 'PUT' || request.url.endsWith('/models/sync'))).toBe(
        false,
      );
      const fetches = api.requests.filter((request) => request.url.endsWith('/models/preview')).length;
      fireEvent.change(within(dialog).getByLabelText('Base URL'), { target: { value: 'https://changed.example.com' } });
      fireEvent.click(within(dialog).getByRole('button', { name: 'Get available models' }));
      expect(
        await within(dialog).findByText('Enter an API key to fetch models after changing the endpoint or protocol.'),
      ).toBeTruthy();
      expect(api.requests.filter((request) => request.url.endsWith('/models/preview')).length).toBe(fetches);
      fireEvent.click(within(dialog).getByRole('button', { name: 'Cancel' }));
      await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
      fireEvent.click(screen.getByRole('button', { name: 'Edit', exact: true }));
      expect(
        within(screen.getByRole('dialog'))
          .getAllByRole('textbox')
          .some((input) => (input as HTMLInputElement).value === 'new-model'),
      ).toBe(false);
    },
  );

  test('keeps Provider ID independent from the display name and requires it on creation', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/llm-models');
    const api = mockProvidersApi();
    renderPage();
    fireEvent.click(await screen.findByRole('button', { name: 'Add provider' }));
    const dialog = screen.getByRole('dialog', { name: 'Add provider' });
    fireEvent.click(within(dialog).getByRole('tab', { name: 'Custom model API' }));
    const inputs = within(dialog).getAllByRole('textbox');
    expect(inputs[0]).toBe(within(dialog).getByLabelText('Provider ID'));
    expect(inputs[1]).toBe(within(dialog).getByLabelText('Display name'));
    fireEvent.change(within(dialog).getByLabelText('Display name'), { target: { value: 'Gateway' } });
    fireEvent.change(within(dialog).getByLabelText('Base URL'), { target: { value: 'https://models.example.com' } });
    fireEvent.change(within(dialog).getByLabelText('API key'), { target: { value: 'test-key' } });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Save' }));
    expect(await within(dialog).findByText('Provider ID is required.')).toBeTruthy();
    expect(api.requests.every((request) => request.method === 'GET')).toBe(true);
    fireEvent.change(within(dialog).getByLabelText('Provider ID'), { target: { value: 'acme-gateway' } });
    fireEvent.change(within(dialog).getByLabelText('Display name'), { target: { value: 'My gateway' } });
    expect((within(dialog).getByLabelText('Provider ID') as HTMLInputElement).value).toBe('acme-gateway');
    fireEvent.click(within(dialog).getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    expect(api.requests.findLast((request) => request.method === 'POST')?.body).toMatchObject({
      slug: 'acme-gateway',
      name: 'My gateway',
    });
  });

  test('shows capacity hints without saving implicit defaults', async () => {
    resetTestDom('https://oma.duck.ai/settings/llm');
    const api = mockProvidersApi([], { organizationProvider: organizationProvider() });
    renderPage('en', 'admin', 'organization');
    fireEvent.click(await screen.findByRole('button', { name: 'Organization default', exact: true }));
    fireEvent.click(screen.getByRole('button', { name: 'Edit', exact: true }));
    let dialog = screen.getByRole('dialog', { name: 'Edit provider' });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Model parameters 1' }));
    for (const [name, hint] of [
      ['Context window 1', '262144'],
      ['Maximum output tokens 1', '32768'],
    ]) {
      const input = within(dialog).getByLabelText(name!) as HTMLInputElement;
      expect(input.value).toBe('');
      expect(input.placeholder).toBe(hint!);
    }
    fireEvent.click(within(dialog).getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    const body = api.requests.findLast((request) => request.method === 'PUT')?.body;
    expect(body?.models).toEqual([{ id: 'shared-model' }]);
    fireEvent.click(screen.getByRole('button', { name: 'Edit', exact: true }));
    dialog = screen.getByRole('dialog', { name: 'Edit provider' });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Model parameters 1' }));
    expect((within(dialog).getByLabelText('Context window 1') as HTMLInputElement).value).toBe('');
    expect((within(dialog).getByLabelText('Maximum output tokens 1') as HTMLInputElement).value).toBe('');
  });

  test('follows catalog capabilities until input types are chosen explicitly', async () => {
    resetTestDom('https://oma.duck.ai/settings/llm');
    const api = mockProvidersApi([], { organizationProvider: organizationProvider() });
    renderPage('en', 'admin', 'organization');
    fireEvent.click(await screen.findByRole('button', { name: 'Organization default', exact: true }));
    fireEvent.click(screen.getByRole('button', { name: 'Edit', exact: true }));
    const dialog = screen.getByRole('dialog', { name: 'Edit provider' });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Model parameters 1' }));
    const image = () => within(dialog).getByRole('checkbox', { name: 'Image' });
    expect(image().getAttribute('aria-checked')).toBe('false');
    fireEvent.change(within(dialog).getByLabelText('Model ID 1'), { target: { value: 'glm-5.3' } });
    await waitFor(() =>
      expect((within(dialog).getByLabelText('Context window 1') as HTMLInputElement).placeholder).toBe('1M'),
    );
    expect((within(dialog).getByLabelText('Maximum output tokens 1') as HTMLInputElement).placeholder).toBe('131072');
    fireEvent.change(within(dialog).getByLabelText('Context window 1'), { target: { value: '128000' } });
    expect((within(dialog).getByLabelText('Maximum output tokens 1') as HTMLInputElement).placeholder).toBe('32768');
    fireEvent.change(within(dialog).getByLabelText('Context window 1'), { target: { value: '' } });
    expect(image().getAttribute('aria-checked')).toBe('true');
    expect(within(dialog).queryByRole('button', { name: 'Use recommended' })).toBeNull();
    fireEvent.click(image());
    expect(image().getAttribute('aria-checked')).toBe('false');
    fireEvent.click(within(dialog).getByRole('button', { name: 'Use recommended' }));
    expect(image().getAttribute('aria-checked')).toBe('true');
    fireEvent.click(within(dialog).getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    expect(api.requests.findLast((request) => request.method === 'PUT')?.body?.models).toEqual([{ id: 'glm-5.3' }]);
  });

  test('saves input types chosen against the catalog recommendation', async () => {
    resetTestDom('https://oma.duck.ai/settings/llm');
    const api = mockProvidersApi([], { organizationProvider: organizationProvider() });
    renderPage('en', 'admin', 'organization');
    fireEvent.click(await screen.findByRole('button', { name: 'Organization default', exact: true }));
    fireEvent.click(screen.getByRole('button', { name: 'Edit', exact: true }));
    const dialog = screen.getByRole('dialog', { name: 'Edit provider' });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Model parameters 1' }));
    fireEvent.change(within(dialog).getByLabelText('Model ID 1'), { target: { value: 'glm-5.3' } });
    const image = within(dialog).getByRole('checkbox', { name: 'Image' });
    await waitFor(() => expect(image.getAttribute('aria-checked')).toBe('true'));
    fireEvent.click(image);
    fireEvent.click(within(dialog).getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    expect(api.requests.findLast((request) => request.method === 'PUT')?.body?.models).toEqual([
      { id: 'glm-5.3', input_modalities: ['text'] },
    ]);
  });

  test('starts with collapsed directories in both provider views without writing configuration', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/llm-models');
    const api = mockProvidersApi([], { organizationProvider: organizationProvider() });
    renderPage();
    const trigger = await screen.findByRole('button', { name: 'Organization default models' });
    expect(trigger.getAttribute('aria-expanded')).toBe('false');
    expect(screen.queryByText('organization/shared-model')).toBeNull();
    expect(screen.getByText('https://models.example.com')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Organization default' }));
    expect(screen.getByRole('button', { name: 'Organization default models' }).getAttribute('aria-expanded')).toBe(
      'false',
    );
    fireEvent.click(screen.getByRole('button', { name: 'Organization default models' }));
    expect(await screen.findByText('organization/shared-model')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'All providers' }));
    expect(screen.getByRole('button', { name: 'Organization default models' }).getAttribute('aria-expanded')).toBe(
      'true',
    );
    expect(api.requests.every((request) => request.method === 'GET')).toBe(true);
  });

  test('search opens matches temporarily and preserves hidden provider expansion across view changes', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/llm-models');
    mockProvidersApi([], {
      initialProviders: [
        providerFromBody('workspace', {
          name: 'Workspace gateway',
          slug: 'workspace',
          base_url: 'https://workspace.example.com',
          api_key: 'test-key',
          models: [{ id: 'local-model' }],
        }),
      ],
      organizationProvider: organizationProvider(),
    });
    renderPage();
    fireEvent.click(await screen.findByRole('button', { name: 'Workspace gateway models' }));
    const search = screen.getByLabelText('Search models');
    fireEvent.change(search, { target: { value: 'shared' } });
    expect(screen.getByRole('button', { name: 'Organization default models' }).getAttribute('aria-expanded')).toBe(
      'true',
    );
    expect(screen.getByText('organization/shared-model')).toBeTruthy();
    fireEvent.change(search, { target: { value: '' } });
    expect(screen.getByRole('button', { name: 'Organization default models' }).getAttribute('aria-expanded')).toBe(
      'false',
    );
    expect(screen.getByRole('button', { name: 'Workspace gateway models' }).getAttribute('aria-expanded')).toBe('true');
    fireEvent.click(screen.getByRole('button', { name: 'Organization default' }));
    fireEvent.click(screen.getByRole('button', { name: 'Organization default models' }));
    fireEvent.click(screen.getByRole('button', { name: 'Organization default models' }));
    fireEvent.click(screen.getByRole('button', { name: 'All providers' }));
    expect(screen.getByRole('button', { name: 'Workspace gateway models' }).getAttribute('aria-expanded')).toBe('true');
    expect(screen.getByRole('button', { name: 'Organization default models' }).getAttribute('aria-expanded')).toBe(
      'false',
    );
  });

  test('keeps directory expansion after refresh and provider edits without toggling on edit', async () => {
    resetTestDom('https://oma.duck.ai/settings/llm');
    mockProvidersApi(['new-model'], { organizationProvider: organizationProvider() });
    renderPage('en', 'admin', 'organization');
    fireEvent.click(await screen.findByRole('button', { name: 'Organization default' }));
    const trigger = () => screen.getByRole('button', { name: 'Organization default models', hidden: true });
    fireEvent.click(screen.getByRole('button', { name: 'Edit' }));
    expect(trigger().getAttribute('aria-expanded')).toBe('false');
    const dialog = screen.getByRole('dialog', { name: 'Edit provider' });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    expect(trigger().getAttribute('aria-expanded')).toBe('false');
    fireEvent.click(trigger());
    fireEvent.click(screen.getByRole('button', { name: 'Refresh model list' }));
    expect(await screen.findByText('organization/new-model')).toBeTruthy();
    expect(trigger().getAttribute('aria-expanded')).toBe('true');
    fireEvent.click(screen.getByRole('button', { name: 'Edit' }));
    fireEvent.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    expect(trigger().getAttribute('aria-expanded')).toBe('true');
  });

  test.each([
    {
      locale: 'en' as const,
      title: 'Add provider',
      name: 'Display name',
      key: 'API key',
      save: 'Save',
      error: 'Provider ID "organization" is reserved for the organization default provider.',
    },
    {
      locale: 'zh-CN' as const,
      title: '添加 Provider',
      name: '显示名称',
      key: 'API 密钥',
      save: '保存',
      error: 'Provider ID“organization”保留给组织默认 Provider。',
    },
  ])(
    'rejects the reserved workspace slug before submitting in $locale',
    async ({ locale, title, name, key, save, error }) => {
      resetTestDom('https://oma.duck.ai/workspaces/default/llm-models');
      const api = mockProvidersApi();
      renderPage(locale);
      fireEvent.click(await screen.findByRole('button', { name: title }));
      const dialog = screen.getByRole('dialog', { name: title });
      fireEvent.click(
        within(dialog).getByRole('tab', { name: locale === 'en' ? 'Custom model API' : '自定义模型 API' }),
      );
      fireEvent.change(within(dialog).getByLabelText('Provider ID'), { target: { value: 'organization' } });
      fireEvent.change(within(dialog).getByLabelText(name), { target: { value: 'Organization' } });
      fireEvent.change(within(dialog).getByLabelText(locale === 'en' ? 'Base URL' : 'API 地址'), {
        target: { value: 'https://workspace.example.com' },
      });
      fireEvent.change(within(dialog).getByLabelText(key), { target: { value: 'workspace-key' } });
      fireEvent.click(within(dialog).getByRole('button', { name: save }));
      expect(await within(dialog).findByText(error)).toBeTruthy();
      expect(api.requests.every((request) => request.method === 'GET')).toBe(true);
    },
  );

  test('organization members can edit and delete defaults', async () => {
    resetTestDom('https://oma.duck.ai/settings/llm');
    const api = mockProvidersApi([], { organizationProvider: organizationProvider() });
    renderPage('en', 'user', 'organization');
    fireEvent.click(await screen.findByRole('button', { name: 'Organization default models' }));
    expect(await screen.findByText('organization/shared-model')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Organization default' }));
    expect(screen.getByRole('button', { name: 'Edit' })).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Delete' })).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Add provider' })).toBeTruthy();
    expect(api.requests.every((request) => !request.url.includes('/workspaces/'))).toBe(true);
  });

  test('creates an organization default using organization preview and persistence endpoints', async () => {
    resetTestDom('https://oma.duck.ai/settings/llm');
    const discovered: LLMModel = {
      id: 'shared-model',
      context_window: 200000,
      max_output_tokens: 32768,
      input_modalities: ['text', 'image'],
    };
    const api = mockProvidersApi(['shared-model'], { previewModels: [discovered] });
    renderPage('en', 'admin', 'organization');
    await screen.findByText('No providers yet');
    fireEvent.click(screen.getByRole('button', { name: 'Add provider' }));
    const dialog = screen.getByRole('dialog', { name: 'Add provider' });
    fireEvent.click(within(dialog).getByRole('tab', { name: 'Custom model API' }));
    const slug = within(dialog).getByLabelText('Provider ID') as HTMLInputElement;
    expect(slug.value).toBe('');
    expect(slug.readOnly).toBe(false);
    fireEvent.change(slug, { target: { value: 'org-gateway' } });
    expect(within(dialog).queryByText('Quick configure AI gateway')).toBeNull();
    fireEvent.change(within(dialog).getByLabelText('Display name'), { target: { value: 'Organization default' } });
    fireEvent.change(within(dialog).getByLabelText('Base URL'), { target: { value: 'https://models.example.com' } });
    fireEvent.change(within(dialog).getByLabelText('API key'), { target: { value: 'organization-key' } });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Get available models' }));
    await waitFor(() =>
      expect(api.requests.some((request) => request.url.endsWith('/llm_providers/preview_models'))).toBe(true),
    );
    fireEvent.click(await screen.findByRole('button', { name: 'Add selected models' }));
    await waitFor(() =>
      expect((within(dialog).getByRole('textbox', { name: 'Model ID 1' }) as HTMLInputElement).value).toBe(
        'shared-model',
      ),
    );
    fireEvent.click(within(dialog).getByRole('button', { name: 'Save' }));
    fireEvent.click(await screen.findByRole('button', { name: 'Organization default models' }));
    expect(await screen.findByText('org-gateway/shared-model')).toBeTruthy();
    const saved = api.requests.find((request) => request.method === 'POST' && request.url.endsWith('/llm_providers'));
    expect(saved?.body?.slug).toBe('org-gateway');
    expect(saved?.body?.models).toEqual([discovered]);
    expect(api.requests.every((request) => !request.url.includes('/workspaces/'))).toBe(true);
    fireEvent.click(screen.getByRole('button', { name: 'Organization default' }));
    expect(screen.getByRole('button', { name: 'Edit' })).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Delete' })).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Edit' }));
    const editor = within(screen.getByRole('dialog', { name: 'Edit provider' }));
    fireEvent.click(editor.getByRole('button', { name: 'Model parameters 1' }));
    expect(editor.getByLabelText('Context window 1')).toHaveProperty('value', '200000');
    expect(editor.getByLabelText('Maximum output tokens 1')).toHaveProperty('value', '32768');
    expect(editor.getByRole('checkbox', { name: 'Text' }).getAttribute('aria-checked')).toBe('true');
    expect(editor.getByRole('checkbox', { name: 'Image' }).getAttribute('aria-checked')).toBe('true');
  });

  test('目录读取被拒绝时显示无权限而不是通用失败', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/llm-models');
    globalThis.fetch = mock(
      async () =>
        new Response(JSON.stringify({ error: 'workspace not allowed' }), {
          status: 403,
          headers: { 'Content-Type': 'application/json' },
        }),
    ) as unknown as typeof fetch;
    renderPage('zh-CN', 'user');

    expect(await screen.findByText('无权限访问')).toBeTruthy();
    expect(screen.getByText('你没有权限查看此组织的模型。')).toBeTruthy();
    expect(screen.queryByText('请求失败，请重试。')).toBeNull();
    expect(screen.queryByRole('alert')).toBeNull();
    expect(screen.queryByRole('button', { name: '添加 Provider' })).toBeNull();
    expect(screen.getByRole('heading', { name: 'LLM 模型' })).toBeTruthy();
  });

  test('shows the English access denied state when the catalog read is forbidden', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/llm-models');
    globalThis.fetch = mock(
      async () =>
        new Response(JSON.stringify({ error: 'workspace not allowed' }), {
          status: 403,
          headers: { 'Content-Type': 'application/json' },
        }),
    ) as unknown as typeof fetch;
    renderPage();

    expect(await screen.findByText('Access denied')).toBeTruthy();
    expect(screen.getByText('You do not have permission to view models in this organization.')).toBeTruthy();
    expect(screen.queryByText('Request failed. Please try again.')).toBeNull();
  });

  test('目录读取的其他失败仍显示通用错误', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/llm-models');
    globalThis.fetch = mock(
      async () =>
        new Response(JSON.stringify({ error: 'unavailable' }), {
          status: 500,
          headers: { 'Content-Type': 'application/json' },
        }),
    ) as unknown as typeof fetch;
    renderPage();

    expect(await screen.findByRole('alert')).toBeTruthy();
    expect(screen.getByText('Request failed. Please try again.')).toBeTruthy();
    expect(screen.queryByText('Access denied')).toBeNull();
  });

  test('用户可以新增供应商', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/llm-models');
    const api = mockProvidersApi();
    renderPage('en', 'user');
    await screen.findByText('No providers yet');
    expect(screen.getByRole('button', { name: 'Add provider' })).toBeTruthy();
    expect(api.requests.length).toBeGreaterThan(0);
    expect(api.requests.every((request) => request.method === 'GET')).toBe(true);
  });

  test('用户可筛选、同步和删除供应商', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/llm-models');
    const api = mockProvidersApi([], {
      initialProviders: [
        {
          api_backend: 'messages',
          type: 'llm_provider',
          created_by: { account_uuid: 'acct_test', name: 'Test creator' },
          can_manage: true,
          id: 'provider_readonly',
          slug: 'readonly',
          name: 'Read gateway',
          base_url: 'https://llm.example.com',
          has_api_key: true,
          api_key_last4: '1234',
          models: [{ id: 'model-one' }, { id: 'model-two' }],
          created_at: '',
          updated_at: '',
        },
      ],
    });
    renderPage('en', 'user');
    fireEvent.click(await screen.findByRole('button', { name: 'Read gateway models' }));
    await screen.findByText('readonly/model-one');
    expect(screen.getByText('readonly/model-two')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Read gateway' }));
    expect(screen.getByRole('button', { name: 'Edit' })).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Delete' })).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Add provider' })).toBeTruthy();
    fireEvent.change(screen.getByLabelText('Search models'), { target: { value: 'new-model' } });
    expect(screen.getByRole('button', { name: /Add new-model/ })).toBeTruthy();
    const reads = api.requests.length;
    fireEvent.click(screen.getByRole('button', { name: 'Refresh model list' }));
    await waitFor(() => expect(api.requests.length).toBeGreaterThan(reads));
    await waitFor(() =>
      expect(api.requests.some((request) => request.method === 'POST' && request.url.includes('/models/sync'))).toBe(
        true,
      ),
    );
  });

  for (const [backend, label, path] of [
    ['messages', 'Anthropic Messages', 'messages'],
    ['chat_completions', 'OpenAI Chat Completions', 'chat/completions'],
  ] as const) {
    test(`creates and edits a ${label} provider and discovers using its backend`, async () => {
      resetTestDom('https://oma.duck.ai/workspaces/default/llm-models');
      const api = mockProvidersApi(['chat-model']);
      renderPage();
      await screen.findByText('No providers yet');
      fireEvent.click(screen.getByRole('button', { name: 'Add provider' }));
      const dialog = screen.getByRole('dialog', { name: 'Add provider' });
      fireEvent.click(within(dialog).getByRole('tab', { name: 'Custom model API' }));
      fireEvent.click(within(dialog).getByRole('combobox', { name: 'API backend' }));
      expect(screen.queryByRole('option', { name: 'OpenAI Responses' })).toBeNull();
      const option = await screen.findByRole('option', { name: label });
      fireEvent.pointerDown(option);
      fireEvent.mouseDown(option);
      fireEvent.pointerUp(option);
      fireEvent.mouseUp(option);
      fireEvent.click(option);
      expect(within(dialog).getByText('—')).toBeTruthy();
      fireEvent.change(within(dialog).getByLabelText('Provider ID'), { target: { value: 'chat-gateway' } });
      fireEvent.change(within(dialog).getByLabelText('Display name'), { target: { value: 'Chat Gateway' } });
      fireEvent.change(within(dialog).getByLabelText('Base URL'), {
        target: { value: `https://chat.example.com/tenant/v1/v1/${path}` },
      });
      fireEvent.change(within(dialog).getByLabelText('API key'), { target: { value: 'chat-key' } });
      fireEvent.click(within(dialog).getByRole('button', { name: 'Get available models' }));
      fireEvent.click(await screen.findByRole('button', { name: 'Add selected models' }));
      await waitFor(() =>
        expect((within(dialog).getByRole('textbox', { name: 'Model ID 1' }) as HTMLInputElement).value).toBe(
          'chat-model',
        ),
      );
      expect(api.requests.find((request) => request.url.endsWith('/preview_models'))?.body).toMatchObject({
        api_backend: backend,
        base_url: `https://chat.example.com/tenant/v1/v1/${path}`,
      });
      fireEvent.click(within(dialog).getByRole('button', { name: 'Save' }));
      await screen.findByRole('button', { name: 'Chat Gateway models' });
      expect(
        api.requests.find((request) => request.method === 'POST' && request.url.endsWith('/llm_providers'))?.body,
      ).toMatchObject({ api_backend: backend, base_url: `https://chat.example.com/tenant/v1/v1/${path}` });
      fireEvent.click(screen.getByRole('button', { name: 'Chat Gateway' }));
      fireEvent.click(await screen.findByRole('button', { name: 'Edit' }));
      const editDialog = screen.getByRole('dialog', { name: 'Edit provider' });
      expect(within(editDialog).getByRole('combobox', { name: 'API backend' }).textContent).toContain(label);
      fireEvent.click(within(editDialog).getByRole('button', { name: 'Save' }));
      await waitFor(() =>
        expect(api.requests.find((request) => request.method === 'PUT')?.body?.api_backend).toBe(backend),
      );
    });
  }

  test('preserves an existing Responses provider without offering Responses as an option', async () => {
    resetTestDom('https://oma.duck.ai/settings/llm');
    const provider = { ...organizationProvider(), api_backend: 'responses' as const };
    const api = mockProvidersApi([], { organizationProvider: provider });
    renderPage();
    fireEvent.click(await screen.findByRole('button', { name: provider.name, exact: true }));
    fireEvent.click(await screen.findByRole('button', { name: 'Edit' }));
    const dialog = screen.getByRole('dialog', { name: 'Edit provider' });
    const backend = within(dialog).getByRole('combobox', { name: 'API backend' });
    expect(backend.textContent).toContain('OpenAI Responses');
    fireEvent.click(backend);
    expect(await screen.findByRole('option', { name: 'Anthropic Messages' })).toBeTruthy();
    expect(screen.getByRole('option', { name: 'OpenAI Chat Completions' })).toBeTruthy();
    expect(screen.queryByRole('option', { name: 'OpenAI Responses' })).toBeNull();
    fireEvent.keyDown(screen.getByPlaceholderText('Search options...'), { key: 'Escape' });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Save' }));
    await waitFor(() =>
      expect(api.requests.find((request) => request.method === 'PUT')?.body?.api_backend).toBe('responses'),
    );
  });

  test('shows the workspace provider empty state', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/llm-models');
    mockProvidersApi();
    renderPage();

    expect(await screen.findByText('No providers yet')).toBeTruthy();
    expect(screen.getAllByRole('button', { name: 'Add provider' })).toHaveLength(1);
    expect(
      screen.queryByText('Add a provider before using Workbench, Agents, Batches, or the Messages API.'),
    ).toBeNull();
  });

  test('keeps an empty-model provider visible through add, edit, model add, and delete', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/llm-models');
    mockProvidersApi();
    renderPage();

    await screen.findByText('No providers yet');
    fireEvent.click(screen.getAllByRole('button', { name: 'Add provider' })[0]);
    const createDialog = screen.getByRole('dialog', { name: 'Add provider' });
    fireEvent.click(within(createDialog).getByRole('tab', { name: 'Custom model API' }));
    fireEvent.change(within(createDialog).getByLabelText('Provider ID'), { target: { value: 'empty-gateway' } });
    fireEvent.change(within(createDialog).getByLabelText('Display name'), { target: { value: 'Empty Gateway' } });
    fireEvent.change(within(createDialog).getByLabelText('Base URL'), {
      target: { value: 'https://empty.example.com/anthropic' },
    });
    fireEvent.change(within(createDialog).getByLabelText('API key'), { target: { value: 'empty-test-key' } });
    fireEvent.click(within(createDialog).getByRole('button', { name: 'Get available models' }));
    expect(await screen.findByText('The provider returned no models. You can add model IDs later.')).toBeTruthy();
    fireEvent.click(within(createDialog).getByRole('button', { name: 'Save' }));

    fireEvent.click(await screen.findByRole('button', { name: 'Empty Gateway models' }));
    expect(screen.getByText('No models configured for this provider.')).toBeTruthy();
    expect(screen.queryAllByTestId('llm-model-row')).toHaveLength(0);

    fireEvent.click(screen.getByRole('button', { name: 'Empty Gateway' }));
    expect(screen.getByText('No models configured for this provider.')).toBeTruthy();
    fireEvent.change(screen.getByLabelText('Search models'), { target: { value: 'glm-4.7' } });
    fireEvent.click(screen.getByRole('button', { name: 'Add glm-4.7 to Empty Gateway' }));
    expect(await screen.findByText('empty-gateway/glm-4.7')).toBeTruthy();

    fireEvent.click(screen.getByRole('button', { name: 'Edit' }));
    const editDialog = screen.getByRole('dialog', { name: 'Edit provider' });
    fireEvent.change(within(editDialog).getByRole('textbox', { name: 'Model ID 1' }), { target: { value: '' } });
    fireEvent.click(within(editDialog).getByRole('button', { name: 'Save' }));
    expect(await screen.findByText('No models configured for this provider.')).toBeTruthy();

    fireEvent.click(screen.getByRole('button', { name: 'Delete' }));
    const deleteDialog = screen.getByRole('alertdialog', { name: 'Delete provider?' });
    fireEvent.click(within(deleteDialog).getByRole('button', { name: 'Delete' }));
    expect(await screen.findByText('No providers yet')).toBeTruthy();
  });

  test('creates multiple providers, preserves a blank edit key, and deletes a provider', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/llm-models');
    window.localStorage.clear();
    window.sessionStorage.clear();
    const api = mockProvidersApi();
    renderPage();

    await screen.findByText('No providers yet');
    await createProvider('DashScope', 'https://dashscope.example.com/anthropic', 'test-secret-1111', [
      'kimi-k2.5',
      'qwen-max',
    ]);
    await createProvider('Moonshot', 'https://moonshot.example.com/anthropic', 'test-secret-2222', ['moonshot-v1']);

    expect(await screen.findByRole('button', { name: 'All providers' })).toBeTruthy();
    expect(screen.getByRole('button', { name: 'DashScope' })).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Moonshot' })).toBeTruthy();
    expect(screen.getByRole('button', { name: 'DashScope models' })).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Moonshot models' })).toBeTruthy();
    expect(screen.getByText('dashscope/kimi-k2.5')).toBeTruthy();
    expect(screen.getByText('dashscope/qwen-max')).toBeTruthy();
    expect(screen.getByText('moonshot/moonshot-v1')).toBeTruthy();
    expect(screen.getAllByTestId('llm-model-row')).toHaveLength(3);
    expect(
      api.requests
        .filter((request) => request.method === 'POST' && request.url.endsWith('/llm_providers'))
        .map((request) => request.body?.slug),
    ).toEqual(['dashscope', 'moonshot']);
    const groupedDashScope = screen.getByTestId('llm-provider-group-provider_1');
    expect(within(groupedDashScope).getByText('https://dashscope.example.com/anthropic')).toBeTruthy();
    expect(within(groupedDashScope).getByText('•••• 1111')).toBeTruthy();
    expect(within(groupedDashScope).getAllByTestId('llm-model-row')).toHaveLength(2);

    fireEvent.click(screen.getByRole('button', { name: 'DashScope models' }));
    expect(screen.getByRole('button', { name: 'DashScope models' }).getAttribute('aria-expanded')).toBe('false');
    expect(screen.getByRole('button', { name: 'Moonshot models' }).getAttribute('aria-expanded')).toBe('true');
    expect(api.requests.some((request) => request.url.includes('/v1/models'))).toBe(false);

    fireEvent.click(screen.getByRole('button', { name: 'DashScope' }));
    const selectedDashScope = screen.getByTestId('llm-provider-group-provider_1');
    expect(within(selectedDashScope).getByText('https://dashscope.example.com/anthropic')).toBeTruthy();
    expect(within(selectedDashScope).getByText('•••• 1111')).toBeTruthy();
    expect(within(selectedDashScope).queryAllByTestId('llm-model-row')).toHaveLength(0);
    fireEvent.click(screen.getByRole('button', { name: 'DashScope models' }));
    expect(within(selectedDashScope).getAllByTestId('llm-model-row')).toHaveLength(2);
    expect(screen.queryByText('test-secret-1111')).toBeNull();

    fireEvent.click(screen.getByRole('button', { name: 'Edit' }));
    const editDialog = screen.getByRole('dialog', { name: 'Edit provider' });
    expect(within(editDialog).queryByLabelText('Provider ID')).toBeNull();
    const editApiKey = within(editDialog).getByLabelText('API key') as HTMLInputElement;
    expect(editApiKey.value).toBe('');
    expect(within(editDialog).getByRole('button', { name: 'Get available models' })).toBeTruthy();
    fireEvent.change(editApiKey, { target: { value: 'replacement-key' } });
    expect(within(editDialog).getByRole('button', { name: 'Get available models' })).toBeTruthy();
    fireEvent.change(editApiKey, { target: { value: '' } });
    expect(within(editDialog).getByRole('button', { name: 'Get available models' })).toBeTruthy();
    fireEvent.change(within(editDialog).getByLabelText('Display name'), {
      target: { value: 'DashScope updated' },
    });
    fireEvent.click(within(editDialog).getByRole('button', { name: 'Save' }));

    expect(await screen.findByRole('button', { name: 'DashScope updated' })).toBeTruthy();
    expect(api.requests.findLast((request) => request.method === 'PUT')?.body).not.toHaveProperty('api_key');
    expect(api.requests.findLast((request) => request.method === 'PUT')?.body?.slug).toBe('dashscope');

    fireEvent.click(screen.getByRole('button', { name: 'Moonshot' }));
    expect(screen.getByText('•••• 2222')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Delete' }));
    const deleteDialog = screen.getByRole('alertdialog', { name: 'Delete provider?' });
    fireEvent.click(within(deleteDialog).getByRole('button', { name: 'Delete' }));

    await waitFor(() => expect(screen.queryByRole('button', { name: 'Moonshot' })).toBeNull());
    expect(screen.getByRole('button', { name: 'DashScope updated' })).toBeTruthy();
    expect(storageText(window.localStorage)).not.toContain('test-secret-1111');
    expect(storageText(window.sessionStorage)).not.toContain('test-secret-1111');
    expect(storageText(window.localStorage)).not.toContain('test-secret-2222');
    expect(storageText(window.sessionStorage)).not.toContain('test-secret-2222');
  }, 10_000);

  test('searches the provider catalog, allows a fuzzy-query model ID, and refreshes providers', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/llm-models');
    const api = mockProvidersApi();
    renderPage();

    expect(await screen.findByText('No providers yet')).toBeTruthy();
    await createProvider('DashScope', 'https://dashscope.example.com/anthropic', 'test-secret-1111', [
      'kimi-k2.5',
      'qwen-max',
    ]);
    fireEvent.click(screen.getByRole('button', { name: 'All providers' }));
    expect(screen.getByRole('button', { name: 'All providers' }).getAttribute('aria-pressed')).toBe('true');
    expect(screen.queryByRole('button', { name: 'Edit' })).toBeNull();
    fireEvent.change(screen.getByLabelText('Search models'), { target: { value: 'missing-model-id' } });
    expect(screen.getByText('No models match this search.')).toBeTruthy();
    fireEvent.change(screen.getByLabelText('Search models'), { target: { value: '' } });

    fireEvent.click(screen.getByRole('button', { name: 'DashScope' }));
    await screen.findByText('dashscope/kimi-k2.5', {}, { timeout: 2000 });

    fireEvent.change(screen.getByLabelText('Search models'), { target: { value: 'kimi' } });
    expect(screen.getByText('dashscope/kimi-k2.5')).toBeTruthy();
    expect(screen.queryByText('dashscope/qwen-max')).toBeNull();
    expect(screen.getByRole('button', { name: 'Add kimi to DashScope' })).toBeTruthy();

    fireEvent.change(screen.getByLabelText('Search models'), { target: { value: 'glm-4.7' } });
    fireEvent.click(await screen.findByRole('button', { name: 'Add glm-4.7 to DashScope' }, { timeout: 2000 }));
    await waitFor(
      () => {
        expect(screen.getByText('dashscope/glm-4.7')).toBeTruthy();
        expect(screen.getByText('dashscope/qwen-max')).toBeTruthy();
      },
      { timeout: 2000 },
    );
    const beforeSync = api.requests.filter((request) => request.url.includes('/models/sync')).length;
    fireEvent.click(screen.getByRole('button', { name: 'Refresh model list' }));
    await waitFor(
      () => {
        expect(api.requests.filter((request) => request.url.includes('/models/sync')).length).toBeGreaterThan(
          beforeSync,
        );
        expect(api.requests.some((request) => request.url.includes('/v1/models'))).toBe(false);
      },
      { timeout: 2000 },
    );
    await waitFor(() =>
      expect((screen.getByRole('button', { name: 'Refresh model list' }) as HTMLButtonElement).disabled).toBe(false),
    );
  });

  test('shows a localized error and keeps the query when adding a model fails', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/llm-models');
    mockProvidersApi([], {
      updateStatus: 400,
      updateCode: 'model_ids_limit',
      updateMessage: 'wording changed',
    });
    renderPage();

    expect(await screen.findByText('No providers yet')).toBeTruthy();
    await createProvider('DashScope', 'https://dashscope.example.com/anthropic', 'test-secret-1111', ['kimi-k2.5']);
    fireEvent.click(screen.getByRole('button', { name: 'DashScope' }));
    const search = screen.getByLabelText('Search models') as HTMLInputElement;
    fireEvent.change(search, { target: { value: 'glm-4.7' } });
    fireEvent.click(screen.getByRole('button', { name: 'Add glm-4.7 to DashScope' }));

    const toastTitle = await screen.findByText('You can configure at most 100 model IDs.');
    expect(toastTitle.closest('[data-sonner-toast]')?.getAttribute('data-type')).toBe('error');
    expect(search.value).toBe('glm-4.7');
    expect(screen.queryByText('wording changed')).toBeNull();
  });

  test('fills model IDs from the provider after URL and key, and refresh syncs live models', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/llm-models');
    const api = mockProvidersApi(['glm-4.7', 'kimi-k2.5']);
    renderPage();

    expect(await screen.findByText('No providers yet')).toBeTruthy();
    fireEvent.click(screen.getAllByRole('button', { name: 'Add provider' })[0]);
    const dialog = screen.getByRole('dialog', { name: 'Add provider' });
    fireEvent.click(within(dialog).getByRole('tab', { name: 'Custom model API' }));
    fireEvent.change(within(dialog).getByLabelText('Provider ID'), { target: { value: 'dashscope' } });
    fireEvent.change(within(dialog).getByLabelText('Display name'), { target: { value: 'DashScope' } });
    fireEvent.change(within(dialog).getByLabelText('Base URL'), {
      target: { value: 'https://dashscope.example.com/anthropic' },
    });
    fireEvent.change(within(dialog).getByLabelText('API key'), { target: { value: 'test-secret-1111' } });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Get available models' }));
    fireEvent.click(await screen.findByRole('button', { name: 'Add selected models' }));

    expect(await within(dialog).findByDisplayValue('glm-4.7', {}, { timeout: 2000 })).toBeTruthy();
    expect(within(dialog).getByDisplayValue('kimi-k2.5')).toBeTruthy();
    expect(api.requests.some((request) => request.url.endsWith('/preview_models'))).toBe(true);

    fireEvent.click(within(dialog).getByRole('button', { name: 'Save' }));
    fireEvent.click(await screen.findByRole('button', { name: 'DashScope models' }));
    expect(await screen.findByText('dashscope/glm-4.7', {}, { timeout: 2000 })).toBeTruthy();
    expect(api.requests.some((request) => request.url.includes('/models/sync'))).toBe(false);

    const beforeRefresh = api.requests.filter((request) => request.url.includes('/models/sync')).length;
    fireEvent.click(screen.getByRole('button', { name: 'Refresh model list' }));
    await waitFor(
      () =>
        expect(api.requests.filter((request) => request.url.includes('/models/sync')).length).toBeGreaterThan(
          beforeRefresh,
        ),
      { timeout: 2000 },
    );
  });

  test('merges fetched models with manually entered model IDs', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/llm-models');
    mockProvidersApi(['glm-4.7', 'kimi-k2.5']);
    renderPage();

    expect(await screen.findByText('No providers yet')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Add provider' }));
    const dialog = screen.getByRole('dialog', { name: 'Add provider' });
    fireEvent.click(within(dialog).getByRole('tab', { name: 'Custom model API' }));
    fireEvent.change(within(dialog).getByLabelText('Base URL'), {
      target: { value: 'https://dashscope.example.com/anthropic' },
    });
    fireEvent.change(within(dialog).getByLabelText('API key'), { target: { value: 'test-secret-1111' } });
    fireEvent.change(within(dialog).getByRole('textbox', { name: 'Model ID 1' }), {
      target: { value: 'manual-model' },
    });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Get available models' }));
    fireEvent.click(await screen.findByRole('button', { name: 'Add selected models' }));

    expect(await within(dialog).findByDisplayValue('manual-model')).toBeTruthy();
    expect(within(dialog).getByDisplayValue('glm-4.7')).toBeTruthy();
    expect(within(dialog).getByDisplayValue('kimi-k2.5')).toBeTruthy();
  });

  test('keeps manually entered model IDs when fetching returns no models', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/llm-models');
    mockProvidersApi();
    renderPage();

    expect(await screen.findByText('No providers yet')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Add provider' }));
    const dialog = screen.getByRole('dialog', { name: 'Add provider' });
    fireEvent.click(within(dialog).getByRole('tab', { name: 'Custom model API' }));
    fireEvent.change(within(dialog).getByLabelText('Base URL'), {
      target: { value: 'https://dashscope.example.com/anthropic' },
    });
    fireEvent.change(within(dialog).getByLabelText('API key'), { target: { value: 'test-secret-1111' } });
    fireEvent.change(within(dialog).getByRole('textbox', { name: 'Model ID 1' }), {
      target: { value: 'manual-model' },
    });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Get available models' }));

    expect(await screen.findByText('The provider returned no models. You can add model IDs later.')).toBeTruthy();
    expect(within(dialog).getByDisplayValue('manual-model')).toBeTruthy();
  });

  test('disables model addition while the update is pending', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/llm-models');
    let finishUpdate = () => {};
    const updateGate = new Promise<void>((resolve) => {
      finishUpdate = resolve;
    });
    mockProvidersApi([], { updateGate });
    renderPage();

    expect(await screen.findByText('No providers yet')).toBeTruthy();
    await createProvider('DashScope', 'https://dashscope.example.com/anthropic', 'test-secret-1111', ['kimi-k2.5']);
    fireEvent.click(screen.getByRole('button', { name: 'DashScope' }));
    fireEvent.change(screen.getByLabelText('Search models'), { target: { value: 'glm-4.7' } });
    const addButton = screen.getByRole('button', { name: 'Add glm-4.7 to DashScope' }) as HTMLButtonElement;
    fireEvent.click(addButton);

    await waitFor(() => expect(addButton.disabled).toBe(true));
    finishUpdate();
    expect(await screen.findByText('dashscope/glm-4.7')).toBeTruthy();
  });

  test('adds a model ID that another provider already serves', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/llm-models');
    mockProvidersApi();
    renderPage();

    expect(await screen.findByText('No providers yet')).toBeTruthy();
    await createProvider('DashScope', 'https://dashscope.example.com/anthropic', 'test-secret-1111', ['kimi-k2.5']);
    await createProvider('Moonshot', 'https://moonshot.example.com/anthropic', 'test-secret-2222', ['moonshot-v1']);
    fireEvent.click(screen.getByRole('button', { name: 'Moonshot' }));
    fireEvent.change(screen.getByLabelText('Search models'), { target: { value: 'kimi-k2.5' } });
    fireEvent.click(screen.getByRole('button', { name: 'Add kimi-k2.5 to Moonshot' }));

    expect(await screen.findByText('moonshot/kimi-k2.5')).toBeTruthy();
    fireEvent.change(screen.getByLabelText('Search models'), { target: { value: '' } });
    fireEvent.click(screen.getByRole('button', { name: 'All providers' }));
    expect(screen.getByText('dashscope/kimi-k2.5')).toBeTruthy();
    expect(screen.getByText('moonshot/kimi-k2.5')).toBeTruthy();
  });

  test('rejects an invalid slug before saving a provider', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/llm-models');
    const api = mockProvidersApi();
    renderPage();

    expect(await screen.findByText('No providers yet')).toBeTruthy();
    fireEvent.click(screen.getAllByRole('button', { name: 'Add provider' })[0]);
    const dialog = screen.getByRole('dialog', { name: 'Add provider' });
    fireEvent.click(within(dialog).getByRole('tab', { name: 'Custom model API' }));
    fireEvent.change(within(dialog).getByLabelText('Display name'), { target: { value: 'DashScope CN' } });
    expect((within(dialog).getByLabelText('Provider ID') as HTMLInputElement).value).toBe('');
    fireEvent.change(within(dialog).getByLabelText('Provider ID'), { target: { value: 'Dash/Scope' } });
    fireEvent.change(within(dialog).getByLabelText('Base URL'), {
      target: { value: 'https://dashscope.example.com/anthropic' },
    });
    fireEvent.change(within(dialog).getByLabelText('API key'), { target: { value: 'test-secret-1111' } });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Save' }));

    expect(
      await within(dialog).findByText(
        'Provider ID must contain 1 to 32 lowercase letters, digits, ".", "_" or "-" and start with a letter or digit.',
      ),
    ).toBeTruthy();
    expect(api.requests.some((request) => request.method === 'POST' && request.url.endsWith('/llm_providers'))).toBe(
      false,
    );
  });

  test('shows a dismissible toast when fetching models fails instead of a not-found alert', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/llm-models');
    mockProvidersApi([], {
      previewStatus: 502,
      previewCode: 'upstream_models_unavailable',
      previewMessage: 'wording changed',
    });
    renderPage();

    expect(await screen.findByText('No providers yet')).toBeTruthy();
    fireEvent.click(screen.getAllByRole('button', { name: 'Add provider' })[0]);
    const dialog = screen.getByRole('dialog', { name: 'Add provider' });
    fireEvent.click(within(dialog).getByRole('tab', { name: 'Custom model API' }));
    fireEvent.change(within(dialog).getByLabelText('Provider ID'), { target: { value: 'dashscope' } });
    fireEvent.change(within(dialog).getByLabelText('Display name'), { target: { value: 'DashScope' } });
    fireEvent.change(within(dialog).getByLabelText('Base URL'), {
      target: { value: 'https://dashscope.example.com/anthropic' },
    });
    fireEvent.change(within(dialog).getByLabelText('API key'), { target: { value: 'test-secret-1111' } });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Get available models' }));

    const toastTitle = await screen.findByText('Could not list models from this provider.', {}, { timeout: 2000 });
    const toastElement = toastTitle.closest('[data-sonner-toast]');
    const toaster = toastElement?.closest('[data-sonner-toaster]');
    const toastRegion = toastElement?.closest('section');
    expect(toastElement?.getAttribute('data-type')).toBe('error');
    expect(toastRegion?.parentElement === document.body).toBeTrue();
    expect(toaster?.getAttribute('data-x-position')).toBe('right');
    expect(toaster?.getAttribute('data-y-position')).toBe('bottom');
    expect(screen.getByRole('dialog', { name: 'Add provider' })).toBeTruthy();
    expect(within(dialog).queryByText('not found')).toBeNull();
    expect(screen.queryByText('not found')).toBeNull();
  });

  test('localizes a slug conflict returned while saving a provider', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/llm-models');
    const api = mockProvidersApi([], {
      createStatus: 409,
      createCode: 'llm_provider_slug_conflict',
      createMessage: 'wording changed',
    });
    renderPage('zh-CN');

    expect(await screen.findByText('尚未配置 Provider')).toBeTruthy();
    fireEvent.click(screen.getAllByRole('button', { name: '添加 Provider' })[0]);
    const dialog = screen.getByRole('dialog', { name: '添加 Provider' });
    fireEvent.click(within(dialog).getByRole('tab', { name: '自定义模型 API' }));
    fireEvent.change(within(dialog).getByLabelText('Provider ID'), { target: { value: 'aliyun' } });
    fireEvent.change(within(dialog).getByLabelText('显示名称'), { target: { value: '阿里云' } });
    fireEvent.change(within(dialog).getByLabelText('API 地址'), {
      target: { value: 'https://dashscope.example.com/anthropic' },
    });
    fireEvent.change(within(dialog).getByLabelText('API 密钥'), { target: { value: 'test-secret-1111' } });
    fireEvent.change(within(dialog).getByRole('textbox', { name: '模型 ID 1' }), {
      target: { value: 'glm-4.7' },
    });
    fireEvent.click(within(dialog).getByRole('button', { name: '保存' }));

    expect(await within(dialog).findByText('该 Provider ID 已在组织中使用。')).toBeTruthy();
    expect(within(dialog).queryByText('wording changed')).toBeNull();
    expect(api.requests.find((request) => request.method === 'POST')?.body?.slug).toBe('aliyun');
  });
});

async function createProvider(name: string, baseUrl: string, apiKey: string, modelIDs: string[]) {
  fireEvent.click(screen.getAllByRole('button', { name: 'Add provider' })[0]);
  const dialog = screen.getByRole('dialog', { name: 'Add provider' });
  fireEvent.click(within(dialog).getByRole('tab', { name: 'Custom model API' }));
  fireEvent.change(within(dialog).getByLabelText('Provider ID'), { target: { value: name.toLowerCase() } });
  fireEvent.change(within(dialog).getByLabelText('Display name'), { target: { value: name } });
  fireEvent.change(within(dialog).getByLabelText('Base URL'), { target: { value: baseUrl } });
  fireEvent.change(within(dialog).getByLabelText('API key'), { target: { value: apiKey } });
  fireEvent.change(within(dialog).getByRole('textbox', { name: 'Model ID 1' }), {
    target: { value: modelIDs[0] },
  });
  for (let index = 1; index < modelIDs.length; index += 1) {
    fireEvent.click(within(dialog).getByRole('button', { name: 'Add model' }));
    fireEvent.change(within(dialog).getByRole('textbox', { name: `Model ID ${index + 1}` }), {
      target: { value: modelIDs[index] },
    });
  }
  fireEvent.click(within(dialog).getByRole('button', { name: 'Save' }));
  await screen.findByRole('button', { name }, { timeout: 2000 });
  fireEvent.click(await screen.findByRole('button', { name: `${name} models` }));
}

for (const role of ['admin', 'user'] as const) {
  test(`retries a failed model catalog with GET requests for ${role} without synchronizing providers`, async () => {
    resetTestDom('https://oma.duck.ai/workspaces/default/llm-models');
    const provider = providerFromBody('provider_retry', {
      name: 'Retry provider',
      slug: 'retry',
      base_url: 'https://retry.example.test',
      models: [{ id: 'example-model' }],
    });
    const methods: string[] = [];
    let catalogAttempts = 0;
    globalThis.fetch = mock(async (input, init) => {
      const url = String(input);
      methods.push(init?.method ?? 'GET');
      if (url.endsWith('/llm_providers')) {
        catalogAttempts++;
        return catalogAttempts === 1
          ? jsonResponse({ error: { message: 'Catalog unavailable' } }, 503)
          : jsonResponse([provider]);
      }
      return jsonResponse({ error: { message: 'Missing organization default' } }, 404);
    }) as unknown as typeof fetch;
    renderPage('en', role);
    await screen.findByRole('alert');
    expect(screen.queryByText('No providers yet')).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Retry', exact: true }));
    await screen.findByRole('button', { name: 'Retry provider models', exact: true });
    expect(screen.queryByRole('alert')).toBeNull();
    expect(catalogAttempts).toBe(2);
    expect(methods.every((method) => method === 'GET')).toBe(true);
    if (role === 'user') expect(screen.getByRole('button', { name: 'Add provider', exact: true })).toBeTruthy();
  });
}

for (const scope of ['workspace', 'organization'] as const) {
  test(`keeps the ${scope} provider form through successful exit before reloading its owning catalog`, async () => {
    resetTestDom(
      scope === 'organization'
        ? 'https://oma.duck.ai/settings/llm'
        : 'https://oma.duck.ai/workspaces/default/llm-models',
    );
    const provider = providerFromBody('provider_exit', {
      name: 'Exit provider',
      slug: scope === 'organization' ? 'organization' : 'exit',
      base_url: 'https://provider.example.test',
      models: [{ id: 'example-model' }],
    });
    const api = mockProvidersApi(
      [],
      scope === 'organization' ? { organizationProvider: { ...provider } } : { initialProviders: [provider] },
    );
    const fetchApi = globalThis.fetch;
    let written = false;
    const reloadStates: boolean[] = [];
    globalThis.fetch = mock(async (input, init) => {
      if (init?.method === 'PUT') {
        const response = await fetchApi(input, init);
        written = true;
        return response;
      }
      if (written && (!init?.method || init.method === 'GET')) {
        const dialog = document.querySelector('[data-slot="dialog-content"]');
        reloadStates.push(!dialog || dialog.hasAttribute('data-closed'));
      }
      return fetchApi(input, init);
    }) as unknown as typeof fetch;
    renderPage('en', 'admin', scope);
    fireEvent.click(await screen.findByRole('button', { name: 'Exit provider', exact: true }));
    fireEvent.click(screen.getByRole('button', { name: 'Edit', exact: true }));
    const dialog = screen.getByRole('dialog', { name: 'Edit provider' });
    const name = within(dialog).getByLabelText('Display name');
    fireEvent.change(name, { target: { value: 'Updated exit provider' } });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Save', exact: true }));
    await waitFor(() => expect(dialog.hasAttribute('data-closed')).toBe(true));
    expect(name).toHaveProperty('value', 'Updated exit provider');
    await screen.findByRole('button', { name: 'Updated exit provider', exact: true });
    expect(reloadStates.length).toBeGreaterThan(0);
    expect(reloadStates.every(Boolean)).toBe(true);
    expect(api.requests.filter((request) => request.method === 'PUT')).toHaveLength(1);
  });
}

const rootRoute = createRootRoute();
const fallbackRoute = createRoute({ getParentRoute: () => rootRoute, path: '$' });
const routeTree = rootRoute.addChildren([fallbackRoute]);

function TestRouter({ children }: { children: ReactNode }) {
  const router = createRouter({ history: createBrowserHistory({ window }), routeTree });
  useEffect(() => {
    const unsubscribe = router.history.subscribe(router.load);
    return () => {
      unsubscribe();
      router.history.destroy();
    };
  }, [router]);
  return <RouterContextProvider router={router}>{children}</RouterContextProvider>;
}

function renderPage(locale: Locale = 'en', role = 'admin', _scope: 'workspace' | 'organization' = 'workspace') {
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } });
  const authValue: AuthContextValue = {
    account: {
      uuid: 'acct_test',
      email_address: 'test@example.com',
      effectiveOrganizationUuid: 'org_test',
      permissions: role === 'admin' ? ['organization:manage', 'members:manage'] : [],
      memberships: [{ role, organization: { uuid: 'org_test' } }],
    },
    status: 'authenticated',
    csrfToken: 'csrf_test',
    refresh: async () => ({ account: null }),
    logout: async () => undefined,
  };
  const workspaceValue: WorkspaceContextValue = {
    orgUuid: 'org_test',
    workspaces: [defaultWorkspace],
    activeWorkspace: defaultWorkspace,
    activeWorkspaceId: defaultWorkspace.id,
    isLoading: false,
    error: null,
    selectWorkspace: () => undefined,
    createWorkspace: async () => defaultWorkspace,
    refreshWorkspaces: async () => undefined,
  };
  const page = (workspaceValue: WorkspaceContextValue) => (
    <TestRouter>
      <I18nProvider initialLocale={locale}>
        <AuthContext.Provider value={authValue}>
          <WorkspaceContext.Provider value={workspaceValue}>
            <QueryClientProvider client={queryClient}>
              <Toaster closeButton toastOptions={{ closeButtonAriaLabel: 'Close' }} />
              <LLMModelsPage />
            </QueryClientProvider>
          </WorkspaceContext.Provider>
        </AuthContext.Provider>
      </I18nProvider>
    </TestRouter>
  );
  const view = render(page(workspaceValue));
  return {
    ...view,
    switchScope: (orgUuid: string, activeWorkspaceId: string) =>
      view.rerender(
        page({
          ...workspaceValue,
          orgUuid,
          activeWorkspaceId,
          activeWorkspace: { ...defaultWorkspace, id: activeWorkspaceId },
        }),
      ),
  };
}

type RecordedRequest = { url: string; method: string; body?: Record<string, unknown> };

function mockProvidersApi(
  liveModelIds: string[] = [],
  options: {
    initialProviders?: LLMProvider[];
    organizationProvider?: LLMProvider;
    organizationProviders?: LLMProvider[];
    previewModels?: LLMModel[];
    previewStatus?: number;
    previewCode?: string;
    previewMessage?: string;
    createStatus?: number;
    createCode?: string;
    createMessage?: string;
    updateStatus?: number;
    updateCode?: string;
    updateMessage?: string;
    updateGate?: Promise<void>;
  } = {},
) {
  let organizations = [
    ...(options.initialProviders ?? []),
    ...(options.organizationProviders ?? (options.organizationProvider ? [options.organizationProvider] : [])),
  ];
  let nextID = 1;
  const requests: RecordedRequest[] = [];
  globalThis.fetch = mock(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input);
    const method = init?.method ?? 'GET';
    const body = parseBody(init?.body);
    requests.push({ url, method, body });

    if (url.endsWith('/llm_provider_presets') && method === 'GET') return jsonResponse({ providers: [] });
    if (url.endsWith('/llm_model_capabilities') && method === 'GET') {
      return jsonResponse({
        models: [
          { id: 'glm-5.3', context_window: 1000000, max_output_tokens: 131072, input_modalities: ['text', 'image'] },
        ],
      });
    }
    const targetProviders = organizations;
    const setProviders = (next: LLMProvider[]) => {
      organizations = next;
    };
    if ((url.endsWith('/preview_models') || url.endsWith('/models/preview')) && method === 'POST') {
      if (options.previewStatus && options.previewStatus >= 400) {
        return jsonResponse(providerError(options.previewCode, options.previewMessage), options.previewStatus);
      }
      return jsonResponse({ models: options.previewModels ?? liveModelIds.map((id) => ({ id })) });
    }
    if (url.includes('/models/sync') && method === 'POST') {
      const providerID = url.match(/\/llm_providers\/([^/?]+)\/models\/sync$/)?.[1];
      const existing = targetProviders.find((provider) => provider.id === providerID);
      if (!existing) return jsonResponse({ error: { message: 'not found' } }, 404);
      const modelIds = existing.models.map((model) => model.id);
      for (const modelId of liveModelIds) {
        if (!modelIds.includes(modelId)) modelIds.push(modelId);
      }
      const updated = { ...existing, models: mergeTestModels(existing.models, modelIds) };
      setProviders(targetProviders.map((provider) => (provider.id === providerID ? updated : provider)));
      return jsonResponse(updated);
    }
    if (url.endsWith('/llm_providers') && method === 'GET') {
      return jsonResponse(targetProviders);
    }
    if (url.endsWith('/llm_providers') && method === 'POST') {
      if (options.createStatus && options.createStatus >= 400) {
        return jsonResponse(providerError(options.createCode, options.createMessage), options.createStatus);
      }
      const provider = providerFromBody(`provider_${nextID++}`, body);
      setProviders([...targetProviders, provider]);
      return jsonResponse(provider);
    }

    const providerID = url.match(/\/llm_providers\/([^/?]+)$/)?.[1];
    if (providerID && method === 'PUT') {
      const existing = targetProviders.find((provider) => provider.id === providerID);
      if (!existing) return jsonResponse({ error: { message: 'not found' } }, 404);
      await options.updateGate;
      if (options.updateStatus && options.updateStatus >= 400) {
        return jsonResponse(providerError(options.updateCode, options.updateMessage), options.updateStatus);
      }
      const updated = providerFromBody(providerID, body, existing.api_key_last4);
      setProviders(targetProviders.map((provider) => (provider.id === providerID ? updated : provider)));
      return jsonResponse(updated);
    }
    if (providerID && method === 'DELETE') {
      setProviders(targetProviders.filter((provider) => provider.id !== providerID));
      return new Response(null, { status: 204 });
    }
    return jsonResponse({ error: { message: 'not found' } }, 404);
  }) as unknown as typeof fetch;
  return { requests };
}

function providerFromBody(id: string, body?: Record<string, unknown>, existingLast4 = ''): LLMProvider {
  const apiKey = typeof body?.api_key === 'string' ? body.api_key : '';
  return {
    type: 'llm_provider',
    created_by: { account_uuid: 'acct_test', name: 'Test creator' },
    can_manage: true,
    id,
    name: String(body?.name ?? ''),
    slug: typeof body?.slug === 'string' ? body.slug : 'default',
    api_backend:
      body?.api_backend === 'responses'
        ? 'responses'
        : body?.api_backend === 'chat_completions'
          ? 'chat_completions'
          : 'messages',
    base_url: String(body?.base_url ?? ''),
    has_api_key: Boolean(apiKey || existingLast4),
    api_key_last4: apiKey ? apiKey.slice(-4) : existingLast4,
    models: Array.isArray(body?.models) ? (body.models as LLMProvider['models']) : [],
    created_at: '2026-08-20T00:00:00Z',
    updated_at: '2026-08-20T00:00:00Z',
  };
}

function parseBody(body: BodyInit | null | undefined): Record<string, unknown> | undefined {
  return typeof body === 'string' ? (JSON.parse(body) as Record<string, unknown>) : undefined;
}

function jsonResponse(body: unknown, status = 200) {
  return new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } });
}

function providerError(code = 'request_failed', message = 'request failed') {
  return { error: 'invalid_request', code, message };
}

function storageText(storage: Storage) {
  return Array.from({ length: storage.length }, (_, index) => storage.getItem(storage.key(index) ?? '') ?? '').join(
    '\n',
  );
}

function organizationProvider(): LLMProvider {
  return {
    ...providerFromBody('provider_organization', {
      name: 'Organization default',
      slug: 'organization',
      base_url: 'https://models.example.com',
      api_key: 'organization-key',
      models: [{ id: 'shared-model' }],
    }),
  };
}

function mergeTestModels(existing: LLMProvider['models'], ids: string[]) {
  return [...existing, ...ids.filter((id) => !existing.some((model) => model.id === id)).map((id) => ({ id }))];
}

test('organization can add multiple providers and edits and deletes target only the selected connection', async () => {
  resetTestDom('https://oma.duck.ai/settings/llm');
  const first = { ...organizationProvider(), id: 'org-kimi', name: 'Kimi', slug: 'kimi' };
  const second = { ...organizationProvider(), id: 'org-deepseek', name: 'DeepSeek', slug: 'deepseek' };
  const api = mockProvidersApi([], { organizationProviders: [first, second] });
  renderPage('en', 'admin', 'organization');
  await screen.findByRole('button', { name: 'Kimi', exact: true });
  await createProvider('OpenAI', 'https://api.example.test', 'test-openai-key', ['new-model']);
  expect(screen.getByRole('button', { name: 'Kimi', exact: true })).toBeTruthy();
  expect(screen.getByRole('button', { name: 'DeepSeek', exact: true })).toBeTruthy();
  expect(screen.getByRole('button', { name: 'Add provider', exact: true })).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'DeepSeek', exact: true }));
  fireEvent.click(screen.getByRole('button', { name: 'Edit', exact: true }));
  fireEvent.change(screen.getByLabelText('Display name'), { target: { value: 'DeepSeek updated' } });
  fireEvent.click(screen.getByRole('button', { name: 'Save', exact: true }));
  await screen.findByRole('button', { name: 'DeepSeek updated', exact: true });
  expect(api.requests.findLast((request) => request.method === 'PUT')?.url).toEndWith('/llm_providers/org-deepseek');
  fireEvent.click(screen.getByRole('button', { name: 'Delete', exact: true }));
  fireEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Delete', exact: true }));
  await waitFor(() => expect(screen.queryByRole('button', { name: 'DeepSeek updated', exact: true })).toBeNull());
  expect(screen.getByRole('button', { name: 'Kimi', exact: true })).toBeTruthy();
  expect(screen.getByRole('button', { name: 'OpenAI', exact: true })).toBeTruthy();
  expect(api.requests.findLast((request) => request.method === 'DELETE')?.url).toEndWith('/llm_providers/org-deepseek');
});

for (const scope of ['organization', 'workspace'] as const) {
  test(`creates a ${scope} provider without requiring a separate display name`, async () => {
    resetTestDom(
      scope === 'organization'
        ? 'https://oma.duck.ai/settings/llm'
        : 'https://oma.duck.ai/workspaces/default/llm-models',
    );
    const api = mockProvidersApi();
    renderPage('en', 'admin', scope);
    fireEvent.click(await screen.findByRole('button', { name: 'Add provider', exact: true }));
    fireEvent.click(screen.getByRole('tab', { name: 'Custom model API', exact: true }));
    fireEvent.change(screen.getByLabelText('Provider ID'), { target: { value: 'my-provider' } });
    fireEvent.change(screen.getByLabelText('Base URL'), { target: { value: 'https://example.test' } });
    fireEvent.change(screen.getByLabelText('API key'), { target: { value: 'test-key' } });
    fireEvent.click(screen.getByRole('button', { name: 'Save', exact: true }));
    await waitFor(() =>
      expect(api.requests.some((request) => request.method === 'POST' && request.body?.name === 'my-provider')).toBe(
        true,
      ),
    );
    expect(api.requests.find((request) => request.method === 'POST')?.url.includes('/workspaces/')).toBe(false);
  });
}
