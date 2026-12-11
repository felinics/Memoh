import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { MEMOH_SENTRY_BUNDLE_DEFINES, MEMOH_VITE_SOURCEMAP_BUILD_OPTIONS } from '@memoh/api-sdk/build-options';
import tailwindcss from '@tailwindcss/vite';
import react from '@vitejs/plugin-react';
import { defineConfig, loadEnv } from 'vite';

const WORKSPACE_ROOT = resolve(import.meta.dirname, '../..');
const OSS_ROOT = resolve(WORKSPACE_ROOT, '..');

function parsePort(raw: string | undefined, fallback: number): number {
  const parsed = Number(raw);
  return Number.isInteger(parsed) && parsed > 0 && parsed <= 65535 ? parsed : fallback;
}

function readWorktreePorts(env: Record<string, string>): { publicPort: string; webPort: number } {
  let filePublicPort: string | undefined;
  let fileWebPort: string | undefined;

  for (const envPath of [resolve(OSS_ROOT, '.worktree.env'), resolve(WORKSPACE_ROOT, '.worktree.env')]) {
    try {
      const raw = readFileSync(envPath, 'utf8');
      const get = (key: string) => raw.match(new RegExp(`^${key}=([^\\s#]+)`, 'm'))?.[1];
      filePublicPort ??= get('DEV_PUBLIC_PORT');
      fileWebPort ??= get('DEV_WEB_PORT');
      break;
    } catch {
      // Fall back to environment variables and standard default ports when .worktree.env is absent.
    }
  }

  return {
    publicPort: env.DEV_PUBLIC_PORT || filePublicPort || '18080',
    webPort: parsePort(env.DEV_WEB_PORT || fileWebPort, 3000),
  };
}

export default defineConfig(({ mode }) => {
  const env = loadEnv(mode, process.cwd(), '');
  const ports = readWorktreePorts(env);
  const publicTarget = env.PUBLIC_API_ORIGIN || `http://localhost:${ports.publicPort}`;
  const proxy = {
    '^/memoh\\.': { target: publicTarget, changeOrigin: true },
    '/auth/': { target: publicTarget, changeOrigin: true },
  };

  return {
    plugins: [react(), tailwindcss()],
    define: { ...MEMOH_SENTRY_BUNDLE_DEFINES },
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
            if (id.includes('/react-router')) return 'vendor-router';
            if (id.includes('/react-dom/') || id.includes('/react/') || id.includes('/scheduler/')) {
              return 'vendor-react';
            }
            return undefined;
          },
        },
      },
    },
    optimizeDeps: {
      exclude: ['@memoh/api-sdk', '@memoh/portal'],
    },
    resolve: {
      dedupe: [
        'react',
        'react-dom',
        'react-router',
        '@tanstack/react-query',
        '@bufbuild/protobuf',
        '@connectrpc/connect',
      ],
    },
    server: {
      port: ports.webPort,
      strictPort: true,
      host: 'localhost',
      fs: { allow: [WORKSPACE_ROOT] },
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
