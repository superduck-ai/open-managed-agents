import { afterEach, describe, expect, mock, test } from 'bun:test';
import { resetTestDom } from '../test/setup';
import { attemptChunkErrorReload, isChunkLoadError, RouteChunkErrorBoundary } from './lazy-route';

const { cleanup, render, screen } = await import('@testing-library/react');

afterEach(() => {
  cleanup();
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

  test('reloads once on chunk 404 and prevents reload loops within cooldown window', () => {
    const store = new Map<string, string>();
    const storage = {
      getItem: (key: string) => store.get(key) ?? null,
      setItem: (key: string, value: string) => {
        store.set(key, value);
      },
    };
    const reload = mock(() => undefined);

    expect(attemptChunkErrorReload(storage, 'https://oma.test/dashboard', reload, 10_000)).toBe(true);
    expect(reload).toHaveBeenCalledTimes(1);

    expect(attemptChunkErrorReload(storage, 'https://oma.test/dashboard', reload, 15_000)).toBe(false);
    expect(reload).toHaveBeenCalledTimes(1);

    expect(attemptChunkErrorReload(storage, 'https://oma.test/dashboard', reload, 30_000)).toBe(true);
    expect(reload).toHaveBeenCalledTimes(2);
  });

  test('renders recovery UI when a lazy route throws a chunk error', () => {
    resetTestDom('https://oma.duck.ai/dashboard');
    const originalError = console.error;
    console.error = () => undefined;
    window.sessionStorage.setItem(
      'oma.chunkReloadAttempt',
      JSON.stringify({ href: 'https://oma.duck.ai/dashboard', at: Date.now() }),
    );
    function BrokenChunk(): never {
      throw new TypeError('Failed to fetch dynamically imported module: /assets/Stale-abc.js');
    }
    try {
      render(
        <RouteChunkErrorBoundary>
          <BrokenChunk />
        </RouteChunkErrorBoundary>,
      );
      expect(screen.getByRole('alert')).toBeTruthy();
      expect(screen.getByText('A new version of the console is available.')).toBeTruthy();
      expect(screen.getByRole('button', { name: 'Reload page' })).toBeTruthy();
    } finally {
      console.error = originalError;
    }
  });
});
