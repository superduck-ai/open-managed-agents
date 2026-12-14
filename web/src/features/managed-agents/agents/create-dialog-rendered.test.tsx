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

function showThinkingEffort() {
  const trigger = screen.getByRole('button', { name: /Thinking effort/ });
  fireEvent.mouseEnter(trigger.parentElement!);
  return trigger;
}

test('sets thinking effort without dropping the selected model', () => {
  const onChange = mountModelPicker();
  showThinkingEffort();
  fireEvent.pointerDown(screen.getByRole('radio', { name: 'Low' }), { button: 0, pointerType: 'mouse' });
  expect(onChange).toHaveBeenCalledWith(
    expect.objectContaining({ model: { id: 'provider/model-one', effort: { type: 'low' } } }),
  );
  expect(screen.getByRole('combobox', { name: 'Model' }).textContent).toContain('Low');
  fireEvent.click(screen.getByRole('radio', { name: 'Low' }));
  expect(screen.getByRole('radiogroup', { name: 'Thinking effort' })).toBeTruthy();
  fireEvent.pointerDown(screen.getByRole('radio', { name: 'Default' }), { button: 0, pointerType: 'mouse' });
  expect(onChange).toHaveBeenLastCalledWith(expect.objectContaining({ model: 'provider/model-one' }));
});

test('hides thinking effort when the pointer leaves', async () => {
  mountModelPicker();
  const trigger = showThinkingEffort();
  expect(screen.getByRole('radiogroup', { name: 'Thinking effort' })).toBeTruthy();
  fireEvent.mouseLeave(trigger.parentElement!);
  await waitFor(() => expect(screen.queryByRole('radiogroup', { name: 'Thinking effort' })).toBeNull());
});

test('tab from thinking effort enters the effort group and escape closes the menu', async () => {
  mountModelPicker();
  const trigger = showThinkingEffort();
  fireEvent.keyDown(trigger, { key: 'Tab' });
  const active = document.activeElement as HTMLElement;
  expect(active.getAttribute('role')).toBe('radio');
  expect(screen.getByRole('listbox')).toBeTruthy();
  expect(active.closest('[data-model-effort-flyout]')).toBeTruthy();
  fireEvent.keyDown(active, { key: 'Escape' });
  await waitFor(() => expect(screen.queryByRole('listbox')).toBeNull());
  expect(screen.queryByRole('radiogroup', { name: 'Thinking effort' })).toBeNull();
});

test('keeps the effort flyout inside a narrow viewport', () => {
  const width = Object.getOwnPropertyDescriptor(window, 'innerWidth');
  Object.defineProperty(window, 'innerWidth', { configurable: true, value: 390 });
  try {
    mountModelPicker();
    const row = screen.getByRole('button', { name: /Thinking effort/ }).parentElement!;
    row.getBoundingClientRect = () =>
      ({
        top: 40,
        left: 16,
        right: 374,
        bottom: 80,
        width: 358,
        height: 40,
        x: 16,
        y: 40,
        toJSON() {
          return {};
        },
      }) as DOMRect;
    fireEvent.mouseEnter(row);
    const flyout = document.querySelector('[data-model-effort-flyout]') as HTMLElement;
    const left = Number.parseFloat(flyout.style.left);
    const flyoutWidth = Number.parseFloat(flyout.style.width);
    expect(left).toBeGreaterThanOrEqual(8);
    expect(left + flyoutWidth).toBeLessThanOrEqual(382);
  } finally {
    if (width) Object.defineProperty(window, 'innerWidth', width);
  }
});

test('moves thinking effort with the arrow keys', async () => {
  const onChange = mountModelPicker();
  showThinkingEffort();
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
  showThinkingEffort();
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

test('keeps a saved effort when the current model is selected again', async () => {
  const onChange = mountModelPicker(
    'provider/model-one',
    [{ id: 'provider/model-one', displayName: 'provider/model-one', efforts: ['low'] }],
    { id: 'provider/model-one', effort: { type: 'max' } },
  );
  fireEvent.click(screen.getByRole('option', { name: 'provider/model-one' }));
  expect(onChange).not.toHaveBeenCalled();
  await waitFor(() => expect(screen.queryByRole('listbox')).toBeNull());
  expect(screen.getByRole('combobox', { name: 'Model' }).textContent).toContain('Max');
});

test('clears thinking effort when the next model does not list it', () => {
  const onChange = mountModelPicker();
  showThinkingEffort();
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
