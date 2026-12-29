import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { gzipSync } from 'node:zlib';

const DIST_DIR = resolve(import.meta.dirname, '..', 'dist');
const INDEX_HTML = resolve(DIST_DIR, 'index.html');

const MAX_ENTRY_TOTAL_GZIP_BYTES = 265 * 1024;
const MAX_ENTRY_JS_GZIP_BYTES = 225 * 1024;

const FORBIDDEN_ENTRY_SIGNATURES = [
  { label: 'CodeMirror', pattern: /@codemirror\/|cm-editor/ },
  { label: 'Tiptap / ProseMirror', pattern: /ProseMirror|@tiptap\// },
  { label: 'Recharts', pattern: /recharts-wrapper|CartesianGrid/ },
  { label: 'Luxon', pattern: /Invalid DateTime|luxon/ },
  { label: '@anthropic-ai/sdk', pattern: /AnthropicError|x-stainless-package-version/ },
];

const FORBIDDEN_PRELOAD_CHUNK_PATTERNS = [
  { label: 'Locale catalog chunk', pattern: /\/assets\/(?:en|zh-CN)-[^/]+\.js$/ },
  { label: 'CodeMirror vendor chunk', pattern: /\/assets\/vendor-codemirror-[^/]+\.js$/ },
  { label: 'Tiptap vendor chunk', pattern: /\/assets\/vendor-tiptap-[^/]+\.js$/ },
  { label: 'Charts vendor chunk', pattern: /\/assets\/vendor-charts-[^/]+\.js$/ },
  { label: 'Markdown vendor chunk', pattern: /\/assets\/vendor-markdown-[^/]+\.js$/ },
];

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

const totalRaw = jsRaw + cssRaw;
const totalGzip = jsGzip + cssGzip;

const formatKb = (bytes) => `${(bytes / 1024).toFixed(2)} kB`;
console.log(
  `Entry JS:     ${formatKb(jsRaw)} raw / ${formatKb(jsGzip)} gzip (budget: ${formatKb(MAX_ENTRY_JS_GZIP_BYTES)})`,
);
console.log(`Entry CSS:    ${formatKb(cssRaw)} raw / ${formatKb(cssGzip)} gzip`);
console.log(
  `Entry JS+CSS: ${formatKb(totalRaw)} raw / ${formatKb(totalGzip)} gzip (budget: ${formatKb(MAX_ENTRY_TOTAL_GZIP_BYTES)})`,
);

if (jsGzip > MAX_ENTRY_JS_GZIP_BYTES) {
  failures.push(`Entry JS gzip size ${formatKb(jsGzip)} exceeds budget ${formatKb(MAX_ENTRY_JS_GZIP_BYTES)}`);
}
if (totalGzip > MAX_ENTRY_TOTAL_GZIP_BYTES) {
  failures.push(`Entry JS+CSS gzip size ${formatKb(totalGzip)} exceeds budget ${formatKb(MAX_ENTRY_TOTAL_GZIP_BYTES)}`);
}

if (failures.length > 0) {
  for (const failure of failures) {
    console.error(`FAIL: ${failure}`);
  }
  process.exit(1);
}

console.log('Bundle budget check passed.');
