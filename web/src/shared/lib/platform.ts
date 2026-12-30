const APPLE_PLATFORM_PATTERN = /\b(mac|iphone|ipad|ipod|ios\b)/i;

export interface PlatformNavigator {
  userAgentData?: {
    platform?: string;
  };
  platform?: string;
  userAgent?: string;
}

export function isApplePlatform(
  nav: PlatformNavigator | null | undefined = typeof navigator === 'undefined'
    ? undefined
    : (navigator as PlatformNavigator),
): boolean {
  const source = nav?.userAgentData?.platform || nav?.platform || nav?.userAgent || '';
  return APPLE_PLATFORM_PATTERN.test(source);
}

export function matchesPrimaryModifierShortcut(
  event: Pick<KeyboardEvent, 'key' | 'metaKey' | 'ctrlKey' | 'altKey' | 'shiftKey' | 'isComposing'>,
  key: string,
  applePlatform = isApplePlatform(),
): boolean {
  if (event.isComposing || event.altKey || event.shiftKey) return false;
  if (event.key?.toLowerCase() !== key.toLowerCase()) return false;
  return applePlatform ? event.metaKey && !event.ctrlKey : event.ctrlKey && !event.metaKey;
}
