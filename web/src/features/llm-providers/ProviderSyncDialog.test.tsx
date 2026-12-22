import { afterEach, expect, mock, test } from 'bun:test';
import '../../test/setup';
import { I18nProvider } from '../../shared/i18n';
import type { LLMProvider } from './api';
import { ProviderActionDialog } from './ProviderActionDialog';

const { cleanup, fireEvent, render, screen } = await import('@testing-library/react');
afterEach(cleanup);

const provider: LLMProvider = {
  id: 'llmp_sync',
  type: 'llm_provider',
  created_by: { account_uuid: 'acct_1', name: 'Creator' },
  can_manage: true,
  name: 'Gateway',
  slug: 'gateway',
  api_backend: 'messages',
  base_url: 'https://gateway.example.test',
  has_api_key: true,
  api_key_last4: '1234',
  models: [{ id: 'm1' }],
  created_at: '',
  updated_at: '',
};

const otherProvider: LLMProvider = {
  ...provider,
  id: 'llmp_other',
  name: 'Other gateway',
  slug: 'other',
};

test('blocks dismiss while syncing, recovers cancel on failure, and resets error for another provider', () => {
  const onClose = mock(() => {});
  const onConfirm = mock(() => {});
  const { rerender } = render(
    <I18nProvider initialLocale="en">
      <ProviderActionDialog
        action="sync"
        provider={provider}
        error=""
        isPending={false}
        onClose={onClose}
        onConfirm={onConfirm}
      />
    </I18nProvider>,
  );
  fireEvent.click(screen.getByRole('button', { name: 'Sync now' }));
  expect(onConfirm).toHaveBeenCalledWith(provider);

  rerender(
    <I18nProvider initialLocale="en">
      <ProviderActionDialog
        action="sync"
        provider={provider}
        error=""
        isPending={true}
        onClose={onClose}
        onConfirm={onConfirm}
      />
    </I18nProvider>,
  );
  expect(screen.getByRole('button', { name: 'Cancel' }).hasAttribute('disabled')).toBe(true);
  fireEvent.keyDown(screen.getByRole('alertdialog'), { key: 'Escape', code: 'Escape' });
  expect(onClose).not.toHaveBeenCalled();

  rerender(
    <I18nProvider initialLocale="en">
      <ProviderActionDialog
        action="sync"
        provider={provider}
        error="Sync failed"
        isPending={false}
        onClose={onClose}
        onConfirm={onConfirm}
      />
    </I18nProvider>,
  );
  expect(screen.getByText('Sync failed')).toBeTruthy();
  expect(screen.getByRole('button', { name: 'Cancel' }).hasAttribute('disabled')).toBe(false);
  fireEvent.click(screen.getByRole('button', { name: 'Sync now' }));
  expect(onConfirm).toHaveBeenCalledTimes(2);
  fireEvent.click(screen.getByRole('button', { name: 'Cancel' }));
  expect(onClose).toHaveBeenCalledTimes(1);

  rerender(
    <I18nProvider initialLocale="en">
      <ProviderActionDialog
        action="sync"
        provider={otherProvider}
        error=""
        isPending={false}
        onClose={onClose}
        onConfirm={onConfirm}
      />
    </I18nProvider>,
  );
  expect(screen.getByText('Sync models for Other gateway?')).toBeTruthy();
  expect(screen.queryByText('Sync failed')).toBeNull();
});
