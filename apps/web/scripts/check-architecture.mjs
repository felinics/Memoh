#!/usr/bin/env node
/**
 * OSS web portal host architecture and production bundle hygiene gate.
 * Validates host import boundaries and (with --bundle) hidden sourcemap, entry budget, and zero initial Sentry/QRCode runtime.
 */
import { existsSync, readdirSync, readFileSync } from 'node:fs';
import { extname, join, relative, resolve } from 'node:path';
import { gzipSync } from 'node:zlib';

const pkgRoot = resolve(import.meta.dirname, '..');
const srcRoot = join(pkgRoot, 'src');
const checkBundle = process.argv.includes('--bundle');

const SOURCE_EXTS = new Set(['.ts', '.tsx']);
const IMPORT_RE =
  /(?:^|\n)\s*(?:import|export)\s+(?:type\s+)?(?:[\s\S]*?\s+from\s+)?['"]([^'"]+)['"]|import\(\s*['"]([^'"]+)['"]\s*\)/g;

const FORBIDDEN_SCOPED_PREFIX = ['@memoh', 'cloud'].join('-') + '/';
const FORBIDDEN_SENTRY_PREFIX = ['@sentry', ''].join('/');
const FORBIDDEN_REACT_ROUTER_RE = /^react-router($|\/)/;
const FORBIDDEN_CONTRACT_SUBPATH_RE = /(?:^|\/)(?:admin|internal)(?:$|\/)/;
const FORBIDDEN_LEGACY_SYMBOL_RE =
  /\b(?:PortalPlugin|ResolvedPortalExtensions|PortalExtensionsProvider|usePortalExtensions|mountPortalApp)\b/;
