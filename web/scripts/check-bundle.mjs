import fs from 'node:fs';
import path from 'node:path';
import zlib from 'node:zlib';
import ts from 'typescript';

const distDir = path.resolve(import.meta.dirname, '..', 'dist');
const indexHtmlPath = path.join(distDir, 'index.html');
const assetsDir = path.join(distDir, 'assets');

const maxPreloadCount = 12;
const maxEntryJsGzipBytes = 470 * 1024;
const maxEntryTotalGzipBytes = 530 * 1024;
const bannedEntryChunkPrefixes = [
  'vendor-yaml-',
  'vendor-schedule-',
  'vendor-anthropic-',
  'sdk-',
  'AgentConfigEditor-',
  'WorkbenchPage-',
  'QuickstartWizardPage-',
  'ConsoleSearchDialog-',
];
const requiredLazyChunkPrefixes = ['AgentConfigEditor-', 'QuickstartWizardPage-', 'vendor-yaml-', 'vendor-schedule-'];

export function extractStaticImports(code, fileName = 'chunk.js') {
  const sourceFile = ts.createSourceFile(fileName, code, ts.ScriptTarget.Latest, false, ts.ScriptKind.JS);
  const specifiers = new Set();
  for (const statement of sourceFile.statements) {
    if (
      (ts.isImportDeclaration(statement) || ts.isExportDeclaration(statement)) &&
      statement.moduleSpecifier &&
      ts.isStringLiteral(statement.moduleSpecifier)
    ) {
      const specifier = statement.moduleSpecifier.text;
      if (specifier.startsWith('./') && specifier.endsWith('.js')) {
        specifiers.add(specifier.slice(2));
      }
    }
  }
  return [...specifiers];
}

export function findCircularDependencies(targetAssetsDir) {
  const emittedJs = fs.readdirSync(targetAssetsDir).filter((file) => file.endsWith('.js'));
  const importGraph = new Map();
  let edgeCount = 0;
  for (const file of emittedJs) {
    const code = fs.readFileSync(path.join(targetAssetsDir, file), 'utf8');
    const imports = extractStaticImports(code, file);
    edgeCount += imports.length;
    importGraph.set(file, imports);
  }

  const visited = new Set();
  const activeStack = new Set();
  const cycles = [];

  function walk(node, trail) {
    if (activeStack.has(node)) {
      cycles.push(trail.slice(trail.indexOf(node)));
      return;
    }
    if (visited.has(node)) return;
    visited.add(node);
    activeStack.add(node);
    for (const next of importGraph.get(node) ?? []) {
      walk(next, [...trail, next]);
    }
    activeStack.delete(node);
  }

  for (const file of emittedJs) {
    walk(file, [file]);
  }

  return { emittedJs, edgeCount, cycles };
}

function fail(message) {
  console.error(`Bundle check failed: ${message}`);
  process.exit(1);
}

function runCheck() {
  if (!fs.existsSync(indexHtmlPath) || !fs.existsSync(assetsDir)) {
    fail('dist/index.html or dist/assets is missing. Run "bun run build" first.');
  }

  const html = fs.readFileSync(indexHtmlPath, 'utf8');
  const entryMatch = html.match(/<script\s+type="module"[^>]+src="(\/assets\/[^"]+\.js)"/);
  if (!entryMatch) {
    fail('No module entry script found in dist/index.html.');
  }

  const entryAsset = entryMatch[1];
  const preloadAssets = [...html.matchAll(/<link\s+rel="modulepreload"[^>]+href="(\/assets\/[^"]+\.js)"/g)].map(
    (match) => match[1],
  );
  const stylesheetAssets = [...html.matchAll(/<link\s+rel="stylesheet"[^>]+href="(\/assets\/[^"]+\.css)"/g)].map(
    (match) => match[1],
  );

  const allHeadJs = [entryAsset, ...preloadAssets];
  let jsGzipBytes = 0;
  let cssGzipBytes = 0;

  for (const asset of [...allHeadJs, ...stylesheetAssets]) {
    const filePath = path.join(distDir, asset);
    if (!fs.existsSync(filePath)) {
      fail(`Asset referenced in dist/index.html does not exist: ${asset}`);
    }
    const buffer = fs.readFileSync(filePath);
    const gzipSize = zlib.gzipSync(buffer, { level: 6 }).length;
    if (asset.endsWith('.css')) {
      cssGzipBytes += gzipSize;
    } else {
      jsGzipBytes += gzipSize;
      const baseName = path.basename(asset);
      for (const prefix of bannedEntryChunkPrefixes) {
        if (baseName.startsWith(prefix)) {
          fail(`Non-cold-start chunk "${baseName}" leaked into dist/index.html static head assets.`);
        }
      }
    }
  }

  if (preloadAssets.length > maxPreloadCount) {
    fail(`modulepreload count ${preloadAssets.length} exceeds budget ${maxPreloadCount}.`);
  }

  if (jsGzipBytes > maxEntryJsGzipBytes) {
    fail(`Entry + modulepreload JS gzip ${jsGzipBytes} B exceeds budget ${maxEntryJsGzipBytes} B.`);
  }

  const totalGzipBytes = jsGzipBytes + cssGzipBytes;
  if (totalGzipBytes > maxEntryTotalGzipBytes) {
    fail(`Entry + modulepreload JS + CSS gzip ${totalGzipBytes} B exceeds budget ${maxEntryTotalGzipBytes} B.`);
  }

  const { emittedJs, edgeCount, cycles } = findCircularDependencies(assetsDir);
  for (const prefix of requiredLazyChunkPrefixes) {
    if (!emittedJs.some((file) => file.startsWith(prefix))) {
      fail(`Expected lazy chunk with prefix "${prefix}" was not emitted in dist/assets.`);
    }
  }

  if (cycles.length > 0) {
    fail(`Detected ${cycles.length} ESM circular chunk dependencies: ${JSON.stringify(cycles)}`);
  }

  const wireFloorMs = (totalGzipBytes / 2_500_000) * 1000;
  console.log(
    `Bundle check passed: ${preloadAssets.length} modulepreload chunks, JS ${(jsGzipBytes / 1024).toFixed(2)} KB gz, CSS ${(cssGzipBytes / 1024).toFixed(2)} KB gz, total ${(totalGzipBytes / 1024).toFixed(2)} KB gz (20Mbps wire floor ${wireFloorMs.toFixed(1)} ms), 0 ESM cycles across ${emittedJs.length} chunks (${edgeCount} static edges).`,
  );
}

if (import.meta.main) {
  runCheck();
}
