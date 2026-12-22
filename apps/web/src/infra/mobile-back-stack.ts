import { useLayoutEffect, useRef } from 'react'
import { getActiveBackHistoryTracker } from './back-history'

type BackSource = 'native' | 'browser'
// A browser pop is already underway. A route-backed view lets it finish
// without dispatching a second Back or closing a local view underneath.
export type MobileBackHandler = (source: BackSource) => boolean | 'history'
export type MobileBackResult = 'handled' | 'exit'

interface RegisteredBackHandler {
  readonly id: number
  readonly priority: number
  readonly handler: MobileBackHandler
}

const MOBILE_BACK_DISMISS_EVENT = 'memoh:mobile-back-dismiss'

const OPEN_TRANSIENT_OVERLAY_SELECTOR = [
  '[data-mobile-back-dismissible="true"][data-open]',
  '[role="alertdialog"][data-open]',
  '[role="menu"][data-open]',
  '[role="listbox"][data-open]',
  '[role="dialog"][data-open]:not([data-mobile-back-managed="true"])',
  '.ui-popup[data-open]',
].join(', ')

const registeredHandlers: RegisteredBackHandler[] = []
let nextHandlerId = 1

function getOpenTransientOverlays(): HTMLElement[] {
  if (typeof document === 'undefined') return []
  const matches = document.querySelectorAll<HTMLElement>(OPEN_TRANSIENT_OVERLAY_SELECTOR)
  const active: HTMLElement[] = []
  for (const el of matches) {
    if (
      el.hasAttribute('data-ending-style')
      || el.hasAttribute('data-closed')
      || el.hasAttribute('data-exiting')
      || el.hasAttribute('inert')
    ) {
      continue
    }
    active.push(el)
  }
  return active
}

export function hasOpenTransientOverlay(): boolean {
  return getOpenTransientOverlays().length > 0
}

function closeTransientOverlay(topOverlay: HTMLElement): void {
  // Prefer non-bubbling direct dismiss so managed sheets (e.g. BottomSheet) close
  // cleanly without broadcasting a global Escape that could also close ModalShell.
  const dismissEvent = new CustomEvent(MOBILE_BACK_DISMISS_EVENT, {
    bubbles: false,
    cancelable: true,
  })
  if (!topOverlay.dispatchEvent(dismissEvent)) return

  // Guard underlying mobile-back-managed dialogs while falling back to Escape
  // for unmanaged Base UI popups (AlertDialog, Menu, Select, Popover).
  const root = document.documentElement
  root.dataset.mobileBackTransientDismiss = 'true'
  try {
    topOverlay.dispatchEvent(
      new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true }),
    )
  } finally {
    delete root.dataset.mobileBackTransientDismiss
  }
}

export function registerMobileBackHandler(
  handler: MobileBackHandler,
  priority = 0,
): () => void {
  const entry: RegisteredBackHandler = {
    id: nextHandlerId++,
    priority,
    handler,
  }
  registeredHandlers.push(entry)
  return () => {
    const idx = registeredHandlers.indexOf(entry)
    if (idx !== -1) {
      registeredHandlers.splice(idx, 1)
    }
  }
}

/**
 * Resolves a single mobile Back gesture in strict LIFO order:
 * 1. Topmost transient overlay (AlertDialog, BottomSheet, Menu, Popover) via Escape.
 * 2. Registered mobile view handlers ordered by `(priority desc, registration LIFO)`.
 */
export function dismissMobileLayer(source: BackSource = 'native'): boolean {
  const overlay = getOpenTransientOverlays().at(-1)
  if (overlay) {
    if (source === 'browser' && overlay.hasAttribute('data-mobile-back-history')) return false
    closeTransientOverlay(overlay)
    return true
  }

  const ordered = [...registeredHandlers].sort(
    (a, b) => b.priority - a.priority || b.id - a.id,
  )
  for (const entry of ordered) {
    const result = entry.handler(source)
    if (result === 'history') return false
    if (result) return true
  }

  return false
}

export function handleMobileBack(): MobileBackResult {
  if (dismissMobileLayer()) return 'handled'
  const tracker = getActiveBackHistoryTracker()
  if (tracker?.canGoBack()) {
    tracker.backOr('/')
    return 'handled'
  }

  return 'exit'
}

/**
 * Registers a LIFO back handler while the calling component is mounted and `enabled`.
 * Higher `priority` values take precedence when parent and child views mount in the same pass.
 */
export function useMobileBackHandler(
  handler: MobileBackHandler,
  enabled = true,
  priority = 0,
): void {
  const handlerRef = useRef(handler)

  useLayoutEffect(() => {
    handlerRef.current = handler
  })

  useLayoutEffect(() => {
    if (!enabled) return
    return registerMobileBackHandler((source) => handlerRef.current(source), priority)
  }, [enabled, priority])
}
