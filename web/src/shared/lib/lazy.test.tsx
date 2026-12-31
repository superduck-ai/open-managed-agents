import { Component, type ReactNode } from 'react';
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  RouterProvider,
} from '@tanstack/react-router';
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

test('a failed zero-prop route retries when only its path parameter changes', async () => {
  let attempts = 0;
  const Detail = lazyExport(async () => {
    if (!attempts++) throw new Error('offline');
    return { Detail: () => <div>Loaded detail</div> };
  }, 'Detail');
  const root = createRootRoute();
  const route = createRoute({ getParentRoute: () => root, path: 'tasks/$id', component: Detail });
  const history = createMemoryHistory({ initialEntries: ['/tasks/a'] });
  const router = createRouter({ history, routeTree: root.addChildren([route]) });
  const scroll = Object.getOwnPropertyDescriptor(globalThis, 'scrollTo');
  Object.assign(globalThis, { scrollTo: () => {} });
  try {
    render(<RouterProvider router={router} />, { onCaughtError: () => undefined });
    await screen.findByRole('alert');
    expect(attempts).toBe(1);
    history.push('/tasks/b');
    expect(await screen.findByText('Loaded detail')).toBeTruthy();
    expect(attempts).toBe(2);
  } finally {
    if (scroll) Object.defineProperty(globalThis, 'scrollTo', scroll);
    else Reflect.deleteProperty(globalThis, 'scrollTo');
  }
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

test('lazyExport renders a visible non-blank skeleton fallback while a lazy route chunk is pending', async () => {
  let resolveChunk: ((mod: { SkillsView: () => ReactNode }) => void) | null = null;
  const LazySkillsView = lazyExport(
    () =>
      new Promise<{ SkillsView: () => ReactNode }>((resolve) => {
        resolveChunk = resolve;
      }),
    'SkillsView',
  );
  render(
    <I18nProvider initialLocale="en">
      <main>
        <LazySkillsView />
      </main>
    </I18nProvider>,
  );
  const status = screen.getByRole('status');
  expect(status.getAttribute('aria-busy')).toBe('true');
  expect(status.textContent?.trim()).toBe('Loading…');
  expect(status.querySelectorAll('[data-slot="skeleton"]').length).toBeGreaterThanOrEqual(4);
  resolveChunk?.({ SkillsView: () => <h1>Skills</h1> });
  expect(await screen.findByRole('heading', { name: 'Skills' })).toBeTruthy();
  expect(screen.queryByRole('status')).toBeNull();
});
