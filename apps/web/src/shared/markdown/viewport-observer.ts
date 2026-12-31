import { useEffect, useState, type RefObject } from 'react'

/**
 * Shared single-instance IntersectionObserver for viewport-gated Markdown blocks
 * (syntax-highlighted code blocks and Mermaid diagrams).
 *
 * Avoids allocating one IntersectionObserver per block across large transcripts
 * and lets off-screen blocks release heavy DOM subtrees (Shiki spans, SVG nodes)
 * back to lightweight fallbacks.
 */

type VisibilityCallback = (isIntersecting: boolean) => void

const callbacks = new WeakMap<Element, VisibilityCallback>()
let sharedObserver: IntersectionObserver | null = null

function getObserver(): IntersectionObserver | null {
  if (typeof IntersectionObserver === 'undefined') return null
  if (!sharedObserver) {
    sharedObserver = new IntersectionObserver(
      (entries) => {
        for (const entry of entries) {
          const cb = callbacks.get(entry.target)
          if (cb) {
            cb(entry.isIntersecting)
          }
        }
      },
      {
        rootMargin: '600px 0px',
        threshold: 0,
      },
    )
  }
  return sharedObserver
}

export function observeNearViewport(
  element: Element,
  onChange: VisibilityCallback,
): () => void {
  const observer = getObserver()
  if (!observer) {
    onChange(true)
    return () => {}
  }
  callbacks.set(element, onChange)
  observer.observe(element)
  return () => {
    callbacks.delete(element)
    observer.unobserve(element)
  }
}

export function useNearViewport(
  ref: RefObject<Element | null>,
  initialVisible = false,
): boolean {
  const [isNear, setIsNear] = useState(initialVisible)

  useEffect(() => {
    const el = ref.current
    if (!el) return
    return observeNearViewport(el, setIsNear)
  }, [ref])

  return isNear
}
