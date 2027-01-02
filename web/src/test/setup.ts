import { Window } from 'happy-dom';
import { catalogs } from '../shared/i18n/I18nProvider';
import enMessages from '../shared/i18n/messages/en.json';
import zhCnMessages from '../shared/i18n/messages/zh-CN.json';

catalogs.en.messages = enMessages;
catalogs['zh-CN'].messages = zhCnMessages;

const testWindow = new Window({ url: 'https://oma.duck.ai/' });
const globalScope = globalThis as unknown as Record<string, unknown>;

globalScope.window = testWindow;
globalScope.document = testWindow.document;
globalScope.Element = testWindow.Element;
globalScope.Node = testWindow.Node;
globalScope.NodeFilter = testWindow.NodeFilter;
globalScope.HTMLElement = testWindow.HTMLElement;
globalScope.HTMLButtonElement = testWindow.HTMLButtonElement;
globalScope.HTMLInputElement = testWindow.HTMLInputElement;
globalScope.HTMLSelectElement = testWindow.HTMLSelectElement;
globalScope.MutationObserver = testWindow.MutationObserver;
globalScope.ResizeObserver = testWindow.ResizeObserver;
globalScope.DOMRect = testWindow.DOMRect;
globalScope.EventTarget = testWindow.EventTarget;
globalScope.Event = testWindow.Event;
globalScope.CustomEvent = testWindow.CustomEvent;
globalScope.MouseEvent = testWindow.MouseEvent;
globalScope.KeyboardEvent = testWindow.KeyboardEvent;
globalScope.FocusEvent = testWindow.FocusEvent;
globalScope.InputEvent = testWindow.InputEvent;
globalScope.navigator = testWindow.navigator;
globalScope.requestAnimationFrame = testWindow.requestAnimationFrame.bind(testWindow);
globalScope.cancelAnimationFrame = testWindow.cancelAnimationFrame.bind(testWindow);
globalScope.getComputedStyle = testWindow.getComputedStyle.bind(testWindow);

const nativeSetTimeout = globalThis.setTimeout.bind(globalThis);
const { act, configure, getConfig } = await import('@testing-library/react');
const defaultAsyncWrapper = getConfig().asyncWrapper;
configure({
  asyncUtilTimeout: 5000,
  asyncWrapper: async (callback) => {
    const result = await defaultAsyncWrapper(callback);
    for (
      let attempt = 0;
      attempt < 10 && testWindow.document.querySelector('[aria-haspopup="menu"]:not([aria-expanded])');
      attempt += 1
    ) {
      await act(async () => {
        await new Promise<void>((resolve) => nativeSetTimeout(resolve, 0));
      });
    }
    return result;
  },
});

Object.defineProperty(testWindow.Node.prototype, Symbol.for('nodejs.util.inspect.custom'), {
  configurable: true,
  value(this: Node) {
    return `<${this.nodeName.toLowerCase()}>`;
  },
});

if (typeof HTMLElement.prototype.getAnimations !== 'function') {
  Object.defineProperty(HTMLElement.prototype, 'getAnimations', {
    configurable: true,
    value: () => [],
  });
}

export function resetTestDom(url: string) {
  const resolved = new URL(url, 'https://oma.duck.ai/');
  if (testWindow.location.origin !== resolved.origin) {
    testWindow.happyDOM.setURL(resolved.href);
  }
  testWindow.history.replaceState(null, '', resolved.href);
  testWindow.document.body.innerHTML = '';
  for (const cookie of testWindow.document.cookie.split(';')) {
    const name = cookie.split('=')[0]?.trim();
    if (name) testWindow.document.cookie = `${name}=; path=/; max-age=0`;
  }
  testWindow.document.documentElement.lang = 'en';
  testWindow.document.documentElement.dir = 'ltr';
  delete testWindow.document.documentElement.dataset.locale;
  delete testWindow.document.documentElement.dataset.theme;
  delete testWindow.document.documentElement.dataset.themeMode;
  testWindow.document.documentElement.className = '';
  testWindow.document.body.removeAttribute('style');
}

export function setTestViewport(width: number, height: number) {
  testWindow.happyDOM.setViewport({ width, height });
}
