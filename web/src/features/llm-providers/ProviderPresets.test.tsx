import { afterEach, expect, mock, test } from 'bun:test';
import '../../test/setup';
import { I18nProvider } from '../../shared/i18n';
import type { DiscoverModels } from './useModelDiscovery';
import { ProviderFormDialog } from './ProviderFormDialog';
import type { LLMModel, LLMProviderInput, ProviderPresetCatalog } from './api';
const { act, cleanup, fireEvent, render, screen, within, waitFor } = await import('@testing-library/react');
afterEach(cleanup);

const catalog: ProviderPresetCatalog = {
  providers: [
    {
      id: 'gateway',
      name: 'Gateway',
      api_backend: 'chat_completions',
      base_url: 'https://gateway.example.test',
      models: [],
    },
  ],
};

function renderPreset(discovered?: string[] | Promise<string[]>) {
  const discover = mock(async ({ baseUrl }: Parameters<DiscoverModels>[0]): Promise<LLMModel[]> => {
    if (discovered) return (await discovered).map((id) => ({ id }));
    return baseUrl === 'https://other.example.com'
      ? [{ id: 'second', context_window: 96000, max_output_tokens: 4096, input_modalities: ['text'] }]
      : [
          { id: 'second', context_window: 200000, max_output_tokens: 32768, input_modalities: ['text', 'image'] },
          { id: 'first' },
        ];
  });
  const save = mock(async (_input: LLMProviderInput) => true);
  render(
    <I18nProvider initialLocale="en">
      <ProviderFormDialog
        provider={null}
        error=""
        isPending={false}
        onClose={() => {}}
        onSubmit={save}
        onDiscoverModels={discover}
        presetCatalog={catalog}
        onReloadPresets={() => {}}
      />
    </I18nProvider>,
  );
  return { save, discover };
}

async function selectGateway() {
  fireEvent.click(screen.getByRole('combobox', { name: 'Model supplier' }));
  fireEvent.click(await screen.findByRole('option', { name: 'Gateway' }));
  fireEvent.change(screen.getByLabelText('API key'), { target: { value: 'test-key' } });
}

test('collapsing custom settings cancels pending discovery and ignores a late response', async () => {
  const discovery = Promise.withResolvers<string[]>();
  const { discover } = renderPreset(discovery.promise);
  await selectGateway();
  const settings = screen.getByRole('button', { name: 'Custom settings' });
  const save = screen.getByRole('button', { name: 'Save' });
  fireEvent.click(settings);
  fireEvent.click(screen.getByRole('button', { name: 'Get available models' }));
  expect(save.matches(':disabled')).toBe(true);
  expect(settings.matches(':disabled, fieldset:disabled *')).toBe(false);
  fireEvent.click(settings);
  expect(settings.getAttribute('aria-expanded')).toBe('false');
  expect(save.matches(':disabled')).toBe(false);
  expect(discover.mock.calls[0][0].signal.aborted).toBe(true);
  await act(async () => discovery.resolve(['late-model']));
  fireEvent.click(settings);
  expect(screen.queryByRole('region', { name: 'Select models' })).toBeNull();
  expect(screen.getByLabelText('API key')).toHaveProperty('value', 'test-key');
  expect(screen.getByRole('button', { name: 'Get available models' }).matches(':disabled')).toBe(false);
});

for (const change of ['Base URL', 'API key', 'API backend']) {
  test(`changing ${change} discards discovered limits but keeps edits`, async () => {
    const { save } = renderPreset();
    await selectGateway();
    fireEvent.click(screen.getByRole('button', { name: 'Custom settings' }));
    fireEvent.click(screen.getByRole('button', { name: 'Get available models' }));
    fireEvent.click(await screen.findByRole('button', { name: 'Add selected models' }));
    fireEvent.click(screen.getByRole('button', { name: 'Model parameters 1' }));
    fireEvent.change(screen.getByLabelText('Maximum output tokens 1'), { target: { value: '8192' } });
    if (change === 'API backend') {
      fireEvent.click(screen.getByRole('combobox', { name: change }));
      fireEvent.click(await screen.findByRole('option', { name: 'Anthropic Messages' }));
    } else {
      fireEvent.change(screen.getByLabelText(change), {
        target: { value: change === 'Base URL' ? 'https://other.example.com' : 'another-key' },
      });
    }
    expect(screen.getByLabelText('Context window 1')).toHaveProperty('value', '');
    fireEvent.click(screen.getByRole('button', { name: 'Save', exact: true }));
    await waitFor(() => expect(save).toHaveBeenCalledTimes(1));
    expect(save.mock.calls[0][0].models[0]).toEqual({ id: 'second', max_output_tokens: 8192 });
  });
}

