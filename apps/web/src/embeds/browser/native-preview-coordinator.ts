import type {
  HostBrowserPreviewBounds,
  HostBrowserPreviewBridge,
  HostBrowserPreviewSuspension,
} from '@memohai/core/host'

// Drag overlays are visible to the user even though they pass pointer events through.
const BACKDROP_SELECTOR = '[data-base-ui-backdrop], .ui-dialog-backdrop, .ui-drawer-backdrop, [data-slot="file-drop-overlay"]'
const MODAL_OVERLAY_SELECTOR = [
  '[role="dialog"]',
  '[role="alertdialog"]',
  '[role="menu"]',
  '[role="listbox"]',
  '[role="tooltip"][data-open]',
  '.ui-popup[data-open]',
  '[data-sonner-toast]',
  '.memoh-toast',
  BACKDROP_SELECTOR,
].join(', ')

const OVERLAY_ATTRIBUTE_FILTER = [
  'role',
  'hidden',
  'inert',
  'aria-hidden',
  'data-open',
  'data-closed',
  'data-base-ui-backdrop',
]

// Electron native browser preview suspension is window-scoped, so coordinate
// suspend(true)/suspend(false) across mounted preview surfaces via active tokens.
const activeSuspenderTokens = new Set<symbol>()

export function resolvePreviewLaunchUrl(rawUrl: string, publicOrigin: string): string {
  const trimmed = rawUrl.trim()
  if (!trimmed) return ''
  if (/^https?:\/\//i.test(trimmed)) return trimmed
  const fallbackOrigin =
    publicOrigin.trim()
    || (typeof window !== 'undefined' && window.location
      ? window.location.origin || `${window.location.protocol}//${window.location.host}`
      : '')
  if (!fallbackOrigin) return trimmed
  try {
    return new URL(trimmed, `${fallbackOrigin.replace(/\/+$/, '')}/`).toString()
  } catch {
    return trimmed
  }
}

function isOccludingOverlayElement(el: Element, surfaceEl: HTMLElement | null): boolean {
  if (!(el instanceof HTMLElement)) return false
  if (surfaceEl && (el === surfaceEl || el.contains(surfaceEl))) return false
  if (el.hidden || el.hasAttribute('data-closed')) return false

  const isBackdrop = el.matches(BACKDROP_SELECTOR)
  if (isBackdrop) {
    if (el.closest('[hidden], [inert]')) return false
  } else if (el.closest('[hidden], [inert], [aria-hidden="true"]')) {
    return false
  }

  const style = window.getComputedStyle(el)
  if (style.display === 'none' || style.visibility === 'hidden') return false
  if (!isBackdrop && style.pointerEvents === 'none') return false

  const rect = el.getBoundingClientRect()
  return rect.width > 0 && rect.height > 0
}

export function hasOpenModalOverlay(surfaceEl: HTMLElement | null): boolean {
  if (typeof document === 'undefined' || !document.body) return false
  const candidates = document.body.querySelectorAll(MODAL_OVERLAY_SELECTOR)
  for (const el of candidates) {
    if (isOccludingOverlayElement(el, surfaceEl)) {
      return true
    }
  }
  return false
}

export function measureSurfaceBounds(el: HTMLElement | null): HostBrowserPreviewBounds | null {
  if (!el) return null
  const rect = el.getBoundingClientRect()
  const width = Math.round(rect.width)
  const height = Math.round(rect.height)
  if (width <= 0 || height <= 0) return null
  return {
    x: Math.round(rect.left),
    y: Math.round(rect.top),
    width,
    height,
  }
}

function boundsEqual(
  a: HostBrowserPreviewBounds | null,
  b: HostBrowserPreviewBounds | null,
): boolean {
  if (a === b) return true
  if (!a || !b) return false
  return a.x === b.x && a.y === b.y && a.width === b.width && a.height === b.height
}

function acquireSuspension(
  bridge: HostBrowserPreviewBridge,
  token: symbol,
): Promise<HostBrowserPreviewSuspension> {
  activeSuspenderTokens.add(token)
  return bridge.suspend(true)
}

function releaseSuspension(
  bridge: HostBrowserPreviewBridge,
  token: symbol,
): Promise<boolean> {
  if (!activeSuspenderTokens.delete(token)) {
    return Promise.resolve(false)
  }
  if (activeSuspenderTokens.size > 0) {
    return Promise.resolve(false)
  }
  return bridge.suspend(false).then(() => true)
}

export function openNativePreview(params: {
  readonly bridge: HostBrowserPreviewBridge
  readonly previewId: string
  readonly url: string
  readonly onReady: () => void
  readonly onError: (error: unknown) => void
}): () => void {
  const { bridge, previewId, url, onReady, onError } = params
  let disposed = false

  void bridge
    .open(previewId, url)
    .then(() => {
      if (disposed) return
      onReady()
    })
    .catch((error: unknown) => {
      if (disposed) return
      if (error instanceof Error && error.message.includes('ERR_ABORTED')) return
      onError(error)
    })

  return () => {
    disposed = true
    void bridge.close(previewId).catch(() => {})
  }
}

export interface NativePreviewSurfaceController {
  readonly syncNow: (force?: boolean) => void
  readonly dispose: () => void
}

export interface AttachNativePreviewSurfaceOptions {
  readonly bridge: HostBrowserPreviewBridge
  readonly previewId: string
  readonly getSurface: () => HTMLElement | null
  readonly onSnapshotChange: (dataUrl: string) => void
}

export function attachNativePreviewSurface(
  options: AttachNativePreviewSurfaceOptions,
): NativePreviewSurfaceController {
  const { bridge, previewId, getSurface, onSnapshotChange } = options
  const suspendToken = Symbol(previewId)

  let disposed = false
  let rafId = 0
  let hasSentLayout = false
  let lastBounds: HostBrowserPreviewBounds | null = null
  let overlayCheckQueued = false
  let isSuspendedForOverlay = false
  let hasSnapshot = false
  let suspensionSeq = 0

  const setSnapshot = (dataUrl: string) => {
    if (!dataUrl) {
      if (hasSnapshot) {
        hasSnapshot = false
        onSnapshotChange('')
      }
      return
    }
    hasSnapshot = true
    onSnapshotChange(dataUrl)
  }

  const applyLayout = (force = false) => {
    if (disposed) return
    const bounds = measureSurfaceBounds(getSurface())
    if (!force && hasSentLayout && boundsEqual(lastBounds, bounds)) return
    hasSentLayout = true
    lastBounds = bounds
    void bridge.layout(previewId, bounds).catch(() => {})
  }

  const scheduleLayout = () => {
    if (disposed || rafId) return
    rafId = requestAnimationFrame(() => {
      rafId = 0
      applyLayout()
    })
  }

  const syncOverlaySuspension = () => {
    if (disposed) return
    const overlayOpen = hasOpenModalOverlay(getSurface())
    if (overlayOpen === isSuspendedForOverlay) return

    isSuspendedForOverlay = overlayOpen
    const currentSeq = ++suspensionSeq

    if (overlayOpen) {
      void acquireSuspension(bridge, suspendToken)
        .then((suspension) => {
          if (disposed || !isSuspendedForOverlay || suspensionSeq !== currentSeq) return ''
          return bridge.snapshot(suspension.revision, previewId)
        })
        .then((dataUrl) => {
          if (disposed || !isSuspendedForOverlay || suspensionSeq !== currentSeq) return
          if (dataUrl) {
            setSnapshot(dataUrl)
          }
        })
        .catch(() => {})
      return
    }

    setSnapshot('')
    void releaseSuspension(bridge, suspendToken)
      .then(() => {
        if (disposed || isSuspendedForOverlay || suspensionSeq !== currentSeq) return
        applyLayout(true)
      })
      .catch(() => {})
  }

  const scheduleOverlayCheck = () => {
    if (disposed || overlayCheckQueued) return
    overlayCheckQueued = true
    queueMicrotask(() => {
      overlayCheckQueued = false
      syncOverlaySuspension()
    })
  }

  // A reload under an existing overlay must suspend the new view before its first layout.
  syncOverlaySuspension()
  applyLayout(true)

  const surface = getSurface()
  const resizeObserver =
    typeof ResizeObserver !== 'undefined' && surface
      ? new ResizeObserver(() => {
          scheduleLayout()
        })
      : null
  if (resizeObserver && surface) {
    resizeObserver.observe(surface)
  }

  const mutationObserver =
    typeof MutationObserver !== 'undefined' && typeof document !== 'undefined' && document.body
      ? new MutationObserver((records) => {
          if (surface && records.some(({ target }) => target !== surface && target.contains(surface))) {
            scheduleLayout()
          }
          if (records.some(({ attributeName }) => !attributeName || OVERLAY_ATTRIBUTE_FILTER.includes(attributeName))) {
            scheduleOverlayCheck()
          }
        })
      : null
  if (mutationObserver && typeof document !== 'undefined' && document.body) {
    mutationObserver.observe(document.body, {
      childList: true,
      subtree: true,
      attributes: true,
      attributeFilter: OVERLAY_ATTRIBUTE_FILTER,
    })
    // Moving a panel without resizing it does not fire ResizeObserver. Only
    // watch layout attributes on the ancestor chain, not the whole chat.
    for (let parent = surface?.parentElement; parent && parent !== document.body; parent = parent.parentElement) {
      mutationObserver.observe(parent, { attributeFilter: ['style', 'class', 'data-side'] })
    }
  }

  if (typeof window !== 'undefined') {
    window.addEventListener('resize', scheduleLayout, { passive: true })
    window.addEventListener('scroll', scheduleLayout, { passive: true, capture: true })
  }

  return {
    syncNow: (force = false) => {
      applyLayout(force)
    },
    dispose: () => {
      if (disposed) return
      disposed = true
      suspensionSeq += 1
      if (rafId) {
        cancelAnimationFrame(rafId)
        rafId = 0
      }
      resizeObserver?.disconnect()
      mutationObserver?.disconnect()
      if (typeof window !== 'undefined') {
        window.removeEventListener('resize', scheduleLayout)
        window.removeEventListener('scroll', scheduleLayout, true)
      }
      setSnapshot('')
      if (isSuspendedForOverlay) {
        isSuspendedForOverlay = false
        void releaseSuspension(bridge, suspendToken).catch(() => {})
      }
      void bridge.layout(previewId, null).catch(() => {})
    },
  }
}
