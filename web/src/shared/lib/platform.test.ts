import { expect, test } from 'bun:test';
import { isApplePlatform, matchesPrimaryModifierShortcut } from './platform';

function makeKeyEvent(
  overrides: Partial<Pick<KeyboardEvent, 'key' | 'metaKey' | 'ctrlKey' | 'altKey' | 'shiftKey' | 'isComposing'>> = {},
) {
  return {
    key: 'k',
    metaKey: false,
    ctrlKey: false,
    altKey: false,
    shiftKey: false,
    isComposing: false,
    ...overrides,
  };
}

test('isApplePlatform returns false for missing, non-Apple, and overridden platforms', () => {
  expect(isApplePlatform(null)).toBe(false);
  expect(isApplePlatform({})).toBe(false);
  expect(isApplePlatform({ userAgentData: { platform: 'Windows' }, platform: 'MacIntel' })).toBe(false);
  expect(isApplePlatform({ userAgentData: { platform: 'Linux' }, userAgent: 'Macintosh' })).toBe(false);
  expect(isApplePlatform({ userAgentData: { platform: 'Chrome OS' } })).toBe(false);
  expect(isApplePlatform({ userAgentData: { platform: 'Android' } })).toBe(false);
  expect(isApplePlatform({ platform: 'Win32', userAgent: 'Macintosh' })).toBe(false);
  expect(isApplePlatform({ platform: 'Linux x86_64' })).toBe(false);
  expect(isApplePlatform({ platform: 'KaiOS' })).toBe(false);
  expect(
    isApplePlatform({
      userAgentData: { platform: '' },
      platform: '',
      userAgent: 'Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36',
    }),
  ).toBe(false);
});

test('isApplePlatform detects Apple platforms across userAgentData, platform, and userAgent fallbacks', () => {
  expect(isApplePlatform({ userAgentData: { platform: 'macOS' }, platform: 'Win32' })).toBe(true);
  expect(isApplePlatform({ userAgentData: { platform: 'iOS' } })).toBe(true);
  expect(isApplePlatform({ userAgentData: { platform: '' }, platform: 'MacIntel' })).toBe(true);
  expect(isApplePlatform({ platform: 'MacPPC' })).toBe(true);
  expect(isApplePlatform({ platform: 'iPhone' })).toBe(true);
  expect(isApplePlatform({ platform: 'iPad' })).toBe(true);
  expect(isApplePlatform({ platform: 'iPod' })).toBe(true);
  expect(
    isApplePlatform({
      userAgentData: { platform: '' },
      platform: '',
      userAgent: 'Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36',
    }),
  ).toBe(true);
  expect(
    isApplePlatform({
      platform: '',
      userAgent: 'Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15',
    }),
  ).toBe(true);
});

test('matchesPrimaryModifierShortcut rejects wrong modifiers, extra modifiers, IME composition, and other keys', () => {
  expect(matchesPrimaryModifierShortcut(makeKeyEvent({ ctrlKey: true }), 'k', true)).toBe(false);
  expect(matchesPrimaryModifierShortcut(makeKeyEvent({ metaKey: true, ctrlKey: true }), 'k', true)).toBe(false);
  expect(matchesPrimaryModifierShortcut(makeKeyEvent({ metaKey: true, shiftKey: true }), 'k', true)).toBe(false);
  expect(matchesPrimaryModifierShortcut(makeKeyEvent({ metaKey: true, altKey: true }), 'k', true)).toBe(false);
  expect(matchesPrimaryModifierShortcut(makeKeyEvent({ metaKey: true, isComposing: true }), 'k', true)).toBe(false);
  expect(matchesPrimaryModifierShortcut(makeKeyEvent({ metaKey: true, key: 'j' }), 'k', true)).toBe(false);

  expect(matchesPrimaryModifierShortcut(makeKeyEvent({ metaKey: true }), 'k', false)).toBe(false);
  expect(matchesPrimaryModifierShortcut(makeKeyEvent({ ctrlKey: true, metaKey: true }), 'k', false)).toBe(false);
  expect(matchesPrimaryModifierShortcut(makeKeyEvent({ ctrlKey: true, shiftKey: true }), 'k', false)).toBe(false);
  expect(matchesPrimaryModifierShortcut(makeKeyEvent({ ctrlKey: true, altKey: true }), 'k', false)).toBe(false);
  expect(matchesPrimaryModifierShortcut(makeKeyEvent({ ctrlKey: true, isComposing: true }), 'k', false)).toBe(false);
  expect(matchesPrimaryModifierShortcut(makeKeyEvent({ ctrlKey: true, key: 'j' }), 'k', false)).toBe(false);
});

test('matchesPrimaryModifierShortcut matches the platform primary modifier case-insensitively', () => {
  expect(matchesPrimaryModifierShortcut(makeKeyEvent({ metaKey: true, key: 'k' }), 'k', true)).toBe(true);
  expect(matchesPrimaryModifierShortcut(makeKeyEvent({ metaKey: true, key: 'K' }), 'k', true)).toBe(true);
  expect(matchesPrimaryModifierShortcut(makeKeyEvent({ ctrlKey: true, key: 'k' }), 'k', false)).toBe(true);
  expect(matchesPrimaryModifierShortcut(makeKeyEvent({ ctrlKey: true, key: 'K' }), 'k', false)).toBe(true);
});
