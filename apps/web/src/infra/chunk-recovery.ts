import { safeSessionGet, safeSessionRemove, safeSessionSet } from './tab-storage'
import { showBootFailure } from './boot-splash'
import { hasPendingPageChanges } from './page-leave'

const CSS_PRELOAD_FAILED = 'Unable to preload CSS for '
export const CHUNK_RELOAD_STORAGE_KEY = 'memoh:v15:chunk-reload-at'
export const PENDING_RELOAD_PATH_STORAGE_KEY = 'memoh:pending-reload-path'
export const CHUNK_RELOAD_COOLDOWN_MS = 60_000

export function isChunkLoadError(error: unknown): boolean {
  const message = error instanceof Error ? error.message : String(error)
  return (
    message.includes('Failed to fetch dynamically imported module')
    || message.includes('Importing a module script failed')
    || message.includes('error loading dynamically imported module')
    || message.includes(CSS_PRELOAD_FAILED)
  )
}

export function extractFailedStylesheet(error: unknown): string | undefined {
  const message = error instanceof Error ? error.message : String(error)
  const at = message.indexOf(CSS_PRELOAD_FAILED)
  return at === -1 ? undefined : message.slice(at + CSS_PRELOAD_FAILED.length).trim()
}

export type DeferredChunkReloadHandler = (error: unknown) => void

const failedStylesheets = new Set<string>()
const pendingStylesheets = new Map<string, Promise<void>>()
let beforeReloadPathProvider: (() => string | null | undefined) | null = null
let deferredReloadHandler: DeferredChunkReloadHandler | null = null

export function setDeferredChunkReloadHandler(
  handler: DeferredChunkReloadHandler | null,
): () => void {
  deferredReloadHandler = handler
  return () => {
    if (deferredReloadHandler === handler) {
      deferredReloadHandler = null
    }
  }
}

export function setBeforeReloadPathProvider(
  provider: (() => string | null | undefined) | null,
): () => void {
  beforeReloadPathProvider = provider
  return () => {
    if (beforeReloadPathProvider === provider) {
      beforeReloadPathProvider = null
    }
  }
}

export function savePendingReloadPath(path: string | null | undefined): void {
  const trimmed = path?.trim()
  if (!trimmed || !trimmed.startsWith('/') || trimmed.startsWith('//')) return
  safeSessionSet(PENDING_RELOAD_PATH_STORAGE_KEY, trimmed)
}

export function consumePendingReloadPath(): string | null {
  const stored = safeSessionGet(PENDING_RELOAD_PATH_STORAGE_KEY)
  if (stored === null) return null
  safeSessionRemove(PENDING_RELOAD_PATH_STORAGE_KEY)
  const trimmed = stored.trim()
  if (!trimmed || !trimmed.startsWith('/') || trimmed.startsWith('//')) return null
  return trimmed
}

export function recordFailedStylesheet(href: string): void {
  if (href) failedStylesheets.add(href)
}

export function getFailedStylesheets(): ReadonlySet<string> {
  return failedStylesheets
}

export function resetChunkRecoveryState(): void {
  failedStylesheets.clear()
  pendingStylesheets.clear()
  beforeReloadPathProvider = null
  deferredReloadHandler = null
}

export function reloadCurrentPage(): void {
  if (beforeReloadPathProvider) {
    savePendingReloadPath(beforeReloadPathProvider())
  }
  if (typeof window !== 'undefined') {
    window.location.reload()
  }
}

export function installChunkPreloadListener(
  target: Pick<Window, 'addEventListener' | 'removeEventListener'> | undefined =
    typeof window !== 'undefined' ? window : undefined,
): () => void {
  if (!target) return () => {}
  const onPreloadError = (event: Event) => {
    const payload = (event as Event & { payload?: unknown }).payload
    const href = extractFailedStylesheet(payload)
    if (href) {
      failedStylesheets.add(href)
    }
  }
  target.addEventListener('vite:preloadError', onPreloadError)
  return () => target.removeEventListener('vite:preloadError', onPreloadError)
}

function defaultLoadStylesheet(href: string): Promise<void> {
  if (typeof document === 'undefined') {
    return Promise.resolve()
  }
  return new Promise<void>((resolve, reject) => {
    for (const link of document.querySelectorAll<HTMLLinkElement>('link[rel="stylesheet"]')) {
      if (link.href === href || link.getAttribute('href') === href) {
        link.remove()
      }
    }
    const link = document.createElement('link')
    link.rel = 'stylesheet'
    link.crossOrigin = ''
    link.href = href
    link.addEventListener('load', () => resolve(), { once: true })
    link.addEventListener('error', () => {
      link.remove()
      reject(new Error(CSS_PRELOAD_FAILED + href))
    }, { once: true })
    document.head.appendChild(link)
  })
}

