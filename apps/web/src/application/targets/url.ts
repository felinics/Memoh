import type { TargetDomainEntry, TargetInvocation } from '@memohai/core/targets'
import { buildSessionPath, parseHandleParam } from '@/shared/routing/bot-route'
import { normalizeLocationHash, normalizeLocationSearch } from '@/shared/routing/return-to'
import { parseSettingsHash } from '@/shared/routing/settings-hash'

export interface TargetLocationSnapshot {
  readonly pathname: string
  readonly searchStr: string
  readonly hash: string
}

export function extractTargetInvocation(
  location: TargetLocationSnapshot,
): TargetInvocation | null {
  const searchParams = new URLSearchParams(location.searchStr)
  const parsedHash = parseSettingsHash(location.hash, location.searchStr)
  const rawTarget = searchParams.get('target') ?? parsedHash?.target ?? ''
  const target = rawTarget.trim()
  if (!target) {
    return null
  }

  const params = { ...parsedHash?.embeddedParams, ...Object.fromEntries(searchParams) }
  delete params.target

  return {
    target,
    ...(Object.keys(params).length > 0 ? { params } : {}),
    source: 'url',
  }
}

export function stripTargetFromLocation(location: TargetLocationSnapshot): string {
  const searchParams = new URLSearchParams(location.searchStr)
  if (searchParams.get('target') === 'bot.agents') {
    searchParams.delete('openAgent')
    searchParams.delete('addAgent')
  } else if (searchParams.get('target') === 'bot.apps') {
    searchParams.delete('app')
  }
  searchParams.delete('target')
  const nextSearch = searchParams.toString()
  const searchPart = nextSearch ? `?${nextSearch}` : ''

  let nextHash = normalizeLocationHash(location.hash)
  if (nextHash) {
    const queryIdx = nextHash.indexOf('?')
    if (queryIdx !== -1) {
      const hashPath = nextHash.slice(0, queryIdx)
      const hashParams = new URLSearchParams(nextHash.slice(queryIdx + 1))
      hashParams.delete('target')
      const remaining = hashParams.toString()
      nextHash = remaining ? `${hashPath}?${remaining}` : hashPath
    }
    if (nextHash === '#') {
      nextHash = ''
    }
  }

  return `${location.pathname}${searchPart}${nextHash}`
}

export function interpolateRouteTemplate(
  template: string,
  params?: Readonly<Record<string, string>>,
): string | null {
  let missing = false
  const interpolated = template.replace(/\{\$(\w+)\}|\$(\w+)/g, (_match, wrapped: string | undefined, bare: string) => {
    const value = params?.[wrapped ?? bare]
    if (value) return encodeURIComponent(value)
    missing = true
    return ''
  })
  return missing ? null : interpolated
}

function extractEmbeddedHashQuery(hash: string): string {
  const queryIdx = hash.indexOf('?')
  return queryIdx === -1 ? '' : hash.slice(queryIdx)
}

function preserveSearchWithTarget(current: TargetLocationSnapshot): string {
  const searchParams = new URLSearchParams(current.searchStr)
  if (!searchParams.has('target')) {
    const parsedHash = parseSettingsHash(current.hash, current.searchStr)
    if (parsedHash?.target) {
      searchParams.set('target', parsedHash.target)
    }
    if (parsedHash?.embeddedParams) {
      for (const [k, v] of Object.entries(parsedHash.embeddedParams)) {
        if (k !== 'target' && !searchParams.has(k)) {
          searchParams.set(k, v)
        }
      }
    }
  }
  const qs = searchParams.toString()
  return qs ? `?${qs}` : ''
}

function matchesSameBotRoute(
  pathname: string,
  handle: string,
  requestedSession?: string,
): boolean {
  const match = /^\/@([^/]+)(?:\/([^/]+))?\/?$/.exec(pathname)
  if (!match?.[1]) return false
  const currentParsed = parseHandleParam(match[1])
  const targetParsed = parseHandleParam(handle)
  if (
    !currentParsed.canonicalBotName
    || currentParsed.canonicalBotName.toLowerCase() !== targetParsed.canonicalBotName.toLowerCase()
  ) {
    return false
  }
  const trimmedSession = requestedSession?.trim() ?? ''
  if (!trimmedSession) {
    return true
  }
  if (!match[2]) return false
  try {
    return decodeURIComponent(match[2]).trim() === trimmedSession
  } catch {
    return match[2].trim() === trimmedSession
  }
}

export function buildHostNavigationUrl(
  domain: TargetDomainEntry,
  current: TargetLocationSnapshot,
  params?: Readonly<Record<string, string>>,
): string | null {
  if (domain.hostHash) {
    const normalizedHash = normalizeLocationHash(domain.hostHash)
    const currentHashPath = normalizeLocationHash(current.hash.split('?')[0])
    // Advanced settings hide their parent. A target on the parent cannot be
    // reached until its own page is visible again.
    const hiddenParent = normalizedHash === '#settings/general' && currentHashPath === '#settings/general/advanced'
    if (currentHashPath === normalizedHash || (!hiddenParent && currentHashPath.startsWith(`${normalizedHash}/`))) {
      return null
    }
    const hashQuery = extractEmbeddedHashQuery(current.hash)
    return `${current.pathname}${normalizeLocationSearch(current.searchStr)}${normalizedHash}${hashQuery}`
  }

  if (domain.hostRoute) {
    const hasSettingsOverlay = Boolean(parseSettingsHash(current.hash))
    if (domain.hostRoute === '/@{$handle}') {
      const rawHandle = params?.handle?.trim() ?? ''
      const requestedSession = params?.session?.trim() ?? ''
      if (!rawHandle || matchesSameBotRoute(current.pathname, rawHandle, requestedSession)) {
        return hasSettingsOverlay ? `${current.pathname}${preserveSearchWithTarget(current)}` : null
      }
      const nextPath = buildSessionPath(rawHandle, requestedSession || undefined)
      if (current.pathname === nextPath && !hasSettingsOverlay) {
        return null
      }
      return `${nextPath}${preserveSearchWithTarget(current)}`
    }

    const resolvedPath = interpolateRouteTemplate(domain.hostRoute, params)
    if (!resolvedPath) {
      return null
    }
    if (current.pathname === resolvedPath && !hasSettingsOverlay) {
      return null
    }
    return `${resolvedPath}${preserveSearchWithTarget(current)}`
  }

  return null
}