test('refetches capabilities for the same ID without overwriting manual fields', async () => {
  const { save } = renderPreset();
  await selectGateway();
  fireEvent.click(screen.getByRole('button', { name: 'Custom settings' }));
  const discover = async (name: string) => {
    fireEvent.click(screen.getByRole('button', { name: 'Get available models' }));
    fireEvent.click(await screen.findByRole('button', { name }));
  };
  await discover('Add selected models');
  fireEvent.click(screen.getByRole('button', { name: 'Model parameters 1' }));
  fireEvent.change(screen.getByLabelText('Display name 1'), { target: { value: 'Custom name' } });
  fireEvent.change(screen.getByLabelText('Maximum output tokens 1'), { target: { value: '2048' } });
  fireEvent.change(screen.getByLabelText('Base URL'), { target: { value: 'https://other.example.com' } });
  await discover('Fill missing parameters');
  fireEvent.click(screen.getByRole('button', { name: 'Save', exact: true }));
  await waitFor(() => expect(save).toHaveBeenCalledTimes(1));
  expect(save.mock.calls[0][0].models).toEqual([
    { id: 'second', name: 'Custom name', context_window: 96000, max_output_tokens: 2048, input_modalities: ['text'] },
    { id: 'first' },
  ]);
});

test('loads empty supplier models, selects fetched models, saves only the connection', async () => {
  const calls = renderPreset();
  expect(screen.getByRole('combobox', { name: 'Model supplier' }).textContent).toContain('Select a supplier');
  await selectGateway();
  expect(screen.queryByLabelText('Base URL')).toBeNull();
  expect(screen.queryByRole('checkbox', { name: /all organizations/ })).toBeNull();
  fireEvent.click(screen.getByRole('button', { name: 'Custom settings' }));
  expect(screen.getByLabelText('API key').getAttribute('placeholder')).toBeNull();
  fireEvent.click(screen.getByRole('button', { name: 'Get available models' }));
  const candidates = await screen.findByRole('region', { name: 'Select models' });
  expect(screen.getAllByRole('dialog')).toHaveLength(1);
  expect(screen.getByLabelText('API key').closest('form')?.hidden).toBe(false);
  expect(screen.getByRole('dialog', { name: 'Add provider' })).toBeTruthy();
  expect(screen.getByLabelText('Base URL').closest('[hidden]')).toBeNull();
  expect(screen.queryByRole('button', { name: 'Save', exact: true })).toBeNull();
  fireEvent.click(within(candidates).getByRole('button', { name: 'Add selected models' }));
  fireEvent.click(screen.getByRole('button', { name: 'Model parameters 1' }));
  expect(screen.getByLabelText('Model ID 1')).toHaveProperty('value', 'second');
  fireEvent.change(screen.getByLabelText('Display name 1'), { target: { value: 'Second model' } });
  fireEvent.change(screen.getByLabelText('Context window 1'), { target: { value: '128K' } });
  expect(screen.queryByRole('button', { name: 'Move model down 1' })).toBeNull();
  fireEvent.click(screen.getByRole('button', { name: 'Save', exact: true }));
  await waitFor(() => expect(calls.save).toHaveBeenCalledTimes(1));
  const input = calls.save.mock.calls[0][0];
  expect(input.models.map((model) => model.id)).toEqual(['second', 'first']);
  expect(input.models[0]).toEqual({
    id: 'second',
    name: 'Second model',
    context_window: 128000,
    max_output_tokens: 32768,
    input_modalities: ['text', 'image'],
  });
});

test('select visible and clear visible only affect filtered discovery candidates and respect quota', async () => {
  const calls = renderPreset(['claude-sonnet', 'deepseek-chat', 'gpt-5']);
  await selectGateway();
  fireEvent.click(screen.getByRole('button', { name: 'Custom settings' }));
  fireEvent.click(screen.getByRole('button', { name: 'Get available models' }));
  const candidates = await screen.findByRole('region', { name: 'Select models' });

  fireEvent.change(within(candidates).getByLabelText('Search models'), { target: { value: 'gpt' } });
  fireEvent.click(within(candidates).getByRole('button', { name: 'Clear visible' }));
  fireEvent.change(within(candidates).getByLabelText('Search models'), { target: { value: 'claude' } });
  fireEvent.click(within(candidates).getByRole('button', { name: 'Clear visible' }));
  fireEvent.click(within(candidates).getByRole('button', { name: 'Select visible' }));
  fireEvent.change(within(candidates).getByLabelText('Search models'), { target: { value: '' } });
  fireEvent.click(within(candidates).getByRole('button', { name: 'Add selected models' }));
  fireEvent.click(screen.getByRole('button', { name: 'Save', exact: true }));
  await waitFor(() => expect(calls.save).toHaveBeenCalledTimes(1));
  expect(calls.save.mock.calls[0][0].models.map((model) => model.id)).toEqual(['claude-sonnet', 'deepseek-chat']);
});

