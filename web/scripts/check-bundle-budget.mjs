import { existsSync, readdirSync, readFileSync } from 'node:fs';
import { basename, resolve } from 'node:path';
import { gzipSync } from 'node:zlib';

const DIST_DIR = resolve(import.meta.dirname, '..', 'dist');
const ASSETS_DIR = resolve(DIST_DIR, 'assets');
const INDEX_HTML = resolve(DIST_DIR, 'index.html');

const MAX_ENTRY_JS_GZIP_BYTES = 225 * 1024;
const MAX_ENTRY_TOTAL_GZIP_BYTES = 265 * 1024;
const MAX_DASHBOARD_JS_GZIP_BYTES = 540 * 1024;

const FORBIDDEN_ENTRY_SIGNATURES = [
  { label: 'CodeMirror', pattern: /@codemirror\/|cm-editor/ },
  { label: 'Tiptap / ProseMirror', pattern: /ProseMirror|@tiptap\// },
  { label: 'Recharts', pattern: /recharts-wrapper|CartesianGrid/ },
  { label: 'Luxon', pattern: /Invalid DateTime|luxon/ },
  { label: '@anthropic-ai/sdk', pattern: /AnthropicError|x-stainless-package-version/ },
];

const FORBIDDEN_DASHBOARD_SIGNATURES = [
  { label: 'CodeMirror', pattern: /@codemirror\/|cm-editor/ },
  { label: 'Tiptap / ProseMirror', pattern: /ProseMirror|@tiptap\// },
  { label: 'Luxon', pattern: /Invalid DateTime|luxon/ },
  { label: '@anthropic-ai/sdk', pattern: /AnthropicError|x-stainless-package-version/ },
];

const FORBIDDEN_PRELOAD_CHUNK_PATTERNS = [
  { label: 'Locale catalog chunk', pattern: /\/assets\/(?:en|zh-CN)-[^/]+\.js$/ },
  { label: 'CodeMirror vendor chunk', pattern: /\/assets\/vendor-codemirror-[^/]+\.js$/ },
  { label: 'Tiptap vendor chunk', pattern: /\/assets\/vendor-tiptap-[^/]+\.js$/ },
  { label: 'Charts vendor chunk', pattern: /\/assets\/vendor-charts-[^/]+\.js$/ },
  { label: 'Markdown vendor chunk', pattern: /\/assets\/vendor-markdown-[^/]+\.js$/ },
  { label: 'Anthropic SDK chunk', pattern: /\/assets\/anthropic-[^/]+\.js$/ },
];

const FORBIDDEN_DASHBOARD_CHUNK_PATTERNS = [
  { label: 'CodeMirror vendor chunk', pattern: /^vendor-codemirror-[^/]+\.js$/ },
  { label: 'Tiptap vendor chunk', pattern: /^vendor-tiptap-[^/]+\.js$/ },
  { label: 'WorkbenchPage chunk', pattern: /^WorkbenchPage-[^/]+\.js$/ },
  { label: 'Anthropic SDK chunk', pattern: /^anthropic-[^/]+\.js$/ },
];

function parseStaticChunkImports(fileName) {
  const fullPath = resolve(ASSETS_DIR, fileName);
  if (!existsSync(fullPath)) return [];
  const text = readFileSync(fullPath, 'utf8');
  const deps = new Set();
  for (const match of text.matchAll(/(?:from|import)\s*["']\.\/([^"']+\.js)["']/g)) {
    deps.add(match[1]);
  }
  return [...deps];
}

function walkChunkGraph(rootFileNames) {
  const visited = new Set();
  const stack = [...rootFileNames];
  while (stack.length > 0) {
    const fileName = stack.pop();
    if (!fileName || visited.has(fileName)) continue;
    const fullPath = resolve(ASSETS_DIR, fileName);
    if (!existsSync(fullPath)) continue;
    visited.add(fileName);
    for (const dep of parseStaticChunkImports(fileName)) {
      if (!visited.has(dep)) {
        stack.push(dep);
      }
    }
  }
  return [...visited];
}

const html = readFileSync(INDEX_HTML, 'utf8');
const assetPaths = [...new Set([...html.matchAll(/(?:src|href)="(\/assets\/[^"]+)"/g)].map((match) => match[1]))];

if (assetPaths.length === 0) {
  console.error('No /assets/* entry files found in dist/index.html');
  process.exit(1);
}

let jsRaw = 0;
let jsGzip = 0;
let cssRaw = 0;
let cssGzip = 0;
const failures = [];

for (const assetPath of assetPaths) {
  const fullPath = resolve(DIST_DIR, assetPath.slice(1));
  const buffer = readFileSync(fullPath);
  const gzipped = gzipSync(buffer).length;

  for (const rule of FORBIDDEN_PRELOAD_CHUNK_PATTERNS) {
    if (rule.pattern.test(assetPath)) {
      failures.push(`Forbidden chunk preloaded in index.html (${rule.label}): ${assetPath}`);
    }
  }

  if (assetPath.endsWith('.js')) {
    jsRaw += buffer.length;
    jsGzip += gzipped;
    const text = buffer.toString('utf8');
    for (const signature of FORBIDDEN_ENTRY_SIGNATURES) {
      if (signature.pattern.test(text)) {
        failures.push(`Forbidden dependency detected in entry JS (${signature.label}): ${assetPath}`);
      }
    }
  } else if (assetPath.endsWith('.css')) {
    cssRaw += buffer.length;
    cssGzip += gzipped;
  }
}

const allJsAssets = readdirSync(ASSETS_DIR).filter((name) => name.endsWith('.js'));
const dashboardRouterChunk = allJsAssets.find((name) => /^DashboardSectionRouter-[^/]+\.js$/.test(name));
const dashboardHomeChunk = allJsAssets.find((name) => /^home-[^/]+\.js$/.test(name));
const enLocaleChunk = allJsAssets.find((name) => /^en-[^/]+\.js$/.test(name));
const toasterChunk = allJsAssets.find((name) => /^sonner-[^/]+\.js$/.test(name));

if (!dashboardRouterChunk || !dashboardHomeChunk || !enLocaleChunk || !toasterChunk) {
  failures.push('Missing expected Dashboard, toaster, or locale chunks in dist/assets');
}

const entryJsNames = assetPaths.filter((asset) => asset.endsWith('.js')).map((asset) => basename(asset));
const dashboardGraph = walkChunkGraph(
  [...entryJsNames, dashboardRouterChunk, dashboardHomeChunk, enLocaleChunk, toasterChunk].filter(Boolean),
);

let dashboardRaw = 0;
let dashboardGzip = 0;
for (const chunkName of dashboardGraph) {
  const buffer = readFileSync(resolve(ASSETS_DIR, chunkName));
  dashboardRaw += buffer.length;
  dashboardGzip += gzipSync(buffer).length;
  for (const rule of FORBIDDEN_DASHBOARD_CHUNK_PATTERNS) {
    if (rule.pattern.test(chunkName)) {
      failures.push(`Forbidden chunk pulled into Dashboard graph (${rule.label}): ${chunkName}`);
    }
  }
  const text = buffer.toString('utf8');
  for (const signature of FORBIDDEN_DASHBOARD_SIGNATURES) {
    if (signature.pattern.test(text)) {
      failures.push(`Forbidden dependency detected in Dashboard graph (${signature.label}): ${chunkName}`);
    }
  }
}

const totalRaw = jsRaw + cssRaw;
const totalGzip = jsGzip + cssGzip;

const formatKb = (bytes) => `${(bytes / 1024).toFixed(2)} kB`;
console.log(
  `Entry JS:           ${formatKb(jsRaw)} raw / ${formatKb(jsGzip)} gzip (budget: ${formatKb(MAX_ENTRY_JS_GZIP_BYTES)})`,
);
console.log(`Entry CSS:          ${formatKb(cssRaw)} raw / ${formatKb(cssGzip)} gzip`);
console.log(
  `Entry JS+CSS:       ${formatKb(totalRaw)} raw / ${formatKb(totalGzip)} gzip (budget: ${formatKb(MAX_ENTRY_TOTAL_GZIP_BYTES)})`,
);
console.log(
  `Dashboard (EN) JS:  ${formatKb(dashboardRaw)} raw / ${formatKb(dashboardGzip)} gzip (budget: ${formatKb(MAX_DASHBOARD_JS_GZIP_BYTES)})`,
);

if (jsGzip > MAX_ENTRY_JS_GZIP_BYTES) {
  failures.push(`Entry JS gzip size ${formatKb(jsGzip)} exceeds budget ${formatKb(MAX_ENTRY_JS_GZIP_BYTES)}`);
}
if (totalGzip > MAX_ENTRY_TOTAL_GZIP_BYTES) {
  failures.push(`Entry JS+CSS gzip size ${formatKb(totalGzip)} exceeds budget ${formatKb(MAX_ENTRY_TOTAL_GZIP_BYTES)}`);
}
if (dashboardGzip > MAX_DASHBOARD_JS_GZIP_BYTES) {
  failures.push(
    `Dashboard (EN) transitive JS gzip size ${formatKb(dashboardGzip)} exceeds budget ${formatKb(MAX_DASHBOARD_JS_GZIP_BYTES)}`,
  );
}

if (failures.length > 0) {
  for (const failure of failures) {
    console.error(`FAIL: ${failure}`);
  }
  process.exit(1);
}

console.log('Bundle budget check passed.');