const ENTRY_GZIP_BUDGET_KB = 180;
const STATIC_CHUNK_IMPORT_RE =
  /(?:^|[;}\n])\s*(?:import|export)\s*(?:[^;()'"\n]*?\bfrom\s*)?['"]\.\/([^'"]+\.js)['"]/g;
const CORE_ERROR_TRACKING_MARKERS = ['BrowserClient', 'sentry_key'];
const REPLAY_RUNTIME_MARKERS = ['replayIntegration', 'ReplayContainer', 'rrweb'];

function collectStaticChunkClosure(assetsDir, entryFiles) {
  const visited = new Set();
  const queue = [...entryFiles];
  while (queue.length > 0) {
    const file = queue.shift();
    if (!file || visited.has(file)) continue;
    const absPath = join(assetsDir, file);
    if (!existsSync(absPath)) continue;
    visited.add(file);
    const text = readFileSync(absPath, 'utf8');
    for (const match of text.matchAll(STATIC_CHUNK_IMPORT_RE)) {
      const dep = match[1];
      if (dep && !visited.has(dep) && existsSync(join(assetsDir, dep))) {
        queue.push(dep);
      }
    }
  }
  return visited;
}

function findMatchedMarkers(text, markers) {
  return markers.filter((marker) => text.includes(marker));
}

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

const files = walkSourceFiles(srcRoot);
const errors = [];

for (const absPath of files) {
  const relPath = relative(srcRoot, absPath).replaceAll('\\', '/');
  const content = readFileSync(absPath, 'utf8');

  const legacyMatch = FORBIDDEN_LEGACY_SYMBOL_RE.exec(content);
  if (legacyMatch) {
    errors.push(`[composition] ${relPath}: removed plugin abstraction "${legacyMatch[0]}" is forbidden`);
  }

  for (const match of content.matchAll(IMPORT_RE)) {
    const spec = match[1] ?? match[2];
    if (!spec) continue;

    if (spec.startsWith(FORBIDDEN_SENTRY_PREFIX)) {
      errors.push(`[security] ${relPath}: direct "${spec}" import is forbidden`);
    }

    if (spec.startsWith(FORBIDDEN_SCOPED_PREFIX)) {
      errors.push(`[isolation] ${relPath}: OSS host app must not import hosted package "${spec}"`);
    }

    if (FORBIDDEN_REACT_ROUTER_RE.test(spec)) {
      errors.push(`[router] ${relPath}: react-router import "${spec}" is forbidden; use @tanstack/react-router`);
    }

    if (!spec.startsWith('.') && FORBIDDEN_CONTRACT_SUBPATH_RE.test(spec)) {
      errors.push(`[security] ${relPath}: browser host app must not import admin/internal contract "${spec}"`);
    }
  }
}

if (checkBundle) {
  const distDir = join(pkgRoot, 'dist');
  const assetsDir = join(distDir, 'assets');
  if (!existsSync(assetsDir)) {
    errors.push('[bundle] missing dist/assets output; run build first');
  } else {
    const jsFiles = readdirSync(assetsDir).filter((file) => file.endsWith('.js'));
    if (jsFiles.length === 0) {
      errors.push('[bundle] no .js assets found under dist/assets');
    }

    for (const file of jsFiles) {
      const text = readFileSync(join(assetsDir, file), 'utf8');
      if (text.includes('sourceMappingURL')) {
        errors.push(`[bundle] ${file} contains sourceMappingURL, violating hidden sourcemap policy`);
      }
    }

    const entryJs = jsFiles.find((file) => file.startsWith('index-'));
    if (!entryJs) {
      errors.push('[bundle] missing entry chunk index-*.js under dist/assets');
    } else {
      const buf = readFileSync(join(assetsDir, entryJs));
      const gzKb = gzipSync(buf).byteLength / 1024;
      if (gzKb > ENTRY_GZIP_BUDGET_KB) {
        errors.push(`[bundle] entry chunk ${entryJs} gzip size ${gzKb.toFixed(1)} KB exceeds ${ENTRY_GZIP_BUDGET_KB} KB`);
      }

      const initialRoots = new Set([entryJs]);
      const indexHtmlPath = join(distDir, 'index.html');
      if (existsSync(indexHtmlPath)) {
        const html = readFileSync(indexHtmlPath, 'utf8');
        for (const match of html.matchAll(/\/assets\/([^"]+\.js)/g)) {
          if (match[1] && existsSync(join(assetsDir, match[1]))) {
            initialRoots.add(match[1]);
          }
        }
      }

      const initialChunkFiles = collectStaticChunkClosure(assetsDir, initialRoots);
      for (const file of initialChunkFiles) {
        const text = readFileSync(join(assetsDir, file), 'utf8');
        const coreHits = findMatchedMarkers(text, CORE_ERROR_TRACKING_MARKERS);
        if (coreHits.length > 0) {
          errors.push(
            `[bundle] initial chunk ${file} eagerly bundles error-tracking runtime (${coreHits.join(', ')})`,
          );
        }
        const replayHits = findMatchedMarkers(text, REPLAY_RUNTIME_MARKERS);
        if (replayHits.length > 0) {
          errors.push(`[bundle] initial chunk ${file} eagerly bundles replay runtime (${replayHits.join(', ')})`);
        }
        if (/\bQRCode\b/.test(text)) {
          errors.push(`[bundle] initial chunk ${file} eagerly bundles qrcode runtime`);
        }
      }

      const coreErrorTrackingChunks = jsFiles.filter((file) => /^error-tracking-(?!core-|replay-).*\.js$/.test(file));
      const replayChunks = jsFiles.filter((file) => /^error-tracking-replay-.*\.js$/.test(file));
      const replayChunkSet = new Set(replayChunks);

      if (coreErrorTrackingChunks.length === 0) {
        errors.push('[bundle] missing lazy core error-tracking chunk (error-tracking-*.js) under dist/assets');
      }
      if (replayChunks.length === 0) {
        errors.push('[bundle] missing separate lazy replay chunk (error-tracking-replay-*.js) under dist/assets');
      }

      if (coreErrorTrackingChunks.length > 0) {
        const coreClosure = collectStaticChunkClosure(assetsDir, coreErrorTrackingChunks);
        for (const file of coreClosure) {
          if (replayChunkSet.has(file)) {
            errors.push(`[bundle] core error-tracking chunk statically imports replay chunk ${file}`);
          }
          const text = readFileSync(join(assetsDir, file), 'utf8');
          const replayHits = findMatchedMarkers(text, REPLAY_RUNTIME_MARKERS);
          if (replayHits.length > 0) {
            errors.push(
              `[bundle] core error-tracking closure chunk ${file} bundles replay runtime (${replayHits.join(', ')})`,
            );
          }
        }
      }
    }
  }
}

if (errors.length > 0) {
  console.error(`OSS web host architecture check failed (${errors.length} violation(s)):\n`);
  for (const err of errors) console.error(`  x ${err}`);
  process.exit(1);
}

console.log(`ok  OSS web host architecture${checkBundle ? ' & bundle' : ''} checks passed (${files.length} source files)`);
