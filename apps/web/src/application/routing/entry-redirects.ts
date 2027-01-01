import type { Edition } from '@/editions/types'
import { buildSettingsHash, isWorkbenchPathname, normalizeRoutePath, parseSettingsHash } from '@/shared/routing'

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

// The access gate must see duplicate team hints to reject ambiguous switches.
function teamSearch(search: string): string {
  const params = new URLSearchParams()
  for (const id of new URLSearchParams(search).getAll('team_id')) params.append('team_id', id)
  return query(params)
}

function settingsHash(section = '', subpath: readonly string[]): string {
  switch (section.toLowerCase()) {
    case 'appearance':
      return buildSettingsHash('appearance', subpath[0] === 'advanced' ? 'advanced' : undefined)
    case 'providers':
      return buildSettingsHash('providers', subpath)
    case 'workspaces':
      return buildSettingsHash('workspaces')
    case 'about':
      return buildSettingsHash('about')
    default:
      return buildSettingsHash()
  }
}

function replace(href: string) {
  return { href, replace: true as const }
}

export function resolveEntryRedirect(
  { pathname, search, hash }: Pick<URL, 'pathname' | 'search' | 'hash'>,
  isHomeEntry?: Edition['isHomeEntry'],
) {
  const invite = /^\/teams\/invites\/([^/]+)\/*$/i.exec(pathname)
  if (invite) return replace('/invite?' + new URLSearchParams({ token: decode(invite[1]!) }))

  const path = normalizeRoutePath(pathname)
  if (path === '/notifications' || isHomeEntry?.(path)) return replace('/' + teamSearch(search))
  if (path === '/settings/email-change') return null

  const settings = /^\/settings(?:\/(.*))?$/i.exec(pathname)
  if (settings) {
    const [section, ...subpath] = (settings[1] ?? '').split('/').filter(Boolean).map(decode)
    const target = settingsHash(section, subpath)
    return replace('/' + (target === '#settings' ? teamSearch(search) : query(new URLSearchParams(search))) + target)
  }

  if (!isWorkbenchPathname(pathname)) return null
  const parsed = parseSettingsHash(hash)
  if (!parsed) return null
  const canonical = settingsHash(parsed.section, parsed.subpath)
  const embedded = canonical !== '#settings' && hash.includes('?') ? hash.slice(hash.indexOf('?')) : ''
  const nextHash = canonical + embedded
  if (nextHash === hash) return null
  return replace(pathname + (canonical === '#settings' ? teamSearch(search) : search) + nextHash)
}
