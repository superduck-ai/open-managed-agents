import { readdirSync, readFileSync } from 'node:fs';
import { basename, resolve } from 'node:path';
import { pathToFileURL } from 'node:url';
import { Window } from 'happy-dom';

const DIST_DIR = resolve(import.meta.dirname, '..', 'dist');
const ASSETS_DIR = resolve(DIST_DIR, 'assets');
const INDEX_HTML = resolve(DIST_DIR, 'index.html');
const BOUNDARY_ERROR_PATTERN = /This page could not be loaded|A new version of the console is available/;

const html = readFileSync(INDEX_HTML, 'utf8');
const entryMatch = html.match(/<script\s+type="module"[^>]*src="(\/assets\/[^"]+\.js)"/);
if (!entryMatch) {
  console.error('FAIL: Could not find module entry script in dist/index.html');
  process.exit(1);
}

const entryAssetPath = entryMatch[1];
const entryFilePath = resolve(ASSETS_DIR, basename(entryAssetPath));

const domWindow = new Window({ url: 'https://oma.local/dashboard' });
domWindow.document.head.innerHTML = `<script type="module" src="${entryAssetPath}"></script>`;
domWindow.document.body.innerHTML = '<div id="root"></div>';

const originalAppendChild = domWindow.document.head.appendChild.bind(domWindow.document.head);
domWindow.document.head.appendChild = (node) => {
  const result = originalAppendChild(node);
  if (node && typeof node === 'object' && node.tagName === 'LINK') {
    queueMicrotask(() => {
      node.dispatchEvent(new domWindow.Event('load'));
    });
  }
  return result;
};

const domGlobals = [
  'window',
  'document',
  'navigator',
  'location',
  'history',
  'localStorage',
  'sessionStorage',
  'HTMLElement',
  'HTMLAnchorElement',
  'HTMLButtonElement',
  'HTMLInputElement',
  'HTMLTextAreaElement',
  'HTMLSelectElement',
  'HTMLScriptElement',
  'SVGElement',
  'Element',
  'Node',
  'Text',
  'DocumentFragment',
  'Event',
  'CustomEvent',
  'MouseEvent',
  'KeyboardEvent',
  'FocusEvent',
  'PointerEvent',
  'MutationObserver',
  'IntersectionObserver',
  'NodeFilter',
  'DOMParser',
  'getComputedStyle',
];

for (const key of domGlobals) {
  if (key in domWindow) {
    Object.defineProperty(globalThis, key, {
      value: domWindow[key],
      configurable: true,
      writable: true,
    });
  }
}

Object.defineProperty(globalThis, 'self', { value: domWindow, configurable: true, writable: true });
Object.defineProperty(domWindow, 'matchMedia', {
  value: (query) => ({
    matches: false,
    media: query,
    onchange: null,
    addListener: () => undefined,
    removeListener: () => undefined,
    addEventListener: () => undefined,
    removeEventListener: () => undefined,
    dispatchEvent: () => false,
  }),
  configurable: true,
});
Object.defineProperty(globalThis, 'matchMedia', { value: domWindow.matchMedia, configurable: true, writable: true });
Object.defineProperty(domWindow, 'scrollTo', { value: () => undefined, configurable: true });
Object.defineProperty(globalThis, 'scrollTo', { value: () => undefined, configurable: true, writable: true });

class NoopResizeObserver {
  observe() {}
  unobserve() {}
  disconnect() {}
}
Object.defineProperty(domWindow, 'ResizeObserver', { value: NoopResizeObserver, configurable: true });
Object.defineProperty(globalThis, 'ResizeObserver', {
  value: NoopResizeObserver,
  configurable: true,
  writable: true,
});

