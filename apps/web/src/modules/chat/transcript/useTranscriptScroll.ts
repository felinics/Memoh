import { prefersReducedMotion } from '@memohai/ui'
import {
  useEffect,
  useEffectEvent,
  useLayoutEffect,
  useRef,
  useState,
  type RefObject,
} from 'react'
import { escapeAttrValue } from './send-flight'

const STICK_TO_BOTTOM_THRESHOLD_PX = 24
const JUMP_TO_BOTTOM_THRESHOLD_PX = 30
const LOAD_OLDER_THRESHOLD_PX = 180
const LAYOUT_SETTLE_MS = 260

type ScrollFollowMode = 'pinned' | 'free'

interface OlderScrollAnchor {
  readonly firstId: string
  readonly prevScrollHeight: number
  readonly prevScrollTop: number
}

function bottomGap(el: HTMLElement): number {
  return Math.max(0, el.scrollHeight - el.scrollTop - el.clientHeight)
}

function computeContentUnderDock(el: HTMLElement | null, hasBottomOverlay: boolean): boolean {
  if (!hasBottomOverlay || !el) return false
  if (el.scrollHeight <= el.clientHeight + 1) return false
  return bottomGap(el) > 20
}

function isDraftToSessionPromotion(prevScope: string, nextScope: string): boolean {
  const prevIdx = prevScope.indexOf(':')
  const nextIdx = nextScope.indexOf(':')
  if (prevIdx <= 0 || nextIdx <= 0) return false
  const prevBot = prevScope.slice(0, prevIdx)
  const nextBot = nextScope.slice(0, nextIdx)
  if (prevBot !== nextBot) return false
  return prevScope.slice(prevIdx + 1) === '__draft__' && nextScope.slice(nextIdx + 1) !== '__draft__'
}

export interface UseTranscriptScrollOptions {
  readonly scopeKey: string
  readonly viewportRef: RefObject<HTMLDivElement | null>
  readonly listContainerRef: RefObject<HTMLDivElement | null>
  readonly firstMessageId: string
  readonly lastMessageId: string
  readonly messageCount: number
  readonly totalSize?: number
  readonly isInitialLoading: boolean
  readonly isStreaming: boolean
  readonly scrollToBottomSignal: number
  readonly dockHeight: number
  readonly hasBottomOverlay: boolean
  readonly canLoadOlder: boolean
  readonly loadOlderFailed: boolean
  readonly onResetScope: (scopeKey: string) => void
  readonly onScrollToEndIndex: (lastIndex: number) => void
  readonly onLoadOlder: () => Promise<number>
}

export interface UseTranscriptScrollResult {
  readonly showJumpButton: boolean
  readonly hasContentUnderDock: boolean
  readonly isPinned: () => boolean
  readonly handleScroll: () => void
  readonly handleJumpToBottom: () => void
  readonly releasePin: () => void
  readonly pinAndFlushToBottom: () => void
  readonly markPinned: () => void
  readonly loadOlder: () => void
}

/**
 * Single-source-of-truth scroll & follow controller for `ChatTranscript`.
 *
 * State machine: `'pinned' | 'free'`.
 * - Tracks `lastScrollTopRef` so upward movement (even < 24px via trackpad or scrollbar drag)
 *   always unpins and never snaps back, while downward arrival re-pins cleanly.
 * - Uses a frame-rate-independent exponential-damping rAF follower for both active streaming
 *   and jump-to-bottom chases so the target always tracks live `scrollHeight` growth on every
 *   frame (never falling behind a moving stream bottom).
 * - Observes both the list container and trailing message row without inline ref churn.
 */
