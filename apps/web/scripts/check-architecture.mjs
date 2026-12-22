#!/usr/bin/env node
/**
 * OSS web portal host architecture and production bundle hygiene gate.
 * Validates host import boundaries and (with --bundle) hidden sourcemaps, entry size budget,
 * and Rollup/Vite module-graph lazy-loading isolation for error-tracking, replay, qrcode, and markdown runtimes.
 */
import { existsSync, readdirSync, readFileSync } from 'node:fs';
import { extname, join, relative, resolve } from 'node:path';
import { pathToFileURL } from 'node:url';
import { gzipSync } from 'node:zlib';
import { loadCachedBundleModuleGraph } from './bundle-graph-cache.mjs';

const pkgRoot = resolve(import.meta.dirname, '..');
const srcRoot = join(pkgRoot, 'src');

const SOURCE_EXTS = new Set(['.ts', '.tsx']);
const IMPORT_RE =
  /(?:^|\n)\s*(?:import|export)\s+(?:type\s+)?(?:[\s\S]*?\s+from\s+)?['"]([^'"]+)['"]|import\(\s*['"]([^'"]+)['"]\s*\)/g;

const FORBIDDEN_SCOPED_PREFIX = ['@memoh', 'cloud'].join('-') + '/';
const FORBIDDEN_SENTRY_PREFIX = ['@sentry', ''].join('/');
const FORBIDDEN_REACT_ROUTER_RE = /^react-router($|\/)/;
const FORBIDDEN_CONTRACT_SUBPATH_RE = /(?:^|\/)(?:admin|internal)(?:$|\/)/;
const ENTRY_GZIP_BUDGET_KB = 180;
const CORE_ERROR_TRACKING_ENTRY_RE = /(?:^|\/)packages\/api-sdk\/(?:src|dist)\/error-tracking\.(?:[cm]?[jt]s)$/;
const REPLAY_ENTRY_RE = /(?:^|\/)packages\/api-sdk\/(?:src|dist)\/error-tracking-replay\.(?:[cm]?[jt]s)$/;

