#!/usr/bin/env node
/**
 * Architecture boundary, cycle detection, and OSS isolation gate for @memoh/ui.
 * Enforces a strict unidirectional DAG (primitives -> shells -> index.ts; primitives -> markdown/*)
 * so optional subpath renderers never leak into the root entry bundle, and keeps UI components
 * decoupled from data, routing, state, validation, and hosted packages.
 */
import { existsSync, readdirSync, readFileSync, statSync } from 'node:fs';
import { dirname, extname, join, relative, resolve } from 'node:path';

const pkgRoot = resolve(import.meta.dirname, '..');
const srcRoot = join(pkgRoot, 'src');

const SOURCE_EXTS = new Set(['.ts', '.tsx']);
const IMPORT_RE =
  /(?:^|\n)\s*(?:import|export)\s+(?:type\s+)?(?:[\s\S]*?\s+from\s+)?['"]([^'"]+)['"]|import\(\s*['"]([^'"]+)['"]\s*\)/g;

const FORBIDDEN_SCOPED_PREFIX = ['@memoh', 'cloud'].join('-') + '/';
const FORBIDDEN_SENTRY_PREFIX = ['@sentry', ''].join('/');
const FORBIDDEN_CONTRACT_SUBPATH_RE = /(?:^|\/)(?:admin|internal)(?:$|\/)/;

const FORBIDDEN_EXTERNAL_PATTERNS = [
  /^@memoh\/api-sdk(?:$|\/)/,
  /^@memoh\/portal(?:$|\/)/,
  /^@tanstack\//,
  /^zustand(?:$|\/)/,
  /^react-hook-form(?:$|\/)/,
  /^zod(?:$|\/)/,
  /^react-router(?:-dom)?(?:$|\/)/,
];

function walkSourceFiles(dir, out = []) {
  if (!existsSync(dir)) return out;
  for (const entry of readdirSync(dir, { withFileTypes: true })) {
    const full = join(dir, entry.name);
    if (entry.isDirectory()) {
      walkSourceFiles(full, out);
    } else if (
      SOURCE_EXTS.has(extname(entry.name)) &&
      !entry.name.endsWith('.d.ts') &&
      !entry.name.endsWith('.test.ts') &&
      !entry.name.endsWith('.test.tsx')
    ) {
      out.push(full);
    }
  }
  return out;
}

function resolveInternal(fromFile, spec) {
  if (!spec.startsWith('.')) {
    return null;
  }

  const base = resolve(dirname(fromFile), spec);
  const candidates = [base, `${base}.ts`, `${base}.tsx`, join(base, 'index.ts'), join(base, 'index.tsx')];
  for (const candidate of candidates) {
    if (existsSync(candidate) && statSync(candidate).isFile()) {
      return relative(srcRoot, candidate).replaceAll('\\', '/');
    }
  }
  return null;
}

function classifyLayer(relPath) {
  if (relPath === 'index.ts') return 'index';
  if (relPath.startsWith('primitives/')) return 'primitives';
  if (relPath.startsWith('shells/')) return 'shells';
  if (relPath.startsWith('markdown/')) return 'markdown';
  return 'unknown';
}

const ALLOWED_INTERNAL_DEPS = {
  primitives: new Set(['primitives']),
  shells: new Set(['primitives', 'shells']),
  markdown: new Set(['primitives', 'markdown']),
  index: new Set(['primitives', 'shells', 'index']),
};

const files = walkSourceFiles(srcRoot);
const errors = [];
const graph = new Map();

for (const absPath of files) {
  const relPath = relative(srcRoot, absPath).replaceAll('\\', '/');
  const content = readFileSync(absPath, 'utf8');
  const fromLayer = classifyLayer(relPath);
  const edges = [];
  graph.set(relPath, edges);

  if (fromLayer === 'unknown') {
    errors.push(`[structure] ${relPath}: file is outside recognized layers (primitives/*, shells/*, markdown/*, index.ts)`);
  }

  for (const match of content.matchAll(IMPORT_RE)) {
    const spec = match[1] ?? match[2];
    if (!spec) continue;

    if (spec.startsWith('@/') || spec.startsWith('#')) {
      errors.push(`[imports] ${relPath}: @memoh/ui must use relative imports instead of alias "${spec}"`);
      continue;
    }

    if (spec.startsWith(FORBIDDEN_SCOPED_PREFIX)) {
      errors.push(`[isolation] ${relPath}: OSS @memoh/ui must not import external hosted package "${spec}"`);
    }

    if (spec.startsWith(FORBIDDEN_SENTRY_PREFIX)) {
      errors.push(`[isolation] ${relPath}: @memoh/ui must not import telemetry runtime "${spec}"`);
    }

    if (!spec.startsWith('.') && FORBIDDEN_CONTRACT_SUBPATH_RE.test(spec)) {
      errors.push(`[security] ${relPath}: @memoh/ui must not import admin/internal subpath "${spec}"`);
    }

    if (!spec.startsWith('.') && FORBIDDEN_EXTERNAL_PATTERNS.some((re) => re.test(spec))) {
      errors.push(`[isolation] ${relPath}: forbidden external dependency "${spec}" in pure UI package`);
    }

    if (!spec.startsWith('.')) {
      continue;
    }

    const targetRel = resolveInternal(absPath, spec);
    if (!targetRel) {
      errors.push(`[imports] ${relPath}: unresolved relative import "${spec}"`);
      continue;
    }

    if (targetRel.startsWith('../') || targetRel === '..') {
      errors.push(`[isolation] ${relPath}: relative import "${spec}" escapes package src root`);
      continue;
    }

    edges.push(targetRel);

    const toLayer = classifyLayer(targetRel);
    const allowed = ALLOWED_INTERNAL_DEPS[fromLayer];
    if (allowed && !allowed.has(toLayer)) {
      errors.push(`[boundary] ${relPath} (${fromLayer}) must not depend on ${targetRel} (${toLayer})`);
    }
  }
}

const WHITE = 0;
const GRAY = 1;
const BLACK = 2;
const color = new Map();
const stack = [];
const reportedCycles = new Set();

function dfs(node) {
  color.set(node, GRAY);
  stack.push(node);
  for (const next of graph.get(node) ?? []) {
    const state = color.get(next) ?? WHITE;
    if (state === GRAY) {
      const idx = stack.indexOf(next);
      const cycle = [...stack.slice(idx), next];
      const key = cycle.toSorted().join('|');
      if (!reportedCycles.has(key)) {
        reportedCycles.add(key);
        errors.push(`[cycle] circular dependency detected: ${cycle.join(' -> ')}`);
      }
    } else if (state === WHITE) {
      dfs(next);
    }
  }
  stack.pop();
  color.set(node, BLACK);
}

for (const node of graph.keys()) {
  if ((color.get(node) ?? WHITE) === WHITE) dfs(node);
}

if (errors.length > 0) {
  console.error(`ui architecture check failed (${errors.length} violation(s)):\n`);
  for (const err of errors) console.error(`  x ${err}`);
  process.exit(1);
}

console.log(`ok  ui architecture, DAG, and isolation checks passed (${files.length} source files)`);
