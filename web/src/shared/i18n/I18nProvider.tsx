import { useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from 'react';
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
const emptyMessages: Record<string, string> = {};

type LocaleLoader = () => Promise<{ default: Record<string, string> }>;

const defaultLocaleLoaders: Record<Locale, LocaleLoader> = {
  en: () => import('./messages/en.json'),
  'zh-CN': () => import('./messages/zh-CN.json'),
};

let localeLoaders: Record<Locale, LocaleLoader> = { ...defaultLocaleLoaders };

const loadedCatalogs = new Map<Locale, Record<string, string>>();
const pendingCatalogs = new Map<Locale, Promise<Record<string, string>>>();

export function preloadLocale(locale: Locale): Promise<Record<string, string>> {
  const cached = loadedCatalogs.get(locale);
  if (cached) {
    return Promise.resolve(cached);
  }
  const inflight = pendingCatalogs.get(locale);
  if (inflight) {
    return inflight;
  }
  const request = localeLoaders[locale]()
    .then((module) => {
      const catalog = module.default;
      loadedCatalogs.set(locale, catalog);
      return catalog;
    })
    .finally(() => {
      pendingCatalogs.delete(locale);
    });
  pendingCatalogs.set(locale, request);
  return request;
}

export function seedLocaleCatalog(locale: Locale, messages: Record<string, string>) {
  loadedCatalogs.set(locale, messages);
}

export function clearLocaleCatalogCacheForTest() {
  loadedCatalogs.clear();
  pendingCatalogs.clear();
}

export function setLocaleLoaderForTest(overrides: Partial<Record<Locale, LocaleLoader>> | null) {
  localeLoaders = overrides ? { ...defaultLocaleLoaders, ...overrides } : { ...defaultLocaleLoaders };
}

export function initializeLocale() {
  if (typeof window === 'undefined') {
    return;
  }
  applyLocale(readLocale());
}

export function I18nProvider({ children, initialLocale }: { children: ReactNode; initialLocale?: Locale }) {
  const [locale, setLocaleState] = useState<Locale>(() => initialLocale ?? readLocale());
  const [catalogRevision, setCatalogRevision] = useState(0);
  const activeRef = useRef(true);
  const switchVersionRef = useRef(0);
  const cachedMessages = loadedCatalogs.get(locale);
  const messages = cachedMessages ?? emptyMessages;

  useEffect(() => {
    activeRef.current = true;
    return () => {
      activeRef.current = false;
    };
  }, []);

  useEffect(() => {
    if (loadedCatalogs.has(locale)) {
      return;
    }
    let active = true;
    void preloadLocale(locale)
      .then(() => {
        if (active) {
          setCatalogRevision((value) => value + 1);
        }
      })
      .catch(() => undefined);
    return () => {
      active = false;
    };
  }, [locale]);

  const intl = useMemo(
    () =>
      createIntl(
        {
          locale,
          defaultLocale,
          messages: loadedCatalogs.get(locale) ?? emptyMessages,
          onError: handleIntlError,
        },
        intlCache,
      ),
    [locale, catalogRevision],
  );

  useEffect(() => {
    applyLocale(locale);
    try {
      window.localStorage.setItem(storageKey, locale);
    } catch {
      return;
    }
  }, [locale]);

  const setLocale = useCallback((nextLocale: Locale) => {
    const requestVersion = ++switchVersionRef.current;
    if (loadedCatalogs.has(nextLocale)) {
      setLocaleState(nextLocale);
      return;
    }
    void preloadLocale(nextLocale)
      .then(() => {
        if (activeRef.current && switchVersionRef.current === requestVersion) {
          setLocaleState(nextLocale);
        }
      })
      .catch(() => undefined);
  }, []);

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
