import { afterEach, describe, expect, test } from 'bun:test';
import { useEffect } from 'react';
import { createIntl, createIntlCache } from 'react-intl';
import { resetTestDom } from '../../test/setup';
import {
  clearLocaleCatalogCacheForTest,
  I18nProvider,
  normalizeLocale,
  preloadLocale,
  readLocale,
  resolveInitialLocale,
  seedLocaleCatalog,
  setLocaleLoaderForTest,
  useI18n,
  useLocale,
} from './index';
import enMessages from './messages/en.json';
import zhCnMessages from './messages/zh-CN.json';

const testingLibrary = await import('@testing-library/react');
const { cleanup, fireEvent, render, screen, waitFor } = testingLibrary;

const catalogIntl = createIntl({ locale: 'en', messages: {} }, createIntlCache());
type IcuMessageAst = ReturnType<ReturnType<typeof catalogIntl.formatters.getMessageFormat>['getAst']>;

const navigatorLanguagesDescriptor = Object.getOwnPropertyDescriptor(window.navigator, 'languages');

afterEach(() => {
  cleanup();
  window.localStorage.clear();
  if (navigatorLanguagesDescriptor) {
    Object.defineProperty(window.navigator, 'languages', navigatorLanguagesDescriptor);
  }
});

describe('i18n locale handling', () => {
  test('normalizes supported browser locale variants', () => {
    expect(normalizeLocale('en-US')).toBe('en');
    expect(normalizeLocale('zh-Hans-CN')).toBe('zh-CN');
    expect(normalizeLocale('zh_TW')).toBe('zh-CN');
    expect(normalizeLocale('fr-FR')).toBeNull();
  });

  test('reads localStorage first and falls back to browser Chinese or English', () => {
    resetTestDom('https://oma.duck.ai/dashboard');
    Object.defineProperty(window.navigator, 'languages', { value: ['zh-Hans-CN', 'en-US'], configurable: true });

    expect(readLocale()).toBe('zh-CN');

    window.localStorage.setItem('oma.locale', 'en');
    expect(readLocale()).toBe('en');

    window.localStorage.setItem('oma.locale', 'not-a-locale');
    Object.defineProperty(window.navigator, 'languages', { value: ['fr-FR'], configurable: true });
    expect(readLocale()).toBe('en');
  });

  test('updates rendered messages, html lang, and persisted locale', () => {
    resetTestDom('https://oma.duck.ai/dashboard');

    render(
      <I18nProvider initialLocale="en">
        <LocaleProbe />
      </I18nProvider>,
    );

    expect(document.documentElement.lang).toBe('en');
    expect(screen.getByText('Dashboard')).toBeTruthy();

    fireEvent.click(screen.getByRole('button', { name: 'Switch to zh-CN' }));

    expect(document.documentElement.lang).toBe('zh-CN');
    expect(document.documentElement.dataset.locale).toBe('zh-CN');
    expect(window.localStorage.getItem('oma.locale')).toBe('zh-CN');
    expect(screen.getByText('仪表盘')).toBeTruthy();
  });

  test('dynamically loads only the requested locale catalog when cache starts empty', async () => {
    resetTestDom('https://oma.duck.ai/dashboard');
    clearLocaleCatalogCacheForTest();
    try {
      await preloadLocale('zh-CN');
      render(
        <I18nProvider initialLocale="zh-CN">
          <LocaleProbe />
        </I18nProvider>,
      );
      expect(screen.getByText('仪表盘')).toBeTruthy();
    } finally {
      seedLocaleCatalog('en', enMessages);
      seedLocaleCatalog('zh-CN', zhCnMessages);
    }
  });

  test('waits for target locale catalog before committing language switch and ignores stale races', async () => {
    resetTestDom('https://oma.duck.ai/dashboard');
    clearLocaleCatalogCacheForTest();
    seedLocaleCatalog('en', enMessages);
    let resolveZh!: (module: { default: Record<string, string> }) => void;
    setLocaleLoaderForTest({
      'zh-CN': () =>
        new Promise((resolve) => {
          resolveZh = resolve;
        }),
    });
    try {
      render(
        <I18nProvider initialLocale="en">
          <LocaleProbe />
        </I18nProvider>,
      );
      expect(document.documentElement.lang).toBe('en');
      expect(screen.getByText('Dashboard')).toBeTruthy();

      fireEvent.click(screen.getByRole('button', { name: 'Switch to zh-CN' }));
      expect(document.documentElement.lang).toBe('en');
      expect(window.localStorage.getItem('oma.locale')).toBe('en');
      expect(screen.getByText('Dashboard')).toBeTruthy();

      resolveZh({ default: zhCnMessages });
      await waitFor(() => expect(screen.getByText('仪表盘')).toBeTruthy());
      expect(document.documentElement.lang).toBe('zh-CN');
      expect(window.localStorage.getItem('oma.locale')).toBe('zh-CN');
    } finally {
      setLocaleLoaderForTest(null);
      seedLocaleCatalog('en', enMessages);
      seedLocaleCatalog('zh-CN', zhCnMessages);
    }
  });

  test('retains active language cleanly when target locale catalog import fails', async () => {
    resetTestDom('https://oma.duck.ai/dashboard');
    clearLocaleCatalogCacheForTest();
    seedLocaleCatalog('en', enMessages);
    setLocaleLoaderForTest({
      'zh-CN': () => Promise.reject(new TypeError('Failed to fetch dynamically imported module')),
    });
    try {
      render(
        <I18nProvider initialLocale="en">
          <LocaleProbe />
        </I18nProvider>,
      );
      fireEvent.click(screen.getByRole('button', { name: 'Switch to zh-CN' }));
      await new Promise((resolve) => setTimeout(resolve, 20));
      expect(document.documentElement.lang).toBe('en');
      expect(window.localStorage.getItem('oma.locale')).toBe('en');
      expect(screen.getByText('Dashboard')).toBeTruthy();
    } finally {
      setLocaleLoaderForTest(null);
      seedLocaleCatalog('en', enMessages);
      seedLocaleCatalog('zh-CN', zhCnMessages);
    }
  });

  test('falls back to English and commits en when initial startup zh-CN catalog fails on empty cache', async () => {
    resetTestDom('https://oma.duck.ai/dashboard');
    clearLocaleCatalogCacheForTest();
    setLocaleLoaderForTest({
      'zh-CN': () => Promise.reject(new TypeError('Failed to fetch dynamically imported module')),
      en: () => Promise.resolve({ default: enMessages }),
    });
    try {
      const resolved = await resolveInitialLocale('zh-CN');
      expect(resolved).toBe('en');

      clearLocaleCatalogCacheForTest();
      render(
        <I18nProvider initialLocale="zh-CN">
          <LocaleProbe />
        </I18nProvider>,
      );
      await waitFor(() => expect(document.documentElement.lang).toBe('en'));
      expect(window.localStorage.getItem('oma.locale')).toBe('en');
      expect(screen.getByText('Dashboard')).toBeTruthy();
    } finally {
      setLocaleLoaderForTest(null);
      seedLocaleCatalog('en', enMessages);
      seedLocaleCatalog('zh-CN', zhCnMessages);
    }
  });

  test('keeps children unmounted through dual-catalog failure and pending retry until a catalog loads', async () => {
    resetTestDom('https://oma.duck.ai/dashboard');
    clearLocaleCatalogCacheForTest();
    let attempt = 0;
    let resolveRetryEn!: (module: { default: Record<string, string> }) => void;
    let childMountCount = 0;
    function BootstrapChild() {
      useEffect(() => {
        childMountCount += 1;
      }, []);
      return <LocaleProbe />;
    }
    setLocaleLoaderForTest({
      'zh-CN': () => Promise.reject(new TypeError('Failed to fetch dynamically imported module')),
      en: () => {
        attempt += 1;
        if (attempt === 1) {
          return Promise.reject(new TypeError('Failed to fetch dynamically imported module'));
        }
        return new Promise((resolve) => {
          resolveRetryEn = resolve;
        });
      },
    });
    try {
      render(
        <I18nProvider initialLocale="zh-CN">
          <BootstrapChild />
        </I18nProvider>,
      );
      expect(await screen.findByRole('alert')).toBeTruthy();
      expect(screen.getByText('Could not load language resources.')).toBeTruthy();
      expect(window.localStorage.getItem('oma.locale')).toBeNull();
      expect(childMountCount).toBe(0);

      fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
      await waitFor(() => expect(resolveRetryEn).toBeDefined());
      expect(screen.getByRole('status')).toBeTruthy();
      expect(childMountCount).toBe(0);

      resolveRetryEn({ default: enMessages });
      await waitFor(() => expect(screen.getByText('Dashboard')).toBeTruthy());
      expect(childMountCount).toBe(1);
      expect(document.documentElement.lang).toBe('en');
      expect(window.localStorage.getItem('oma.locale')).toBe('en');
    } finally {
      setLocaleLoaderForTest(null);
      seedLocaleCatalog('en', enMessages);
      seedLocaleCatalog('zh-CN', zhCnMessages);
    }
  });
});

