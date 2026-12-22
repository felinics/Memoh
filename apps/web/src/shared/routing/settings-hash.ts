import { MOBILE_VIEWPORT_MEDIA_QUERY, useIsMobileViewport } from '@memohai/ui'
import type { RouterHistory } from '@tanstack/react-router'
import { useSyncExternalStore } from 'react'
import { getActiveBackHistoryTracker } from '@/infra/back-history'
import { getNativeSettingsPlugin } from '@/infra/native-mobile'

const COMPACT_HEIGHT_MEDIA_QUERY = '(height < 32rem)'
const SETTINGS_PAGES_MEDIA_QUERY = `${MOBILE_VIEWPORT_MEDIA_QUERY}, ${COMPACT_HEIGHT_MEDIA_QUERY}`

function subscribeCompactHeight(onStoreChange: () => void): () => void {
  if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') {
    return () => {}
  }
  const mql = window.matchMedia(COMPACT_HEIGHT_MEDIA_QUERY)
  mql.addEventListener('change', onStoreChange)
  return () => mql.removeEventListener('change', onStoreChange)
}

function getCompactHeightSnapshot(): boolean {
  if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') {
    return false
  }
  return window.matchMedia(COMPACT_HEIGHT_MEDIA_QUERY).matches
}

function getCompactHeightServerSnapshot(): boolean {
  return false
}

function useCompactHeightViewport(): boolean {
  return useSyncExternalStore(
    subscribeCompactHeight,
    getCompactHeightSnapshot,
    getCompactHeightServerSnapshot,
  )
}

// Keep the page stack on phones in landscape and in native Android settings hosts.
export function useSettingsPages() {
  const narrow = useIsMobileViewport()
  const compactHeight = useCompactHeightViewport()
  return narrow || compactHeight || Boolean(getNativeSettingsPlugin())
}

declare module '@tanstack/react-router' {
  interface HistoryState {
    settingsBack?: boolean
    chatOrigin?: string
  }
}

export interface ParsedSettingsHash {
  isOpen: true
  section: string | undefined
  subpath: readonly string[]
  subpathStr: string
  normalizedHash: string
  target: string | undefined
  embeddedParams: Record<string, string>
}

export function isAppearanceAdvancedTarget(target: string | null | undefined) {
  return target === 'settings.general.highlight'
    || target === 'settings.general.mermaid'
    || target === 'settings.general.examples'
}

export function parseSettingsHash(
  rawHash: string | undefined | null,
  rawSearch?: string | undefined | null,
): ParsedSettingsHash | null {
  if (!rawHash) return null
  const withoutSharp = rawHash.startsWith('#') ? rawHash.slice(1) : rawHash
  if (!withoutSharp) return null

  const queryIndex = withoutSharp.indexOf('?')
  const hashPath = queryIndex === -1 ? withoutSharp : withoutSharp.slice(0, queryIndex)
  const embeddedQuery = queryIndex === -1 ? '' : withoutSharp.slice(queryIndex + 1)

  const normalizedPath = hashPath.replace(/^\/+/, '').replace(/\/+$/, '')
  if (normalizedPath !== 'settings' && !normalizedPath.startsWith('settings/')) {
    return null
  }

  const segments = normalizedPath.split('/').slice(1).filter(Boolean).map((segment) => {
    try {
      return decodeURIComponent(segment)
    } catch {
      return segment
    }
  })

  const section = segments[0]
  const subpath = segments.slice(1)
  const subpathStr = subpath.join('/')

  const embeddedParams: Record<string, string> = {}
  if (embeddedQuery) {
    const parsedEmbedded = new URLSearchParams(embeddedQuery)
    for (const [key, value] of parsedEmbedded.entries()) {
      embeddedParams[key] = value
    }
  }

  let searchTarget: string | undefined
  if (rawSearch) {
    const parsedSearch = new URLSearchParams(rawSearch.startsWith('?') ? rawSearch.slice(1) : rawSearch)
    searchTarget = parsedSearch.get('target') ?? undefined
  }

  const target = searchTarget || embeddedParams.target || undefined

  return {
    isOpen: true,
    section,
    subpath,
    subpathStr,
    normalizedHash: buildSettingsHash(section, subpath),
    target,
    embeddedParams,
  }
}

