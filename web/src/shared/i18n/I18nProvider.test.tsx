import { afterEach, describe, expect, test } from 'bun:test';
import { createIntl, createIntlCache } from 'react-intl';
import { resetTestDom } from '../../test/setup';
import { I18nProvider, normalizeLocale, readLocale, useI18n, useLocale } from './index';
import { catalogs } from './I18nProvider';
import enMessages from './messages/en.json';
import zhCnMessages from './messages/zh-CN.json';

const testingLibrary = await import('@testing-library/react');
const { cleanup, fireEvent, render, screen } = testingLibrary;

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

  for (const initial of [true, false]) {
    test(`failed ${initial ? 'initial' : 'switched'} catalog leaves the locale intact and allows retry`, async () => {
      resetTestDom('https://oma.duck.ai/dashboard');
      const original = catalogs['zh-CN'];
      let attempts = 0;
      const unhandled: unknown[] = [];
      const capture = (event: PromiseRejectionEvent) => unhandled.push(event.reason);
      const captureProcess = (reason: unknown) => unhandled.push(reason);
      window.addEventListener('unhandledrejection', capture);
      process.on('unhandledRejection', captureProcess);
      catalogs['zh-CN'] = {
        load: async () => {
          if (!attempts++) throw new Error('offline');
          return { default: zhCnMessages };
        },
      };
      try {
        document.documentElement.lang = 'en';
        const stored = initial ? 'zh-CN' : 'en';
        window.localStorage.setItem('oma.locale', stored);
        render(
          <I18nProvider>
            <LocaleProbe />
          </I18nProvider>,
        );
        const toggle = screen.getByRole('button', { name: 'Switch to zh-CN' });
        if (!initial) fireEvent.click(toggle);
        await testingLibrary.act(async () => {
          await Bun.sleep(0);
        });
        expect(attempts).toBe(1);
        expect(unhandled).toEqual([]);
        expect(screen.getByText('en')).toBeTruthy();
        expect(document.documentElement.lang).toBe('en');
        expect(window.localStorage.getItem('oma.locale')).toBe(stored);
        fireEvent.click(toggle);
        expect(await screen.findByText('仪表盘')).toBeTruthy();
        expect(document.documentElement.lang).toBe('zh-CN');
        expect(window.localStorage.getItem('oma.locale')).toBe('zh-CN');
        expect(attempts).toBe(2);
      } finally {
        catalogs['zh-CN'] = original;
        window.removeEventListener('unhandledrejection', capture);
        process.off('unhandledRejection', captureProcess);
      }
    });
  }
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
  const { locale, setLocale } = useLocale();

  return (
    <div>
      <span>{locale}</span>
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