test('preserves configured blank-ID rows during discovery merge and aligns quota with duplicate rows', async () => {
  const ninetyNine = Array.from({ length: 98 }, (_, index) => ({ id: `m-${index + 1}` }));
  const providerWithDup = {
    id: 'llmp_dup',
    type: 'llm_provider' as const,
    created_by: null,
    can_manage: true,
    name: 'Dup gateway',
    slug: 'dup-gw',
    api_backend: 'messages' as const,
    base_url: 'https://dup.example.test',
    has_api_key: true,
    api_key_last4: '1234',
    models: [...ninetyNine, { id: 'm-1' }],
    created_at: '',
    updated_at: '',
  };
  render(
    <I18nProvider initialLocale="en">
      <ProviderFormDialog
        provider={providerWithDup}
        initialTab="models"
        error=""
        isPending={false}
        onClose={() => {}}
        onSubmit={async () => true}
        onDiscoverModels={async () => [{ id: 'gamma' }, { id: 'delta' }]}
      />
    </I18nProvider>,
  );
  fireEvent.click(screen.getByRole('button', { name: 'Get available models' }));
  const candidates = await screen.findByRole('region', { name: 'Select models' });
  expect(within(candidates).getByText('1 slots remaining (max 100)')).toBeTruthy();
  fireEvent.click(within(candidates).getByRole('button', { name: 'Add selected models' }));
  expect(screen.getByText('gamma')).toBeTruthy();
  expect(screen.queryByText('delta')).toBeNull();
});

test('keeps parameterized blank-ID draft row when merging discovered models', async () => {
  renderPreset(['gamma']);
  await selectGateway();
  fireEvent.click(screen.getByRole('button', { name: 'Custom settings' }));
  fireEvent.click(screen.getByRole('button', { name: 'Add model', exact: true }));
  fireEvent.change(screen.getByLabelText('Model ID 1'), { target: { value: '   ' } });
  fireEvent.change(screen.getByLabelText('Context window 1'), { target: { value: '1M' } });
  fireEvent.click(screen.getByRole('button', { name: 'Get available models' }));
  const candidates = await screen.findByRole('region', { name: 'Select models' });
  fireEvent.click(within(candidates).getByRole('button', { name: 'Add selected models' }));
  expect(screen.getByText('gamma')).toBeTruthy();
  expect(screen.getByLabelText('Context window 1')).toHaveProperty('value', '1M');
});

test('shows unsaved indicator for custom API creation and cancels discovery when switching tabs', async () => {
  renderPreset(['gamma']);
  fireEvent.click(screen.getByRole('tab', { name: 'Custom model API' }));
  expect(screen.queryByText('Unsaved')).toBeNull();
  fireEvent.change(screen.getByLabelText('Base URL'), { target: { value: 'https://custom.example.test' } });
  fireEvent.change(screen.getByLabelText('API key'), { target: { value: 'secret-key' } });
  expect(screen.getByText('Unsaved')).toBeTruthy();

  fireEvent.click(screen.getByRole('tab', { name: /Models/ }));
  fireEvent.click(screen.getByRole('button', { name: 'Get available models' }));
  await screen.findByRole('region', { name: 'Select models' });
  expect(screen.queryByRole('button', { name: 'Save', exact: true })).toBeNull();

  fireEvent.click(screen.getByRole('tab', { name: 'Connection & key' }));
  expect(screen.getByRole('button', { name: 'Save', exact: true })).toBeTruthy();
  expect(screen.queryByRole('region', { name: 'Select models' })).toBeNull();
});

test('collapses preset custom settings cleanly while discovery is open and restores footer actions', async () => {
  renderPreset(['gamma']);
  await selectGateway();
  fireEvent.click(screen.getByRole('button', { name: 'Custom settings' }));
  fireEvent.click(screen.getByRole('button', { name: 'Get available models' }));
  await screen.findByRole('region', { name: 'Select models' });
  expect(screen.queryByRole('button', { name: 'Save', exact: true })).toBeNull();
  fireEvent.click(screen.getByRole('button', { name: 'Custom settings' }));
  expect(screen.getByRole('button', { name: 'Save', exact: true })).toBeTruthy();
  expect(screen.queryByRole('region', { name: 'Select models' })).toBeNull();
});

