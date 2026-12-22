import { defineConfig, externalizeDepsPlugin } from 'electron-vite'
import react, { reactCompilerPreset } from '@vitejs/plugin-react'
import babel from '@rolldown/plugin-babel'
import tailwindcss from '@tailwindcss/vite'
import { createRequire } from 'node:module'
import { fileURLToPath } from 'node:url'
import { resolve } from 'node:path'
import { webBuildPlugins } from '../web/vite.shared.mjs'

const require = createRequire(import.meta.url)

const defaultPort = 8082
const defaultHost = '127.0.0.1'
const defaultApiBaseUrl = process.env.MEMOH_DESKTOP_BASE_URL || process.env.MEMOH_WEB_PROXY_TARGET || process.env.VITE_API_URL || 'http://localhost:18082'

function isBrowserProxyHost(value: string | undefined): boolean {
  const hostname = (value ?? '').split(':')[0]?.toLowerCase() ?? ''
  return hostname.includes('.browser.')
}

function isLoopbackBaseUrl(rawUrl: string): boolean {
  try {
    const hostname = new URL(rawUrl).hostname.replace(/^\[|\]$/g, '').toLowerCase()
    return hostname === 'localhost' || hostname === '::1' || /^127(?:\.\d{1,3}){3}$/.test(hostname)
  } catch {
    return true
  }
}

function resolveProxyTarget(command: 'build' | 'serve'): { port: number; host: string; baseUrl: string } {
  const configuredProxyTarget = process.env.MEMOH_WEB_PROXY_TARGET?.trim()
  const configuredPath = process.env.MEMOH_CONFIG_PATH?.trim() || process.env.CONFIG_PATH?.trim()
  const configPath = configuredPath && configuredPath.length > 0 ? configuredPath : '../../config.toml'

  let port = defaultPort
  let host = defaultHost
  const baseUrl = defaultApiBaseUrl.replace(/\/+$/, '').replace(/\/api$/, '')

  const shouldReadConfig = command !== 'build' && (Boolean(configuredProxyTarget) || Boolean(configuredPath))

  if (shouldReadConfig) {
    try {
      const { loadConfig } = require('@memohai/config') as {
        loadConfig: (path: string) => { web?: { port?: number; host?: string } }
      }
      let config
      try {
        config = loadConfig(configPath)
      } catch {
        config = loadConfig('../../conf/app.docker.toml')
      }
      port = config.web?.port ?? defaultPort
      host = config.web?.host ?? defaultHost
    } catch {
      // Fall back to env/default values when config.toml is unavailable.
    }
  }

  return { port, host, baseUrl }
}

export default defineConfig(({ command }) => {
  const { port, host, baseUrl } = resolveProxyTarget(command)
  const bundledMainDeps = ['@electron-toolkit/utils', '@memohai/core']
  const desktopBaseUrl = process.env.MEMOH_DESKTOP_BASE_URL?.trim() ?? ''
  const desktopAppId = process.env.MEMOH_DESKTOP_APP_ID?.trim() ?? ''
  const updateBaseUrl = process.env.MEMOH_DESKTOP_UPDATE_BASE_URL?.trim() ?? ''

  return {
    main: {
      build: {
        // Use build.lib.entry rather than rollupOptions.input so Vite 8's
        // compat merge does not overwrite externalizeDepsPlugin's externals.
        lib: {
          entry: {
            index: resolve(__dirname, 'src/main/index.ts'),
            'runtime-worker': resolve(__dirname, 'src/main/runtime-worker.ts'),
          },
        },
      },
      define: {
        // Keep MEMOH_DESKTOP_BASE_URL available as a real process environment
        // variable at launch. The compiled default uses a distinct key so a
        // production app can still be redirected to a local QA deployment.
        'process.env.MEMOH_DESKTOP_BUILD_BASE_URL': JSON.stringify(desktopBaseUrl),
        'process.env.MEMOH_DESKTOP_APP_ID': JSON.stringify(desktopAppId),
        'process.env.MEMOH_DESKTOP_UPDATE_BASE_URL': JSON.stringify(updateBaseUrl),
      },
      plugins: [externalizeDepsPlugin({ exclude: bundledMainDeps })],
    },
    preload: {
      plugins: [externalizeDepsPlugin({ exclude: bundledMainDeps })],
    },
    renderer: {
      root: resolve(__dirname, 'src/renderer'),
      // Reuse apps/web/public so absolute-path assets (e.g. /logo.svg) resolve
      // when web modules are imported directly from the desktop renderer.
      publicDir: resolve(__dirname, '../web/public'),
      plugins: [
        ...webBuildPlugins(resolve(__dirname, '../web')),
        react(),
        babel({
          presets: [reactCompilerPreset()],
        }),
        tailwindcss(),
      ],
      resolve: {
        dedupe: [
          'react',
          'react-dom',
          'react/jsx-runtime',
          'react/jsx-dev-runtime',
          'react/compiler-runtime',
          '@tanstack/react-query',
          '@tanstack/react-router',
        ],
        alias: {
          '@renderer': fileURLToPath(new URL('./src/renderer/src', import.meta.url)),
          // Match apps/web/vite.config.ts aliases so imported web modules resolve cleanly.
          '@': fileURLToPath(new URL('../web/src', import.meta.url)),
          '#': fileURLToPath(new URL('../../packages/ui/src', import.meta.url)),
        },
      },
      optimizeDeps: {
        entries: [
          'src/renderer/src/main.tsx',
        ],
        include: [
          'react',
          'react-dom',
          'react-dom/client',
          'react/jsx-runtime',
          'react/jsx-dev-runtime',
          'react/compiler-runtime',
          '@tanstack/react-router',
          '@tanstack/react-query',
          'lucide-react',
          'sonner',
        ],
      },
      build: {
        rollupOptions: {
          input: {
            index: resolve(__dirname, 'src/renderer/index.html'),
          },
        },
      },
      server: {
        port,
        host,
        hmr: {
          overlay: false,
        },
        proxy: {
          '^/api/bots/[^/]+/channel/weixin/qr/(start|poll)$': {
            target: process.env.MEMOH_CHANNEL_PROXY_TARGET?.trim() || baseUrl,
            changeOrigin: true,
            ws: true,
            xfwd: true,
            rewrite: (path: string) => process.env.MEMOH_CHANNEL_PROXY_TARGET?.trim() ? path.replace(/^\/api/, '') : path,
          },
          '/api': {
            target: baseUrl,
            changeOrigin: !isLoopbackBaseUrl(baseUrl),
            ws: true,
            xfwd: true,
          },
          '/w': {
            target: baseUrl,
            changeOrigin: true,
            ws: true,
          },
          '/channels': {
            target: process.env.MEMOH_CHANNEL_PROXY_TARGET?.trim() || baseUrl,
            changeOrigin: true,
            ws: true,
            xfwd: true,
          },
          '/': {
            target: baseUrl,
            changeOrigin: false,
            ws: true,
            xfwd: true,
            bypass(req: { headers: { host?: string }; url?: string }) {
              return isBrowserProxyHost(req.headers.host) ? undefined : req.url
            },
          },
        },
      },
    },
  }
})
