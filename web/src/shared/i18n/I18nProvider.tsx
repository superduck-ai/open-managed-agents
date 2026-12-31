import { useCallback, useEffect, useMemo, useState, type ReactNode } from 'react';
import {
  IntlProvider,
  ReactIntlErrorCode,
  createIntl,
  createIntlCache,
  type IntlConfig,
  type MessageDescriptor,
} from 'react-intl';
import {
  I18nContext,
  defaultLocale,
  supportedLocales,
  type I18nContextValue,
  type Locale,
  type MessageValues,
} from './context';
const storageKey = 'oma.locale';
const intlCache = createIntlCache();

type Catalog = {
  load: () => Promise<{ default: Record<string, string> }>;
  messages?: Record<string, string>;
};

export const catalogs: Record<Locale, Catalog> = {
  en: { load: () => import('./messages/en.json') },
  'zh-CN': { load: () => import('./messages/zh-CN.json') },
};

export function I18nProvider({ children, initialLocale }: { children: ReactNode; initialLocale?: Locale }) {
  const [requested, setLocale] = useState<Locale | null>(() => initialLocale ?? readLocale());
  const [active, setActive] = useState(() => (requested && catalogs[requested].messages ? requested : null));
  const locale = active ?? defaultLocale;
  const messages = catalogs[locale].messages;
  const intl = useMemo(
    () =>
      createIntl(
        {
          locale,
          defaultLocale,
          messages,
          onError: handleIntlError,
        },
        intlCache,
      ),
    [locale, messages],
  );

  useEffect(() => {
    if (!requested) return;
    const catalog = catalogs[requested];
    if (catalog.messages) {
      setActive(requested);
      return;
    }
    let cancelled = false;
    void catalog
      .load()
      .then(({ default: messages }) => {
        catalog.messages = messages;
        if (!cancelled) setActive(requested);
      })
      .catch(() => {
        if (!cancelled) setLocale(null);
      });
    return () => {
      cancelled = true;
    };
  }, [requested]);

  useEffect(() => {
    if (!active) return;
    applyLocale(active);
    try {
      window.localStorage.setItem(storageKey, active);
    } catch {
      return;
    }
  }, [active]);

  const msg = useCallback(
    (id: string, defaultMessage: string, values?: MessageValues) =>
      intl.formatMessage({ id, defaultMessage } as MessageDescriptor, values),
    [intl],
  );

  const value = useMemo<I18nContextValue>(
    () => ({
      locale,
      setLocale,
      msg,
    }),
    [locale, msg, setLocale],
  );

  return (
    <IntlProvider locale={locale} defaultLocale={defaultLocale} messages={messages} onError={handleIntlError}>
      <I18nContext.Provider value={value}>{children}</I18nContext.Provider>
    </IntlProvider>
  );
}

export function readLocale(): Locale {
  if (typeof window === 'undefined') {
    return defaultLocale;
  }

  try {
    const stored = normalizeLocale(window.localStorage.getItem(storageKey));
    if (stored) {
      return stored;
    }
  } catch {
    return defaultLocale;
  }

  const browserLocales = window.navigator.languages?.length
    ? window.navigator.languages
    : [window.navigator.language].filter(Boolean);
  for (const browserLocale of browserLocales) {
    const normalized = normalizeLocale(browserLocale);
    if (normalized) {
      return normalized;
    }
  }

  return defaultLocale;
}

export function normalizeLocale(value: string | null | undefined): Locale | null {
  if (!value) {
    return null;
  }
  const normalized = value.replace('_', '-').toLowerCase();
  if (normalized === 'en' || normalized.startsWith('en-')) {
    return 'en';
  }
  if (normalized === 'zh' || normalized.startsWith('zh-')) {
    return 'zh-CN';
  }
  return supportedLocales.find((locale) => locale.toLowerCase() === normalized) ?? null;
}

function applyLocale(locale: Locale) {
  document.documentElement.lang = locale;
  document.documentElement.dir = 'ltr';
  document.documentElement.dataset.locale = locale;
}

function handleIntlError(error: Parameters<NonNullable<IntlConfig['onError']>>[0]) {
  if (error.code === ReactIntlErrorCode.MISSING_TRANSLATION) {
    return;
  }
  console.error(error);
}
