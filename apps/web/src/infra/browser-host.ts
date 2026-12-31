import {
  createDefaultRuntimeConfig,
  detectOsFamily,
  normalizeOrigin,
  parseSafeHttpUrl,
  type EditionId,
  type HostBridge,
  type HostNotificationPayload,
  type HostRuntimeConfig,
  type WsAuthMode,
} from '@memohai/core/host'
import { getWebEnv } from './env'

function readEditionFromEnv(): EditionId {
  const raw = import.meta.env.VITE_EDITION?.trim().toLowerCase()
  return raw === 'oss' ? 'oss' : 'cloud'
}

function readWsAuthModeFromEnv(rawValue: string | undefined, edition: EditionId): WsAuthMode {
  const raw = rawValue?.trim().toLowerCase()
  if (raw === 'cookie' || raw === 'ticket') return raw
  return edition === 'oss' ? 'cookie' : 'ticket'
}

function readBrowserOrigin(): string {
  if (typeof window === 'undefined' || !window.location) return ''
  return normalizeOrigin(window.location.origin || `${window.location.protocol}//${window.location.host}`)
}

const MAX_REMOTE_ICON_BYTES = 512 * 1024

async function fetchIconDataUrl(safeUrl: string): Promise<string> {
  if (typeof fetch !== 'function') return safeUrl
  try {
    const response = await fetch(safeUrl)
    if (!response.ok) return safeUrl
    const blob = await response.blob()
    const mime = blob.type.split(';')[0]?.trim() ?? ''
    if (!mime.startsWith('image/') || blob.size > MAX_REMOTE_ICON_BYTES) {
      return safeUrl
    }
    const bytes = new Uint8Array(await blob.arrayBuffer())
    let binary = ''
    for (const byte of bytes) {
      binary += String.fromCharCode(byte)
    }
    return `data:${mime};base64,${btoa(binary)}`
  } catch {
    return safeUrl
  }
}

export interface BrowserHostOptions {
  edition?: EditionId
  apiBaseUrl?: string
  platformApiBaseUrl?: string
  publicOrigin?: string
  wsAuthMode?: WsAuthMode
}

export function createBrowserHostBridge(options: BrowserHostOptions = {}): HostBridge {
  const env = getWebEnv()
  const edition = options.edition ?? readEditionFromEnv()
  const config: HostRuntimeConfig = createDefaultRuntimeConfig({
    edition,
    hostKind: 'browser',
    apiBaseUrl: options.apiBaseUrl ?? env.apiUrl ?? (edition === 'oss' ? '/api' : '/api/memoh'),
    platformApiBaseUrl: options.platformApiBaseUrl ?? env.platformApiUrl ?? '/api/v1',
    publicOrigin: options.publicOrigin ?? env.publicOrigin ?? readBrowserOrigin(),
    wsAuthMode: options.wsAuthMode ?? readWsAuthModeFromEnv(env.wsAuthMode, edition),
    requiresTeamScope: edition !== 'oss',
    osFamily: detectOsFamily(),
  })

  return {
    edition: config.edition,
    kind: 'browser',
    getRuntimeConfig: () => ({
      ...config,
      publicOrigin: config.publicOrigin || readBrowserOrigin(),
      capabilities: { ...config.capabilities },
    }),
    openExternal: async (url: string) => {
      const safeUrl = parseSafeHttpUrl(url)
      if (typeof window !== 'undefined') {
        window.open(safeUrl, '_blank', 'noopener,noreferrer')
      }
    },
    notify: async (payload: HostNotificationPayload, actions) => {
      if (actions?.signal.aborted || typeof Notification === 'undefined' || Notification.permission !== 'granted') {
        actions?.onClose()
        return
      }
      const notification = new Notification(payload.title, {
        body: payload.body,
        tag: payload.tag,
        silent: payload.silent,
      })
      if (!actions) return

      const detach = () => {
        notification.onclick = null
        notification.onclose = null
        actions.signal.removeEventListener('abort', close)
      }
      const close = () => {
        detach()
        notification.close()
      }
      actions.signal.addEventListener('abort', close, { once: true })
      notification.onclose = () => {
        detach()
        actions.onClose()
      }
      notification.onclick = () => {
        close()
        window.focus()
        actions.onClick()
      }
    },
    loadRemoteIcon: async (url: string) => {
      const safeUrl = parseSafeHttpUrl(url)
      return fetchIconDataUrl(safeUrl)
    },
    window: {
      isFullScreen: async () => typeof document !== 'undefined' && Boolean(document.fullscreenElement),
      onFullScreenChanged: (listener) => {
        if (typeof document === 'undefined') return () => {}
        const handleChange = () => {
          listener(Boolean(document.fullscreenElement))
        }
        document.addEventListener('fullscreenchange', handleChange)
        return () => {
          document.removeEventListener('fullscreenchange', handleChange)
        }
      },
      setIgnoreMenuShortcuts: async () => {},
      closeSelf: async () => {
        if (typeof window !== 'undefined') {
          window.close()
        }
      },
      setBadgeCount: async () => {},
      onNavigate: () => () => {},
    },
    shortcuts: {
      setMenuAccelerators: async () => {},
      onKeyboardCommand: () => () => {},
    },
  }
}

let activeHost: HostBridge | null = null

export function getBrowserHost(): HostBridge {
  if (!activeHost) {
    activeHost = createBrowserHostBridge()
  }
  return activeHost
}

export function setBrowserHost(host: HostBridge): void {
  activeHost = host
}

export * from './browser-actions'
