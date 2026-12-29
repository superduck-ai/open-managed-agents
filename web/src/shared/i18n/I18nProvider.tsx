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

export async function resolveInitialLocale(preferredLocale?: Locale): Promise<Locale> {
  const target = preferredLocale ?? readLocale();
  try {
    await preloadLocale(target);
    if (typeof window !== 'undefined') applyLocale(target);
    return target;
  } catch {
    if (target !== defaultLocale) {
      try {
        await preloadLocale(defaultLocale);
      } catch {
        if (typeof window !== 'undefined') applyLocale(defaultLocale);
        return defaultLocale;
      }
    }
    if (typeof window !== 'undefined') applyLocale(defaultLocale);
    return defaultLocale;
  }
}

function persistLocale(locale: Locale) {
  applyLocale(locale);
  try {
    window.localStorage.setItem(storageKey, locale);
  } catch {
    return;
  }
}

function StartupLocaleLoadingFallback() {
  return <div role="status" aria-busy="true" className="min-h-screen" />;
}

function StartupLocaleErrorFallback({ onRetry }: { onRetry: () => void }) {
  return (
    <div role="alert" className="flex min-h-screen flex-col items-center justify-center gap-3 p-6 text-foreground">
      <h1 className="text-base font-medium">Could not load language resources.</h1>
      <p className="text-sm text-muted-foreground">Check your connection and retry or reload the page.</p>
      <div className="flex items-center gap-2">
        <button
          type="button"
          className="rounded-md bg-primary px-4 py-2 text-sm font-medium text-primary-foreground"
          onClick={onRetry}
        >
          Retry
        </button>
        <button
          type="button"
          className="rounded-md border border-border bg-background px-4 py-2 text-sm font-medium text-foreground"
          onClick={() => window.location.reload()}
        >
          Reload page
        </button>
      </div>
    </div>
  );
}

export function I18nProvider({ children, initialLocale }: { children: ReactNode; initialLocale?: Locale }) {
  const [locale, setLocaleState] = useState<Locale>(() => initialLocale ?? readLocale());
  const [catalogRevision, setCatalogRevision] = useState(0);
  const [startupLoadFailed, setStartupLoadFailed] = useState(false);
  const [retryNonce, setRetryNonce] = useState(0);
  const activeRef = useRef(true);
  const switchVersionRef = useRef(0);
  const cachedMessages = loadedCatalogs.get(locale);
  const messages = cachedMessages ?? emptyMessages;
  const hasLoadedCatalog = cachedMessages !== undefined;

  useEffect(() => {
    activeRef.current = true;
    return () => {
      activeRef.current = false;
    };
  }, []);

  useEffect(() => {
    if (loadedCatalogs.has(locale)) {
      setStartupLoadFailed(false);
      return;
    }
    if (startupLoadFailed) {
      return;
    }
    let active = true;
    void preloadLocale(locale)
      .then(() => {
        if (!active) return;
        setStartupLoadFailed(false);
        setCatalogRevision((value) => value + 1);
      })
      .catch(async () => {
        if (!active) return;
        if (locale !== defaultLocale) {
          try {
            await preloadLocale(defaultLocale);
            if (!active) return;
            setStartupLoadFailed(false);
            setLocaleState(defaultLocale);
            setCatalogRevision((value) => value + 1);
            return;
          } catch {
            if (!active) return;
            setLocaleState(defaultLocale);
          }
        }
        setStartupLoadFailed(true);
      });
    return () => {
      active = false;
    };
  }, [locale, retryNonce, startupLoadFailed]);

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
    if (!hasLoadedCatalog) {
      return;
    }
    persistLocale(locale);
  }, [hasLoadedCatalog, locale]);

  const setLocale = useCallback((nextLocale: Locale) => {
    const requestVersion = ++switchVersionRef.current;
    if (loadedCatalogs.has(nextLocale)) {
      setStartupLoadFailed(false);
      setLocaleState(nextLocale);
      return;
    }
    void preloadLocale(nextLocale)
      .then(() => {
        if (activeRef.current && switchVersionRef.current === requestVersion) {
          setStartupLoadFailed(false);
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

  if (!hasLoadedCatalog) {
    if (startupLoadFailed) {
      return (
        <StartupLocaleErrorFallback
          onRetry={() => {
            setStartupLoadFailed(false);
            setRetryNonce((value) => value + 1);
          }}
        />
      );
    }
    return <StartupLocaleLoadingFallback />;
  }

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
