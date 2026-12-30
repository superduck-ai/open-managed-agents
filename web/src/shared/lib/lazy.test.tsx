import { afterEach, expect, test } from 'bun:test';
import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { I18nProvider } from '../i18n';
import { lazyExport } from './lazy';

afterEach(() => {
  cleanup();
});

test('lazyExport shows local retry fallback on chunk failure and recovers on retry', async () => {
  const originalConsoleError = console.error;
  console.error = () => undefined;
  let attempts = 0;
  const LazyPanel = lazyExport(async () => {
    attempts += 1;
    if (attempts === 1) throw new Error('Chunk fetch failed');
    return {
      RecoveredPanel: ({ label }: { label: string }) => <div>{label}</div>,
    };
  }, 'RecoveredPanel');

  try {
    render(
      <I18nProvider initialLocale="en">
        <div>
          <h1>Host page</h1>
          <LazyPanel label="Recovered view" />
        </div>
      </I18nProvider>,
    );

    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toContain('Failed to load view');
    expect(screen.getByRole('heading', { name: 'Host page' })).toBeTruthy();

    fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    expect(await screen.findByText('Recovered view')).toBeTruthy();
    expect(attempts).toBe(2);
  } finally {
    console.error = originalConsoleError;
  }
});
