import {
  createContext,
  useEffect,
  useLayoutEffect,
  useRef,
  useState,
  type CSSProperties,
  type KeyboardEvent,
  type PointerEvent as ReactPointerEvent,
  type ReactNode,
  type TransitionEvent,
} from 'react'
import { cn } from '../primitives/cn'
import { prefersReducedMotion } from '../targets/scroll'
import { useUiLabels } from '../primitives/ui-labels'

const UNMOUNT_FALLBACK_MS = 320
const OPEN_SETTLE_FALLBACK_MS = 360

export type PushDrawerSide = 'left' | 'right'

export const PushDrawerResizingContext = createContext(false)

export const PUSH_DRAWER_DEFAULTS = {
  left: {
    defaultWidth: 292,
    minWidth: 220,
    compactWidth: 64,
    maxWidth: 440,
  },
  right: {
    defaultWidth: 336,
    minWidth: 292,
    maxWidth: 640,
  },
} as const

export interface PushDrawerShellProps {
  readonly side: PushDrawerSide
  readonly open: boolean
  /** When false (e.g. draft sessions without a right panel), the drawer is omitted from layout. */
  readonly available?: boolean
  /** Controlled drawer width in pixels. */
  readonly width?: number
  readonly onWidthChange?: (nextWidth: number) => void
  /** Notifies callers while the width slide transition is in flight so heavy panel bodies can defer work until settled. */
  readonly onAnimatingChange?: (animating: boolean) => void
  readonly defaultWidth?: number
  readonly minWidth?: number
  /** Optional snap point below the minimum usable full width. */
  readonly compactWidth?: number
  readonly maxWidth?: number
  readonly resizable?: boolean
  readonly resizeLabel?: string
  /** Renders the 60px top feathered shield preventing header content from colliding with corner toggles. */
  readonly topShield?: boolean
  /** When true, children are only mounted while open (and during the close slide-out transition). */
  readonly unmountOnClose?: boolean
  /** Renders as a viewport-covering slide-over drawer while keeping children mounted across wide/tablet transitions. */
  readonly overlay?: boolean
  /** Called when clicking the backdrop scrim in overlay mode. */
  readonly onOverlayClose?: () => void
  readonly className?: string
  readonly innerClassName?: string
  readonly 'aria-label'?: string
  readonly children: ReactNode | ((compact: boolean) => ReactNode)
}

function clampWidth(value: number, min: number, max: number): number {
  return Math.min(max, Math.max(min, Math.round(value)))
}

/**
 * Wide-screen mirrored left/right push drawer.
 * Glides smoothly via width transition with a `contain: strict` fixed-width inner pane,
 * 6px outward-straddling 1.2px hairline resize handle (matching Memoh 1.0), and live 1:1
 * rAF resize that only persists on pointerup. A compact drawer snaps on release.
 */