const requestAnimationFramePolyfill = (callback) => setTimeout(() => callback(Date.now()), 0);
const cancelAnimationFramePolyfill = (id) => clearTimeout(id);
Object.defineProperty(domWindow, 'requestAnimationFrame', { value: requestAnimationFramePolyfill, configurable: true });
Object.defineProperty(domWindow, 'cancelAnimationFrame', { value: cancelAnimationFramePolyfill, configurable: true });
Object.defineProperty(globalThis, 'requestAnimationFrame', {
  value: requestAnimationFramePolyfill,
  configurable: true,
  writable: true,
});
Object.defineProperty(globalThis, 'cancelAnimationFrame', {
  value: cancelAnimationFramePolyfill,
  configurable: true,
  writable: true,
});

domWindow.localStorage.setItem('oma.locale', 'en');

const runtimeErrors = [];
const originalConsoleError = console.error;
console.error = (...args) => {
  const message = args.map((item) => (item instanceof Error ? item.stack || item.message : String(item))).join(' ');
  if (/The width\(0\) and height\(0\) of chart should be greater than 0/.test(message)) {
    return;
  }
  runtimeErrors.push(`console.error: ${message}`);
  originalConsoleError(...args);
};

process.on('uncaughtException', (error) => {
  runtimeErrors.push(`uncaughtException: ${error?.stack || error}`);
});
process.on('unhandledRejection', (reason) => {
  runtimeErrors.push(`unhandledRejection: ${reason instanceof Error ? reason.stack : String(reason)}`);
});
domWindow.addEventListener('error', (event) => {
  runtimeErrors.push(`window.error: ${event?.error?.stack || event?.message || String(event)}`);
});

let bootstrapCalls = 0;
globalThis.fetch = async (input) => {
  const url = new URL(String(input), 'https://oma.local');
  if (url.pathname === '/api/bootstrap') {
    bootstrapCalls += 1;
    return Response.json({
      account: {
        uuid: 'acct-smoke',
        email_address: 'smoke@example.com',
        default_organization_uuid: 'org-a',
        permissions: ['organization:manage', 'workspaces:manage'],
        memberships: [{ organization: { uuid: 'org-a', name: 'Org A' }, role: 'admin' }],
      },
      csrf_token: 'csrf-smoke',
      organization_access: {
        source: 'organization_member',
        organization: { uuid: 'org-a', name: 'Org A' },
        organization_role: 'admin',
        workspace_role: 'workspace_admin',
      },
    });
  }
  if (url.pathname === '/api/organizations/org-a/workspaces/ws-a/overview') {
    return Response.json({
      start_time: '2026-12-22T00:00:00Z',
      end_time: '2026-12-29T00:00:00Z',
      timezone: 'UTC',
      agent_count: 1,
      session_count: 0,
      failed_session_count: 0,
      active_agent_count: 0,
      daily: [],
      agents: [],
    });
  }
  if (url.pathname === '/api/console/organizations/org-a/workspaces') {
    return Response.json([
      { id: 'ws-a', name: 'Default', type: 'workspace', is_default: true, effective_role: 'workspace_admin' },
    ]);
  }
  if (url.pathname.endsWith('/mcp_tunnels') || url.pathname.endsWith('/mcp_servers')) {
    return Response.json([]);
  }
  if (url.pathname.startsWith('/v1/models')) {
    return Response.json({ data: [{ id: 'claude-sonnet-4-6', display_name: 'Claude Sonnet 4.6' }] });
  }
  return Response.json({ data: [], has_more: false, total_count: 0 });
};

async function waitForCondition(predicate, description, timeoutMs = 4000) {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    if (predicate()) {
      return;
    }
    await new Promise((resolveTimer) => setTimeout(resolveTimer, 25));
  }
  const snippet = (domWindow.document.body.textContent ?? '').replace(/\s+/g, ' ').trim().slice(0, 240);
  throw new Error(`Timed out waiting for ${description}. Body snippet: ${snippet}`);
}

function mainText() {
  return domWindow.document.querySelector('main')?.textContent ?? '';
}

