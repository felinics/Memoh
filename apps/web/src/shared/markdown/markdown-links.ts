import { isValidTargetKey } from '@memohai/core/targets'
import { getPublicOrigin, sdkApiUrl } from '@/data'
import { normalizeRouteHandle } from '@/shared/routing/bot-route'

export interface ParsedLocalhostAddress {
  readonly port: number
  readonly path: string
  readonly display: string
}

export type MarkdownLinkTarget =
  | { readonly kind: 'file'; readonly path: string }
  | { readonly kind: 'browser'; readonly address: string; readonly href: string }
  | { readonly kind: 'external'; readonly href: string }
  | { readonly kind: 'native'; readonly href: string }

export type MarkdownImageResolution =
  | { readonly kind: 'image'; readonly url: string; readonly workspacePath?: string }
  | { readonly kind: 'workspace-link'; readonly workspacePath: string }
  | { readonly kind: 'error' }

const BOT_MEDIA_PATH_RE = /^\/bots\/([0-9a-f-]+)\/media\/([0-9a-f]{64})(?:[?#].*)?$/i
const SCHEME_PREFIX_RE = /^[a-z][a-z\d+.-]*:/i
const PORT_IN_URL_RE = /^[a-z][a-z\d+.-]*:\/\/(?:\[[^\]]+\]|[^/:?#]+):(\d+)/i
const CONTROL_CHAR_RE = /[\u0000-\u001f\u007f]/
const SAFE_DATA_IMAGE_RE = /^data:image\/[a-z0-9.+-]+(?:;[^,]*)?,/i

// Only assistant Markdown uses this bridge. Ordinary file paths and web
// previews retain their own query strings and never select a different Bot.
export function parseAssistantTarget(href: string | undefined) {
  if (!href?.includes('target=')) return null
  // Only an explicit /@handle pins a Bot. Generic links use the receiving view's context.
  let handle: string | undefined
  let key: string
  if (href.startsWith('#target=')) {
    key = href.slice('#target='.length)
  } else {
    if (!/^https?:\/\//i.test(href)) return null
    let url: URL
    try {
      url = new URL(href)
      if (url.origin !== new URL(getPublicOrigin()).origin) return null
    } catch {
      return null
    }
    if (url.username || url.password || url.hash || !url.search.startsWith('?target=')) return null
    if (url.pathname.startsWith('/@')) {
      handle = normalizeRouteHandle(url.pathname.slice(2))
      if (!handle || handle.includes('/') || handle.includes('\\')) return null
    } else if (url.pathname !== '/') {
      return null
    }
    key = url.search.slice('?target='.length)
  }
  return { handle, key: isValidTargetKey(key) ? key : null }
}

export function parseLocalhostHref(raw: string | null | undefined): ParsedLocalhostAddress | null {
  const trimmed = (raw ?? '').trim()
  if (!trimmed) return null

  let candidate = trimmed
  if (/^:\d+($|[/?#])/.test(candidate)) {
    candidate = `localhost${candidate}`
  } else if (/^\d+\/?(?:[?#]|$)/.test(candidate)) {
    // A numeric directory is ambiguous. Require :port or a host before a path.
    candidate = `localhost:${candidate}`
  }
  if (!/^https?:\/\//i.test(candidate)) {
    candidate = `http://${candidate}`
  }

  // Read the explicit port before URL normalizes :80 and :443 away.
  const portMatch = PORT_IN_URL_RE.exec(candidate)
  if (!portMatch) return null
  const port = Number.parseInt(portMatch[1]!, 10)
  if (!Number.isInteger(port) || port < 1 || port > 65535) return null

  let parsed: URL
  try {
    parsed = new URL(candidate)
  } catch {
    return null
  }

  if (parsed.username || parsed.password) return null
  const hostname = parsed.hostname.toLowerCase()
  if (hostname !== 'localhost' && hostname !== '127.0.0.1' && hostname !== '[::1]') {
    return null
  }

  const path = `${parsed.pathname || '/'}${parsed.search}${parsed.hash}`
  return {
    port,
    path,
    display: `localhost:${port}${path}`,
  }
}

export function isBareDomainAutolink(label: string, href: string): boolean {
  const text = label.trim()
  if (!text || !/^http:\/\//i.test(href) || /^www\./i.test(text)) return false
  try {
    return new URL(`http://${text}`).href === new URL(href).href
  } catch {
    return false
  }
}

function decodeCleanPath(rawPath: string): string | null {
  const withoutSuffix = rawPath.split(/[?#]/, 1)[0] ?? ''
  if (!withoutSuffix || withoutSuffix.includes('\\')) return null
  try {
    const decoded = decodeURIComponent(withoutSuffix)
    if (!decoded || CONTROL_CHAR_RE.test(decoded)) return null
    return decoded
  } catch {
    return null
  }
}

export function classifyMarkdownLink(
  rawHref: string | undefined,
  label?: string,
): MarkdownLinkTarget | null {
  const value = (rawHref ?? '').trim()
  if (!value || CONTROL_CHAR_RE.test(value) || value.includes('\\')) return null
  if (label !== undefined && isBareDomainAutolink(label, value)) return null

  if (value.startsWith('#') || /^mailto:/i.test(value)) {
    return { kind: 'native', href: value }
  }

  // The workspace resolves ./ paths from its root, not the current chat URL.
  const workspacePath = value.startsWith('./') ? value.slice(1) : value
  if (workspacePath.startsWith('/') && !workspacePath.startsWith('//')) {
    const path = decodeCleanPath(workspacePath)
    return path ? { kind: 'file', path } : null
  }

  const local = parseLocalhostHref(value)
  if (local) {
    return { kind: 'browser', address: local.display, href: value }
  }

  if (/^https?:\/\//i.test(value) || value.startsWith('//')) {
    try {
      const parsed = new URL(value, 'https://example.invalid')
      // A loopback address without a usable workspace port must never
      // fall through to the browser on the user's computer.
      if (['localhost', 'localhost.', '127.0.0.1', '[::1]'].includes(parsed.hostname)) return null
      if (parsed.protocol === 'http:' || parsed.protocol === 'https:') {
        return { kind: 'external', href: value }
      }
    } catch {
      return null
    }
    return null
  }

  return null
}

export function resolveMarkdownImageSource(
  rawSrc: string | undefined,
  options: { botId?: string; teamId?: string } = {},
): MarkdownImageResolution {
  const value = (rawSrc ?? '').trim()
  if (!value || value.startsWith('memoh-media-error:')) {
    return { kind: 'error' }
  }

  const botMediaMatch = BOT_MEDIA_PATH_RE.exec(value)
  if (botMediaMatch) {
    const query: Record<string, unknown> = {}
    const teamId = options.teamId?.trim()
    if (teamId) query.team_id = teamId
    return {
      kind: 'image',
      url: sdkApiUrl({
        subresource: true,
        url: '/bots/{bot_id}/media/{content_hash}',
        path: {
          bot_id: botMediaMatch[1]!,
          content_hash: botMediaMatch[2]!,
        },
        query,
      }),
    }
  }

  if (/^https?:\/\//i.test(value) || value.startsWith('//') || value.startsWith('blob:') || SAFE_DATA_IMAGE_RE.test(value)) {
    return { kind: 'image', url: value }
  }

  // Workspace absolute path (/workspace/..., /data/..., /...) or relative path without scheme
  if ((value.startsWith('/') && !value.startsWith('//')) || !SCHEME_PREFIX_RE.test(value)) {
    const workspacePath = decodeCleanPath(value)
    if (!workspacePath) return { kind: 'error' }

    const botId = options.botId?.trim()
    if (botId) {
      const query: Record<string, unknown> = { path: workspacePath }
      const teamId = options.teamId?.trim()
      if (teamId) query.team_id = teamId
      return {
        kind: 'image',
        url: sdkApiUrl({
          subresource: true,
          url: '/bots/{bot_id}/container/fs/download',
          path: { bot_id: botId },
          query,
        }),
        workspacePath,
      }
    }
    return { kind: 'workspace-link', workspacePath }
  }

  return { kind: 'error' }
}
