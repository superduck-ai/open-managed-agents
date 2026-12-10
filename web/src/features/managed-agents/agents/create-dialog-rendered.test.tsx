import '../../../test/setup';
import { afterEach, expect, mock, test } from 'bun:test';
import { useState } from 'react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { I18nProvider } from '../../../shared/i18n';
import { blankAgentTemplate, createDialogAgentConfig } from '../agentConfig';
import { AgentConfigRenderedEditor } from './create-dialog-rendered';
import { type AgentModelOption } from './create-dialog-model';
import { type CreateAgentInput } from '../types';

const { cleanup, fireEvent, render, screen, within, waitFor } = await import('@testing-library/react');
const clients: QueryClient[] = [];
afterEach(() => {
  cleanup();
  for (const client of clients) client.clear();
  clients.length = 0;
});

function mountModelPicker(
  value = 'provider/model-one',
  modelOptions?: AgentModelOption[],
  model?: CreateAgentInput['model'],
) {
  const client = new QueryClient({ defaultOptions: { queries: { enabled: false, retry: false } } });
  clients.push(client);
  const onChange = mock();
  function Harness() {
    const [draft, setDraft] = useState<CreateAgentInput>(() => {
      const next = createDialogAgentConfig(blankAgentTemplate, 'en', undefined, value);
      if (model !== undefined) {
        next.model = model;
      }
      return next;
    });
    return (
      <QueryClientProvider client={client}>
        <I18nProvider initialLocale="en">
          <AgentConfigRenderedEditor
            workspaceId="sample"
            draft={draft}
            modelOptions={
              modelOptions ?? [
                {
                  id: 'provider/model-one',
                  displayName: 'provider/model-one',
                  efforts: ['low', 'medium', 'high', 'xhigh', 'max'],
                },
                { id: 'provider/model-two', displayName: 'Model Two' },
              ]
            }
            onChange={(next) => {
              onChange(next);
              setDraft(next);
            }}
          />
        </I18nProvider>
      </QueryClientProvider>
    );
  }
  render(<Harness />);
  fireEvent.click(screen.getByRole('combobox', { name: 'Model' }));
  return onChange;
}

test('shows identical model name and ID once while retaining distinct names and IDs', () => {
  mountModelPicker();
  const single = screen.getByRole('option', { name: 'provider/model-one' });
  expect(within(single).getAllByText('provider/model-one')).toHaveLength(1);
  const distinct = screen.getByRole('option', { name: 'Model Two provider/model-two' });
  expect(within(distinct).getByText('Model Two')).toBeTruthy();
  expect(within(distinct).getByText('provider/model-two')).toBeTruthy();
});

test('sets thinking effort without dropping the selected model', () => {
  const onChange = mountModelPicker();
  fireEvent.click(screen.getByRole('button', { name: /Thinking effort/ }));
  fireEvent.click(screen.getByRole('radio', { name: 'Low' }));
  expect(onChange).toHaveBeenCalledWith(
    expect.objectContaining({ model: { id: 'provider/model-one', effort: { type: 'low' } } }),
  );
  fireEvent.click(screen.getByRole('radio', { name: 'Default' }));
  expect(onChange).toHaveBeenLastCalledWith(expect.objectContaining({ model: 'provider/model-one' }));
});

test('moves thinking effort with the arrow keys', async () => {
  const onChange = mountModelPicker();
  fireEvent.click(screen.getByRole('button', { name: /Thinking effort/ }));
  const group = screen.getByRole('radiogroup', { name: 'Thinking effort' });
  fireEvent.keyDown(group, { key: 'ArrowDown' });
  await waitFor(() =>
    expect(onChange).toHaveBeenCalledWith(
      expect.objectContaining({ model: { id: 'provider/model-one', effort: { type: 'low' } } }),
    ),
  );
  fireEvent.keyDown(group, { key: 'ArrowDown' });
  await waitFor(() =>
    expect(onChange).toHaveBeenLastCalledWith(
      expect.objectContaining({ model: { id: 'provider/model-one', effort: { type: 'medium' } } }),
    ),
  );
});

test('hides thinking effort when the selected model has no catalog levels', () => {
  mountModelPicker('provider/model-two');
  expect(screen.queryByRole('button', { name: /Thinking effort/ })).toBeNull();
});

test('shows a saved effort when the catalog lists no levels', () => {
  const onChange = mountModelPicker(
    'provider/model-one',
    [{ id: 'provider/model-one', displayName: 'provider/model-one' }],
    { id: 'provider/model-one', effort: { type: 'max' } },
  );
  fireEvent.click(screen.getByRole('button', { name: /Thinking effort/ }));
  expect(screen.getByRole('radio', { name: 'Max' })).toBeTruthy();
  fireEvent.click(screen.getByRole('radio', { name: 'Default' }));
  expect(onChange).toHaveBeenLastCalledWith(expect.objectContaining({ model: 'provider/model-one' }));
});

test('keeps a saved effort when the next model catalog is unavailable', () => {
  const onChange = mountModelPicker(
    'provider/model-one',
    [
      { id: 'provider/model-one', displayName: 'provider/model-one', effortsKnown: false },
      { id: 'provider/model-two', displayName: 'Model Two', effortsKnown: false },
    ],
    { id: 'provider/model-one', effort: { type: 'low' } },
  );
  fireEvent.click(screen.getByRole('option', { name: 'Model Two provider/model-two' }));
  expect(onChange).toHaveBeenLastCalledWith(
    expect.objectContaining({ model: { id: 'provider/model-two', effort: { type: 'low' } } }),
  );
});

test('clears thinking effort when the next model does not list it', () => {
  const onChange = mountModelPicker();
  fireEvent.click(screen.getByRole('button', { name: /Thinking effort/ }));
  fireEvent.click(screen.getByRole('radio', { name: 'Low' }));
  fireEvent.click(screen.getByRole('option', { name: 'Model Two provider/model-two' }));
  expect(onChange).toHaveBeenLastCalledWith(expect.objectContaining({ model: 'provider/model-two' }));
});

test('keeps unavailable selected models and searches and selects using the model ID', async () => {
  const onChange = mountModelPicker('provider/unavailable');
  expect(screen.getByRole('option', { name: 'provider/unavailable' })).toBeTruthy();
  fireEvent.change(screen.getByRole('combobox', { name: 'Search models...' }), {
    target: { value: 'provider/model-two' },
  });
  fireEvent.click(screen.getByRole('option', { name: 'Model Two provider/model-two' }));
  expect(onChange).toHaveBeenCalledWith(expect.objectContaining({ model: 'provider/model-two' }));
  await waitFor(() => expect(screen.queryByRole('listbox')).toBeNull());
});
