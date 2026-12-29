import { afterEach, describe, expect, mock, test } from 'bun:test';
import { lazy } from 'react';
import { resetTestDom } from '../test/setup';
import { I18nProvider } from '../shared/i18n';
import { AppToaster } from './App';
import {
  attemptChunkErrorReload,
  clearChunkErrorReloadAttempt,
  isChunkLoadError,
  lazyRoute,
  RouteChunkErrorBoundary,
} from './lazy-route';

const { cleanup, render, screen, waitFor } = await import('@testing-library/react');

afterEach(() => {
  cleanup();
  window.sessionStorage.clear();
});

describe('lazy-route chunk recovery', () => {
  test('recognizes stale deploy chunk load errors across browsers', () => {
    expect(isChunkLoadError(new TypeError('Failed to fetch dynamically imported module: /assets/Foo-123.js'))).toBe(
      true,
    );
    expect(isChunkLoadError(new Error('Importing a module script failed.'))).toBe(true);
    expect(isChunkLoadError(Object.assign(new Error('Loading chunk 42 failed.'), { name: 'ChunkLoadError' }))).toBe(
      true,
    );
    expect(isChunkLoadError(new Error('Unable to preload CSS for /assets/Foo.css'))).toBe(true);
    expect(isChunkLoadError(new Error('Network timeout'))).toBe(false);
    expect(isChunkLoadError(null)).toBe(false);
  });

  test('reloads at most once per route and build without time-based loop expiry until cleared', () => {
    const store = new Map<string, string>();
    const storage = {
      getItem: (key: string) => store.get(key) ?? null,
      setItem: (key: string, value: string) => {
        store.set(key, value);
      },
      removeItem: (key: string) => {
        store.delete(key);
      },
    };
    const reload = mock(() => undefined);

    expect(attemptChunkErrorReload(storage, 'https://oma.duck.ai/dashboard', reload, 'build-a')).toBe(true);
    expect(reload).toHaveBeenCalledTimes(1);

    expect(attemptChunkErrorReload(storage, 'https://oma.duck.ai/dashboard', reload, 'build-a')).toBe(false);
    expect(reload).toHaveBeenCalledTimes(1);

    expect(attemptChunkErrorReload(storage, 'https://oma.duck.ai/dashboard', reload, 'build-b')).toBe(true);
    expect(reload).toHaveBeenCalledTimes(2);

    clearChunkErrorReloadAttempt(storage, 'https://oma.duck.ai/dashboard', 'build-b');
    expect(attemptChunkErrorReload(storage, 'https://oma.duck.ai/dashboard', reload, 'build-b')).toBe(true);
    expect(reload).toHaveBeenCalledTimes(3);
  });

  test('does not trigger reload when user navigates away before a slow lazy chunk rejects', async () => {
    resetTestDom('https://oma.duck.ai/route-a');
    let rejectLoader!: (reason: unknown) => void;
    const SlowRoute = lazyRoute(
      () =>
        new Promise<{ Page: () => null }>((_resolve, reject) => {
          rejectLoader = reject;
        }),
      (module) => module.Page,
    );
    const reload = mock(() => undefined);
    const originalReload = window.location.reload;
    Object.defineProperty(window.location, 'reload', { value: reload, configurable: true });
    try {
      const view = render(<SlowRoute />);
      view.rerender(<h1>Navigated to Route B</h1>);
      expect(screen.getByRole('heading', { name: 'Navigated to Route B' })).toBeTruthy();

      rejectLoader(new TypeError('Failed to fetch dynamically imported module: /assets/RouteA-stale.js'));
      await new Promise((resolve) => setTimeout(resolve, 20));
      expect(reload).not.toHaveBeenCalled();
      expect(screen.getByRole('heading', { name: 'Navigated to Route B' })).toBeTruthy();
    } finally {
      Object.defineProperty(window.location, 'reload', { value: originalReload, configurable: true });
    }
  });

  test('renders recovery UI when a lazy route throws a chunk error', () => {
    resetTestDom('https://oma.duck.ai/dashboard');
    const originalError = console.error;
    console.error = () => undefined;
    const reload = mock(() => undefined);
    function BrokenChunk(): never {
      throw new TypeError('Failed to fetch dynamically imported module: /assets/Stale-abc.js');
    }
    try {
      render(
        <RouteChunkErrorBoundary onChunkReload={reload}>
          <BrokenChunk />
        </RouteChunkErrorBoundary>,
      );
      expect(reload).toHaveBeenCalledTimes(1);
      expect(screen.getByRole('alert')).toBeTruthy();
      expect(screen.getByText('A new version of the console is available.')).toBeTruthy();
      expect(screen.getByRole('button', { name: 'Reload page' })).toBeTruthy();
    } finally {
      console.error = originalError;
    }
  });

  test('keeps app mounted when optional LazyToaster chunk rejects', async () => {
    resetTestDom('https://oma.duck.ai/login');
    const originalError = console.error;
    console.error = () => undefined;
    const FailingToaster = lazy(() =>
      Promise.reject(new TypeError('Failed to fetch dynamically imported module: /assets/sonner-stale.js')),
    );
    try {
      render(
        <I18nProvider initialLocale="en">
          <AppToaster ToasterComponent={FailingToaster} />
          <main>
            <h1>Console Still Mounted</h1>
          </main>
        </I18nProvider>,
      );
      await waitFor(() => expect(screen.getByRole('heading', { name: 'Console Still Mounted' })).toBeTruthy());
      await new Promise((resolve) => setTimeout(resolve, 20));
      expect(screen.getByRole('heading', { name: 'Console Still Mounted' })).toBeTruthy();
    } finally {
      console.error = originalError;
    }
  });
});
