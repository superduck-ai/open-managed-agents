import { Component, type ReactNode } from 'react';
import { afterEach, expect, test } from 'bun:test';
import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { I18nProvider } from '../i18n';
import { lazyExport } from './lazy';

afterEach(() => {
  cleanup();
});

test('lazyExport shows local retry fallback on chunk failure and recovers on retry', async () => {
  let attempts = 0;
  const LazyPanel = lazyExport(async () => {
    attempts += 1;
    if (attempts === 1) throw new Error('Chunk fetch failed');
    return {
      RecoveredPanel: ({ label }: { label: string }) => <div>{label}</div>,
    };
  }, 'RecoveredPanel');

  render(
    <I18nProvider initialLocale="en">
      <div>
        <h1>Host page</h1>
        <LazyPanel label="Recovered view" />
      </div>
    </I18nProvider>,
    { onCaughtError: () => undefined },
  );

  const alert = await screen.findByRole('alert');
  expect(alert.textContent).toContain('Failed to load view');
  expect(screen.getByRole('heading', { name: 'Host page' })).toBeTruthy();

  fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
  expect(await screen.findByText('Recovered view')).toBeTruthy();
  expect(attempts).toBe(2);
});

test('changing view props retries a failed import without resetting the host', async () => {
  let attempts = 0;
  const Panel = lazyExport(async () => {
    if (!attempts++) throw new Error('offline');
    return { Panel: ({ id }: { id: string }) => <div>{id}</div> };
  }, 'Panel');
  const view = render(<Panel id="first" />, { onCaughtError: () => undefined });
  await screen.findByRole('alert');
  view.rerender(<Panel id="first" />);
  expect(attempts).toBe(1);
  view.rerender(<Panel id="second" />);
  expect(await screen.findByText('second')).toBeTruthy();
  expect(attempts).toBe(2);
});

test('a lazy view forwards render errors to the host boundary', async () => {
  class Host extends Component<{ children: ReactNode }> {
    state = { message: '' };
    static getDerivedStateFromError(error: Error) {
      return { message: error.message };
    }
    render() {
      return this.state.message || this.props.children;
    }
  }
  const Panel = lazyExport(
    async () => ({
      Panel: () => {
        throw new Error('broken render');
      },
    }),
    'Panel',
  );
  render(
    <Host>
      <Panel />
    </Host>,
    { onCaughtError: () => undefined },
  );
  expect(await screen.findByText('broken render')).toBeTruthy();
  expect(screen.queryByRole('alert')).toBeNull();
});
