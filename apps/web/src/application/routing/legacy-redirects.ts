import type { LegacyRedirectLocation, LegacyRedirectRule } from '@/editions/types'
import { DEFAULT_BOT_SETTINGS_SECTION } from '@/modules/bots/settings/types'
import { PROVIDER_SCOPES, buildProvidersSubpath, type ProviderScopeTab } from '@/pages/settings/providers/provider-scopes'
import { buildSettingsHash, formatBotHandle, normalizeRoutePath } from '@/shared/routing'

const LEGACY_PROVIDER_TABS: Readonly<Record<string, ProviderScopeTab>> = {
  voice: 'voice',
  speech: 'voice',
  transcription: 'voice',
  video: 'video',
  'web-search': 'web-search',
}

function safeDecodeSegment(segment: string): string {
  try {
    return decodeURIComponent(segment)
  } catch {
    return segment
  }
}

function parseSearchParams(search: string): URLSearchParams {
  return new URLSearchParams(search.startsWith('?') ? search.slice(1) : search)
}

function serializeSearchParams(params: URLSearchParams): string {
  const qs = params.toString()
  return qs ? `?${qs}` : ''
}

function appendQueryBeforeHash(basePath: string, search: string, hash: string): string {
  const normalizedSearch = search && !search.startsWith('?') ? `?${search}` : search
  const normalizedHash = hash && !hash.startsWith('#') ? `#${hash}` : hash
  return `${basePath}${normalizedSearch}${normalizedHash}`
}

function normalizeSupermarketSubpath(rawSegments: readonly string[]): string[] {
  const decoded = rawSegments.map(safeDecodeSegment).filter(Boolean)
  if (decoded.length === 0) return []
  const first = decoded[0]!.toLowerCase()
  if (first === 'category' || first === 'app') {
    return decoded
  }
  if (first === 'skills' && decoded.length >= 3) {
    return ['app', decoded[1]!, decoded[2]!, ...decoded.slice(3)]
  }
  if (decoded.length >= 2) {
    return ['app', decoded[0]!, decoded[1]!, ...decoded.slice(2)]
  }
  return decoded
}

// 1.0 kept catalog state in the page query. Only move catalog-specific
// fields into the settings hash so team and login routing still see the rest.
function supermarketRedirect(segments: readonly string[], search: string): string {
  const params = parseSearchParams(search)
  const embedded = new URLSearchParams()
  for (const name of ['revision', 'botId', 'component']) {
    const value = params.get(name)
    if (value) embedded.set(name, value)
    params.delete(name)
  }
  const hash = buildSettingsHash('supermarket', normalizeSupermarketSubpath(segments))
  return appendQueryBeforeHash('/', serializeSearchParams(params), embedded.size ? `${hash}?${embedded}` : hash)
}

export const coreLegacyRedirects: readonly LegacyRedirectRule[] = [
  {
    id: 'legacy-providers-connect',
    match(location) {
      if (normalizeRoutePath(location.pathname) === '/providers/connect') {
        return appendQueryBeforeHash('/connect/provider', location.search, location.hash)
      }
      return null
    },
  },
  {
    id: 'legacy-top-level-usage',
    match(location) {
      if (normalizeRoutePath(location.pathname) === '/usage') {
        return appendQueryBeforeHash('/', location.search, '#settings/usage')
      }
      return null
    },
  },
  {
    id: 'legacy-bot-or-chat',
    match(location) {
      const match = /^\/(?:bot|chat)(?:\/(.*))?$/i.exec(location.pathname)
      if (!match) return null
      const restRaw = (match[1] ?? '').replace(/\/+$/, '')
      if (!restRaw) {
        return appendQueryBeforeHash('/', location.search, location.hash)
      }
      const segments = restRaw.split('/').filter(Boolean)
      const [firstRaw, ...tail] = segments
      const decodedFirst = safeDecodeSegment(firstRaw!)
      const formattedHandle = encodeURIComponent(formatBotHandle(decodedFirst))

      if (tail.length === 0) {
        const params = parseSearchParams(location.search)
        const querySession = params.get('session')?.trim() ?? ''
        if (querySession) {
          params.delete('session')
          const targetPath = `/@${formattedHandle}/${encodeURIComponent(querySession)}`
          return appendQueryBeforeHash(targetPath, serializeSearchParams(params), location.hash)
        }
        return appendQueryBeforeHash(`/@${formattedHandle}`, location.search, location.hash)
      }

      const firstTailLower = safeDecodeSegment(tail[0]!).toLowerCase()
      if (firstTailLower === 'settings') {
        return botSettingsRedirect(formattedHandle, tail.slice(1), location)
      }

      if (firstTailLower === 'sessions' && tail.length >= 2) {
        const sessionId = encodeURIComponent(safeDecodeSegment(tail[1]!))
        return appendQueryBeforeHash(`/@${formattedHandle}/${sessionId}`, location.search, location.hash)
      }

      if (tail.length === 1) {
        return appendQueryBeforeHash(`/@${formattedHandle}/${tail[0]}`, location.search, location.hash)
      }

      return appendQueryBeforeHash(`/@${formattedHandle}`, location.search, location.hash)
    },
  },
  {
    id: 'legacy-supermarket',
    match(location) {
      const match = /^\/supermarket(?:\/(.*))?$/i.exec(location.pathname)
      if (!match) return null
      const rest = (match[1] ?? '').replace(/\/+$/, '')
      const rawSegments = rest ? rest.split('/').filter(Boolean) : []
      return supermarketRedirect(rawSegments, location.search)
    },
  },
  {
    id: 'legacy-settings',
    match(location) {
      const match = /^\/settings(?:\/(.*))?$/i.exec(location.pathname)
      if (!match) return null
      const rest = (match[1] ?? '').replace(/\/+$/, '')
      if (!rest) {
        return appendQueryBeforeHash('/', location.search, '#settings')
      }
      const segments = rest.split('/').filter(Boolean)
      const [rawSection, ...subpath] = segments
      const sectionLower = rawSection!.toLowerCase()

      if (sectionLower === 'bots') {
        if (subpath.length === 0) {
          return appendQueryBeforeHash('/', location.search, location.hash)
        }
        const botSegment = safeDecodeSegment(subpath[0]!)
        if (botSegment.toLowerCase() === 'new') {
          const params = parseSearchParams(location.search)
          params.set('create_bot', '1')
          return appendQueryBeforeHash('/', serializeSearchParams(params), location.hash)
        }
        const formattedHandle = encodeURIComponent(formatBotHandle(botSegment))
        return botSettingsRedirect(formattedHandle, subpath.slice(1), location)
      }

      if (sectionLower === 'memory') {
        return appendQueryBeforeHash('/', location.search, location.hash)
      }

      if (sectionLower === 'keyboard') {
        const params = parseSearchParams(location.search)
        if (!params.get('target')) {
          params.set('target', 'settings.general.chat-shortcuts')
        }
        return appendQueryBeforeHash('/', serializeSearchParams(params), '#settings/appearance')
      }

      if (sectionLower === 'supermarket') {
        return supermarketRedirect(subpath, location.search)
      }

      const providerTab = LEGACY_PROVIDER_TABS[sectionLower]
      if ((sectionLower === 'providers' || providerTab) && subpath.length === 0) {
        const params = parseSearchParams(location.search)
        const tab = providerTab ?? params.get('tab')?.trim().toLowerCase() ?? ''
        const scope = PROVIDER_SCOPES.find((item) => item.tab === tab) ?? PROVIDER_SCOPES[0]
        const detail = params.get(scope.detailQueryKey)?.trim()
        params.delete('tab')
        params.delete(scope.detailQueryKey)
        const hash = buildSettingsHash('providers', buildProvidersSubpath(scope.tab, detail))
        return appendQueryBeforeHash('/', serializeSearchParams(params), hash)
      }

      const targetSection = providerTab
        ? 'providers'
        : sectionLower === 'people'
          ? 'users'
          : sectionLower === 'profile'
            ? 'account'
            : rawSection!
      const targetSubpath = subpath.map(safeDecodeSegment)
      if (providerTab) targetSubpath.unshift(providerTab)
      const hash = buildSettingsHash(targetSection, targetSubpath)
      return appendQueryBeforeHash('/', location.search, hash)
    },
  },
]

