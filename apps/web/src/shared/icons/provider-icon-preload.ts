import { useEffect, useSyncExternalStore } from 'react'
import { getBrowserHost } from '@/infra/browser-host'

// Keep room for the full catalog so preloading won't evict visible icons while they load.
const MAX_ENTRIES = 256
const PRELOAD_CONCURRENCY = 4
const RETRY_COOLDOWN_MS = 30_000

/**
 * `''` = loading, `null` = failed / rejected by host loader, non-empty string = data URL or safe HTTP URL.
 */
type CachedIconSource = string | null

const sources = new Map<string, CachedIconSource>()
const retryAfter = new Map<string, number>()
const listeners = new Set<() => void>()
let customLoader: ((url: string) => Promise<string>) | undefined

function emitChange(): void {
  for (const listener of listeners) {
    listener()
  }
}

function subscribe(listener: () => void): () => void {
  listeners.add(listener)
  return () => {
    listeners.delete(listener)
  }
}

export function configureProviderIconLoader(
  loader: ((url: string) => Promise<string>) | undefined,
): void {
  customLoader = loader
}

function setSource(url: string, value: CachedIconSource): void {
  const prev = sources.get(url)
  sources.set(url, value)
  if (prev !== value) {
    emitChange()
  }
}

function isFreshCacheEntry(url: string): boolean {
  return sources.has(url) && (retryAfter.get(url) ?? Number.POSITIVE_INFINITY) > Date.now()
}

async function loadIconUrl(url: string): Promise<void> {
  const host = getBrowserHost()
  const isNativeLoader = Boolean(customLoader || host.kind === 'desktop')
  try {
    const resolved = customLoader
      ? await customLoader(url)
      : await host.loadRemoteIcon(url)
    if (!resolved) {
      throw new Error('Empty icon source')
    }
    if (typeof Image !== 'undefined') {
      const image = new Image()
      image.src = resolved
      if (typeof image.decode === 'function') {
        await image.decode()
      }
    }
    if (sources.has(url)) {
      setSource(url, resolved)
    }
  } catch {
    if (sources.has(url)) {
      // Never retry a desktop native rejection through Chromium directly.
      setSource(url, isNativeLoader ? null : url)
      retryAfter.set(url, Date.now() + RETRY_COOLDOWN_MS)
    }
  }
}

export function ensureProviderIconPreloaded(url: string): CachedIconSource {
  const trimmed = url.trim()
  void requestProviderIcon(trimmed)
  return sources.get(trimmed) ?? ''
}

function requestProviderIcon(trimmed: string): Promise<void> | undefined {
  if (!trimmed || !/^https?:\/\//i.test(trimmed)) return

  if (isFreshCacheEntry(trimmed)) {
    const cached = sources.get(trimmed) ?? ''
    sources.delete(trimmed)
    sources.set(trimmed, cached)
    return
  }

  retryAfter.delete(trimmed)
  const prev = sources.get(trimmed)
  sources.set(trimmed, '')
  if (sources.size > MAX_ENTRIES) {
    const oldest = sources.keys().next().value
    if (oldest !== undefined) {
      sources.delete(oldest)
      retryAfter.delete(oldest)
    }
  }
  if (prev !== undefined && prev !== '') {
    emitChange()
  }
  return loadIconUrl(trimmed)
}

export async function preloadProviderIcons(icons: Iterable<string | undefined | null>): Promise<void> {
  if (typeof Image === 'undefined') return
  // Share one iterator, leaving unstarted icons uncached so visible rows can request them immediately.
  const remaining = new Set(icons).values()
  async function worker() {
    for (const icon of remaining) {
      if (icon) await requestProviderIcon(icon.trim())
    }
  }
  await Promise.all(Array.from({ length: PRELOAD_CONCURRENCY }, worker))
}

export function useProviderIconSource(url: string | undefined): CachedIconSource {
  const trimmed = url?.trim() ?? ''
  const isHttp = /^https?:\/\//i.test(trimmed)

  useEffect(() => {
    if (!isHttp || typeof Image === 'undefined') return
    if (!isFreshCacheEntry(trimmed)) {
      ensureProviderIconPreloaded(trimmed)
    }
  }, [isHttp, trimmed])

  return useSyncExternalStore(
    subscribe,
    () => {
      if (!isHttp) return ''
      if (typeof Image === 'undefined') return trimmed
      return sources.get(trimmed) ?? ''
    },
    () => (isHttp ? trimmed : ''),
  )
}
