import '../../../test/setup';
import { afterEach, expect, mock, test } from 'bun:test';
import { useState } from 'react';
import { CreateDialogPicker, CreateDialogPickerList } from './create-dialog-picker';

const { cleanup, fireEvent, render, screen, waitFor } = await import('@testing-library/react');

afterEach(cleanup);

const options = [{ id: 'agent-research', label: 'Research assistant' }];

const skillOptions = [
  { id: 'api-integration', label: 'api-integration' },
  { id: 'impl-deployment', label: 'impl-deployment' },
  { id: 'backup-restoration', label: 'backup-restoration' },
  { id: 'image-generation', label: 'image-generation' },
  { id: 'verify-verification', label: 'verify-verification' },
  { id: 'impl-delivery-verification', label: 'impl-delivery-verification' },
  { id: 'skill_uL5r7EPw12njUEmxa7G2IFsK', label: 'iot-troubleshooting' },
];

function optionLabels() {
  return screen.queryAllByRole('option').map((option) => option.textContent);
}

function ControlledPicker({ closeOnSelect }: { closeOnSelect: boolean }) {
  const [search, setSearch] = useState('');
  return (
    <CreateDialogPicker
      label="Add agent"
      placeholder="Add agent"
      searchPlaceholder="Search agents..."
      emptyLabel="No agents found."
      options={options}
      selectedIds={[]}
      onToggle={() => {}}
      searchValue={search}
      onSearchChange={setSearch}
      closeOnSelect={closeOnSelect}
    />
  );
}

for (const closeOnSelect of [false, true]) {
  test(`clears a controlled query after ${closeOnSelect ? 'selection' : 'dismissal'}`, async () => {
    render(<ControlledPicker closeOnSelect={closeOnSelect} />);
    const trigger = screen.getByRole('combobox', { name: 'Add agent' });
    fireEvent.click(trigger);
    fireEvent.change(screen.getByPlaceholderText('Search agents...'), { target: { value: 'Research' } });
    if (closeOnSelect) fireEvent.click(await screen.findByRole('option', { name: 'Research assistant' }));
    else fireEvent.click(trigger);
    await waitFor(() => expect(screen.queryByPlaceholderText('Search agents...')).toBeNull());
    fireEvent.click(trigger);
    expect(screen.getByPlaceholderText('Search agents...')).toHaveProperty('value', '');
  });
}

test('names the picker search from its supplied search placeholder', () => {
  render(
    <CreateDialogPickerList
      searchPlaceholder="Search agents..."
      emptyLabel="No agents found."
      options={options}
      selectedIds={[]}
      onToggle={() => {}}
    />,
  );

  expect(screen.getByRole('combobox', { name: 'Search agents...' })).toBeTruthy();
});

test('shows the supplied no-results state when filtering existing options', async () => {
  render(
    <CreateDialogPickerList
      searchPlaceholder="Search skills..."
      emptyLabel="No skills found."
      options={options}
      selectedIds={[]}
      onToggle={() => {}}
    />,
  );

  fireEvent.change(screen.getByPlaceholderText('Search skills...'), { target: { value: 'no-match' } });
  expect(await screen.findByText('No skills found.')).toBeTruthy();
  expect(screen.queryByRole('option', { name: 'Research assistant' })).toBeNull();
});

test('filters local options by substring without matching unrelated skills', async () => {
  render(
    <CreateDialogPickerList
      searchPlaceholder="Search skills..."
      emptyLabel="No skills found."
      options={skillOptions}
      selectedIds={[]}
      onToggle={() => {}}
    />,
  );
  const input = screen.getByPlaceholderText('Search skills...');
  fireEvent.change(input, { target: { value: 'iot-troubleshooting' } });
  await waitFor(() => expect(optionLabels()).toEqual(['iot-troubleshooting']));
  fireEvent.change(input, { target: { value: 'iot' } });
  await waitFor(() => expect(optionLabels()).toEqual(['iot-troubleshooting']));
});

test('matches local options by name and id tokens and ranks prefix matches first', async () => {
  const tokenOptions = [
    { id: 'agent-research', label: 'Research assistant' },
    { id: 'agent-writer', label: 'Writer' },
    { id: 'skill_iot_ops', label: 'Operations' },
    { id: 'agent-market-research', label: 'Market research' },
  ];
  render(
    <CreateDialogPickerList
      searchPlaceholder="Search agents..."
      emptyLabel="No agents found."
      options={tokenOptions}
      selectedIds={[]}
      onToggle={() => {}}
    />,
  );
  const input = screen.getByPlaceholderText('Search agents...');
  fireEvent.change(input, { target: { value: 'research' } });
  await waitFor(() => expect(optionLabels()).toEqual(['Research assistant', 'Market research']));
  fireEvent.change(input, { target: { value: 'agent writer' } });
  await waitFor(() => expect(optionLabels()).toEqual(['Writer']));
  fireEvent.change(input, { target: { value: 'skill_iot' } });
  await waitFor(() => expect(optionLabels()).toEqual(['Operations']));
});

test('keeps a supplied search value when no change handler is provided', () => {
  render(
    <CreateDialogPickerList
      searchPlaceholder="Search skills..."
      emptyLabel="No skills found."
      options={skillOptions}
      selectedIds={[]}
      onToggle={() => {}}
      searchValue="iot"
    />,
  );

  expect(screen.getByPlaceholderText('Search skills...')).toHaveProperty('value', 'iot');
  expect(optionLabels()).toEqual(['iot-troubleshooting']);
});

test('resets the list scroll position when the query changes', async () => {
  const iotOptions = Array.from({ length: 12 }, (_, index) => ({
    id: `iot-skill-${index}`,
    label: `iot-skill-${index}`,
  }));
  render(
    <CreateDialogPickerList
      searchPlaceholder="Search skills..."
      emptyLabel="No skills found."
      options={iotOptions}
      selectedIds={[]}
      onToggle={() => {}}
    />,
  );
  const list = screen.getByRole('listbox');
  list.scrollTop = 180;
  fireEvent.change(screen.getByPlaceholderText('Search skills...'), { target: { value: 'iot-skill-1' } });
  await waitFor(() => expect(optionLabels().length).toBeGreaterThan(0));
  expect(list.scrollTop).toBe(0);
});

test('leaves controlled search results to the supplied options', () => {
  render(
    <CreateDialogPickerList
      searchPlaceholder="Search skills..."
      emptyLabel="No skills found."
      options={skillOptions}
      selectedIds={[]}
      onToggle={() => {}}
      searchValue="iot"
      onSearchChange={() => {}}
    />,
  );

  expect(optionLabels()).toEqual(skillOptions.map((option) => option.label));
});

test('keeps a multi-select picker open after choosing an option', async () => {
  const toggle = mock();
  render(
    <CreateDialogPicker
      label="Add subagent"
      placeholder="Add subagent"
      searchPlaceholder="Search agents..."
      emptyLabel="No agents found."
      options={options}
      selectedIds={[]}
      onToggle={toggle}
    />,
  );

  fireEvent.click(screen.getByRole('combobox', { name: 'Add subagent' }));
  fireEvent.click(await screen.findByRole('option', { name: 'Research assistant' }));
  expect(toggle).toHaveBeenCalledWith('agent-research');
  expect(screen.getByPlaceholderText('Search agents...')).toBeTruthy();
});