const LEGACY_BOT_TAB_TARGET_MAP: Readonly<Record<string, string>> = {
  overview: 'bot',
  general: 'bot.advanced',
  model: 'bot.model',
  agents: 'bot.agents',
  acp: 'bot.agents',
  skills: 'bot.skills',
  memory: 'bot.memory',
  access: 'bot.access',
  channels: 'bot.channels',
  mcp: 'bot.mcp',
  apps: 'bot.apps',
  connectors: 'bot.apps.connectors',
  schedule: 'bot.schedules',
  schedules: 'bot.schedules',
  reminders: 'bot.schedules',
  container: 'bot.container',
  'remote-runtime': 'bot.container',
  advanced: 'bot.advanced',
}

// 1.0 accepted both a standalone tab and an Advanced subsection for these controls.
const LEGACY_ADVANCED_TARGETS: Readonly<Record<string, string>> = {
  hooks: 'bot.schedules.hooks',
  'tool-approval': 'bot.advanced.tool-approval',
  desktop: 'bot.advanced.desktop',
  network: 'bot.advanced.network',
  compaction: 'bot.advanced.compaction',
}

function botSettingsRedirect(
  formattedHandle: string,
  path: readonly string[],
  location: LegacyRedirectLocation,
): string {
  const params = parseSearchParams(location.search)
  const tab = (path[0] ? safeDecodeSegment(path[0]) : params.get('tab'))?.trim().toLowerCase() ?? ''
  params.delete('tab')
  if (!params.get('target')) {
    const section = path[1] ? safeDecodeSegment(path[1]).toLowerCase() : params.get('section')
    const subTarget = section && (tab === 'advanced' || (LEGACY_BOT_TAB_TARGET_MAP[tab] === 'bot.schedules' && section === 'hooks'))
      ? LEGACY_ADVANCED_TARGETS[section]
      : undefined
    if (subTarget && !path[1]) params.delete('section')
    const target = subTarget ?? LEGACY_ADVANCED_TARGETS[tab] ?? LEGACY_BOT_TAB_TARGET_MAP[tab]
    params.set('target', target ?? `bot.${DEFAULT_BOT_SETTINGS_SECTION}`)
  }
  return appendQueryBeforeHash(`/@${formattedHandle}`, serializeSearchParams(params), location.hash)
}

export interface LegacyRedirectResolution {
  ruleId: string
  to: string
  replace: true
}

export function resolveLegacyRedirect(
  location: LegacyRedirectLocation,
  editionRules: readonly LegacyRedirectRule[] = [],
): LegacyRedirectResolution | null {
  const orderedRules = [...editionRules, ...coreLegacyRedirects]
  for (const rule of orderedRules) {
    const target = rule.match(location)
    if (target) {
      return {
        ruleId: rule.id,
        to: target,
        replace: true,
      }
    }
  }
  return null
}
