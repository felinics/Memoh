import { createHash } from 'node:crypto';
import { existsSync, readFileSync, statSync } from 'node:fs';
import { join } from 'node:path';

/**
 * Loads the cached Rollup module graph emitted by `viteBundleGraph.ts` when it strictly matches
 * the current `dist/` output and is not older than any scanned source file; returns null otherwise.
 */
export function loadCachedBundleModuleGraph(appRoot, distDir, distJsFiles, sourceFiles) {
  const cachePath = join(appRoot, 'node_modules', '.cache', 'memoh-bundle-graph.json');
  if (!existsSync(cachePath)) return null;
  try {
    const cacheMtimeMs = statSync(cachePath).mtimeMs;
    for (const srcFile of sourceFiles) {
      if (statSync(srcFile).mtimeMs > cacheMtimeMs) return null;
    }

    const parsed = JSON.parse(readFileSync(cachePath, 'utf8'));
    if (
      !parsed ||
      !Array.isArray(parsed.chunks) ||
      !Array.isArray(parsed.htmlPreloadedAssets) ||
      typeof parsed.indexHtmlSha256 !== 'string'
    ) {
      return null;
    }

    const indexHtmlPath = join(distDir, 'index.html');
    if (existsSync(indexHtmlPath)) {
      const actualHtmlSha = createHash('sha256').update(readFileSync(indexHtmlPath)).digest('hex');
      if (parsed.indexHtmlSha256 !== actualHtmlSha) return null;
    } else if (parsed.indexHtmlSha256 !== '') {
      return null;
    }

    const assetsDir = join(distDir, 'assets');
    const expectedFiles = distJsFiles.map((f) => `assets/${f}`).toSorted();
    const cachedByFile = new Map();
    for (const chunk of parsed.chunks) {
      if (typeof chunk?.fileName !== 'string' || typeof chunk?.byteLength !== 'number') return null;
      cachedByFile.set(chunk.fileName, chunk);
    }
    const cachedFiles = [...cachedByFile.keys()].toSorted();
    if (expectedFiles.length !== cachedFiles.length) return null;

    for (let i = 0; i < expectedFiles.length; i += 1) {
      const expected = expectedFiles[i];
      if (expected !== cachedFiles[i]) return null;
      const relAsset = expected.slice('assets/'.length);
      const actualSize = statSync(join(assetsDir, relAsset)).size;
      if (cachedByFile.get(expected).byteLength !== actualSize) return null;
    }

    return { chunks: cachedByFile, htmlPreloadedAssets: new Set(parsed.htmlPreloadedAssets) };
  } catch {
    return null;
  }
}