function loadStylesheet(
  href: string,
  loader: (href: string) => Promise<void>,
): Promise<void> {
  let pending = pendingStylesheets.get(href)
  if (!pending) {
    pending = loader(href)
      .then(() => {
        failedStylesheets.delete(href)
      })
      .finally(() => {
        pendingStylesheets.delete(href)
      })
    pendingStylesheets.set(href, pending)
  }
  return pending
}

export interface StylesheetRecoveryOptions {
  loadStylesheet?: (href: string) => Promise<void>
}

export function withStylesheetRecovery<T>(
  load: () => Promise<T>,
  options: StylesheetRecoveryOptions = {},
): () => Promise<T> {
  const ownStylesheets = new Set<string>()
  const stylesheetLoader = options.loadStylesheet ?? defaultLoadStylesheet

  return async () => {
    let loadedModule: T
    try {
      loadedModule = await load()
    } catch (error) {
      const href = extractFailedStylesheet(error)
      if (href) {
        ownStylesheets.add(href)
        failedStylesheets.add(href)
      }
      throw error
    }

    if (failedStylesheets.size > 0) {
      const results = await Promise.allSettled(
        Array.from(failedStylesheets).map((href) =>
          loadStylesheet(href, stylesheetLoader).then(() => href),
        ),
      )
      for (const result of results) {
        if (result.status === 'fulfilled') {
          ownStylesheets.delete(result.value)
        }
      }
      for (const href of ownStylesheets) {
        if (failedStylesheets.has(href)) {
          throw new Error(CSS_PRELOAD_FAILED + href)
        }
      }
    }

    return loadedModule
  }
}

export interface ChunkReloadOptions {
  now?: () => number
  reload?: () => void
  cooldownMs?: number
  readTimestamp?: () => string | null
  writeTimestamp?: (value: string) => void
}

export function reloadForChunkLoadError(options: ChunkReloadOptions = {}): boolean {
  if (hasPendingPageChanges()) return false
  const now = options.now ?? (() => Date.now())
  const cooldownMs = options.cooldownMs ?? CHUNK_RELOAD_COOLDOWN_MS
  const readTimestamp = options.readTimestamp ?? (() => safeSessionGet(CHUNK_RELOAD_STORAGE_KEY))
  const writeTimestamp = options.writeTimestamp ?? ((value: string) => safeSessionSet(CHUNK_RELOAD_STORAGE_KEY, value))
  const reload = options.reload ?? (() => {
    if (typeof window !== 'undefined') {
      window.location.reload()
    }
  })

  const currentTime = now()
  let lastRaw: string | null = null
  try {
    lastRaw = readTimestamp()
  } catch {
    return false
  }

  const last = Number(lastRaw)
  if (Number.isFinite(last) && last > 0 && Math.abs(currentTime - last) < cooldownMs) {
    return false
  }

  try {
    // Storage helpers tolerate quota and privacy restrictions. Only reload
    // when the next document will see the cooldown.
    const stamp = String(currentTime)
    writeTimestamp(stamp)
    if (readTimestamp() !== stamp) return false
  } catch {
    return false
  }

  if (beforeReloadPathProvider) {
    savePendingReloadPath(beforeReloadPathProvider())
  }

  reload()
  return true
}

export interface HandleChunkErrorOptions extends ChunkReloadOptions {
  showBootFailureOnRepeat?: boolean
  onDeferredReload?: DeferredChunkReloadHandler
}

export function handlePotentialChunkError(
  error: unknown,
  options?: HandleChunkErrorOptions,
): boolean {
  if (!isChunkLoadError(error)) return false
  const pendingChanges = hasPendingPageChanges()
  const reloaded = pendingChanges ? false : reloadForChunkLoadError(options)
  if (!reloaded && options?.showBootFailureOnRepeat) {
    if (pendingChanges) {
      const notify = options.onDeferredReload ?? deferredReloadHandler
      notify?.(error)
    } else {
      const detail = error instanceof Error ? error.message : String(error)
      showBootFailure(detail, options.now ? { now: options.now } : undefined)
    }
  }
  return reloaded
}