test('can save an empty configured supplier without fetching any models', async () => {
  const calls = renderPreset();
  await selectGateway();
  fireEvent.click(screen.getByRole('button', { name: 'Save', exact: true }));
  await waitFor(() => expect(calls.save).toHaveBeenCalledTimes(1));
  expect(calls.save.mock.calls[0][0].models).toEqual([]);
});

test('marks only the missing supplier API key and focuses its input', async () => {
  const calls = renderPreset();
  fireEvent.click(screen.getByRole('combobox', { name: 'Model supplier' }));
  fireEvent.click(await screen.findByRole('option', { name: 'Gateway' }));
  fireEvent.click(screen.getByRole('button', { name: 'Save', exact: true }));
  const key = screen.getByLabelText('API key');
  expect(key.getAttribute('aria-invalid')).toBe('true');
  expect(await screen.findByText('API key is required.')).toBeTruthy();
  expect(document.activeElement).toBe(key);
  expect(screen.queryByText('Display name is required.')).toBeNull();
  fireEvent.change(key, { target: { value: 'test-key' } });
  expect(key.getAttribute('aria-invalid')).toBe('false');
  expect(screen.queryByText('API key is required.')).toBeNull();
  expect(calls.save).not.toHaveBeenCalled();
});

test('shows field-specific custom API errors and keeps model display names optional', async () => {
  renderPreset();
  fireEvent.click(screen.getByRole('tab', { name: 'Custom model API' }));
  fireEvent.click(screen.getByRole('button', { name: 'Save', exact: true }));
  for (const label of ['Provider ID', 'Base URL', 'API key']) {
    expect(screen.getByLabelText(label).getAttribute('aria-invalid')).toBe('true');
  }
  fireEvent.click(screen.getByRole('tab', { name: /Models/ }));
  fireEvent.click(screen.getByRole('button', { name: 'Add model' }));
  expect(screen.getByLabelText('Display name 1').getAttribute('aria-invalid')).not.toBe('true');
  expect(screen.getByText('Display name is optional. Leave it blank to use the model ID.')).toBeTruthy();
  fireEvent.change(screen.getByLabelText('Model ID 1'), { target: { value: 'model-without-name' } });
  expect(screen.getByLabelText('Display name 1').getAttribute('placeholder')).toBe('model-without-name');
});

test('groups advanced fields in the disclosure and preserves their draft when reopened', async () => {
  renderPreset();
  await selectGateway();
  const trigger = screen.getByRole('button', { name: 'Custom settings' });
  expect(trigger.getAttribute('aria-expanded')).toBe('false');
  expect(screen.queryByRole('button', { name: 'Get available models' })).toBeNull();
  fireEvent.click(trigger);
  const panel = document.getElementById(trigger.getAttribute('aria-controls')!);
  expect(panel).toBeTruthy();
  expect(panel!.contains(screen.getByLabelText('Base URL'))).toBe(true);
  expect(panel!.contains(screen.getByRole('button', { name: 'Get available models' }))).toBe(true);
  expect(panel!.contains(screen.getByLabelText('API key'))).toBe(false);
  expect(screen.queryByRole('checkbox', { name: /all organizations/ })).toBeNull();
  fireEvent.change(screen.getByLabelText('Base URL'), { target: { value: 'https://edited.example.test' } });
  fireEvent.click(trigger);
  expect(trigger.getAttribute('aria-expanded')).toBe('false');
  expect(screen.getByLabelText('API key')).toHaveProperty('value', 'test-key');
  expect(screen.queryByRole('checkbox', { name: /all organizations/ })).toBeNull();
  fireEvent.click(trigger);
  expect(screen.getByLabelText('Base URL')).toHaveProperty('value', 'https://edited.example.test');
});

test('opens advanced settings and focuses an invalid hidden connection field', async () => {
  const calls = renderPreset();
  await selectGateway();
  const trigger = screen.getByRole('button', { name: 'Custom settings' });
  fireEvent.click(trigger);
  fireEvent.change(screen.getByLabelText('Base URL'), { target: { value: '' } });
  fireEvent.click(trigger);
  fireEvent.click(screen.getByRole('button', { name: 'Save', exact: true }));
  await waitFor(() => expect(trigger.getAttribute('aria-expanded')).toBe('true'));
  expect(screen.getByLabelText('Base URL').getAttribute('aria-invalid')).toBe('true');
  await waitFor(() => expect(document.activeElement).toBe(screen.getByLabelText('Base URL')));
  expect(calls.save).not.toHaveBeenCalled();
});