export function buildSettingsHash(
  section?: string,
  subpath?: string | readonly string[],
): string {
  const cleanSection = section?.trim().replace(/^\/+|\/+$/g, '')
  if (!cleanSection) return '#settings'

  const subSegments = Array.isArray(subpath)
    ? subpath.map((s) => s.trim()).filter(Boolean)
    : typeof subpath === 'string'
      ? subpath.split('/').map((s) => s.trim()).filter(Boolean)
      : []

  const encodedParts = [cleanSection, ...subSegments].map((part) => encodeURIComponent(part))
  return `#settings/${encodedParts.join('/')}`
}

export interface SettingsOverlayRouterLike {
  history: Pick<RouterHistory, 'location' | 'push' | 'replace' | 'back' | 'canGoBack'>
}

// A pushed settings entry owns one Back step even after a Forward or reload.
// Replacing its filters or removing a target keeps that origin and the chat underneath.
export function navigateToSettings(
  router: SettingsOverlayRouterLike,
  href: string,
  replace: boolean,
  ignoreBlocker = false,
): string {
  const { history } = router
  const { location } = history
  if (href === location.href) return href
  if (replace) history.replace(href, location.state, { ignoreBlocker })
  else history.push(href, {
    ...location.state,
    settingsBack: true,
    chatOrigin: location.state.chatOrigin ?? location.state.__TSR_key,
  }, { ignoreBlocker })
  return href
}

export function openSettingsOverlay(
  router: SettingsOverlayRouterLike,
  section?: string,
  subpath?: string | readonly string[],
  options: { replace?: boolean; target?: string; ignoreBlocker?: boolean } = {},
): string {
  const { pathname, search } = router.history.location
  const target = options.target ? `?target=${encodeURIComponent(options.target)}` : ''
  const nextUrl = `${pathname}${search}${buildSettingsHash(section, subpath)}${target}`
  const replace = options.replace ?? (
    !getNativeSettingsPlugin() && (typeof window === 'undefined' || !window.matchMedia?.(SETTINGS_PAGES_MEDIA_QUERY).matches)
  )
  return navigateToSettings(router, nextUrl, replace, options.ignoreBlocker)
}

export const switchSettingsSection = openSettingsOverlay

export function closeSettingsOverlay(
  router: SettingsOverlayRouterLike,
  options: { replace?: boolean } = {},
): string {
  const { history } = router
  const { pathname, search, hash, state } = history.location
  const nextUrl = pathname + search
  if (!hash) return nextUrl
  const chatState = { ...state }
  delete chatState.settingsBack
  if (options.replace ?? true) history.replace(nextUrl, chatState)
  else history.push(nextUrl, chatState)
  return nextUrl
}

export function tryBackFromSettings({ history }: SettingsOverlayRouterLike): boolean {
  const tracker = getActiveBackHistoryTracker()
  const canBack = tracker ? tracker.canGoBack() : history.canGoBack()
  if (!history.location.state.settingsBack || !canBack) return false
  history.back()
  return true
}

/** In-app entries return to their actual origin. Cold links fall back to the parent. */
export function backOrSettingsOverlay(
  router: SettingsOverlayRouterLike,
  fallbackSection?: string | null,
  fallbackSubpath?: string | readonly string[],
  fallbackEmbeddedQuery?: string,
): string {
  const { history } = router
  const { pathname, search, state } = history.location
  const base = pathname + search
  const fallbackUrl = fallbackSection === null ? base
    : base + buildSettingsHash(fallbackSection, fallbackSubpath)
      + (fallbackEmbeddedQuery ? `?${fallbackEmbeddedQuery}` : '')
  if (tryBackFromSettings(router)) return fallbackUrl
  if (fallbackSection === null) closeSettingsOverlay(router)
  else history.replace(fallbackUrl, state)
  return fallbackUrl
}