export function PushDrawerShell({
  side,
  open,
  available = true,
  width: controlledWidth,
  onWidthChange,
  onAnimatingChange,
  defaultWidth: defaultWidthProp,
  minWidth: minWidthProp,
  compactWidth,
  maxWidth: maxWidthProp,
  resizable = true,
  resizeLabel,
  topShield = true,
  unmountOnClose = false,
  overlay = false,
  onOverlayClose,
  className,
  innerClassName,
  'aria-label': ariaLabel,
  children,
}: PushDrawerShellProps) {
  const defaults = PUSH_DRAWER_DEFAULTS[side]
  const defaultWidth = defaultWidthProp ?? defaults.defaultWidth
  const minWidth = minWidthProp ?? defaults.minWidth
  const maxWidth = maxWidthProp ?? defaults.maxWidth

  const labels = useUiLabels()
  const [uncontrolledWidth, setUncontrolledWidth] = useState(defaultWidth)
  const [resizing, setResizing] = useState(false)
  const [closing, setClosing] = useState(false)
  const [animating, setAnimating] = useState(false)
  const [prevOpen, setPrevOpen] = useState(open)
  const shellRef = useRef<HTMLDivElement>(null)
  const cleanupDragRef = useRef<(() => void) | null>(null)
  const onAnimatingChangeRef = useRef(onAnimatingChange)

  useEffect(() => {
    onAnimatingChangeRef.current = onAnimatingChange
  }, [onAnimatingChange])

  if (open !== prevOpen) {
    setPrevOpen(open)
    if (overlay || prefersReducedMotion()) {
      setClosing(false)
      setAnimating(false)
    } else if (open) {
      setClosing(false)
      setAnimating(true)
    } else {
      setClosing(true)
      setAnimating(true)
    }
  }
  if (overlay && (animating || closing)) {
    setAnimating(false)
    setClosing(false)
  }

  useEffect(() => {
    onAnimatingChangeRef.current?.(animating)
  }, [animating])

  useEffect(() => {
    if (!animating) return
    const timer = setTimeout(() => {
      setAnimating(false)
      setClosing(false)
    }, open ? OPEN_SETTLE_FALLBACK_MS : UNMOUNT_FALLBACK_MS)
    return () => clearTimeout(timer)
  }, [animating, open])

  const shouldRenderChildren = !unmountOnClose || open || closing

  function handleShellTransitionEnd(event: TransitionEvent<HTMLDivElement>) {
    if (event.target !== event.currentTarget || event.propertyName !== 'width') {
      return
    }
    setAnimating(false)
    if (!open) {
      setClosing(false)
    }
  }

  const width = controlledWidth ?? uncontrolledWidth
  const currentWidth = width === compactWidth ? width : clampWidth(width, minWidth, maxWidth)
  const snapPoint = compactWidth === undefined ? minWidth : (minWidth + compactWidth) / 2
  const targetCompact = compactWidth !== undefined && currentWidth < snapPoint
  const [compact, setCompact] = useState(targetCompact)
  const paneRef = useRef<HTMLElement>(null)
  // Drive external chrome (toggle button / header reserve) from committed width as soon as a
  // transition starts so it runs in lockstep with `--drawer-size` instead of reacting late.
  // Keep folded content mounted until ResizeObserver crosses `snapPoint` while collapsing so it
  // fades out to opacity 0 via CSS `--detail`, while un-folding immediately on expand so it
  // fades in from opacity 0 instead of popping in at ~90% opacity.
  const chromeCompact = resizing ? compact : targetCompact
  const contentCompact = compact && (resizing || targetCompact)

  // Follow the visible width for keyboard focus and hit testing. The committed
  // width may already be at the opposite end while the pane is still settling.
  useLayoutEffect(() => {
    const pane = paneRef.current
    if (!pane || compactWidth === undefined || overlay) return
    let previous: boolean | undefined
    const observer = new ResizeObserver(([entry]) => {
      if (!entry) return
      const next = entry.contentRect.width < snapPoint
      if (previous === next) return
      previous = next
      setCompact(next)
    })
    observer.observe(pane)
    return () => observer.disconnect()
  }, [available, compactWidth, overlay, snapPoint])

  useEffect(() => {
    if (overlay) {
      cleanupDragRef.current?.()
      cleanupDragRef.current = null
    }
  }, [overlay])

  useLayoutEffect(() => {
    if (!overlay || !open || !paneRef.current) return
    const drawer = paneRef.current
    const trigger = document.activeElement
    const activeInsideDrawer = trigger instanceof Node && drawer.contains(trigger)
    const hasOpenDialog = Boolean(
      document.querySelector(
        '[role="dialog"][data-open]:not([data-mobile-back-managed="true"]), [role="alertdialog"][data-open]',
      ),
    )
    if (!activeInsideDrawer && !hasOpenDialog) {
      drawer.focus({ preventScroll: true })
    }
    return () => {
      // React removes inert from the underlying page during this same commit.
      queueMicrotask(() => {
        const active = document.activeElement
        if (active !== document.body && !drawer.contains(active)) return
        if (trigger instanceof HTMLElement && trigger.isConnected) trigger.focus({ preventScroll: true })
      })
    }
  }, [overlay, open])

  function updateWidth(next: number) {
    const clamped = next === compactWidth ? next : clampWidth(next, minWidth, maxWidth)
    if (controlledWidth === undefined) {
      setUncontrolledWidth(clamped)
    }
    onWidthChange?.(clamped)
  }

  useEffect(() => {
    return () => {
      cleanupDragRef.current?.()
      cleanupDragRef.current = null
    }
  }, [])

  if (!available) {
    return null
  }

  function handleResizeStart(event: ReactPointerEvent<HTMLDivElement>) {
    if (!resizable || !open || overlay) return
    if (event.pointerType === 'mouse' && event.button !== 0) return
    event.preventDefault()

    cleanupDragRef.current?.()

    const startX = event.clientX
    if (!shellRef.current) return
    const shell = shellRef.current
    const handle = event.currentTarget
    const pointerId = event.pointerId
    try {
      handle.setPointerCapture(pointerId)
    } catch {
      // Ignore synthetic events or environments that reject pointer capture.
    }
    const startWidth = compactWidth === undefined ? currentWidth : shell.getBoundingClientRect().width
    let pendingWidth = startWidth
    let lastAppliedWidth = startWidth
    let crossedMinimum = startWidth < minWidth
    let rafId = 0
    const prevCursor = document.body.style.cursor
    document.body.style.cursor = 'col-resize'
    setResizing(true)

    function applyLiveWidth() {
      rafId = 0
      if (compactWidth !== undefined) {
        // No lag during ordinary panel resizing. Smooth fast pointer moves
        // through the compact range so they cannot skip the intermediate layout.
        crossedMinimum ||= pendingWidth < minWidth
        if (crossedMinimum) {
          const distance = Math.abs(pendingWidth - lastAppliedWidth)
          const duration = Math.min(220, Math.max(65, distance * 1.3))
          shell.style.setProperty('--drawer-follow', `${duration}ms`)
        }
        lastAppliedWidth = pendingWidth
        shell.style.setProperty('--drawer-drag', String(pendingWidth))
      } else {
        shell.style.setProperty('--drawer-w', `${pendingWidth}px`)
      }
    }

    function handleMove(moveEvent: PointerEvent) {
      if (moveEvent.pointerId !== pointerId) return
      const delta = side === 'left' ? moveEvent.clientX - startX : startX - moveEvent.clientX
      const next = clampWidth(startWidth + delta, compactWidth ?? minWidth, maxWidth)
      if (next === pendingWidth) return
      pendingWidth = next
      if (!rafId) rafId = requestAnimationFrame(applyLiveWidth)
    }

    function stopDrag(commit = true) {
      if (rafId) {
        cancelAnimationFrame(rafId)
        rafId = 0
      }
      try {
        if (handle.hasPointerCapture(pointerId)) {
          handle.releasePointerCapture(pointerId)
        }
      } catch {
        // Ignore if element unmounted or capture already released.
      }
      document.body.style.cursor = prevCursor
      window.removeEventListener('pointermove', handleMove)
      window.removeEventListener('pointerup', handlePointerUp)
      window.removeEventListener('pointercancel', handlePointerCancel)
      cleanupDragRef.current = null
      const didCommit = commit && pendingWidth !== startWidth
      const nextRest = didCommit
        ? compactWidth !== undefined && pendingWidth < snapPoint
          ? compactWidth
          : clampWidth(pendingWidth, minWidth, maxWidth)
        : currentWidth
      if (compactWidth !== undefined) {
        // Update `--drawer-rest` synchronously before removing `--drawer-drag` so `--drawer-size`
        // never briefly reverts to the pre-drag resting width before React commits.
        shell.style.setProperty('--drawer-rest', String(nextRest))
        shell.style.removeProperty('--drawer-follow')
        shell.style.removeProperty('--drawer-drag')
      } else if (commit) {
        applyLiveWidth()
      } else {
        shell.style.setProperty('--drawer-w', `${currentWidth}px`)
      }
      setResizing(false)
      if (didCommit) {
        updateWidth(nextRest)
      }
    }

    function handlePointerUp(upEvent: PointerEvent) {
      if (upEvent.pointerId !== pointerId) return
      stopDrag(true)
    }

    function handlePointerCancel(cancelEvent: PointerEvent) {
      if (cancelEvent.pointerId !== pointerId) return
      stopDrag(false)
    }

    cleanupDragRef.current = () => stopDrag(false)
    window.addEventListener('pointermove', handleMove)
    window.addEventListener('pointerup', handlePointerUp)
    window.addEventListener('pointercancel', handlePointerCancel)
  }

  function handleResizeKeyDown(event: KeyboardEvent<HTMLDivElement>) {
    if (!resizable || !open) return
    const step = event.shiftKey ? 32 : 16
    if (event.key === 'ArrowLeft' || event.key === 'ArrowRight') {
      event.preventDefault()
      const growing = (event.key === 'ArrowRight') === (side === 'left')
      if (compactWidth !== undefined && currentWidth <= minWidth && !growing) {
        updateWidth(compactWidth)
      } else {
        updateWidth(currentWidth + (growing ? step : -step))
      }
    } else if (event.key === 'Home') {
      event.preventDefault()
      updateWidth(defaultWidth)
    }
  }

  const isLeft = side === 'left'
  const effectiveResizeLabel =
    resizeLabel ?? (isLeft ? (labels.resizeSidebar ?? labels.resizePanel) : labels.resizePanel)

  return (
    <div
      ref={shellRef}
      data-side={side}
      data-open={open ? 'true' : 'false'}
      data-animating={!overlay && animating ? 'true' : undefined}
      data-snappable={!overlay && compactWidth !== undefined ? true : undefined}
      data-compact={!overlay && chromeCompact && open ? true : undefined}
      data-resizing={!overlay ? (resizing ? 'true' : 'false') : undefined}
      aria-hidden={!open || undefined}
      onTransitionEnd={overlay ? undefined : handleShellTransitionEnd}
      style={overlay
        ? undefined
        : ((compactWidth === undefined
            ? { '--drawer-w': `${currentWidth}px` }
            : {
                '--drawer-rest': currentWidth,
                '--drawer-min': minWidth,
                '--drawer-range': Math.max(1, minWidth - compactWidth),
              }) as CSSProperties & Record<`--${string}`, string | number>)}
      className={cn(
        overlay
          ? [
              'fixed inset-0 z-40 flex overflow-clip transition-opacity duration-200',
              !isLeft && 'justify-end',
              open ? 'pointer-events-auto opacity-100' : 'pointer-events-none opacity-0',
            ]
          : 'ui-drawer-shell relative flex h-full shrink-0 overflow-visible',
        className,
      )}
    >
      {overlay ? (
        <div
          key="scrim"
          aria-hidden="true"
          onClick={onOverlayClose}
          className="absolute inset-0 bg-scrim"
        />
      ) : null}

      <div
        key="frame"
        className={cn(
          overlay
            ? 'relative z-10 flex h-full'
            : [
                'relative flex h-full w-full min-h-0 min-w-0 overflow-clip',
                isLeft ? 'justify-end' : 'surface-neutral-scope justify-start',
              ],
        )}
      >
        {topShield && !overlay && (
          <div
            key="top-shield"
            aria-hidden="true"
            className={cn(
              'pointer-events-none absolute top-0 z-10 h-[54px]',
              isLeft
                ? 'left-0 w-[calc(60px+var(--desktop-traffic-light-inset,0px))] bg-gradient-to-r from-rail from-75% to-transparent'
                : 'right-0 w-[60px] bg-gradient-to-l from-page from-75% to-transparent',
            )}
          />
        )}

        <aside
          key="pane"
          ref={paneRef}
          tabIndex={overlay ? -1 : undefined}
          role={overlay ? 'dialog' : undefined}
          aria-modal={overlay ? (open || undefined) : undefined}
          aria-label={ariaLabel}
          inert={!open || undefined}
          style={overlay ? undefined : { width: 'var(--drawer-w)' }}
          className={cn(
            overlay
              ? [
                  'relative flex h-full flex-col min-h-0 min-w-0 overflow-clip transition-transform duration-200',
                  isLeft
                    ? 'w-[min(308px,86vw)] border-r border-line bg-rail text-sidebar-ink'
                    : 'surface-neutral-scope w-[min(480px,100vw)] border-l border-line bg-page text-ink',
                  open ? 'translate-x-0' : isLeft ? '-translate-x-full' : 'translate-x-full',
                ]
              : [
                  'ui-drawer-pane flex h-full shrink-0 flex-col min-h-0 min-w-0 overflow-clip',
                  isLeft ? 'bg-rail text-sidebar-ink' : 'bg-page text-ink',
                ],
            innerClassName,
          )}
        >
          <PushDrawerResizingContext value={resizing}>
            {shouldRenderChildren && (typeof children === 'function' ? children(overlay ? false : contentCompact) : children)}
          </PushDrawerResizingContext>
        </aside>
      </div>

      {!overlay && resizable && open && (
        <div
          key="resizer"
          role="separator"
          aria-orientation="vertical"
          aria-label={effectiveResizeLabel}
          aria-valuenow={currentWidth}
          aria-valuemin={compactWidth ?? minWidth}
          aria-valuemax={maxWidth}
          tabIndex={0}
          onPointerDown={handleResizeStart}
          onDoubleClick={() => updateWidth(defaultWidth)}
          onKeyDown={handleResizeKeyDown}
          className={cn(
            'group/resize absolute inset-y-0 z-30 w-1.5 cursor-col-resize touch-none select-none outline-none [-webkit-app-region:no-drag] [@media(pointer:coarse)]:w-4',
            isLeft
              ? 'left-[calc(100%-1px)] [@media(pointer:coarse)]:left-[calc(100%-6px)]'
              : 'right-[calc(100%-1px)] [@media(pointer:coarse)]:right-[calc(100%-6px)]',
          )}
        >
          <div
            className={cn(
              'pointer-events-none absolute inset-y-0 w-[1.2px] transition-colors duration-150',
              isLeft
                ? 'left-px [@media(pointer:coarse)]:left-1.5'
                : 'right-px [@media(pointer:coarse)]:right-1.5',
              resizing
                ? 'bg-line-strong'
                : 'bg-transparent group-hover/resize:bg-line-strong group-focus-visible/resize:bg-accent',
            )}
          />
        </div>
      )}
    </div>
  )
}
