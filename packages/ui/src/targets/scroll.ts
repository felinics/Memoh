const DEFAULT_SCROLL_MARGIN_TOP = 72
export const DEFAULT_HIGHLIGHT_DURATION_MS = 1800

const FOCUSABLE_SELECTOR =
  'a[href], button:not([disabled]), input:not([disabled]), select:not([disabled]), textarea:not([disabled]), [tabindex]:not([tabindex="-1"])'

export function prefersReducedMotion(): boolean {
  if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') {
    return false
  }
  return window.matchMedia('(prefers-reduced-motion: reduce)').matches
}

function findNearestScrollableAncestor(element: HTMLElement): HTMLElement | null {
  for (let parent = element.parentElement; parent; parent = parent.parentElement) {
    if (parent.dataset.targetScrollContainer === 'true') return parent
    if (parent.scrollHeight <= parent.clientHeight) continue
    const { overflowY } = getComputedStyle(parent)
    if (overflowY === 'auto' || overflowY === 'scroll' || overflowY === 'overlay') return parent
  }
  return null
}

export function scrollAndFocusTarget(element: HTMLElement): () => void {
  const behavior = prefersReducedMotion() ? 'auto' : 'smooth'
  const previousMargin = element.style.scrollMarginTop

  element.style.scrollMarginTop = `${DEFAULT_SCROLL_MARGIN_TOP}px`

  const ancestor = findNearestScrollableAncestor(element)
  if (ancestor) {
    const ancestorRect = ancestor.getBoundingClientRect()
    const elementRect = element.getBoundingClientRect()
    const nextTop = Math.max(
      0,
      ancestor.scrollTop + (elementRect.top - ancestorRect.top) - DEFAULT_SCROLL_MARGIN_TOP,
    )
    ancestor.scrollTo({
      top: nextTop,
      behavior,
    })
  } else {
    element.scrollIntoView({
      block: 'center',
      inline: 'nearest',
      behavior,
    })
  }

  const addedTabIndex = !element.matches(FOCUSABLE_SELECTOR) && !element.hasAttribute('tabindex')
  if (addedTabIndex) element.setAttribute('tabindex', '-1')
  element.focus({ preventScroll: true })
  element.setAttribute('data-ui-target-highlighted', 'true')

  return () => {
    element.style.scrollMarginTop = previousMargin
    element.removeAttribute('data-ui-target-highlighted')
    if (addedTabIndex) element.removeAttribute('tabindex')
  }
}