/** Normalizes a Rollup/Vite module ID by stripping virtual NUL prefixes, queries, hashes, and backslashes. */
export function normalizeModuleId(moduleId) {
  return String(moduleId).replace(/^\0+/, '').split(/[?#]/, 1)[0].replaceAll('\\', '/');
}

/** Extracts the npm package name from the innermost node_modules segment of a module ID, or null for local files. */
export function extractNodeModulePackage(moduleId) {
  const normalized = normalizeModuleId(moduleId);
  const marker = '/node_modules/';
  const idx = normalized.lastIndexOf(marker);
  if (idx === -1) return null;
  const rest = normalized.slice(idx + marker.length);
  const parts = rest.split('/');
  if (parts[0]?.startsWith('@')) {
    return parts.length >= 2 && parts[1] ? `${parts[0]}/${parts[1]}` : null;
  }
  return parts[0] || null;
}

export function isSentryPackage(pkg) {
  return pkg !== null && (pkg.startsWith('@sentry/') || pkg.startsWith('@sentry-internal/'));
}

export function isReplayPackage(pkg) {
  return (
    pkg !== null &&
    (pkg === '@sentry/replay' ||
      pkg.startsWith('@sentry/replay-') ||
      pkg === '@sentry-internal/replay' ||
      pkg.startsWith('@sentry-internal/replay-') ||
      pkg === '@sentry-internal/rrweb' ||
      pkg.startsWith('@sentry-internal/rrweb-') ||
      pkg === 'rrweb' ||
      pkg.startsWith('rrweb-') ||
      pkg.startsWith('@rrweb/'))
  );
}

export function isCoreErrorTrackingEntryModule(moduleId) {
  return CORE_ERROR_TRACKING_ENTRY_RE.test(normalizeModuleId(moduleId));
}

export function isReplayEntryModule(moduleId) {
  return REPLAY_ENTRY_RE.test(normalizeModuleId(moduleId));
}

export function isErrorTrackingRuntimeModule(moduleId) {
  return isSentryPackage(extractNodeModulePackage(moduleId)) || isCoreErrorTrackingEntryModule(moduleId);
}

export function isReplayRuntimeModule(moduleId) {
  return isReplayPackage(extractNodeModulePackage(moduleId)) || isReplayEntryModule(moduleId);
}

export function isQrCodeRuntimeModule(moduleId) {
  return extractNodeModulePackage(moduleId) === 'qrcode';
}

export function isMarkdownRuntimeModule(moduleId) {
  const pkg = extractNodeModulePackage(moduleId);
  return pkg !== null && (pkg === 'streamdown' || pkg.startsWith('@streamdown/'));
}

function describeMatchedModules(moduleIds, predicate) {
  const matched = new Set();
  for (const id of moduleIds) {
    if (!predicate(id)) continue;
    const pkg = extractNodeModulePackage(id);
    if (pkg) {
      matched.add(pkg);
    } else {
      const parts = normalizeModuleId(id).split('/');
      matched.add(parts.slice(-3).join('/'));
    }
  }
  return [...matched].toSorted();
}

/** Computes the transitive static-import closure (following Rollup chunk.imports, never dynamicImports). */
export function collectStaticChunkClosure(chunksByFileName, rootFileNames) {
  const visited = new Set();
  const queue = [...rootFileNames];
  while (queue.length > 0) {
    const fileName = queue.shift();
    if (!fileName || visited.has(fileName)) continue;
    const chunk = chunksByFileName.get(fileName);
    if (!chunk) continue;
    visited.add(fileName);
    for (const dep of chunk.imports ?? []) {
      if (dep && !visited.has(dep) && chunksByFileName.has(dep)) {
        queue.push(dep);
      }
    }
  }
  return visited;
}

/**
 * Inspects a Rollup/Vite chunk graph for initial-entry isolation, core-vs-replay chunk separation,
 * and positive non-vacuous presence of lazy runtime modules.
 */
export function analyzeBundleModuleGraph({ chunks, htmlPreloadedAssets = new Set() }) {
  const errors = [];
  const allChunks = [...chunks.values()];
  const totalModuleIds = allChunks.reduce((sum, chunk) => sum + (chunk.moduleIds?.length ?? 0), 0);

  if (allChunks.length === 0 || totalModuleIds === 0) {
    errors.push('[bundle] Rollup/Vite module graph is empty; cannot verify chunk boundaries');
    return { errors, chunkCount: allChunks.length, moduleCount: totalModuleIds };
  }

  const entryChunks = allChunks.filter((chunk) => chunk.isEntry);
  if (entryChunks.length === 0) {
    errors.push('[bundle] no entry chunk (isEntry=true) found in Rollup/Vite module graph');
    return { errors, chunkCount: allChunks.length, moduleCount: totalModuleIds };
  }

  const initialRoots = new Set(entryChunks.map((chunk) => chunk.fileName));
  for (const asset of htmlPreloadedAssets) {
    if (chunks.has(asset)) {
      initialRoots.add(asset);
    }
  }

  const initialClosure = collectStaticChunkClosure(chunks, initialRoots);
  if (initialClosure.size === 0) {
    errors.push('[bundle] initial static-import closure is empty');
    return { errors, chunkCount: allChunks.length, moduleCount: totalModuleIds };
  }

  for (const fileName of initialClosure) {
    const chunk = chunks.get(fileName);
    if (!chunk) continue;
    const errorTrackingHits = describeMatchedModules(chunk.moduleIds, isErrorTrackingRuntimeModule);
    if (errorTrackingHits.length > 0) {
      errors.push(
        `[bundle] initial static-import chunk ${fileName} eagerly bundles error-tracking modules (${errorTrackingHits.join(', ')})`,
      );
    }
    const replayHits = describeMatchedModules(chunk.moduleIds, isReplayRuntimeModule);
    if (replayHits.length > 0) {
      errors.push(
        `[bundle] initial static-import chunk ${fileName} eagerly bundles replay modules (${replayHits.join(', ')})`,
      );
    }
    const qrHits = describeMatchedModules(chunk.moduleIds, isQrCodeRuntimeModule);
    if (qrHits.length > 0) {
      errors.push(
        `[bundle] initial static-import chunk ${fileName} eagerly bundles qrcode modules (${qrHits.join(', ')})`,
      );
    }
    const markdownHits = describeMatchedModules(chunk.moduleIds, isMarkdownRuntimeModule);
    if (markdownHits.length > 0) {
      errors.push(
        `[bundle] initial static-import chunk ${fileName} eagerly bundles markdown runtime modules (${markdownHits.join(', ')})`,
      );
    }
  }

  const coreErrorTrackingChunks = allChunks.filter((chunk) =>
    chunk.moduleIds.some(isCoreErrorTrackingEntryModule),
  );
  const replayChunks = allChunks.filter((chunk) => chunk.moduleIds.some(isReplayRuntimeModule));
  const replayChunkSet = new Set(replayChunks.map((chunk) => chunk.fileName));

  if (coreErrorTrackingChunks.length === 0) {
    errors.push('[bundle] missing lazy core error-tracking chunk in module graph (packages/api-sdk/src/error-tracking.ts)');
  } else {
    const coreClosure = collectStaticChunkClosure(
      chunks,
      coreErrorTrackingChunks.map((chunk) => chunk.fileName),
    );
    let coreHasSentryRuntime = false;
    for (const fileName of coreClosure) {
      const chunk = chunks.get(fileName);
      if (!chunk) continue;
      if (chunk.moduleIds.some((id) => isSentryPackage(extractNodeModulePackage(id)))) {
        coreHasSentryRuntime = true;
      }
      if (replayChunkSet.has(fileName)) {
        errors.push(`[bundle] core error-tracking chunk statically imports replay chunk ${fileName}`);
      }
      const replayHits = describeMatchedModules(chunk.moduleIds, isReplayRuntimeModule);
      if (replayHits.length > 0) {
        errors.push(
          `[bundle] core error-tracking static closure chunk ${fileName} bundles replay modules (${replayHits.join(', ')})`,
        );
      }
    }
    if (!coreHasSentryRuntime) {
      errors.push('[bundle] lazy core error-tracking closure contains no third-party error-tracking runtime modules');
    }
  }

  if (replayChunks.length === 0) {
    errors.push('[bundle] missing separate lazy replay chunk in module graph');
  } else {
    const hasThirdPartyReplayRuntime = replayChunks.some((chunk) =>
      chunk.moduleIds.some((id) => isReplayPackage(extractNodeModulePackage(id))),
    );
    if (!hasThirdPartyReplayRuntime) {
      errors.push('[bundle] lazy replay chunk contains no third-party replay runtime modules');
    }
  }

  const lazyQrChunks = allChunks.filter(
    (chunk) => !initialClosure.has(chunk.fileName) && chunk.moduleIds.some(isQrCodeRuntimeModule),
  );
  if (lazyQrChunks.length === 0) {
    errors.push('[bundle] missing lazy qrcode chunk outside initial static-import closure');
  }

  return { errors, chunkCount: allChunks.length, moduleCount: totalModuleIds };
}

/** Runs an in-memory Vite production build (write: false) to extract exact Rollup chunk moduleIds and static imports. */
async function collectBundleModuleGraph(appRoot) {
  const { build } = await import('vite');
  const chunks = new Map();
  const htmlPreloadedAssets = new Set();
  const prevCwd = process.cwd();
  process.chdir(appRoot);
  try {
    await build({
      root: appRoot,
      configFile: join(appRoot, 'vite.config.ts'),
      mode: 'production',
      logLevel: 'silent',
      build: {
        write: false,
        emptyOutDir: false,
        sourcemap: false,
      },
      plugins: [
        {
          name: 'memoh-bundle-module-graph-inspector',
          enforce: 'post',
          generateBundle(_options, bundle) {
            for (const item of Object.values(bundle)) {
              if (item.type === 'chunk') {
                const moduleIds =
                  Array.isArray(item.moduleIds) && item.moduleIds.length > 0
                    ? [...item.moduleIds]
                    : Object.keys(item.modules ?? {});
                chunks.set(item.fileName, {
                  fileName: item.fileName,
                  name: item.name,
                  isEntry: Boolean(item.isEntry),
                  isDynamicEntry: Boolean(item.isDynamicEntry),
                  facadeModuleId: item.facadeModuleId ?? null,
                  imports: [...(item.imports ?? [])],
                  dynamicImports: [...(item.dynamicImports ?? [])],
                  moduleIds,
                });
              } else if (
                item.type === 'asset' &&
                item.fileName === 'index.html' &&
                typeof item.source === 'string'
              ) {
                for (const match of item.source.matchAll(/\/?(assets\/[^"'\s>]+\.js)/g)) {
                  if (match[1]) {
                    htmlPreloadedAssets.add(match[1]);
                  }
                }
              }
            }
          },
        },
      ],
    });
  } finally {
    process.chdir(prevCwd);
  }
  return { chunks, htmlPreloadedAssets };
}

function walkJsFiles(dir, baseDir = dir, out = []) {
  for (const entry of readdirSync(dir, { withFileTypes: true })) {
    const full = join(dir, entry.name);
    if (entry.isDirectory()) {
      walkJsFiles(full, baseDir, out);
    } else if (entry.isFile() && entry.name.endsWith('.js')) {
      out.push(relative(baseDir, full).replaceAll('\\', '/'));
    }
  }
  return out;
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

async function main() {
  const checkBundle = process.argv.includes('--bundle');
  const files = walkSourceFiles(srcRoot);
  const errors = [];

  for (const absPath of files) {
    const relPath = relative(srcRoot, absPath).replaceAll('\\', '/');
    const content = readFileSync(absPath, 'utf8');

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

  let bundleSummary = '';
  if (checkBundle) {
    const distDir = join(pkgRoot, 'dist');
    const assetsDir = join(distDir, 'assets');
    if (!existsSync(assetsDir)) {
      errors.push('[bundle] missing dist/assets output; run build first');
    } else {
      const jsFiles = walkJsFiles(assetsDir);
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
        if (!existsSync(join(assetsDir, `${entryJs}.map`))) {
          errors.push(`[bundle] missing hidden sourcemap ${entryJs}.map under dist/assets`);
        }
        const buf = readFileSync(join(assetsDir, entryJs));
        const gzKb = gzipSync(buf).byteLength / 1024;
        if (gzKb > ENTRY_GZIP_BUDGET_KB) {
          errors.push(`[bundle] entry chunk ${entryJs} gzip size ${gzKb.toFixed(1)} KB exceeds ${ENTRY_GZIP_BUDGET_KB} KB`);
        }
      }

      const graph =
        loadCachedBundleModuleGraph(pkgRoot, distDir, jsFiles, files) ?? (await collectBundleModuleGraph(pkgRoot));
      const indexHtmlPath = join(distDir, 'index.html');
      if (existsSync(indexHtmlPath)) {
        const html = readFileSync(indexHtmlPath, 'utf8');
        for (const match of html.matchAll(/\/?(assets\/[^"'\s>]+\.js)/g)) {
          if (match[1]) {
            graph.htmlPreloadedAssets.add(match[1]);
          }
        }
      }

      const analysis = analyzeBundleModuleGraph(graph);
      errors.push(...analysis.errors);
      bundleSummary = `, verified ${analysis.chunkCount} chunks / ${analysis.moduleCount} moduleIds`;
    }
  }

  if (errors.length > 0) {
    console.error(`OSS web host architecture check failed (${errors.length} violation(s)):\n`);
    for (const err of errors) console.error(`  x ${err}`);
    process.exit(1);
  }

  console.log(
    `ok  OSS web host architecture${checkBundle ? ' & bundle' : ''} checks passed (${files.length} source files${bundleSummary})`,
  );
}

const isMain = process.argv[1] && import.meta.url === pathToFileURL(resolve(process.argv[1])).href;
if (isMain) {
  await main();
}