describe('i18n catalogs', () => {
  test('keeps semantic keys aligned across locales', () => {
    const enKeys = Object.keys(enMessages).sort();
    const zhKeys = Object.keys(zhCnMessages).sort();

    expect(zhKeys).toEqual(enKeys);
    for (const key of enKeys) {
      expect(key.includes('.')).toBe(true);
      expect(key).not.toMatch(/^[a-f0-9]{16,}$/i);
      expect((enMessages as Record<string, string>)[key]?.trim()).not.toBe('');
      expect((zhCnMessages as Record<string, string>)[key]?.trim()).not.toBe('');
    }
  });

  test('distinguishes plural branch text from arguments and includes nested arguments', () => {
    expect(extractIcuParams('{action} {count, plural, one {environment} other {# environments}}?')).toEqual([
      'action',
      'count',
    ]);
    expect(extractIcuParams('{count, plural, one {{name}} other {{owner} has # items}}')).toEqual([
      'count',
      'name',
      'owner',
    ]);
  });

  test('keeps ICU parameter names consistent across translations', () => {
    for (const [key, defaultMessage] of Object.entries(enMessages as Record<string, string>)) {
      expect(extractIcuParams((zhCnMessages as Record<string, string>)[key] ?? '')).toEqual(
        extractIcuParams(defaultMessage),
      );
    }
  });
});

function LocaleProbe() {
  const { msg } = useI18n();
  const { setLocale } = useLocale();

  return (
    <div>
      <p>{msg('nav.dashboard', 'Dashboard')}</p>
      <button type="button" onClick={() => setLocale('zh-CN')}>
        Switch to zh-CN
      </button>
    </div>
  );
}

function extractIcuParams(message: string) {
  const params = new Set<string>();
  const visit = (elements: IcuMessageAst) => {
    for (const element of elements) {
      if (element.type !== 0 && 'value' in element) params.add(element.value);
      if ('options' in element) {
        for (const option of Object.values(element.options)) visit(option.value);
      }
      if ('children' in element) visit(element.children);
    }
  };
  visit(catalogIntl.formatters.getMessageFormat(message, 'en').getAst());
  return [...params].sort();
}
