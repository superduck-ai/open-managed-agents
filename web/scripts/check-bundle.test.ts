import { describe, expect, test } from 'bun:test';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { extractStaticImports, findCircularDependencies } from './check-bundle.mjs';

describe('check-bundle AST static import analysis', () => {
  test('extracts minified zero-whitespace static imports and re-exports', () => {
    const code = [
      'import{o as e}from"./rolldown-runtime-CMxvf4Kt.js";',
      'import*as t from"./vendor-react-M6CsNkK5.js";',
      'import"./side-effect-A1.js";',
      'export{a as b}from"./shared-B2.js";',
      'export*from"./reexport-C3.js";',
      'const lazy=()=>import("./lazy-D4.js");',
    ].join('');

    expect(extractStaticImports(code)).toEqual([
      'rolldown-runtime-CMxvf4Kt.js',
      'vendor-react-M6CsNkK5.js',
      'side-effect-A1.js',
      'shared-B2.js',
      'reexport-C3.js',
    ]);
  });

  test('detects circular dependencies between minified two-file chunks', () => {
    const tempDir = fs.mkdtempSync(path.join(os.tmpdir(), 'oma-cycle-test-'));
    try {
      fs.writeFileSync(path.join(tempDir, 'alpha-1.js'), 'import{b}from"./beta-2.js";export const a=b+1;');
      fs.writeFileSync(path.join(tempDir, 'beta-2.js'), 'import{a}from"./alpha-1.js";export const b=a+1;');
      const result = findCircularDependencies(tempDir);
      expect(result.edgeCount).toBe(2);
      expect(result.cycles.length).toBeGreaterThan(0);
      expect(result.cycles[0]).toEqual(['alpha-1.js', 'beta-2.js', 'alpha-1.js']);
    } finally {
      fs.rmSync(tempDir, { recursive: true, force: true });
    }
  });

  test('reports zero cycles for acyclic minified chunks', () => {
    const tempDir = fs.mkdtempSync(path.join(os.tmpdir(), 'oma-acyclic-test-'));
    try {
      fs.writeFileSync(path.join(tempDir, 'entry-1.js'), 'import{x}from"./shared-2.js";console.log(x);');
      fs.writeFileSync(path.join(tempDir, 'shared-2.js'), 'export const x=42;');
      const result = findCircularDependencies(tempDir);
      expect(result.edgeCount).toBe(1);
      expect(result.cycles).toEqual([]);
    } finally {
      fs.rmSync(tempDir, { recursive: true, force: true });
    }
  });
});
