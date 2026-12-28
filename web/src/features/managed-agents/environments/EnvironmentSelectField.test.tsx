import { afterEach, expect, test } from 'bun:test';
import { useState } from 'react';
import { resetTestDom } from '../../../test/setup';
import { I18nProvider } from '../../../shared/i18n';
import { EnvironmentSelectField } from './EnvironmentSelectField';
const { cleanup, fireEvent, render, screen, waitFor } = await import('@testing-library/react');

afterEach(cleanup);

const options = [
  { id: 'env_alpha123456', label: 'oma-eval bfcl/live-simple-0032 febe486c5803fc37f2c8734' },
  { id: 'env_beta789012', label: 'oma-eval tau2/telecom-2284 8fb88300631e83088557df3e' },
  { id: 'env_gamma345678', label: 'oma-eval tau2/telecom-2284 c56a49e9f32e5776e754da17' },
];

function Harness({ onSelect }: { onSelect: (id: string) => void }) {
  const [value, setValue] = useState('');
  return (
    <I18nProvider initialLocale="en">
      <EnvironmentSelectField
        label="Environment"
        value={value}
        placeholder="Select an environment"
        options={options}
        onChange={(next) => {
          setValue(next);
          onSelect(next);
        }}
      />
    </I18nProvider>
  );
}

test('searches environment names and exact IDs without fuzzy or placeholder matches', async () => {
  resetTestDom('https://oma.duck.ai/workspaces/default/sessions');
  const selected: string[] = [];
  render(<Harness onSelect={(id) => selected.push(id)} />);
  const trigger = screen.getByRole('combobox', { name: 'Environment' });
  expect(trigger.textContent).toContain('Select an environment');
  fireEvent.click(trigger);
  expect(screen.getAllByRole('option')).toHaveLength(options.length);
  expect(screen.queryByRole('option', { name: 'Select an environment' })).toBeNull();
  const search = screen.getByPlaceholderText('Search by name or exact ID');
  fireEvent.change(search, { target: { value: 'TELECOM-2284' } });
  expect(screen.getAllByRole('option').map((option) => option.textContent)).toEqual([
    options[1]!.label,
    options[2]!.label,
  ]);
  fireEvent.change(search, { target: { value: 'febe' } });
  expect(screen.getAllByRole('option').map((option) => option.textContent)).toEqual([options[0]!.label]);
  fireEvent.change(search, { target: { value: 'env_beta789012' } });
  expect(screen.getAllByRole('option').map((option) => option.textContent)).toEqual([options[1]!.label]);
  fireEvent.change(search, { target: { value: 'env_beta' } });
  expect(screen.queryAllByRole('option')).toHaveLength(0);
  expect(screen.getByText('No matching options.')).toBeTruthy();
  fireEvent.change(search, { target: { value: 'telecom-2284 c56' } });
  fireEvent.click(screen.getByRole('option', { name: options[2]!.label }));
  await waitFor(() => expect(screen.queryByPlaceholderText('Search by name or exact ID')).toBeNull());
  expect(selected).toEqual(['env_gamma345678']);
  expect(trigger.textContent).toContain(options[2]!.label);
  fireEvent.click(trigger);
  expect((screen.getByPlaceholderText('Search by name or exact ID') as HTMLInputElement).value).toBe('');
  expect(screen.getAllByRole('option')).toHaveLength(options.length);
});