function assertCleanRender(routeLabel) {
  const text = domWindow.document.body.textContent ?? '';
  if (BOUNDARY_ERROR_PATTERN.test(text)) {
    throw new Error(`RouteChunkErrorBoundary rendered on ${routeLabel}`);
  }
  if (!domWindow.document.querySelector('main')) {
    throw new Error(`Missing <main> content on ${routeLabel}`);
  }
  if (runtimeErrors.length > 0) {
    throw new Error(`Runtime errors on ${routeLabel}:\n${runtimeErrors.join('\n')}`);
  }
}

async function navigateViaSidebarLink(hrefSuffix, label) {
  const link = [...domWindow.document.querySelectorAll('a[href]')].find((anchor) =>
    anchor.getAttribute('href')?.endsWith(hrefSuffix),
  );
  if (!link) {
    throw new Error(`Could not find sidebar link ending with ${hrefSuffix} (${label})`);
  }
  link.dispatchEvent(new domWindow.MouseEvent('click', { bubbles: true, cancelable: true, button: 0 }));
  await waitForCondition(() => domWindow.location.pathname.endsWith(hrefSuffix), `navigation to ${hrefSuffix}`);
}

try {
  await import(pathToFileURL(entryFilePath).href);

  await waitForCondition(
    () =>
      Boolean(domWindow.document.querySelector('a[href$="/agents"]')) &&
      !domWindow.document.querySelector('[role="status"][aria-busy="true"]') &&
      mainText().includes('No sessions in this period'),
    'Dashboard main overview render',
  );
  await new Promise((resolveTimer) => setTimeout(resolveTimer, 100));
  assertCleanRender('/dashboard');
  if (bootstrapCalls !== 1) {
    throw new Error(`Expected exactly 1 /api/bootstrap call on cold Dashboard load, got ${bootstrapCalls}`);
  }
  console.log('Built-bundle smoke PASS: /dashboard (1 /api/bootstrap, main overview verified)');

  await navigateViaSidebarLink('/agents', 'Agents');
  await waitForCondition(
    () => mainText().includes('Create agent') && mainText().includes('No agents yet'),
    'Agents main page render',
  );
  await new Promise((resolveTimer) => setTimeout(resolveTimer, 80));
  assertCleanRender('/workspaces/ws-a/agents');
  console.log('Built-bundle smoke PASS: /workspaces/ws-a/agents (main verified)');

  await navigateViaSidebarLink('/sessions', 'Sessions');
  await waitForCondition(
    () =>
      mainText().includes('No sessions yet') && !domWindow.document.querySelector('[role="status"][aria-busy="true"]'),
    'Sessions main page render',
  );
  await new Promise((resolveTimer) => setTimeout(resolveTimer, 80));
  assertCleanRender('/workspaces/ws-a/sessions');
  console.log('Built-bundle smoke PASS: /workspaces/ws-a/sessions (main verified)');

  const keyChunks = readdirSync(ASSETS_DIR).filter(
    (name) =>
      name.endsWith('.js') &&
      /^(DashboardSectionRouter|home|ManagedAgentsPage|ManagedResources|AgentsResourcePage|entities|AgentCreatePage|detail|dialogs|SessionDetailPage|WorkbenchPage|AgentConfigEditor|api|chart|anthropic|en|zh-CN|ObservabilityPage|EvaluationsPage|MCPServersPage|LLMModelsPage|OrganizationSettingsPage)-/.test(
        name,
      ),
  );
  for (const chunkName of keyChunks) {
    await import(pathToFileURL(resolve(ASSETS_DIR, chunkName)).href);
  }
  assertCleanRender(`direct ESM evaluation of ${keyChunks.length} built chunks`);
  console.log(`Built-bundle smoke PASS: evaluated ${keyChunks.length} key built chunks with 0 runtime throws.`);
  await domWindow.happyDOM.close();
  process.exit(0);
} catch (error) {
  originalConsoleError('FAIL: Built-bundle runtime smoke test failed:', error instanceof Error ? error.message : error);
  await domWindow.happyDOM.close().catch(() => undefined);
  process.exit(1);
}
