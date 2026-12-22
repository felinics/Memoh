import { CompositorSpring, PAGE_SPRING, VelocityTracker, rubberBand } from '@memohai/ui'
import { useEffect, useLayoutEffect, useRef, type ReactNode } from 'react'
import './mobile-nav-pager.css'

const SLOP = 8
const HORIZONTAL_RATIO = 1.2
const PROJECTION_S = 0.14
const OPEN_THRESHOLD = 0.42
const CLOSE_THRESHOLD = 0.55
const FLING_VELOCITY = 500
const OVERDRAG_RANGE = 60
const EDGE_DEADZONE_PX = 24

const NO_DRAG_SELECTOR = [
  'textarea',
  'input',
  'select',
  '[contenteditable="true"]',
  '[data-slot="input-group"]',
  '[role="dialog"]',
  '[role="alertdialog"]',
  '[role="menu"]',
  '[data-no-pager-drag]',
].join(', ')

const BLOCKING_OVERLAY_SELECTOR = [
  '[role="alertdialog"][data-open]:not([data-ending-style]):not([data-exiting="true"])',
  '[role="menu"][data-open]:not([data-ending-style]):not([data-exiting="true"])',
  '[role="listbox"][data-open]:not([data-ending-style]):not([data-exiting="true"])',
  '[role="dialog"][data-open]:not([data-ending-style]):not([data-exiting="true"])',
  '[role="dialog"][aria-modal="true"]:not([data-ending-style]):not([data-exiting="true"])',
  '.ui-popup[data-open]:not([data-ending-style]):not([data-exiting="true"])',
].join(', ')

function hasOpenBlockingOverlay(): boolean {
  if (typeof document === 'undefined') return false
  return document.querySelector(BLOCKING_OVERLAY_SELECTOR) !== null
}

function hasActiveTextSelection(): boolean {
  if (typeof window === 'undefined' || typeof window.getSelection !== 'function') return false
  const selection = window.getSelection()
  return Boolean(selection && !selection.isCollapsed && selection.toString().trim().length > 0)
}

function canInnerScrollHorizontally(target: Element | null, stopAt: Element, dx: number): boolean {
  if (!target) return false
  for (let el: Element | null = target; el && el !== stopAt; el = el.parentElement) {
    if (el.scrollWidth <= el.clientWidth + 1) continue
    const overflowX = getComputedStyle(el).overflowX
    if (overflowX !== 'auto' && overflowX !== 'scroll') continue
    // Swiping right (dx > 0) scrolls inner container toward the left edge;
    // swiping left (dx < 0) scrolls inner container toward the right edge.
    if (dx > 0 && el.scrollLeft > 1) return true
    if (dx < 0 && el.scrollLeft + el.clientWidth < el.scrollWidth - 1) return true
  }
  return false
}

function blurFocusedElement(): void {
  if (typeof document === 'undefined') return
  const active = document.activeElement
  if (active instanceof HTMLElement) {
    active.blur()
  }
}

function resetMainPageElement(el: HTMLDivElement | null): void {
  if (!el) return
  el.style.transform = ''
}

export interface MobileNavPagerProps {
  readonly open: boolean
  readonly onOpenChange: (open: boolean) => void
  readonly mainPageEl: HTMLDivElement | null
  readonly covered?: boolean
  readonly ariaLabel: string
  readonly children: ReactNode
}

type GestureState = 'pending' | 'dragging' | 'ignored' | null

/**
 * Full-width Two-Page mobile peer pager:
 * left page (`MobileHome`, 100vw) and right page (Chat main stage, 100vw) translate
 * 1:1 together on the GPU compositor with 120Hz spring physics and mid-air interruption.
 */
