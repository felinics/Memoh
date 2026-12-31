import type { LegacyRedirectLocation, LegacyRedirectRule } from '@/editions/types'
import { buildSessionPath, buildSettingsHash, normalizeRoutePath, parseSettingsHash } from '@/shared/routing'

function decode(segment: string): string {
  try {
    return decodeURIComponent(segment)
  } catch {
    return segment
  }
}

function query(params: URLSearchParams): string {
  return params.size ? `?${params.toString()}` : ''
}

// Carry membership hints through the access gate, including duplicate values:
// the gate must reject ambiguous switches rather than silently choosing one.
function homeWithTeam(search: string): string {
  const params = new URLSearchParams()
  for (const id of new URLSearchParams(search).getAll('team_id')) params.append('team_id', id)
  return '/' + query(params)
}

function settingsHash(section = '', subpath: readonly string[] = []): string {
  switch (section.toLowerCase()) {
    case 'appearance':
    case 'keyboard':
    case 'general':
      return buildSettingsHash('appearance', subpath[0] === 'advanced' ? 'advanced' : undefined)
    case 'providers':
    case 'models':
      return buildSettingsHash('providers', subpath)
    case 'workspaces':
    case 'workspace':
      return buildSettingsHash('workspaces')
    case 'about':
      return buildSettingsHash('about')
    default:
      return buildSettingsHash()
  }
}

function sessionPath(session?: string): string {
  const id = session?.trim()
  if (!id || id === '.' || id === '..' || /[/\\?#]/.test(id)) return '/'
  return buildSessionPath('default', id)
}

export const coreLegacyRedirects: readonly LegacyRedirectRule[] = [
  {
    id: 'team-invite',
    match({ pathname }) {
      const match = /^\/teams\/invites\/([^/]+)\/*$/i.exec(pathname)
      return match ? '/invite?' + new URLSearchParams({ token: decode(match[1]!) }) : null
    },
  },
  {
    id: 'provider-connect',
    match({ pathname, search, hash }) {
      const path = normalizeRoutePath(pathname)
      return path === '/providers/connect' || path === '/connect-provider' ? `/connect/provider${search}${hash}` : null
    },
  },
  {
    id: 'retired-pages',
    match({ pathname, search }) {
      if (normalizeRoutePath(pathname) === '/login/help') {
        const target = new URLSearchParams(search).get('return_to')
        return target ? '/login?' + new URLSearchParams({ return_to: target }) : '/login'
      }
      return /^\/(?:notifications|workspace|workspaces|schedules|mcp|account|team|usage|references)(?:\/|$)/i.test(pathname)
        ? homeWithTeam(search) : null
    },
  },
  {
    id: 'chat',
    match({ pathname, search, hash }) {
      const match = /^\/(?:bot|chat)(?:\/(.*))?$/i.exec(pathname)
      if (!match) return null
      const parts = (match[1] ?? '').split('/').filter(Boolean).map(decode)
      const params = new URLSearchParams(search)
      const ids = [...params.getAll('conversation'), ...params.getAll('session')]
      // The old /chat URL used ?conversation=; 1.5 used /chat/:handle/sessions/:id.
      if (parts.length === 3 && parts[1] === 'sessions') ids.push(parts[2]!)
      else if (parts.length === 2 && parts[1] !== 'settings') ids.push(parts[1]!)
      const id = ids.every(value => value === ids[0]) ? ids[0] : undefined
      const settings = parseSettingsHash(hash)
      return sessionPath(id) + homeWithTeam(search).slice(1) + (settings ? settingsHash(settings.section, settings.subpath) : '')
    },
  },
  {
    id: 'settings',
    match({ pathname, search }) {
      const match = /^\/settings(?:\/(.*))?$/i.exec(pathname)
      if (!match || normalizeRoutePath(pathname) === '/settings/email-change') return null
      const [section, ...subpath] = (match[1] ?? '').split('/').filter(Boolean).map(decode)
      const params = new URLSearchParams(search)
      if (section === 'keyboard') params.set('target', 'settings.general.chat-shortcuts')
      if (section === 'providers' && !subpath.length) {
        const provider = params.get('provider')?.trim()
        if (provider) subpath.push('models', provider)
        params.delete('provider')
        params.delete('tab')
      }
      const hash = settingsHash(section, subpath)
      return (hash === '#settings' ? homeWithTeam(search) : '/' + query(params)) + hash
    },
  },
  {
    id: 'workbench',
    match({ pathname, search, hash }) {
      const session = /^\/@[^/]+(?:\/([^/]+))?\/*$/.exec(pathname)
      if (pathname !== '/' && !session) return null
      const path = sessionPath(session?.[1] ? decode(session[1]) : undefined)
      const parsed = parseSettingsHash(hash)
      if (!parsed) return path === pathname ? null : path + search + hash
      const canonical = settingsHash(parsed.section, parsed.subpath)
      const embedded = hash.includes('?') && canonical !== '#settings' ? hash.slice(hash.indexOf('?')) : ''
      const nextHash = canonical + embedded
      if (nextHash === hash && path === pathname) return null
      return path + (canonical === '#settings' ? homeWithTeam(search).slice(1) : search) + nextHash
    },
  },
]

export interface LegacyRedirectResolution {
  ruleId: string
  to: string
  replace: true
}

export function resolveLegacyRedirect(
  location: LegacyRedirectLocation,
  editionRules: readonly LegacyRedirectRule[] = [],
): LegacyRedirectResolution | null {
  for (const rule of [...editionRules, ...coreLegacyRedirects]) {
    const to = rule.match(location)
    if (to && to !== location.pathname + location.search + location.hash) {
      return { ruleId: rule.id, to, replace: true }
    }
  }
  return null
}