test('cancels discovery with Escape, restores draft and focus in the provider form', async () => {
  renderPreset();
  await selectGateway();
  fireEvent.click(screen.getByRole('button', { name: 'Custom settings' }));
  fireEvent.change(screen.getByLabelText('Display name'), { target: { value: 'My gateway' } });
  fireEvent.click(screen.getByRole('button', { name: 'Get available models' }));
  const dialog = await screen.findByRole('region', { name: 'Select models' });
  fireEvent.keyDown(dialog, { key: 'Escape', code: 'Escape' });
  await screen.findByRole('dialog', { name: 'Add provider' });
  expect(screen.getByLabelText('Display name')).toHaveProperty('value', 'My gateway');
  expect(screen.getByLabelText('API key')).toHaveProperty('value', 'test-key');
  expect(document.activeElement).toBe(screen.getByRole('button', { name: 'Get available models' }));
});

test('custom provider name uses Provider ID as placeholder and fallback when left blank', async () => {
  const { save } = renderPreset();
  expect(screen.queryByText(/Choose a supplier to fill in/)).toBeNull();
  fireEvent.click(screen.getByRole('tab', { name: 'Custom model API', exact: true }));
  const id = screen.getByLabelText('Provider ID');
  const name = screen.getByLabelText('Display name');
  expect(id.getAttribute('placeholder')).toBe('deepseek');
  expect(screen.queryByText(/Paste a base URL or a full/)).toBeNull();
  fireEvent.change(id, { target: { value: 'my-provider' } });
  expect(name).toHaveProperty('value', '');
  expect(name.getAttribute('placeholder')).toBe('my-provider');
  fireEvent.change(id, { target: { value: 'another-provider' } });
  expect(name).toHaveProperty('value', '');
  expect(name.getAttribute('placeholder')).toBe('another-provider');
  fireEvent.change(name, { target: { value: 'Research models' } });
  fireEvent.change(id, { target: { value: 'research' } });
  expect(name).toHaveProperty('value', 'Research models');
  fireEvent.change(name, { target: { value: '' } });
  expect(name).toHaveProperty('value', '');
  expect(name.getAttribute('placeholder')).toBe('research');
  fireEvent.change(screen.getByLabelText('Base URL'), { target: { value: 'https://example.test' } });
  fireEvent.change(screen.getByLabelText('API key'), { target: { value: 'test-key' } });
  fireEvent.click(screen.getByRole('button', { name: 'Save', exact: true }));
  await waitFor(() => expect(save).toHaveBeenCalledTimes(1));
  expect(save.mock.calls[0][0].name).toBe('research');
});

test('cancels inline selection without changing model drafts or expanded parameters', async () => {
  renderPreset();
  await selectGateway();
  fireEvent.click(screen.getByRole('button', { name: 'Custom settings' }));
  fireEvent.click(screen.getByRole('button', { name: 'Add model', exact: true }));
  fireEvent.change(screen.getByLabelText('Model ID 1'), { target: { value: 'manual-model' } });
  fireEvent.change(screen.getByLabelText('Context window 1'), { target: { value: '128K' } });
  fireEvent.click(screen.getByRole('button', { name: 'Get available models' }));
  const selection = await screen.findByRole('region', { name: 'Select models' });
  fireEvent.click(within(selection).getByRole('button', { name: 'Cancel', exact: true }));
  expect(screen.queryByRole('region', { name: 'Select models' })).toBeNull();
  expect(screen.getByLabelText('Model ID 1')).toHaveProperty('value', 'manual-model');
  expect(screen.getByLabelText('Context window 1')).toHaveProperty('value', '128K');
  expect(screen.getByRole('button', { name: 'Model parameters 1' }).getAttribute('aria-expanded')).toBe('true');
});

test('discards candidates when connection settings change', async () => {
  renderPreset();
  await selectGateway();
  fireEvent.click(screen.getByRole('button', { name: 'Custom settings' }));
  fireEvent.click(screen.getByRole('button', { name: 'Get available models' }));
  await screen.findByRole('region', { name: 'Select models' });
  const baseURL = screen.getByLabelText('Base URL');
  baseURL.focus();
  fireEvent.change(baseURL, { target: { value: 'https://new.example.test' } });
  expect(document.activeElement).toBe(baseURL);
  expect(screen.queryByRole('region', { name: 'Select models' })).toBeNull();
  expect(screen.getByRole('button', { name: 'Save', exact: true }).disabled).toBe(false);
});
