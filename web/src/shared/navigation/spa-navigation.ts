import type { ComponentPropsWithoutRef, MouseEvent } from 'react';
import { isPlainNavigationClick } from './navigation-paths';

export type SpaNavigateOptions = {
  replace?: boolean;
};

export type SpaNavigator = (href: string, options?: SpaNavigateOptions) => void | Promise<void>;
export type SpaPreloader = (href: string) => void;

const NON_SPA_PATH_PREFIX = /^\/(?:api|v1|auth|oauth|web-api)(?:\/|\?|$)/;

let registeredNavigator: SpaNavigator | null = null;
let registeredPreloader: SpaPreloader | null = null;

export function registerSpaNavigator(navigator: SpaNavigator | null) {
  registeredNavigator = navigator;
}

export function registerSpaPreloader(preloader: SpaPreloader | null) {
  registeredPreloader = preloader;
}

export function resolveInternalSpaHref(href?: string): string | null {
  if (!href) return null;
  const trimmed = href.trim();
  if (!trimmed || trimmed.startsWith('#') || trimmed.startsWith('//')) return null;
  if (/^(?:mailto|tel|javascript|blob|data):/i.test(trimmed)) return null;

  const baseOrigin = typeof window !== 'undefined' ? window.location.origin : 'https://oma.local';
  try {
    const parsed = new URL(trimmed, baseOrigin);
    if (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') return null;
    if (parsed.origin !== baseOrigin) return null;
    if (NON_SPA_PATH_PREFIX.test(parsed.pathname)) return null;
    return `${parsed.pathname}${parsed.search}${parsed.hash}`;
  } catch {
    return null;
  }
}

export function isInternalSpaHref(href?: string): boolean {
  return resolveInternalSpaHref(href) !== null;
}

export function preloadSpaHref(href?: string) {
  if (!registeredPreloader) return;
  const resolved = resolveInternalSpaHref(href);
  if (resolved) {
    registeredPreloader(resolved);
  }
}

export function navigateSpa(href: string, options?: SpaNavigateOptions) {
  const resolved = resolveInternalSpaHref(href);
  if (!resolved) {
    if (typeof window !== 'undefined') {
      if (options?.replace) {
        window.location.replace(href);
      } else {
        window.location.assign(href);
      }
    }
    return;
  }
  if (registeredNavigator) {
    void registeredNavigator(resolved, options);
    return;
  }
  if (typeof window === 'undefined') return;
  if (options?.replace) {
    window.history.replaceState(null, '', resolved);
  } else {
    window.history.pushState(null, '', resolved);
  }
  const event =
    typeof window.PopStateEvent === 'function' ? new window.PopStateEvent('popstate') : new window.Event('popstate');
  window.dispatchEvent(event);
}

function hasDownloadDirective(download: unknown, element?: HTMLAnchorElement | null): boolean {
  if (element?.hasAttribute('download')) {
    return true;
  }
  return download !== undefined && download !== false;
}

export function handleSpaLinkClick(
  event: MouseEvent<HTMLAnchorElement>,
  href?: string,
  options?: SpaNavigateOptions & { target?: string; download?: unknown },
): boolean {
  const target = options?.target ?? event.currentTarget?.target;
  const hasDownload = hasDownloadDirective(options?.download, event.currentTarget);
  if (event.defaultPrevented || target || hasDownload || !isPlainNavigationClick(event)) {
    return false;
  }
  const resolved = resolveInternalSpaHref(href ?? event.currentTarget?.getAttribute('href') ?? undefined);
  if (!resolved) {
    return false;
  }
  event.preventDefault();
  navigateSpa(resolved, options);
  return true;
}

export function spaAnchorProps({
  href,
  target,
  download,
  onClick,
  onMouseEnter,
  onFocus,
  ...rest
}: ComponentPropsWithoutRef<'a'>): ComponentPropsWithoutRef<'a'> {
  const hasDownload = download !== undefined && download !== false;
  return {
    ...rest,
    href,
    target,
    download,
    onClick: (event) => {
      onClick?.(event);
      handleSpaLinkClick(event, href, { target, download });
    },
    onMouseEnter: (event) => {
      onMouseEnter?.(event);
      if (!target && !hasDownload) preloadSpaHref(href);
    },
    onFocus: (event) => {
      onFocus?.(event);
      if (!target && !hasDownload) preloadSpaHref(href);
    },
  };
}