export function MobileNavPager({
  open,
  onOpenChange,
  mainPageEl,
  covered = false,
  ariaLabel,
  children,
}: MobileNavPagerProps) {
  const navPageRef = useRef<HTMLDivElement>(null)
  const mainPageElRef = useRef<HTMLDivElement | null>(null)
  const boundMainElRef = useRef<HTMLDivElement | null>(null)
  const widthRef = useRef(0)
  const releaseVelocityRef = useRef<number | null>(null)
  const springRef = useRef<CompositorSpring | null>(null)
  const trackerRef = useRef<VelocityTracker | null>(null)
  const gestureRef = useRef<GestureState>(null)
  const startRef = useRef({ x: 0, y: 0, value: 0 })
  const startTargetRef = useRef<Element | null>(null)
  const capturedPointerRef = useRef<{ el: Element; pointerId: number } | null>(null)
  const suppressClickUntilRef = useRef(0)

  const openRef = useRef(open)
  const coveredRef = useRef(covered)
  const onOpenChangeRef = useRef(onOpenChange)
  const prevOpenRef = useRef<boolean | null>(null)

  useLayoutEffect(() => {
    openRef.current = open
    coveredRef.current = covered
    onOpenChangeRef.current = onOpenChange
    mainPageElRef.current = mainPageEl
  })

  useLayoutEffect(() => {
    const navEl = navPageRef.current
    if (!navEl || !mainPageEl) {
      springRef.current?.cancelAnims()
      springRef.current = null
      boundMainElRef.current = null
      prevOpenRef.current = null
      return
    }

    mainPageElRef.current = mainPageEl
    const mainEl = mainPageElRef.current
    widthRef.current = navEl.offsetWidth || widthRef.current

    if (!springRef.current || boundMainElRef.current !== mainEl) {
      springRef.current?.cancelAnims()
      boundMainElRef.current = mainEl
      prevOpenRef.current = null
      springRef.current = new CompositorSpring(0, () => [
        {
          el: navPageRef.current,
          prop: 'transform',
          format: (x) => `translate3d(${(x - widthRef.current).toFixed(2)}px, 0, 0)`,
        },
        {
          el: mainPageElRef.current,
          prop: 'transform',
          format: (x) => `translate3d(${x.toFixed(2)}px, 0, 0)`,
        },
      ])
    }

    const prevOpen = prevOpenRef.current
    if (prevOpen === null) {
      prevOpenRef.current = open
      springRef.current.setImmediate(open ? widthRef.current : 0)
      return
    }

    if (prevOpen === open) return
    prevOpenRef.current = open

    if (open) {
      blurFocusedElement()
    }
    const velocity = releaseVelocityRef.current
    if (velocity === null) {
      springRef.current.setImmediate(open ? widthRef.current : 0)
      if (!window.matchMedia('(prefers-reduced-motion: reduce)').matches) {
        const incoming = open ? navEl : mainEl
        incoming.animate([{ opacity: 0 }, { opacity: 1 }], { duration: 160, easing: 'ease-out' })
      }
      return
    }
    releaseVelocityRef.current = null
    springRef.current.springTo(open ? widthRef.current : 0, velocity, PAGE_SPRING)
  }, [mainPageEl, open])

  useEffect(() => {
    const navEl = navPageRef.current
    const borrowedMain = mainPageElRef.current
    if (!navEl || !mainPageEl || !borrowedMain) return

    const tracker = trackerRef.current ?? new VelocityTracker()
    trackerRef.current = tracker

    const measure = () => {
      widthRef.current = navEl.offsetWidth || widthRef.current
    }

    const releaseCapture = () => {
      const captured = capturedPointerRef.current
      if (!captured) return
      capturedPointerRef.current = null
      try {
        if (captured.el.hasPointerCapture(captured.pointerId)) {
          captured.el.releasePointerCapture(captured.pointerId)
        }
      } catch {
        // Ignore if element unmounted or pointer already ended.
      }
    }

    const onPointerDown = (event: PointerEvent) => {
      if (coveredRef.current || hasOpenBlockingOverlay()) return
      if (event.button !== 0 || !event.isPrimary || !(event.target instanceof Element)) return
      if (
        event.pointerType === 'touch'
        && (event.clientX < EDGE_DEADZONE_PX || event.clientX > window.innerWidth - EDGE_DEADZONE_PX)
      ) {
        return
      }
      if (event.pointerType === 'mouse' && event.target.closest('.select-text')) return
      if (hasActiveTextSelection()) return
      const page = openRef.current ? navPageRef.current : mainPageElRef.current
      if (!page) return
      // Once the active page changes, a finger landing on the part of the
      // outgoing page still on screen hits the parent of the inert page.
      const resuming = event.target === page.parentElement
        && mainPageEl.getAnimations().some(animation => animation.playState === 'running')
      if (!page.contains(event.target) && !resuming) return
      if (event.target.closest(NO_DRAG_SELECTOR)) return

      gestureRef.current = 'pending'
      startTargetRef.current = event.target
      startRef.current = { x: event.clientX, y: event.clientY, value: 0 }
      tracker.reset()
      tracker.add(event.clientX)
    }

    const onPointerMove = (event: PointerEvent) => {
      const gesture = gestureRef.current
      if (!gesture || gesture === 'ignored' || !event.isPrimary) return

      const dx = event.clientX - startRef.current.x
      const dy = event.clientY - startRef.current.y
      const spring = springRef.current
      if (!spring) return

      if (gesture === 'pending') {
        if (Math.abs(dx) < SLOP && Math.abs(dy) < SLOP) return
        const horizontal = Math.abs(dx) > Math.abs(dy) * HORIZONTAL_RATIO
        const towardChange = (dx > 0 && !openRef.current) || (dx < 0 && openRef.current)
        const activePage = openRef.current ? navPageRef.current : mainPageElRef.current
        if (
          !horizontal
          || !towardChange
          || !activePage
          || hasActiveTextSelection()
          || canInnerScrollHorizontally(startTargetRef.current, activePage, dx)
        ) {
          gestureRef.current = 'ignored'
          return
        }
        gestureRef.current = 'dragging'
        measure()
        spring.sampleMidAirIfRunning()
        startRef.current = { x: event.clientX, y: event.clientY, value: spring.current }
        try {
          activePage.setPointerCapture(event.pointerId)
          capturedPointerRef.current = { el: activePage, pointerId: event.pointerId }
        } catch {
          // Synthetic or already-ended pointers may reject capture.
        }
        if (!openRef.current) {
          blurFocusedElement()
        }
      }

      tracker.add(event.clientX)
      const raw = startRef.current.value + (event.clientX - startRef.current.x)
      const x = raw < 0 ? rubberBand(raw, OVERDRAG_RANGE) : Math.min(raw, widthRef.current)
      spring.setImmediate(x, tracker.getVelocity())
    }

    const onPointerUp = (event: PointerEvent) => {
      if (!event.isPrimary) return
      releaseCapture()
      if (gestureRef.current === 'dragging') {
        suppressClickUntilRef.current = performance.now() + 80
        const v = tracker.getVelocity()
        const spring = springRef.current
        const w = widthRef.current
        const currentX = spring ? spring.current : 0
        const projected = currentX + v * PROJECTION_S
        const wasOpen = openRef.current
        const nextOpen = wasOpen
          ? !(projected < w * CLOSE_THRESHOLD || v < -FLING_VELOCITY)
          : projected > w * OPEN_THRESHOLD || v > FLING_VELOCITY

        if (nextOpen === wasOpen) {
          spring?.springTo(wasOpen ? w : 0, v, PAGE_SPRING)
        } else {
          releaseVelocityRef.current = v
          onOpenChangeRef.current(nextOpen)
        }
      }
      gestureRef.current = null
      startTargetRef.current = null
    }

    const onPointerCancel = (event: PointerEvent) => {
      if (!event.isPrimary) return
      releaseCapture()
      if (gestureRef.current === 'dragging') {
        springRef.current?.springTo(openRef.current ? widthRef.current : 0, 0, PAGE_SPRING)
      }
      gestureRef.current = null
      startTargetRef.current = null
    }

    const onClickCapture = (event: MouseEvent) => {
      if (performance.now() < suppressClickUntilRef.current) {
        event.stopPropagation()
        event.preventDefault()
      }
    }

    const resizeObserver = new ResizeObserver(() => {
      const prevW = widthRef.current
      measure()
      if (widthRef.current !== prevW && gestureRef.current !== 'dragging') {
        springRef.current?.setImmediate(openRef.current ? widthRef.current : 0)
      }
    })
    resizeObserver.observe(navEl)

    document.addEventListener('pointerdown', onPointerDown, { capture: true, passive: true })
    window.addEventListener('pointermove', onPointerMove, { passive: true })
    window.addEventListener('pointerup', onPointerUp, { passive: true })
    window.addEventListener('pointercancel', onPointerCancel, { passive: true })
    document.addEventListener('click', onClickCapture, true)

    return () => {
      if (boundMainElRef.current === borrowedMain) {
        springRef.current?.cancelAnims()
        springRef.current = null
        boundMainElRef.current = null
        prevOpenRef.current = null
      }
      releaseCapture()
      gestureRef.current = null
      startTargetRef.current = null
      resizeObserver.disconnect()
      document.removeEventListener('pointerdown', onPointerDown, { capture: true })
      window.removeEventListener('pointermove', onPointerMove)
      window.removeEventListener('pointerup', onPointerUp)
      window.removeEventListener('pointercancel', onPointerCancel)
      document.removeEventListener('click', onClickCapture, true)
      resetMainPageElement(borrowedMain)
    }
  }, [mainPageEl])

  return (
    <div
      ref={navPageRef}
      data-mobile-nav-page=""
      role="navigation"
      aria-label={ariaLabel}
      aria-hidden={!open || covered || undefined}
      inert={!open || covered || undefined}
      className="absolute inset-0 bg-page text-ink will-change-transform"
    >
      {children}
    </div>
  )
}
