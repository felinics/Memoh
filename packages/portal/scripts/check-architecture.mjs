#!/usr/bin/env node
/**
 * Architecture boundary, cycle detection, and OSS isolation gate for @memoh/portal.
 * Enforces a strict unidirectional DAG across shared layers, feature slices, app shell, and package entry.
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
const FORBIDDEN_LEGACY_ROUTER_RE = /^react-router($|\/)/;
// AuthOutcome.WAITLIST_REQUIRED is a live wire-protocol enum member in @memoh/api-sdk,
// but its admission UI flow belongs to external host composition (via LoginPage's neutral
// matchAuthOutcome / extraAuthViews hooks) rather than hardcoded OSS portal branches.
const FORBIDDEN_HOSTED_AUTH_OUTCOME_RE = /\bWAITLIST_REQUIRED\b/;

function walkSourceFiles(dir, out = []) {
  if (!existsSync(dir)) return out;
  for (const entry of readdirSync(dir, { withFileTypes: true })) {
    const full = join(dir, entry.name);
    if (entry.isDirectory()) {
      if (entry.name === 'paraglide') continue;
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
  let base;
  if (spec.startsWith('#')) {
    base = join(srcRoot, spec.slice(1));
  } else if (spec.startsWith('.')) {
    base = resolve(dirname(fromFile), spec);
  } else {
    return null;
  }

  const candidates = [
    base,
    `${base}.ts`,
    `${base}.tsx`,
    `${base}.js`,
    join(base, 'index.ts'),
    join(base, 'index.tsx'),
  ];
  for (const candidate of candidates) {
    if (existsSync(candidate) && statSync(candidate).isFile()) {
      return relative(srcRoot, candidate).replaceAll('\\', '/');
    }
  }
  return null;
}

function classifyLayer(relPath) {
  if (relPath === 'index.ts') return { layer: 'index', feature: null };
  if (relPath.startsWith('paraglide/')) return { layer: 'paraglide', feature: null };
  if (relPath.startsWith('app/')) return { layer: 'app', feature: null };
  if (relPath.startsWith('shared/lib/')) return { layer: 'shared:lib', feature: null };
  if (relPath.startsWith('shared/theme/')) return { layer: 'shared:theme', feature: null };
  if (relPath.startsWith('shared/i18n/')) return { layer: 'shared:i18n', feature: null };
  if (relPath.startsWith('shared/deeplink/')) return { layer: 'shared:deeplink', feature: null };
  if (relPath.startsWith('shared/session/')) return { layer: 'shared:session', feature: null };
  if (relPath.startsWith('shared/api/')) return { layer: 'shared:api', feature: null };
  if (relPath.startsWith('shared/feedback/')) return { layer: 'shared:feedback', feature: null };
  if (relPath.startsWith('shared/ui/')) return { layer: 'shared:ui', feature: null };
  if (relPath.startsWith('shared/auth/')) return { layer: 'shared:auth', feature: null };
  if (relPath.startsWith('shared/captcha/')) return { layer: 'shared:captcha', feature: null };
  if (relPath.startsWith('features/')) {
    const feature = relPath.split('/')[1] ?? null;
    return { layer: 'feature', feature };
  }
  if (relPath.startsWith('assets/') || relPath.startsWith('styles/') || relPath === 'styles.css') {
    return { layer: 'assets', feature: null };
  }
  return { layer: 'unknown', feature: null };
}

const ALLOWED_INTERNAL_DEPS = {
  'shared:lib': new Set(['shared:lib']),
  'shared:theme': new Set(['shared:lib', 'shared:theme']),
  'shared:i18n': new Set(['shared:lib', 'shared:i18n', 'paraglide']),
  'shared:deeplink': new Set(['shared:lib', 'shared:i18n', 'shared:deeplink']),
  'shared:session': new Set(['shared:lib', 'shared:session']),
  'shared:api': new Set(['shared:lib', 'shared:theme', 'shared:i18n', 'shared:session', 'shared:captcha', 'shared:api']),
  'shared:feedback': new Set(['shared:lib', 'shared:theme', 'shared:i18n', 'shared:feedback']),
  'shared:ui': new Set(['shared:lib', 'shared:theme', 'shared:i18n', 'shared:api', 'shared:ui']),
  'shared:auth': new Set([
    'shared:lib',
    'shared:theme',
    'shared:i18n',
    'shared:deeplink',
    'shared:session',
    'shared:api',
    'shared:ui',
    'shared:auth',
  ]),
  'shared:captcha': new Set([
    'shared:lib',
    'shared:theme',
    'shared:i18n',
    'shared:captcha',
  ]),
  feature: new Set([
    'shared:lib',
    'shared:theme',
    'shared:i18n',
    'shared:deeplink',
    'shared:session',
    'shared:api',
    'shared:ui',
    'shared:auth',
    'assets',
  ]),
  app: new Set([
    'shared:lib',
    'shared:theme',
    'shared:i18n',
    'shared:deeplink',
    'shared:session',
    'shared:api',
    'shared:feedback',
    'shared:ui',
    'shared:auth',
    'shared:captcha',
    'feature',
    'app',
    'assets',
  ]),
  index: new Set([
    'shared:lib',
    'shared:theme',
    'shared:i18n',
    'shared:deeplink',
    'shared:session',
    'shared:api',
    'shared:feedback',
    'shared:ui',
    'shared:auth',
    'shared:captcha',
    'feature',
    'app',
    'index',
    'assets',
  ]),
};

const FORBIDDEN_EXTERNAL_BY_LAYER = {
  'shared:lib': [/^react($|\/)/, /^react-dom($|\/)/, /^@tanstack\//, /^@memoh\/api-sdk/, /^@memoh\/ui($|\/)/],
};

const files = walkSourceFiles(srcRoot);
const errors = [];
const graph = new Map();

for (const absPath of files) {
  const relPath = relative(srcRoot, absPath).replaceAll('\\', '/');
  const content = readFileSync(absPath, 'utf8');
  const from = classifyLayer(relPath);
  const edges = [];
  graph.set(relPath, edges);

  if (from.layer === 'unknown') {
    errors.push(`[structure] ${relPath}: file is outside recognized layers (shared/*, features/*, app/*, index.ts)`);
  }

  if (FORBIDDEN_HOSTED_AUTH_OUTCOME_RE.test(content)) {
    errors.push(
      `[isolation] ${relPath}: @memoh/portal must not hardcode WAITLIST_REQUIRED; compose non-core auth outcomes via LoginPage hooks`,
    );
  }

  for (const match of content.matchAll(IMPORT_RE)) {
    const spec = match[1] ?? match[2];
    if (!spec) continue;

    if (spec.startsWith('@/')) {
      errors.push(`[imports] ${relPath}: @memoh/portal must use "#..." subpath imports instead of alias "${spec}"`);
      continue;
    }

    if (spec === '..' || spec.startsWith('../')) {
      errors.push(`[imports] ${relPath}: cross-directory import "${spec}" must use a "#..." subpath import`);
      continue;
    }

    if (FORBIDDEN_LEGACY_ROUTER_RE.test(spec)) {
      errors.push(`[router] ${relPath}: "${spec}" is forbidden; use @tanstack/react-router`);
    }

    if (spec.startsWith(FORBIDDEN_SENTRY_PREFIX)) {
      errors.push(`[security] ${relPath}: direct "${spec}" import is forbidden; use @memoh/api-sdk/error-tracking`);
    }

    if (spec.startsWith(FORBIDDEN_SCOPED_PREFIX)) {
      errors.push(`[isolation] ${relPath}: OSS @memoh/portal must not import external hosted package "${spec}"`);
    }

    if (!spec.startsWith('.') && !spec.startsWith('#') && FORBIDDEN_CONTRACT_SUBPATH_RE.test(spec)) {
      errors.push(`[security] ${relPath}: browser @memoh/portal must not import admin/internal contract "${spec}"`);
    }

    const forbiddenExt = FORBIDDEN_EXTERNAL_BY_LAYER[from.layer];
    if (forbiddenExt?.some((re) => re.test(spec))) {
      errors.push(`[layer] ${relPath} (${from.layer}): forbidden external dependency "${spec}"`);
    }

    const targetRel = resolveInternal(absPath, spec);
    if (!targetRel) {
      if (spec.startsWith('#')) {
        errors.push(`[imports] ${relPath}: unresolved subpath import "${spec}"`);
      }
      continue;
    }
    edges.push(targetRel);

    const to = classifyLayer(targetRel);
    if (from.layer === 'feature' && to.layer === 'feature') {
      if (from.feature !== to.feature) {
        errors.push(
          `[boundary] ${relPath} (feature:${from.feature}) must not import sibling feature ${targetRel} (feature:${to.feature})`,
        );
      }
      continue;
    }

    const allowed = ALLOWED_INTERNAL_DEPS[from.layer];
    if (allowed && !allowed.has(to.layer)) {
      errors.push(`[boundary] ${relPath} (${from.layer}) must not depend on ${targetRel} (${to.layer})`);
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
      const key = [...cycle].toSorted().join('|');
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
  console.error(`portal architecture check failed (${errors.length} violation(s)):\n`);
  for (const err of errors) console.error(`  x ${err}`);
  process.exit(1);
}

console.log(`ok  portal architecture, DAG, and isolation checks passed (${files.length} source files)`);
