import { useEffect, type RefObject } from 'react'

export interface ImeKeyboardLikeEvent {
  isComposing?: boolean
  keyCode?: number
  which?: number
  nativeEvent?: {
    isComposing?: boolean
    keyCode?: number
  }
}

/**
 * Unified IME composition guard covering Safari/Chrome/CJK keyCode 229 quirks.
 */
export function isImeComposing(event: ImeKeyboardLikeEvent | null | undefined): boolean {
  if (!event) return false
  if (event.isComposing === true || event.nativeEvent?.isComposing === true) return true
  if (event.keyCode === 229 || event.which === 229 || event.nativeEvent?.keyCode === 229) return true
  return false
}

const INPUT_OWNER_SELECTOR = [
  'input',
  'textarea',
  'select',
  '[contenteditable=""]',
  '[contenteditable="true"]',
  '[role="textbox"]',
  '[role="combobox"]',
  '[role="searchbox"]',
  '.monaco-editor',
  '.cm-editor',
  '.xterm',
  'canvas[data-novnc]',
  '[data-vnc-canvas]',
].join(',')

const PORTALLED_OVERLAY_SELECTOR = [
  '[role="dialog"]',
  '[role="alertdialog"]',
  '[role="menu"]',
  '[role="listbox"]',
  '[data-overlay-open="true"]',
].join(',')

function isTextInputOwner(target: EventTarget | null): boolean {
  if (!target || typeof HTMLElement === 'undefined' || !(target instanceof HTMLElement)) {
    return false
  }
  if (target.isContentEditable) return true
  return target.closest(INPUT_OWNER_SELECTOR) !== null
}

export function hasVisiblePortalledOverlay(doc: Document = document): boolean {
  const overlays = doc.querySelectorAll(PORTALLED_OVERLAY_SELECTOR)
  for (const el of overlays) {
    if (!(el instanceof HTMLElement)) continue
    if (el.getAttribute('aria-hidden') === 'true') continue
    if (el.hidden) continue
    if (el.getClientRects().length === 0) continue
    if (typeof getComputedStyle === 'function' && getComputedStyle(el).visibility === 'hidden') {
      continue
    }
    return true
  }
  return false
}

function shouldRedirectKeydownToComposer(event: KeyboardEvent): boolean {
  if (event.defaultPrevented) return false
  if (isImeComposing(event)) return false
  if (event.ctrlKey || event.metaKey || event.altKey) return false
  if (typeof document !== 'undefined' && isTextInputOwner(document.activeElement)) return false
  if (isTextInputOwner(event.target)) return false
  if (hasVisiblePortalledOverlay()) return false

  // Do not hijack Space when focused on a button or interactive control.
  if (event.key === ' ' && event.target instanceof HTMLElement) {
    if (event.target.closest('button, a, [role="button"], [role="checkbox"], [role="switch"]')) {
      return false
    }
  }

  // Only printable single characters trigger unfocused redirect.
  return event.key.length === 1
}

export interface UseComposerFocusControllerOptions {
  textareaRef: RefObject<HTMLTextAreaElement | null>
}

export function useComposerFocusController(options: UseComposerFocusControllerOptions) {
  const { textareaRef } = options

  useEffect(() => {
    if (typeof document === 'undefined') return

    const resolveDestination = (event: Event): HTMLTextAreaElement | null => {
      if (event.defaultPrevented) return null
      if (isTextInputOwner(document.activeElement) || isTextInputOwner(event.target)) return null
      const path = typeof event.composedPath === 'function' ? event.composedPath() : []
      if (path.some((node) => isTextInputOwner(node))) return null
      if (hasVisiblePortalledOverlay()) return null
      const el = textareaRef.current
      if (!el || !el.isConnected || el.disabled || el.readOnly || el.closest('[inert]')) return null
      if (el.getClientRects().length === 0) return null
      return el
    }

    // Focusing during keydown retargets the pending keypress at the composer.
    const handleKeyDown = (event: KeyboardEvent) => {
      if (!shouldRedirectKeydownToComposer(event)) return
      const el = resolveDestination(event)
      if (!el) return
      el.focus({ preventScroll: true })
    }

    const handlePaste = (event: ClipboardEvent) => {
      const el = resolveDestination(event)
      if (!el) return
      const clipboard = event.clipboardData
      if (!clipboard) return
      const hasFiles = (clipboard.files?.length ?? 0) > 0
      const text = clipboard.getData('text/plain')
      if (!hasFiles && !text) return

      el.focus({ preventScroll: true })
      if (!text) return
      event.preventDefault()
      el.setRangeText(text, el.selectionStart, el.selectionEnd, 'end')
      el.dispatchEvent(new Event('input', { bubbles: true }))
    }

    document.addEventListener('keydown', handleKeyDown)
    document.addEventListener('paste', handlePaste)
    return () => {
      document.removeEventListener('keydown', handleKeyDown)
      document.removeEventListener('paste', handlePaste)
    }
  }, [textareaRef])

  return {
    isImeComposing,
  }
}