export function useTranscriptScroll({
  scopeKey,
  viewportRef,
  listContainerRef,
  firstMessageId,
  lastMessageId,
  messageCount,
  totalSize = 0,
  isInitialLoading,
  isStreaming,
  scrollToBottomSignal,
  dockHeight,
  hasBottomOverlay,
  canLoadOlder,
  loadOlderFailed,
  onResetScope,
  onScrollToEndIndex,
  onLoadOlder,
}: UseTranscriptScrollOptions): UseTranscriptScrollResult {
  const modeRef = useRef<ScrollFollowMode>('pinned')
  const isStreamingRef = useRef(isStreaming)
  const initializedScopeRef = useRef('')
  const activeScopeRef = useRef(scopeKey)
  const olderAnchorRef = useRef<OlderScrollAnchor | null>(null)
  const lastScrollTopRef = useRef(0)
  const writingScrollTopRef = useRef(false)
  const writeGuardRafRef = useRef<number | null>(null)
  const followRafRef = useRef<number | null>(null)
  const followLastTsRef = useRef(0)
  const jumpInFlightRef = useRef(false)
  const lastViewportWidthRef = useRef(0)
  const layoutResizeUntilRef = useRef(0)
  const touchStartRef = useRef<Touch | null>(null)
  const momentumTimerRef = useRef<number | null>(null)
  const autoPageRef = useRef<string | null>(null)
  const scopeKeyRef = useRef(scopeKey)
  const hasBottomOverlayRef = useRef(hasBottomOverlay)

  const [jumpState, setJumpState] = useState<{ scope: string; visible: boolean }>({
    scope: scopeKey,
    visible: false,
  })
  const showJumpButton = jumpState.scope === scopeKey && jumpState.visible

  const [dockElevatedState, setDockElevatedState] = useState<{ scope: string; elevated: boolean }>({
    scope: scopeKey,
    elevated: false,
  })
  const hasContentUnderDock = dockElevatedState.scope === scopeKey && dockElevatedState.elevated

  useLayoutEffect(() => {
    // The reply actions expand after the last text update. Keep following
    // that layout change only when the reader was still at the bottom.
    if (isStreamingRef.current && !isStreaming && scopeKeyRef.current === scopeKey && modeRef.current === 'pinned') {
      layoutResizeUntilRef.current = performance.now() + LAYOUT_SETTLE_MS
    }
    isStreamingRef.current = isStreaming
    scopeKeyRef.current = scopeKey
    hasBottomOverlayRef.current = hasBottomOverlay
  }, [isStreaming, scopeKey, hasBottomOverlay])

  function setJumpVisible(visible: boolean) {
    const activeKey = scopeKeyRef.current
    setJumpState((prev) =>
      prev.scope === activeKey && prev.visible === visible
        ? prev
        : { scope: activeKey, visible },
    )
  }

  function syncDockElevated(el: HTMLElement | null) {
    const activeKey = scopeKeyRef.current
    const elevated = computeContentUnderDock(el, hasBottomOverlayRef.current)
    setDockElevatedState((prev) =>
      prev.scope === activeKey && prev.elevated === elevated
        ? prev
        : { scope: activeKey, elevated },
    )
  }

  function clearWriteGuard() {
    if (writeGuardRafRef.current !== null) {
      cancelAnimationFrame(writeGuardRafRef.current)
      writeGuardRafRef.current = null
    }
    writingScrollTopRef.current = false
  }

  function cancelSmoothFollow() {
    if (followRafRef.current !== null) {
      cancelAnimationFrame(followRafRef.current)
      followRafRef.current = null
    }
    followLastTsRef.current = 0
    jumpInFlightRef.current = false
  }

  function stopAllAnimations() {
    cancelSmoothFollow()
    clearWriteGuard()
  }

  function writeScrollTop(el: HTMLElement, nextTop: number) {
    clearWriteGuard()
    writingScrollTopRef.current = true
    el.scrollTop = nextTop
    lastScrollTopRef.current = el.scrollTop
    syncDockElevated(el)
    writeGuardRafRef.current = requestAnimationFrame(() => {
      writeGuardRafRef.current = null
      writingScrollTopRef.current = false
    })
  }

  function flushToBottomNow() {
    if (touchStartRef.current || momentumTimerRef.current !== null) return
    cancelSmoothFollow()
    const el = viewportRef.current
    if (!el) return
    writeScrollTop(el, Math.max(0, el.scrollHeight - el.clientHeight))
    setJumpVisible(false)
  }

  function scheduleSmoothFollow(options?: { readonly force?: boolean }) {
    if (touchStartRef.current || momentumTimerRef.current !== null) return
    const el = viewportRef.current
    if (!el) return
    const force = options?.force === true
    if ((!isStreamingRef.current && !force) || prefersReducedMotion()) {
      flushToBottomNow()
      return
    }
    setJumpVisible(false)
    if (followRafRef.current !== null) return

    followLastTsRef.current = performance.now()
    const step = (now: number) => {
      followRafRef.current = null
      const viewport = viewportRef.current
      if (!viewport || modeRef.current !== 'pinned' || olderAnchorRef.current !== null) {
        followLastTsRef.current = 0
        jumpInFlightRef.current = false
        writingScrollTopRef.current = false
        return
      }
      const target = Math.max(0, viewport.scrollHeight - viewport.clientHeight)
      const remaining = target - viewport.scrollTop
      if (remaining <= 1) {
        jumpInFlightRef.current = false
        if (remaining > 0) {
          writeScrollTop(viewport, target)
        } else {
          clearWriteGuard()
        }
        followLastTsRef.current = 0
        return
      }
      const dt = Math.min(0.05, Math.max(0.004, (now - followLastTsRef.current) / 1000))
      followLastTsRef.current = now
      const damping = remaining > 1600 ? 26 : remaining > 480 ? 22 : 18
      const alpha = 1 - Math.exp(-damping * dt)
      const delta = Math.max(remaining * alpha, Math.min(remaining, 1.5))
      writingScrollTopRef.current = true
      viewport.scrollTop = Math.min(target, viewport.scrollTop + delta)
      lastScrollTopRef.current = viewport.scrollTop
      syncDockElevated(viewport)
      followRafRef.current = requestAnimationFrame(step)
    }

    followRafRef.current = requestAnimationFrame(step)
  }

  function unpinFromUserGesture() {
    stopAllAnimations()
    modeRef.current = 'free'
    const el = viewportRef.current
    if (!el) return
    lastScrollTopRef.current = el.scrollTop
    setJumpVisible(bottomGap(el) >= JUMP_TO_BOTTOM_THRESHOLD_PX)
  }

  function requestLoadOlder() {
    if (!canLoadOlder || olderAnchorRef.current || messageCount === 0 || !firstMessageId) {
      return
    }
    const el = viewportRef.current
    if (!el) return

    const anchor = {
      firstId: firstMessageId,
      prevScrollHeight: el.scrollHeight,
      prevScrollTop: el.scrollTop,
    }
    olderAnchorRef.current = anchor
    autoPageRef.current = firstMessageId
    // A successful prepend consumes its anchor in the layout effect, after
    // React commits the new rows. A stale request must not release a newer one.
    void onLoadOlder().then((loaded) => {
      if (!loaded && olderAnchorRef.current === anchor) olderAnchorRef.current = null
    })
  }

  const fillShortPage = useEffectEvent(() => {
    const el = viewportRef.current
    if (!el || el.clientHeight === 0 || el.scrollHeight > el.clientHeight + 1) return
    if (isInitialLoading || loadOlderFailed || initializedScopeRef.current !== scopeKey) return
    if (autoPageRef.current !== firstMessageId) requestLoadOlder()
  })

  useEffect(() => {
    const frame = requestAnimationFrame(fillShortPage)
    return () => cancelAnimationFrame(frame)
  }, [scopeKey, firstMessageId, messageCount, totalSize, canLoadOlder, isInitialLoading, loadOlderFailed])

  const onUnpinGesture = useEffectEvent(() => {
    unpinFromUserGesture()
  })

  const onInterruptJump = useEffectEvent(() => {
    if (!jumpInFlightRef.current) return
    cancelSmoothFollow()
    const el = viewportRef.current
    if (!el) return
    const gap = bottomGap(el)
    modeRef.current = gap < STICK_TO_BOTTOM_THRESHOLD_PX ? 'pinned' : 'free'
    setJumpVisible(gap >= JUMP_TO_BOTTOM_THRESHOLD_PX)
  })

  const onFollowGrowth = useEffectEvent(() => {
    scheduleSmoothFollow()
  })

  const onFlushBottom = useEffectEvent(() => {
    flushToBottomNow()
  })

  const onWriteScrollTop = useEffectEvent((el: HTMLElement, nextTop: number) => {
    writeScrollTop(el, nextTop)
  })

  const onReset = useEffectEvent((nextScopeKey: string) => {
    autoPageRef.current = null
    touchStartRef.current = null
    if (momentumTimerRef.current !== null) window.clearTimeout(momentumTimerRef.current)
    momentumTimerRef.current = null
    stopAllAnimations()
    onResetScope(nextScopeKey)
  })

  const onStopAnimations = useEffectEvent(() => {
    stopAllAnimations()
  })

  const onScrollToIndexEnd = useEffectEvent((lastIndex: number) => {
    onScrollToEndIndex(lastIndex)
  })

  const onSyncDockElevated = useEffectEvent((el: HTMLElement | null) => {
    syncDockElevated(el)
  })

  // Cleanup animations on unmount
  useEffect(() => {
    return () => {
      onStopAnimations()
    }
  }, [])

  // Single capture-phase gesture listener set on the transcript root
  useEffect(() => {
    const viewport = viewportRef.current
    if (!viewport) return
    const interactionRoot = viewport.parentElement ?? viewport

    const handleWheel = (event: WheelEvent) => {
      if (event.deltaY === 0) return
      if (event.deltaY < 0) {
        onUnpinGesture()
      }
    }

    const clearMomentum = () => {
      if (momentumTimerRef.current !== null) window.clearTimeout(momentumTimerRef.current)
      momentumTimerRef.current = null
    }
    const resumeFollow = () => {
      clearMomentum()
      if (modeRef.current === 'pinned' && !olderAnchorRef.current) onFollowGrowth()
    }
    const handleScrollEnd = () => {
      if (momentumTimerRef.current !== null) resumeFollow()
    }
    const handleTouchStart = (event: TouchEvent) => {
      clearMomentum()
      touchStartRef.current = event.touches[0] ?? null
      onInterruptJump()
      onStopAnimations()
    }

    const handleTouchMove = (event: TouchEvent) => {
      const start = touchStartRef.current
      const current = event.touches[0]
      if (!start || !current) return
      const dy = current.clientY - start.clientY
      if (dy >= 6 && dy >= Math.abs(current.clientX - start.clientX)) {
        onUnpinGesture()
      }
    }

    const handleTouchEnd = (event: TouchEvent) => {
      if (event.touches.length || !touchStartRef.current) return
      touchStartRef.current = null
      // WebKit can cancel touch delivery before the first inertial scroll.
      if (event.type === 'touchcancel') momentumTimerRef.current = window.setTimeout(resumeFollow, 500)
      else resumeFollow()
    }

    const handlePointerDown = (event: PointerEvent) => {
      if (event.pointerType === 'touch') return
      const target = event.target
      const isScrollbarPointer =
        target === viewport
        || (target instanceof Element && Boolean(target.closest('[data-slot="scroll-area-scrollbar"]')))
      if (isScrollbarPointer) {
        onUnpinGesture()
      } else if (jumpInFlightRef.current) {
        onInterruptJump()
      }
    }

    const handleKeyDown = (event: KeyboardEvent) => {
      const target = event.target
      if (
        target instanceof HTMLElement
        && (target.tagName === 'INPUT'
          || target.tagName === 'TEXTAREA'
          || target.isContentEditable)
      ) {
        return
      }
      if (
        event.key === 'ArrowUp'
        || event.key === 'PageUp'
        || event.key === 'Home'
        || (event.key === ' ' && event.shiftKey)
      ) {
        onUnpinGesture()
      }
    }

    interactionRoot.addEventListener('wheel', handleWheel, { capture: true, passive: true })
    viewport.addEventListener('scrollend', handleScrollEnd)
    interactionRoot.addEventListener('touchstart', handleTouchStart, { passive: true })
    interactionRoot.addEventListener('touchmove', handleTouchMove, { passive: true })
    interactionRoot.addEventListener('touchend', handleTouchEnd, { passive: true })
    interactionRoot.addEventListener('touchcancel', handleTouchEnd, { passive: true })
    interactionRoot.addEventListener('pointerdown', handlePointerDown, { passive: true })
    interactionRoot.addEventListener('keydown', handleKeyDown)

    return () => {
      interactionRoot.removeEventListener('wheel', handleWheel, { capture: true })
      clearMomentum()
      touchStartRef.current = null
      viewport.removeEventListener('scrollend', handleScrollEnd)
      interactionRoot.removeEventListener('touchstart', handleTouchStart)
      interactionRoot.removeEventListener('touchmove', handleTouchMove)
      interactionRoot.removeEventListener('touchend', handleTouchEnd)
      interactionRoot.removeEventListener('touchcancel', handleTouchEnd)
      interactionRoot.removeEventListener('pointerdown', handlePointerDown)
      interactionRoot.removeEventListener('keydown', handleKeyDown)
    }
  }, [viewportRef])

  // Scope reset + initial snap to bottom + preserve reading anchor after loading older history.
  // Runs in a single useLayoutEffect so scope reset ALWAYS precedes initial scroll positioning.
  useLayoutEffect(() => {
    if (activeScopeRef.current !== scopeKey) {
      const prevScope = activeScopeRef.current
      activeScopeRef.current = scopeKey
      const keepPromotedFlightState =
        isDraftToSessionPromotion(prevScope, scopeKey) && isStreamingRef.current
      if (keepPromotedFlightState) {
        initializedScopeRef.current = scopeKey
        onSyncDockElevated(viewportRef.current)
      } else {
        modeRef.current = 'pinned'
        olderAnchorRef.current = null
        lastScrollTopRef.current = 0
        onReset(scopeKey)
      }
    }

    const el = viewportRef.current
    if (!el) return
    lastViewportWidthRef.current = el.clientWidth
    onSyncDockElevated(el)

    const anchor = olderAnchorRef.current
    if (anchor && firstMessageId && firstMessageId !== anchor.firstId) {
      const heightDelta = el.scrollHeight - anchor.prevScrollHeight
      onWriteScrollTop(el, Math.max(0, anchor.prevScrollTop + heightDelta))
      olderAnchorRef.current = null
      return
    }

    if (messageCount === 0) return

    if (initializedScopeRef.current !== scopeKey) {
      initializedScopeRef.current = scopeKey
      modeRef.current = 'pinned'
      onScrollToIndexEnd(messageCount - 1)
      onWriteScrollTop(el, Math.max(0, el.scrollHeight - el.clientHeight))
      const raf = requestAnimationFrame(() => {
        if (modeRef.current === 'pinned') {
          onFlushBottom()
        }
      })
      return () => cancelAnimationFrame(raf)
    }

    if (modeRef.current === 'pinned' && olderAnchorRef.current === null) {
      onFlushBottom()
    }
  }, [scopeKey, firstMessageId, lastMessageId, messageCount, viewportRef])

  // Observe list container, viewport container (e.g. sidebar open/close resize), and active trailing message row.
  // Idle user disclosure toggles (error details, thought/tool accordions) must grow downward under the stationary
  // pointer rather than scrolling the transcript upward out from under the cursor.
  useEffect(() => {
    const container = listContainerRef.current
    const viewport = viewportRef.current
    if (!container) return
    if (viewport) {
      lastViewportWidthRef.current = viewport.clientWidth
    }

    const observer = new ResizeObserver((entries) => {
      const vp = viewportRef.current
      onSyncDockElevated(vp)
      fillShortPage()
      if (olderAnchorRef.current !== null) return
      if (modeRef.current !== 'pinned') {
        if (vp) {
          setJumpVisible(bottomGap(vp) >= JUMP_TO_BOTTOM_THRESHOLD_PX)
        }
        return
      }
      const viewportEntry = vp ? entries.find((entry) => entry.target === vp) : undefined
      if (viewportEntry && vp) {
        const nextWidth = vp.clientWidth
        const widthChanged = Math.abs(nextWidth - lastViewportWidthRef.current) > 0.5
        lastViewportWidthRef.current = nextWidth
        if (widthChanged) {
          layoutResizeUntilRef.current = performance.now() + LAYOUT_SETTLE_MS
        }
        onFlushBottom()
        return
      }
      if (isStreamingRef.current) {
        onFollowGrowth()
      } else if (performance.now() < layoutResizeUntilRef.current) {
        onFlushBottom()
      }
    })
    // A lazy image can finish after the initial scroll, while the virtual
    // list still has the height it measured before the image was decoded.
    const handleMediaLoad = (event: Event) => {
      if (modeRef.current === 'pinned' && (event.target instanceof HTMLImageElement || event.target instanceof HTMLVideoElement)) {
        layoutResizeUntilRef.current = performance.now() + LAYOUT_SETTLE_MS
      }
    }
    container.addEventListener('load', handleMediaLoad, true)
    container.addEventListener('loadedmetadata', handleMediaLoad, true)
    observer.observe(container)
    if (viewport) {
      observer.observe(viewport)
    }

    if (lastMessageId) {
      const trailingEl = container.querySelector<HTMLElement>(
        `[data-msg-key="${escapeAttrValue(lastMessageId)}"]`,
      )
      if (trailingEl) {
        observer.observe(trailingEl)
      }
    }

    return () => {
      container.removeEventListener('load', handleMediaLoad, true)
      container.removeEventListener('loadedmetadata', handleMediaLoad, true)
      observer.disconnect()
    }
  }, [scopeKey, lastMessageId, isInitialLoading, listContainerRef, viewportRef])

  // Keep the bottom edge anchored during layout changes, including the final reply actions.
  // Never fire during idle user clicks (e.g. expanding error details or thinking blocks) so buttons stay under the pointer.
  useLayoutEffect(() => {
    onSyncDockElevated(viewportRef.current)
    if (
      modeRef.current === 'pinned'
      && olderAnchorRef.current === null
      && !isStreamingRef.current
      && performance.now() < layoutResizeUntilRef.current
    ) {
      onFlushBottom()
    }
  }, [totalSize, scopeKey, viewportRef])

  // Keep pinned transcript flush when the floating ComposerDock changes height
  useLayoutEffect(() => {
    onSyncDockElevated(viewportRef.current)
    if (!hasBottomOverlay || dockHeight <= 0) return
    if (modeRef.current === 'pinned' && olderAnchorRef.current === null) {
      onFlushBottom()
    }
  }, [hasBottomOverlay, dockHeight, viewportRef])

  // Re-pin and snap to bottom synchronously before paint when the user explicitly submits a new message
  useLayoutEffect(() => {
    if (scrollToBottomSignal <= 0) return
    modeRef.current = 'pinned'
    onFlushBottom()
  }, [scrollToBottomSignal])

  function handleScroll() {
    const el = viewportRef.current
    if (!el) return
    const gap = bottomGap(el)
    const currentTop = Math.max(0, Math.min(el.scrollTop, el.scrollHeight - el.clientHeight))
    syncDockElevated(el)

    const scrolledUp = gap > 1 && currentTop < lastScrollTopRef.current - 1
    if (!scrolledUp && (followRafRef.current !== null || writingScrollTopRef.current)) {
      lastScrollTopRef.current = currentTop
      return
    }

    const scrolledDown = currentTop > lastScrollTopRef.current + 1
    lastScrollTopRef.current = currentTop

    if (scrolledUp) {
      stopAllAnimations()
      modeRef.current = 'free'
      setJumpVisible(gap >= JUMP_TO_BOTTOM_THRESHOLD_PX)
      if (!loadOlderFailed && currentTop <= LOAD_OLDER_THRESHOLD_PX) {
        requestLoadOlder()
      }
      return
    }

    if (gap < STICK_TO_BOTTOM_THRESHOLD_PX) {
      if (scrolledDown || modeRef.current === 'pinned') {
        modeRef.current = 'pinned'
        setJumpVisible(false)
      }
      return
    }

    if (
      modeRef.current === 'pinned'
      && olderAnchorRef.current === null
      && (isStreamingRef.current || performance.now() < layoutResizeUntilRef.current)
    ) {
      scheduleSmoothFollow()
      return
    }

    modeRef.current = 'free'
    setJumpVisible(gap >= JUMP_TO_BOTTOM_THRESHOLD_PX)
    if (!loadOlderFailed && currentTop <= LOAD_OLDER_THRESHOLD_PX) {
      requestLoadOlder()
    }
  }

  function handleJumpToBottom() {
    stopAllAnimations()
    const el = viewportRef.current
    if (!el) return
    modeRef.current = 'pinned'
    setJumpVisible(false)
    const gap = bottomGap(el)
    if (prefersReducedMotion() || gap < STICK_TO_BOTTOM_THRESHOLD_PX) {
      flushToBottomNow()
      return
    }
    jumpInFlightRef.current = true
    scheduleSmoothFollow({ force: true })
  }

  function pinAndFlushToBottom() {
    modeRef.current = 'pinned'
    flushToBottomNow()
  }

  function markPinned() {
    modeRef.current = 'pinned'
  }

  function isPinned() {
    return modeRef.current === 'pinned'
  }

  return {
    showJumpButton,
    hasContentUnderDock,
    isPinned,
    handleScroll,
    handleJumpToBottom,
    releasePin: unpinFromUserGesture,
    pinAndFlushToBottom,
    markPinned,
    loadOlder: requestLoadOlder,
  }
}
