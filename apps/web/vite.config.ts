import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { pathToFileURL } from 'node:url';
import { MEMOH_VITE_SOURCEMAP_BUILD_OPTIONS, createMemohSentryBundleDefines } from '@memoh/api-sdk/build-options';
import babel from '@rolldown/plugin-babel';
import tailwindcss from '@tailwindcss/vite';
import react, { reactCompilerPreset } from '@vitejs/plugin-react';
import { type Plugin, defineConfig, loadEnv } from 'vite';
import { createEmitBundleGraphPlugin } from './viteBundleGraph.ts';

const REPO_ROOT = resolve(import.meta.dirname, '../..');
const PORTAL_PARAGLIDE_DIR = resolve(import.meta.dirname, '../../packages/portal/src/paraglide');

function parsePort(raw: string | undefined, fallback: number): number {
  const parsed = Number(raw);
  return Number.isInteger(parsed) && parsed > 0 && parsed <= 65535 ? parsed : fallback;
}

function readWorktreePorts(env: Record<string, string>): { publicPort: string; webPort: number } {
  let filePublicPort: string | undefined;
  let fileWebPort: string | undefined;

  try {
    const raw = readFileSync(resolve(REPO_ROOT, '.worktree.env'), 'utf8');
    const get = (key: string) => raw.match(new RegExp(`^${key}=([^\\s#]+)`, 'm'))?.[1];
    filePublicPort = get('DEV_PUBLIC_PORT');
    fileWebPort = get('DEV_WEB_PORT');
  } catch {
    // Fall back to environment variables and standard default ports when .worktree.env is absent.
  }

  return {
    publicPort: env.DEV_PUBLIC_PORT || filePublicPort || '18080',
    webPort: parsePort(env.DEV_WEB_PORT || fileWebPort, 3000),
  };
}

function redirectLoopbackIPToLocalhost(port: number): Plugin {
  return {
    name: 'redirect-loopback-ip-to-localhost',
    apply: 'serve',
    configureServer(server) {
      server.middlewares.use((req, res, next) => {
        const host = req.headers.host ?? '';
        if (host === `127.0.0.1:${port}` || host === `[::1]:${port}`) {
          const rawUrl = req.url ?? '/';
          const safePath = rawUrl.startsWith('/') && !rawUrl.startsWith('//') ? rawUrl : '/';
          res.statusCode = 302;
          res.setHeader('Location', `http://localhost:${port}${safePath}`);
          res.end();
          return;
        }
        next();
      });
    },
  };
}

function verifyTranslationsPlugin(outdirs: readonly string[]): Plugin {
  return {
    name: 'memoh:verify-translations',
    apply: 'build',
    // Paraglide can emit empty modules when an inlang plugin fails to load.
    async generateBundle() {
      await Promise.all(
        outdirs.map(async (outdir) => {
          const runtime: unknown = await import(pathToFileURL(resolve(outdir, 'runtime.js')).href);
          const locales =
            typeof runtime === 'object' && runtime !== null && 'locales' in runtime ? runtime.locales : undefined;
          if (!Array.isArray(locales) || locales.length === 0) {
            throw new Error(`Paraglide runtime exported no locales in ${outdir}. Check the inlang plugins.`);
          }
          await Promise.all(
            locales.map(async (locale) => {
              if (typeof locale !== 'string' || locale.length === 0) {
                throw new Error(`Paraglide runtime exported an invalid locale in ${outdir}.`);
              }
              const messages: unknown = await import(pathToFileURL(resolve(outdir, 'messages', `${locale}.js`)).href);
              if (
                typeof messages !== 'object' ||
                messages === null ||
                !Object.values(messages).some((value) => typeof value === 'function')
              ) {
                throw new Error(
                  `Paraglide generated no translations for ${locale} in ${outdir}. Check the inlang plugins.`,
                );
              }
            }),
          );
        }),
      );
    },
  };
}

