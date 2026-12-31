import { defineConfig, type Plugin, type PreviewServer, type ViteDevServer } from 'vite'
import react, { reactCompilerPreset } from '@vitejs/plugin-react'
import babel from '@rolldown/plugin-babel'
import tailwindcss from '@tailwindcss/vite'
import { createRequire } from 'node:module'
import { existsSync, readFileSync } from 'node:fs'
import { resolve } from 'node:path'
import { fileURLToPath } from 'node:url'
import { webBuildPlugins } from './vite.shared.mjs'
import { generateUiTargets, normalizeCatalogOrigin } from '../../scripts/generate-ui-targets.mjs'

function uiTargetCatalog(): Plugin {
  let edition: string
  let configuredOrigin: string | undefined
  function catalog(publicOrigin = configuredOrigin) {
    const result = generateUiTargets({ edition, publicOrigin })
    if (!result.ok || !result.json || !result.markdown) {
      throw new Error(`Invalid UI targets\n${result.errors.join('\n')}`)
    }
    return { 'ui-targets.json': result.json, 'ui-targets.md': result.markdown }
  }

  function serve(server: ViteDevServer | PreviewServer, preview: boolean) {
    server.middlewares.use((req, res, next) => {
      const name = req.url?.split('?')[0]?.slice(1)
      if ((req.method !== 'GET' && req.method !== 'HEAD')
        || (name !== 'ui-targets.json' && name !== 'ui-targets.md')) return next()
      // A workspace can fetch via a private gateway. Use the browser-facing
      // server URL, never the arbitrary Host supplied by that request.
      const local = server.resolvedUrls?.local[0]
      const origin = configuredOrigin || (local && new URL(local).origin)
      if (!origin) throw new Error('Set VITE_PUBLIC_ORIGIN for this Web deployment')
      // Preview must exercise the emitted files, even if source has changed.
      const file = resolve(server.config.root, server.config.build.outDir, name)
      if (preview && !existsSync(file)) {
        res.statusCode = 404
        res.end()
        return
      }
      const body = preview
        ? readFileSync(file, 'utf8')
            .replace(/(["`])\/\?target=/g, (_, quote) => `${quote}${origin}/?target=`)
        : catalog(origin)[name]
      const type = name.endsWith('.md') ? 'text/markdown' : 'application/json'
      res.setHeader('Content-Type', `${type}; charset=utf-8`)
      res.setHeader('Cache-Control', 'no-cache')
      res.end(req.method === 'HEAD' ? undefined : body)
    })
  }

  return {
    name: 'memoh:ui-targets',
    configResolved(config) {
      edition = config.env.VITE_EDITION
      configuredOrigin = normalizeCatalogOrigin(config.env.VITE_PUBLIC_ORIGIN)
    },
    configureServer(server) {
      serve(server, false)
    },
    configurePreviewServer(server) {
      serve(server, true)
    },
    generateBundle() {
      for (const [fileName, source] of Object.entries(catalog())) {
        this.emitFile({ type: 'asset', fileName, source })
      }
    },
  }
}

// https://vite.dev/config/
export default defineConfig(({ command }) => {
  const require = createRequire(import.meta.url)
  const defaultPort = 8082
  const defaultHost = '127.0.0.1'
  const defaultApiBaseUrl = process.env.VITE_API_URL ?? 'http://localhost:8080'
  const configuredProxyTarget = process.env.MEMOH_WEB_PROXY_TARGET?.trim()
  const configuredChannelProxyTarget = process.env.MEMOH_CHANNEL_PROXY_TARGET?.trim()
  const configuredPath = process.env.MEMOH_CONFIG_PATH?.trim() || process.env.CONFIG_PATH?.trim()
  const configPath = configuredPath && configuredPath.length > 0 ? configuredPath : '../../config.toml'

  let port = defaultPort
  let host = defaultHost
  let baseUrl = configuredProxyTarget || defaultApiBaseUrl

  if (command !== 'build') {
    try {
      const { loadConfig, getBaseUrl } = require('@memohai/config') as {
        loadConfig: (path: string) => {
          web?: { port?: number; host?: string }
        }
        getBaseUrl: (config: unknown) => string
      }
      let config
      try {
        config = loadConfig(configPath)
      } catch {
        config = loadConfig('../../conf/app.local.toml')
      }
      port = config.web?.port ?? defaultPort
      host = config.web?.host ?? defaultHost
      baseUrl = configuredProxyTarget || getBaseUrl(config)
    } catch {
      // Fall back to env/default values when config.toml is unavailable.
    }
  }

  function readCliPort(argv: readonly string[]): number | undefined {
    for (let i = 0; i < argv.length; i += 1) {
      const arg = argv[i]
      if (arg === '--port' || arg === '-p') {
        const next = Number(argv[i + 1])
        if (Number.isInteger(next) && next > 0) return next
      } else if (arg.startsWith('--port=')) {
        const next = Number(arg.slice('--port='.length))
        if (Number.isInteger(next) && next > 0) return next
      }
    }
    return undefined
  }

  function isBrowserProxyHost(value: string | undefined): boolean {
    const hostname = (value ?? '').split(':')[0]?.toLowerCase() ?? ''
    return hostname.includes('.browser.')
  }

  const browserHostProxy = {
    target: baseUrl,
    changeOrigin: false,
    ws: true,
    xfwd: true,
    bypass(req: { headers: { host?: string }; url?: string }) {
      return isBrowserProxyHost(req.headers.host) ? undefined : req.url
    },
  }

  const apiProxy = {
    target: baseUrl,
    // BFF validates Origin vs Host strictly; keep the browser Host header intact.
    changeOrigin: false,
    ws: true,
    xfwd: true,
  }

  const channelProxy = {
    target: configuredChannelProxyTarget || baseUrl,
    changeOrigin: true,
    ws: true,
    xfwd: true,
  }

  const channelApiProxy = {
    ...channelProxy,
    rewrite: (path: string) => path.replace(/^\/api/, ''),
  }

  const proxy = {
    '^/memoh\\.workspace\\.v1\\.ProcessControlService/': { target: baseUrl, changeOrigin: true },
    '^/memoh\\.workspace\\.v1\\.ToolService/Run(?:\\?|$)': { target: baseUrl, changeOrigin: true },
    '^/memoh\\.workspace\\.link\\.v1\\.LinkService/': { target: baseUrl, changeOrigin: true, ws: true },
    '^/memoh\\.agentsession\\.v1\\.AgentStreamService/': { target: baseUrl, changeOrigin: true },
    '^/memoh\\.agentsession\\.v1\\.McpService/': { target: baseUrl, changeOrigin: true },
    '^/memoh[.]': { target: baseUrl, changeOrigin: true },
    '/auth/': { target: baseUrl, changeOrigin: true },
    '/.well-known/': { target: baseUrl, changeOrigin: true },
    '^/api/bots/[^/]+/channel/weixin/qr/(start|poll)$': channelApiProxy,
    '/api': apiProxy,
    '/w': {
      target: baseUrl,
      changeOrigin: true,
      ws: true,
    },
    '/channels': channelProxy,
    '/': browserHostProxy,
  }

  const cliPort = command === 'serve' ? readCliPort(process.argv) : undefined
  const cacheDir =
    command === 'serve' && cliPort !== undefined && cliPort !== port
      ? `node_modules/.vite-${cliPort}`
      : undefined

  return {
    ...(cacheDir ? { cacheDir } : {}),
    build: {
      sourcemap: process.env.MEMOH_WEB_SOURCEMAPS === '1' ? 'hidden' : false,
    },
    plugins: [
      uiTargetCatalog(),
      ...webBuildPlugins(fileURLToPath(new URL('.', import.meta.url)), command),
      react(),
      babel({
        presets: [reactCompilerPreset()],
      }),
      tailwindcss(),
    ],
    optimizeDeps: {
      include: [
        'react',
        'react-dom',
        'react-dom/client',
        'react/jsx-runtime',
        'react/jsx-dev-runtime',
        'react/compiler-runtime',
        '@tanstack/react-router',
        '@tanstack/react-query',
        '@tanstack/react-virtual',
        '@memohai/ui > @base-ui/react/alert-dialog',
        '@memohai/ui > @base-ui/react/button',
        '@memohai/ui > @base-ui/react/context-menu',
        '@memohai/ui > @base-ui/react/dialog',
        '@memohai/ui > @base-ui/react/input',
        '@memohai/ui > @base-ui/react/menu',
        '@memohai/ui > @base-ui/react/popover',
        '@memohai/ui > @base-ui/react/scroll-area',
        '@memohai/ui > @base-ui/react/select',
        '@memohai/ui > @base-ui/react/separator',
        '@memohai/ui > @base-ui/react/switch',
        '@memohai/ui > @base-ui/react/tooltip',
        'lucide-react',
        'sonner',
        'zustand',
        'zod',
        'clsx',
        'tailwind-merge',
        'class-variance-authority',
        'streamdown',
        '@streamdown/cjk',
        '@streamdown/code',
        '@streamdown/math',
        '@streamdown/mermaid',
        '@json-render/core',
        '@xterm/xterm',
        '@xterm/addon-fit',
        '@xterm/addon-web-links',
        '@novnc/novnc',
        'monaco-editor',
        'docx-preview',
      ],
    },
    server: {
      port,
      host,
      hmr: {
        overlay: false,
      },
      proxy,
    },
    preview: {
      port,
      host: '0.0.0.0',
      proxy,
      allowedHosts: true,
    },
    resolve: {
      dedupe: [
        'react',
        'react-dom',
        'react/jsx-runtime',
        'react/jsx-dev-runtime',
        'react/compiler-runtime',
      ],
      alias: {
        '@': fileURLToPath(new URL('./src', import.meta.url)),
      },
    },
  }
})
