import { createHash } from 'node:crypto';
import { mkdirSync, writeFileSync } from 'node:fs';
import { dirname, resolve } from 'node:path';

interface BundleChunkMeta {
  readonly fileName: string;
  readonly name: string;
  readonly isEntry: boolean;
  readonly isDynamicEntry: boolean;
  readonly facadeModuleId: string | null;
  readonly imports: readonly string[];
  readonly dynamicImports: readonly string[];
  readonly moduleIds: readonly string[];
  readonly byteLength: number;
}

interface BundleOutputChunkLike {
  readonly type: 'chunk';
  readonly fileName: string;
  readonly name: string;
  readonly isEntry?: boolean;
  readonly isDynamicEntry?: boolean;
  readonly facadeModuleId?: string | null;
  readonly imports?: readonly string[];
  readonly dynamicImports?: readonly string[];
  readonly moduleIds?: readonly string[];
  readonly modules?: Readonly<Record<string, unknown>>;
  readonly code: string;
}

interface BundleOutputAssetLike {
  readonly type: 'asset';
  readonly fileName: string;
  readonly source: string | Uint8Array;
}

interface ResolvedBuildConfigLike {
  readonly root: string;
  readonly mode: string;
  readonly build: {
    readonly ssr?: boolean | string;
    readonly write?: boolean;
    readonly outDir: string;
  };
}

export interface EmitBundleGraphPlugin {
  readonly name: string;
  readonly apply: 'build';
  readonly enforce: 'post';
  configResolved(config: ResolvedBuildConfigLike): void;
  writeBundle(_options: unknown, bundle: Readonly<Record<string, BundleOutputChunkLike | BundleOutputAssetLike>>): void;
}

/**
 * Emits the Rollup chunk and module-ID graph to `node_modules/.cache/memoh-bundle-graph.json`
 * after client production builds write `dist/` (never inside `dist/`) so `check-architecture.mjs --bundle`
 * can verify the exact built bundle without running a second Vite build.
 * Structurally typed to avoid importing `vite` across pnpm workspace boundaries.
 */
export function createEmitBundleGraphPlugin(pkgRoot: string): EmitBundleGraphPlugin {
  const outPath = resolve(pkgRoot, 'node_modules/.cache/memoh-bundle-graph.json');
  const expectedDistDir = resolve(pkgRoot, 'dist');
  let shouldEmit = false;

  return {
    name: 'memoh:emit-bundle-graph',
    apply: 'build',
    enforce: 'post',
    configResolved(config) {
      shouldEmit =
        config.mode === 'production' &&
        !config.build.ssr &&
        config.build.write !== false &&
        resolve(config.root, config.build.outDir) === expectedDistDir;
    },
    writeBundle(_options, bundle) {
      if (!shouldEmit) return;
      const chunks: BundleChunkMeta[] = [];
      const htmlPreloadedAssets: string[] = [];
      let indexHtmlSha256 = '';

      for (const item of Object.values(bundle)) {
        if (item.type === 'chunk') {
          const moduleIds =
            Array.isArray(item.moduleIds) && item.moduleIds.length > 0
              ? [...item.moduleIds]
              : Object.keys(item.modules ?? {});
          chunks.push({
            fileName: item.fileName,
            name: item.name,
            isEntry: Boolean(item.isEntry),
            isDynamicEntry: Boolean(item.isDynamicEntry),
            facadeModuleId: item.facadeModuleId ?? null,
            imports: [...(item.imports ?? [])],
            dynamicImports: [...(item.dynamicImports ?? [])],
            moduleIds,
            byteLength: Buffer.byteLength(item.code, 'utf8'),
          });
        } else if (item.type === 'asset' && item.fileName === 'index.html' && typeof item.source === 'string') {
          indexHtmlSha256 = createHash('sha256').update(item.source, 'utf8').digest('hex');
          for (const match of item.source.matchAll(/\/?(assets\/[^"'\s>]+\.js)/g)) {
            if (match[1]) htmlPreloadedAssets.push(match[1]);
          }
        }
      }

      mkdirSync(dirname(outPath), { recursive: true });
      writeFileSync(outPath, JSON.stringify({ chunks, htmlPreloadedAssets, indexHtmlSha256 }));
    },
  };
}