export default defineConfig(({ mode }) => {
  const env = loadEnv(mode, process.cwd(), '');
  const ports = readWorktreePorts(env);
  const publicTarget = env.PUBLIC_API_ORIGIN || `http://localhost:${ports.publicPort}`;
  const connectorTarget = env.CLIENT_CONNECTOR_ORIGIN || publicTarget;
  const proxy = {
    '^/memoh\\.workspace\\.v1\\.ProcessControlService/': { target: connectorTarget, changeOrigin: true },
    '^/memoh\\.workspace\\.v1\\.ToolService/Run(?:\\?|$)': { target: connectorTarget, changeOrigin: true },
    '^/memoh\\.workspace\\.link\\.v1\\.LinkService/': { target: connectorTarget, changeOrigin: true, ws: true },
    '^/memoh\\.agentsession\\.v1\\.AgentStreamService/': { target: connectorTarget, changeOrigin: true },
    '^/memoh\\.agentsession\\.v1\\.McpService/': { target: connectorTarget, changeOrigin: true },
    '^/memoh\\.': { target: publicTarget, changeOrigin: true },
    '/auth/': { target: publicTarget, changeOrigin: true },
    '/.well-known/': { target: publicTarget, changeOrigin: true },
    '/connect.sh': { target: publicTarget, changeOrigin: true },
    '/connect.ps1': { target: publicTarget, changeOrigin: true },
    '/downloads/': { target: publicTarget, changeOrigin: true },
  };

  return {
    plugins: [
      redirectLoopbackIPToLocalhost(ports.webPort),
      verifyTranslationsPlugin([PORTAL_PARAGLIDE_DIR]),
      createEmitBundleGraphPlugin(import.meta.dirname),
      react(),
      babel({ presets: [reactCompilerPreset()] }),
      tailwindcss(),
    ],
    define: { ...createMemohSentryBundleDefines({ release: env.SENTRY_RELEASE || env.VITE_APP_RELEASE }) },
    build: {
      ...MEMOH_VITE_SOURCEMAP_BUILD_OPTIONS,
      chunkSizeWarningLimit: 750,
      rollupOptions: {
        output: {
          manualChunks(id) {
            if (!id.includes('node_modules')) return undefined;
            if (id.includes('/@base-ui/')) return 'vendor-baseui';
            if (id.includes('/lucide-react/')) return 'vendor-icons';
            if (id.includes('/@bufbuild/') || id.includes('/@connectrpc/')) return 'vendor-connect';
            if (id.includes('/@tanstack/')) return 'vendor-tanstack';
            if (id.includes('/react-hook-form/') || id.includes('/@hookform/') || id.includes('/zod/')) {
              return 'vendor-forms';
            }
            if (id.includes('/zustand/')) return 'vendor-state';
            if (id.includes('/react-dom/') || id.includes('/react/') || id.includes('/scheduler/')) {
              return 'vendor-react';
            }
            return undefined;
          },
        },
      },
    },
    optimizeDeps: {
      // Include excluded local source-package entries (including isolated subpaths) in Vite's dep scan so all nested runtime
      // and CJS dependencies (e.g. Base UI's CJS use-sync-external-store/shim, streamdown/core's CJS extend/debug, qrcode, ConnectRPC)
      // are discovered and pre-bundled automatically with zero manual include lists.
      entries: [
        'index.html',
        '../../packages/ui/src/index.ts',
        '../../packages/ui/src/markdown/index.ts',
        '../../packages/portal/src/index.ts',
        '../../packages/api-sdk/src/index.ts',
      ],
      exclude: ['@memoh/api-sdk', '@memoh/ui', '@memoh/portal'],
    },
    resolve: {
      dedupe: [
        'react',
        'react-dom',
        'react/jsx-runtime',
        'react/jsx-dev-runtime',
        'react/compiler-runtime',
        '@tanstack/react-router',
        '@tanstack/react-query',
        'zustand',
        '@bufbuild/protobuf',
        '@connectrpc/connect',
      ],
    },
    server: {
      port: ports.webPort,
      strictPort: true,
      host: 'localhost',
      fs: { allow: [REPO_ROOT] },
      proxy,
    },
    preview: {
      port: ports.webPort + 1,
      strictPort: true,
      host: 'localhost',
      proxy,
    },
  };
});
