import { afterEach, describe, expect, mock, test } from 'bun:test';
import { lazy, startTransition, useState } from 'react';
import { resetTestDom } from '../test/setup';
import { I18nProvider } from '../shared/i18n';
import { useScopeUnsavedChanges } from '../shared/organizations/unsaved';
import { useScopeConfirmation } from '../features/organizations/useScopeConfirmation';
import { OptionalLazyBoundary } from '../shared/ui/optional-lazy-boundary';
import { AppToaster } from './App';
import {
  attemptChunkErrorReload,
  clearChunkErrorReloadOnDeparture,
  isChunkLoadError,
  lazyRoute,
  loadCachedModule,
  RouteChunkErrorBoundary,
  RouteOutletBoundary,
} from './lazy-route';

const { cleanup, fireEvent, render, screen, waitFor } = await import('@testing-library/react');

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

  test('tracks a bounded set of builds per URL across alternating deploys A, B, A, B and resets only on URL departure', () => {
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
    expect(attemptChunkErrorReload(storage, 'https://oma.duck.ai/dashboard', reload, 'build-b')).toBe(true);
    expect(attemptChunkErrorReload(storage, 'https://oma.duck.ai/dashboard', reload, 'build-a')).toBe(false);
    expect(attemptChunkErrorReload(storage, 'https://oma.duck.ai/dashboard', reload, 'build-b')).toBe(false);
    expect(reload).toHaveBeenCalledTimes(2);

    clearChunkErrorReloadOnDeparture(storage, 'https://oma.duck.ai/dashboard');
    expect(attemptChunkErrorReload(storage, 'https://oma.duck.ai/dashboard', reload, 'build-a')).toBe(false);
    expect(reload).toHaveBeenCalledTimes(2);

    clearChunkErrorReloadOnDeparture(storage, 'https://oma.duck.ai/agents');
    expect(attemptChunkErrorReload(storage, 'https://oma.duck.ai/dashboard', reload, 'build-a')).toBe(true);
    expect(reload).toHaveBeenCalledTimes(3);
  });

  test('outer lazy parent mount does not clear reload guard for a failing nested lazy child across 3 mounts', async () => {
    resetTestDom('https://oma.duck.ai/dashboard');
    const originalError = console.error;
    console.error = () => undefined;
    const reload = mock(() => undefined);
    const originalReload = window.location.reload;
    Object.defineProperty(window.location, 'reload', { value: reload, configurable: true });
    try {
      for (let attempt = 0; attempt < 3; attempt += 1) {
        const NestedChild = lazyRoute(
          async () => {
            await new Promise((resolve) => setTimeout(resolve, 10));
            throw new TypeError('Failed to fetch dynamically imported module: /assets/DashboardSectionRouter-stale.js');
          },
          (module: { Child: () => null }) => module.Child,
        );
        const OuterParent = lazyRoute(
          async () => ({
            Parent: function ParentView() {
              return (
                <div>
                  <h1>Outer Loaded</h1>
                  <NestedChild />
                </div>
              );
            },
          }),
          (module) => module.Parent,
        );
        const view = render(<OuterParent />);
        await screen.findByText('Outer Loaded');
        await screen.findByText('A new version of the console is available.');
        view.unmount();
      }
      expect(reload).toHaveBeenCalledTimes(1);
    } finally {
      Object.defineProperty(window.location, 'reload', { value: originalReload, configurable: true });
      console.error = originalError;
    }
  });

  test('handles blocked sessionStorage getter gracefully for both successful and failed lazy imports', async () => {
    resetTestDom('https://oma.duck.ai/dashboard');
    const originalError = console.error;
    console.error = () => undefined;
    const reload = mock(() => undefined);
    const originalReload = window.location.reload;
    const originalDescriptor = Object.getOwnPropertyDescriptor(window, 'sessionStorage');
    Object.defineProperty(window.location, 'reload', { value: reload, configurable: true });
    Object.defineProperty(window, 'sessionStorage', {
      get() {
        throw new DOMException('Blocked storage', 'SecurityError');
      },
      configurable: true,
    });
    try {
      const OkRoute = lazyRoute(
        async () => ({
          Page: () => <h1>Loaded Without Storage</h1>,
        }),
        (module) => module.Page,
      );
      const okView = render(<OkRoute />);
      await screen.findByText('Loaded Without Storage');
      okView.unmount();

      const FailingRoute = lazyRoute(
        async () => {
          throw new TypeError('Failed to fetch dynamically imported module: /assets/Broken-stale.js');
        },
        (module: { Page: () => null }) => module.Page,
      );
      render(<FailingRoute />);
      await screen.findByText('A new version of the console is available.');
      expect(reload).not.toHaveBeenCalled();
    } finally {
      if (originalDescriptor) {
        Object.defineProperty(window, 'sessionStorage', originalDescriptor);
      }
      Object.defineProperty(window.location, 'reload', { value: originalReload, configurable: true });
      console.error = originalError;
    }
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

  test('renders visible dismissible error fallback and keeps switch blocked when scope confirmation dialog chunk rejects', async () => {
    resetTestDom('https://oma.duck.ai/dashboard');
    const originalError = console.error;
    console.error = () => undefined;
    const onSwitch = mock(() => undefined);
    const FailingConfirmDialog = lazy(() =>
      Promise.reject(new TypeError('Failed to fetch dynamically imported module: /assets/ScopeConfirmationDialog.js')),
    );
    function DirtySwitchHarness() {
      useScopeUnsavedChanges(true);
      const confirmation = useScopeConfirmation(FailingConfirmDialog);
      return (
        <div>
          <button type="button" onClick={() => confirmation.request(onSwitch)}>
            Switch workspace
          </button>
          {confirmation.dialog}
        </div>
      );
    }
    try {
      render(
        <I18nProvider initialLocale="en">
          <DirtySwitchHarness />
        </I18nProvider>,
      );
      const switchButton = screen.getByRole('button', { name: 'Switch workspace' });
      switchButton.focus();
      fireEvent.click(switchButton);
      const alertBar = await screen.findByRole('alert');
      expect(alertBar.getAttribute('aria-modal')).toBeNull();
      expect(screen.getByText('Could not load confirmation dialog')).toBeTruthy();
      expect(onSwitch).not.toHaveBeenCalled();

      const keepEditingButton = screen.getByRole('button', { name: 'Keep editing' });
      await waitFor(() => expect(document.activeElement).toBe(keepEditingButton));

      fireEvent.keyDown(keepEditingButton, { key: 'Escape' });
      await waitFor(() => expect(screen.queryByRole('alert')).toBeNull());
      expect(document.activeElement).toBe(switchButton);
      expect(onSwitch).not.toHaveBeenCalled();

      fireEvent.click(switchButton);
      expect(await screen.findByRole('alert')).toBeTruthy();
      fireEvent.click(screen.getByRole('button', { name: 'Keep editing' }));
      await waitFor(() => expect(screen.queryByRole('alert')).toBeNull());
      expect(onSwitch).not.toHaveBeenCalled();
    } finally {
      console.error = originalError;
    }
  });

  test('logs unexpected non-chunk runtime errors inside OptionalLazyBoundary', () => {
    resetTestDom('https://oma.duck.ai/dashboard');
    const originalError = console.error;
    const logged: unknown[] = [];
    console.error = (...args: unknown[]) => {
      logged.push(...args);
    };
    const bug = new Error('Unexpected null dereference');
    function BuggyWidget(): never {
      throw bug;
    }
    try {
      render(
        <OptionalLazyBoundary>
          <BuggyWidget />
        </OptionalLazyBoundary>,
      );
      expect(logged).toContain(bug);
    } finally {
      console.error = originalError;
    }
  });

  test('renders prefetched lazyRoute synchronously without flashing Loading page fallback', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/ws_1/sessions');
    const loader = mock(async () => ({
      Page: function PrefetchedSessionsPage() {
        return <h1>Instant Sessions</h1>;
      },
    }));
    const SessionsRoute = lazyRoute(loader, (module) => module.Page);
    await loadCachedModule(loader);

    render(<SessionsRoute />);
    expect(screen.getByRole('heading', { name: 'Instant Sessions' })).toBeTruthy();
    expect(screen.queryByText('Loading page…')).toBeNull();
    expect(loader).toHaveBeenCalledTimes(1);
  });

  test('keeps previous route visible during startTransition inside RouteOutletBoundary while unprefetched chunk loads', async () => {
    resetTestDom('https://oma.duck.ai/workspaces/ws_1/dashboard');
    let resolveSessions!: (module: { Page: () => JSX.Element }) => void;
    const SessionsRoute = lazyRoute(
      () =>
        new Promise<{ Page: () => JSX.Element }>((resolve) => {
          resolveSessions = resolve;
        }),
      (module) => module.Page,
    );

    function Harness() {
      const [page, setPage] = useState<'dashboard' | 'sessions'>('dashboard');
      return (
        <div>
          <button
            type="button"
            onClick={() => {
              startTransition(() => {
                setPage('sessions');
              });
            }}
          >
            Go sessions
          </button>
          <RouteOutletBoundary>
            {page === 'dashboard' ? <h1>Dashboard Visible</h1> : <SessionsRoute />}
          </RouteOutletBoundary>
        </div>
      );
    }

    render(<Harness />);
    expect(screen.getByRole('heading', { name: 'Dashboard Visible' })).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Go sessions' }));

    expect(screen.getByRole('heading', { name: 'Dashboard Visible' })).toBeTruthy();
    expect(screen.queryByText('Loading page…')).toBeNull();

    resolveSessions({
      Page: function LoadedSessions() {
        return <h1>Sessions Ready</h1>;
      },
    });
    expect(await screen.findByRole('heading', { name: 'Sessions Ready' })).toBeTruthy();
    expect(screen.queryByText('Loading page…')).toBeNull();
  });
});
