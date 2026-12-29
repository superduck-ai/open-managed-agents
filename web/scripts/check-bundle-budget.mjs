import { existsSync, readdirSync, readFileSync } from 'node:fs';
import { basename, resolve } from 'node:path';
import { gzipSync } from 'node:zlib';

const DIST_DIR = resolve(import.meta.dirname, '..', 'dist');
const ASSETS_DIR = resolve(DIST_DIR, 'assets');
const INDEX_HTML = resolve(DIST_DIR, 'index.html');

const MAX_ENTRY_JS_GZIP_BYTES = 225 * 1024;
const MAX_ENTRY_TOTAL_GZIP_BYTES = 265 * 1024;
const MAX_ENTRY_JS_CHUNKS = 8;
const MAX_DASHBOARD_JS_GZIP_BYTES = 540 * 1024;
const MAX_DASHBOARD_JS_CHUNKS = 22;

const EDITOR_FORBIDDEN_SIGNATURES = [
  { label: 'CodeMirror', pattern: /@codemirror\/|cm-editor/ },
  { label: 'Tiptap / ProseMirror', pattern: /ProseMirror|@tiptap\// },
];

const DASHBOARD_FORBIDDEN_SIGNATURES = [
  ...EDITOR_FORBIDDEN_SIGNATURES,
  { label: 'Luxon', pattern: /Invalid DateTime|luxon/ },
  { label: '@anthropic-ai/sdk', pattern: /AnthropicError|x-stainless-package-version/ },
];

const ENTRY_FORBIDDEN_SIGNATURES = [
  ...DASHBOARD_FORBIDDEN_SIGNATURES,
  { label: 'Recharts', pattern: /recharts-wrapper|CartesianGrid/ },
];

const EDITOR_FORBIDDEN_CHUNK_PATTERNS = [
  { label: 'CodeMirror chunk', pattern: /^(?:vendor-codemirror|AgentConfigEditor)-[^/]+\.js$/ },
  { label: 'Tiptap / Workbench chunk', pattern: /^(?:vendor-tiptap|WorkbenchPage)-[^/]+\.js$/ },
];

const DASHBOARD_FORBIDDEN_CHUNK_PATTERNS = [
  ...EDITOR_FORBIDDEN_CHUNK_PATTERNS,
  { label: 'Anthropic SDK chunk', pattern: /^anthropic-[^/]+\.js$/ },
];

const ENTRY_FORBIDDEN_CHUNK_PATTERNS = [
  ...DASHBOARD_FORBIDDEN_CHUNK_PATTERNS,
  { label: 'Locale catalog chunk', pattern: /^(?:en|zh-CN)-[^/]+\.js$/ },
  { label: 'Charts chunk', pattern: /^(?:vendor-charts|chart)-[^/]+\.js$/ },
];

const assetCache = new Map();

function readAsset(fileName) {
  let cached = assetCache.get(fileName);
  if (!cached) {
    const buffer = readFileSync(resolve(ASSETS_DIR, fileName));
    cached = {
      raw: buffer.length,
      gzip: gzipSync(buffer).length,
      text: buffer.toString('utf8'),
    };
    assetCache.set(fileName, cached);
  }
  return cached;
}

function parseStaticChunkImports(fileName) {
  const fullPath = resolve(ASSETS_DIR, fileName);
  if (!existsSync(fullPath)) return [];
  const { text } = readAsset(fileName);
  const deps = new Set();
  for (const match of text.matchAll(/(?:from|import)\s*["']\.\/([^"']+\.js)["']/g)) {
    deps.add(match[1]);
  }
  return [...deps];
}

function buildChunkGraph(allJsFiles) {
  const graph = new Map();
  for (const fileName of allJsFiles) {
    graph.set(fileName, parseStaticChunkImports(fileName));
  }
  return graph;
}

function findCircularChunkCycles(graph) {
  const visiting = new Set();
  const visited = new Set();
  const cycles = [];

  function dfs(node, stack) {
    visiting.add(node);
    stack.push(node);
    for (const dep of graph.get(node) ?? []) {
      if (visiting.has(dep)) {
        cycles.push([...stack.slice(stack.indexOf(dep)), dep]);
      } else if (!visited.has(dep) && graph.has(dep)) {
        dfs(dep, stack);
      }
    }
    stack.pop();
    visiting.delete(node);
    visited.add(node);
  }

  for (const node of graph.keys()) {
    if (!visited.has(node)) {
      dfs(node, []);
    }
  }
  return cycles;
}

function walkChunkGraph(graph, rootFileNames) {
  const visited = new Set();
  const stack = [...rootFileNames];
  while (stack.length > 0) {
    const fileName = stack.pop();
    if (!fileName || visited.has(fileName)) continue;
    if (!existsSync(resolve(ASSETS_DIR, fileName))) continue;
    visited.add(fileName);
    for (const dep of graph.get(fileName) ?? parseStaticChunkImports(fileName)) {
      if (!visited.has(dep)) {
        stack.push(dep);
      }
    }
  }
  return [...visited];
}

function inspectChunkGraph(label, chunkNames, chunkPatterns, contentSignatures, failures) {
  let raw = 0;
  let gzip = 0;
  for (const chunkName of chunkNames) {
    const asset = readAsset(chunkName);
    raw += asset.raw;
    gzip += asset.gzip;
    for (const rule of chunkPatterns) {
      if (rule.pattern.test(chunkName)) {
        failures.push(`Forbidden chunk in ${label} (${rule.label}): ${chunkName}`);
      }
    }
    for (const signature of contentSignatures) {
      if (signature.pattern.test(asset.text)) {
        failures.push(`Forbidden dependency detected in ${label} (${signature.label}): ${chunkName}`);
      }
    }
  }
  return { raw, gzip };
}

const html = readFileSync(INDEX_HTML, 'utf8');
const assetPaths = [...new Set([...html.matchAll(/(?:src|href)="(\/assets\/[^"]+)"/g)].map((match) => match[1]))];

if (assetPaths.length === 0) {
  console.error('No /assets/* entry files found in dist/index.html');
  process.exit(1);
}

const allJsAssets = readdirSync(ASSETS_DIR).filter((name) => name.endsWith('.js'));
const chunkGraph = buildChunkGraph(allJsAssets);
const failures = [];

const cycles = findCircularChunkCycles(chunkGraph);
for (const cycle of cycles) {
  failures.push(`Circular ESM chunk dependency detected: ${cycle.join(' -> ')}`);
}

const entryJsNames = assetPaths.filter((asset) => asset.endsWith('.js')).map((asset) => basename(asset));
const entryCssNames = assetPaths.filter((asset) => asset.endsWith('.css')).map((asset) => basename(asset));

const entryJsStats = inspectChunkGraph(
  'entry JS',
  entryJsNames,
  ENTRY_FORBIDDEN_CHUNK_PATTERNS,
  ENTRY_FORBIDDEN_SIGNATURES,
  failures,
);

let cssRaw = 0;
let cssGzip = 0;
for (const cssName of entryCssNames) {
  const asset = readAsset(cssName);
  cssRaw += asset.raw;
  cssGzip += asset.gzip;
}

const findChunk = (pattern) => allJsAssets.find((name) => pattern.test(name));
const dashboardRouterChunk = findChunk(/^DashboardSectionRouter-[^/]+\.js$/);
const dashboardHomeChunk = findChunk(/^home-[^/]+\.js$/);
const enLocaleChunk = findChunk(/^en-[^/]+\.js$/);
const toasterChunk = findChunk(/^sonner-[^/]+\.js$/);
const managedAgentsPageChunk = findChunk(/^ManagedAgentsPage-[^/]+\.js$/);
const managedResourcesChunk = findChunk(/^ManagedResources-[^/]+\.js$/);
const agentsListChunk = findChunk(/^AgentsResourcePage-[^/]+\.js$/);
const entitiesListChunk = findChunk(/^entities-[^/]+\.js$/);

if (!dashboardRouterChunk || !dashboardHomeChunk || !enLocaleChunk || !toasterChunk) {
  failures.push('Missing expected Dashboard, toaster, or locale chunks in dist/assets');
}
if (!managedAgentsPageChunk || !managedResourcesChunk || !agentsListChunk || !entitiesListChunk) {
  failures.push('Missing expected Managed Agents list chunks in dist/assets');
}

const dashboardGraph = walkChunkGraph(
  chunkGraph,
  [...entryJsNames, dashboardRouterChunk, dashboardHomeChunk, enLocaleChunk, toasterChunk].filter(Boolean),
);
const dashboardStats = inspectChunkGraph(
  'Dashboard graph',
  dashboardGraph,
  DASHBOARD_FORBIDDEN_CHUNK_PATTERNS,
  DASHBOARD_FORBIDDEN_SIGNATURES,
  failures,
);

const managedListGraph = walkChunkGraph(
  chunkGraph,
  [...entryJsNames, managedAgentsPageChunk, managedResourcesChunk, agentsListChunk, entitiesListChunk].filter(Boolean),
);
inspectChunkGraph(
  'Managed Agents list graph',
  managedListGraph,
  EDITOR_FORBIDDEN_CHUNK_PATTERNS,
  EDITOR_FORBIDDEN_SIGNATURES,
  failures,
);

const totalRaw = entryJsStats.raw + cssRaw;
const totalGzip = entryJsStats.gzip + cssGzip;

const formatKb = (bytes) => `${(bytes / 1024).toFixed(2)} kB`;
console.log(
  `Entry JS:           ${formatKb(entryJsStats.raw)} raw / ${formatKb(entryJsStats.gzip)} gzip (${entryJsNames.length} chunks; budget: ${formatKb(MAX_ENTRY_JS_GZIP_BYTES)}, <= ${MAX_ENTRY_JS_CHUNKS} chunks)`,
);
console.log(`Entry CSS:          ${formatKb(cssRaw)} raw / ${formatKb(cssGzip)} gzip`);
console.log(
  `Entry JS+CSS:       ${formatKb(totalRaw)} raw / ${formatKb(totalGzip)} gzip (budget: ${formatKb(MAX_ENTRY_TOTAL_GZIP_BYTES)})`,
);
console.log(
  `Dashboard (EN) JS:  ${formatKb(dashboardStats.raw)} raw / ${formatKb(dashboardStats.gzip)} gzip (${dashboardGraph.length} chunks; budget: ${formatKb(MAX_DASHBOARD_JS_GZIP_BYTES)}, <= ${MAX_DASHBOARD_JS_CHUNKS} chunks)`,
);
console.log(`ESM chunk cycles:   ${cycles.length} across ${allJsAssets.length} chunks`);

if (entryJsStats.gzip > MAX_ENTRY_JS_GZIP_BYTES) {
  failures.push(
    `Entry JS gzip size ${formatKb(entryJsStats.gzip)} exceeds budget ${formatKb(MAX_ENTRY_JS_GZIP_BYTES)}`,
  );
}
if (totalGzip > MAX_ENTRY_TOTAL_GZIP_BYTES) {
  failures.push(`Entry JS+CSS gzip size ${formatKb(totalGzip)} exceeds budget ${formatKb(MAX_ENTRY_TOTAL_GZIP_BYTES)}`);
}
if (entryJsNames.length > MAX_ENTRY_JS_CHUNKS) {
  failures.push(`Entry JS chunk count ${entryJsNames.length} exceeds budget ${MAX_ENTRY_JS_CHUNKS}`);
}
if (dashboardStats.gzip > MAX_DASHBOARD_JS_GZIP_BYTES) {
  failures.push(
    `Dashboard (EN) transitive JS gzip size ${formatKb(dashboardStats.gzip)} exceeds budget ${formatKb(MAX_DASHBOARD_JS_GZIP_BYTES)}`,
  );
}
if (dashboardGraph.length > MAX_DASHBOARD_JS_CHUNKS) {
  failures.push(`Dashboard JS chunk count ${dashboardGraph.length} exceeds budget ${MAX_DASHBOARD_JS_CHUNKS}`);
}

if (failures.length > 0) {
  for (const failure of failures) {
    console.error(`FAIL: ${failure}`);
  }
  process.exit(1);
}

console.log('Bundle budget check passed.');
