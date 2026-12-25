import { nextTick, onScopeDispose, ref, watch, type ComputedRef, type Ref } from 'vue'
import { useEventListener, useIntersectionObserver, useResizeObserver } from '@vueuse/core'

export const OLDER_HISTORY_ROOT_MARGIN_PX = 200
const NEAR_BOTTOM_THRESHOLD_PX = 30

/**
 * Mirrors IntersectionObserver({ root: viewport, rootMargin: `${marginPx}px 0px 0px 0px`, threshold: 0 }).
 * Returns false when the scroll viewport is unmeasured/hidden so detached or
 * layout-less environments (e.g. jsdom without layout mocks) never fire spurious fetches.
 */
export function isOlderHistorySentinelInRange(
  viewport: HTMLElement | null,
  sentinel: HTMLElement | null,
  marginPx = OLDER_HISTORY_ROOT_MARGIN_PX,
): boolean {
  if (!viewport || !sentinel || !sentinel.isConnected || viewport.clientHeight <= 0) return false
  const marker = sentinel.getBoundingClientRect()
  const bounds = viewport.getBoundingClientRect()
  return marker.bottom >= bounds.top - marginPx && marker.top <= bounds.bottom
}

/**
 * True when the conversation is tall enough that scrolling to the bottom moves
 * the top sentinel outside the observer's top rootMargin. When false, the
 * sentinel stays intersecting even at the bottom and cannot re-trigger
 * IntersectionObserver on its own.
 */
export function canSentinelLeaveObserverRange(
  viewport: HTMLElement | null,
  sentinel: HTMLElement | null,
  marginPx = OLDER_HISTORY_ROOT_MARGIN_PX,
): boolean {
  if (!viewport || !sentinel || !sentinel.isConnected || viewport.clientHeight <= 0) return true
  const marker = sentinel.getBoundingClientRect()
  const bounds = viewport.getBoundingClientRect()
  const sentinelBottomInContent = marker.bottom - bounds.top + viewport.scrollTop
  const maxScrollTop = Math.max(0, viewport.scrollHeight - viewport.clientHeight)
  const sentinelBottomAtBottom = sentinelBottomInContent - maxScrollTop
  return sentinelBottomAtBottom < -marginPx
}

export function isViewportNearBottom(
  viewport: HTMLElement | null,
  thresholdPx = NEAR_BOTTOM_THRESHOLD_PX,
): boolean {
  if (!viewport || viewport.clientHeight <= 0) return false
  return viewport.scrollHeight - viewport.scrollTop - viewport.clientHeight < thresholdPx
}

export function shouldLoadOlderHistory(opts: {
  visible: boolean
  loadingInitial: boolean
  scrollLocked: boolean
  loadingOlder: boolean
  hasMoreOlder: boolean
  olderLoadFailed: boolean
  cursor: string | null
  autoPausedForCursor: string | null
}): boolean {
  if (!opts.visible) return false
  if (opts.loadingInitial || opts.scrollLocked) return false
  if (opts.loadingOlder || !opts.hasMoreOlder || opts.olderLoadFailed) return false
  if (!opts.cursor) return false
  if (opts.autoPausedForCursor !== null && opts.autoPausedForCursor === opts.cursor) return false
  return true
}

export function didOlderHistoryLoadMakeProgress(opts: {
  loadedCount: number
  previousCursor: string | null
  currentCursor: string | null
}): boolean {
  if (opts.loadedCount > 0) return true
  if (opts.previousCursor !== opts.currentCursor && opts.currentCursor !== null) return true
  return false
}

export interface UseOlderHistoryPaginationOptions {
  scrollEl: Ref<HTMLElement | null>
  contentEl?: Ref<HTMLElement | null>
  sentinelEl: Ref<HTMLElement | null>
  visible: Ref<boolean> | ComputedRef<boolean>
  loadingInitial: Ref<boolean> | ComputedRef<boolean>
  scrollLocked: Ref<boolean> | ComputedRef<boolean>
  loadingOlder: Ref<boolean> | ComputedRef<boolean>
  hasMoreOlder: Ref<boolean> | ComputedRef<boolean>
  olderLoadFailed: Ref<boolean> | ComputedRef<boolean>
  cursor: Ref<string | null> | ComputedRef<string | null>
  sessionKey: Ref<string> | ComputedRef<string>
  loadOlder: () => Promise<number>
  onBeforePrependAwayFromBottom?: () => void
  marginPx?: number
}

/**
 * Coordinates sentinel-based older-history loading for chat transcripts.
 *
 * IntersectionObserver is edge-triggered: if the top sentinel is already inside
 * rootMargin while initial history is still loading (or before any settled turn
 * provides a pagination cursor), rendering a short page never produces a second
 * intersection event. This composable rechecks sentinel geometry once readiness
 * or cursor state settles, continues backfilling while content is too short for
 * the sentinel to leave the observation zone, and stops automatically on errors
 * or stalled cursors while exposing a manual retry entry point.
 */
export function useOlderHistoryPagination(options: UseOlderHistoryPaginationOptions) {
  const marginPx = options.marginPx ?? OLDER_HISTORY_ROOT_MARGIN_PX
  const autoPausedForCursor = ref<string | null>(null)
  // A preview tab can switch sessions while the previous page is still loading.
  const loadingSessions = new Set<string>()
  let disposed = false
  let recheckToken = 0
  let recheckRaf: number | null = null
  let pendingRequireShortContent: boolean | null = null

  function cancelScheduledRecheck() {
    recheckToken += 1
    pendingRequireShortContent = null
    if (recheckRaf !== null && typeof cancelAnimationFrame === 'function') {
      cancelAnimationFrame(recheckRaf)
      recheckRaf = null
    }
  }

  async function runLoad(trigger: 'observer' | 'recheck' | 'manual') {
    const sessionBefore = options.sessionKey.value
    if (disposed || loadingSessions.has(sessionBefore)) return

    if (trigger === 'manual') {
      if (
        !options.visible.value
        || options.loadingInitial.value
        || options.loadingOlder.value
        || !options.hasMoreOlder.value
        || !options.cursor.value
      ) return
    } else if (!shouldLoadOlderHistory({
      visible: options.visible.value,
      loadingInitial: options.loadingInitial.value,
      scrollLocked: options.scrollLocked.value,
      loadingOlder: options.loadingOlder.value,
      hasMoreOlder: options.hasMoreOlder.value,
      olderLoadFailed: options.olderLoadFailed.value,
      cursor: options.cursor.value,
      autoPausedForCursor: autoPausedForCursor.value,
    })) {
      return
    }

    const cursorBefore = options.cursor.value
    if (!cursorBefore) return

    if (trigger === 'manual') {
      autoPausedForCursor.value = null
    }
    if (!isViewportNearBottom(options.scrollEl.value)) {
      options.onBeforePrependAwayFromBottom?.()
    }

    let loaded = 0
    loadingSessions.add(sessionBefore)
    try {
      loaded = await options.loadOlder()
    } catch (error) {
      if (options.sessionKey.value === sessionBefore) {
        autoPausedForCursor.value = cursorBefore
      }
      console.error('Failed to load older messages:', error)
      return
    } finally {
      loadingSessions.delete(sessionBefore)
    }

    if (disposed || options.sessionKey.value !== sessionBefore) return
    if (options.olderLoadFailed.value || !options.hasMoreOlder.value) return

    const cursorAfter = options.cursor.value
    if (!didOlderHistoryLoadMakeProgress({
      loadedCount: loaded,
      previousCursor: cursorBefore,
      currentCursor: cursorAfter,
    })) {
      autoPausedForCursor.value = cursorAfter ?? cursorBefore
      return
    }

    autoPausedForCursor.value = null
    scheduleRecheck({ requireShortContent: true })
  }

  function performRecheck(requireShortContent: boolean) {
    if (disposed || loadingSessions.has(options.sessionKey.value)) return
    if (!shouldLoadOlderHistory({
      visible: options.visible.value,
      loadingInitial: options.loadingInitial.value,
      scrollLocked: options.scrollLocked.value,
      loadingOlder: options.loadingOlder.value,
      hasMoreOlder: options.hasMoreOlder.value,
      olderLoadFailed: options.olderLoadFailed.value,
      cursor: options.cursor.value,
      autoPausedForCursor: autoPausedForCursor.value,
    })) return

    const viewport = options.scrollEl.value
    const sentinel = options.sentinelEl.value
    if (!isOlderHistorySentinelInRange(viewport, sentinel, marginPx)) return
    if (requireShortContent && canSentinelLeaveObserverRange(viewport, sentinel, marginPx)) return

    void runLoad('recheck')
  }

  function scheduleRecheck(opts: { requireShortContent?: boolean } = {}) {
    if (disposed) return
    const nextRequireShort = opts.requireShortContent === true
    if (pendingRequireShortContent === null) {
      pendingRequireShortContent = nextRequireShort
    } else if (!nextRequireShort) {
      // A full readiness recheck supersedes a short-content-only continuation.
      pendingRequireShortContent = false
    }

    const token = ++recheckToken
    void nextTick(() => {
      if (disposed || token !== recheckToken) return
      const run = () => {
        recheckRaf = null
        if (disposed || token !== recheckToken) return
        const requireShort = pendingRequireShortContent === true
        pendingRequireShortContent = null
        performRecheck(requireShort)
      }
      if (typeof requestAnimationFrame === 'function') {
        if (recheckRaf !== null && typeof cancelAnimationFrame === 'function') {
          cancelAnimationFrame(recheckRaf)
        }
        recheckRaf = requestAnimationFrame(run)
      } else {
        run()
      }
    })
  }

  useIntersectionObserver(
    options.sentinelEl,
    ([entry]) => {
      if (!entry) return
      if (!entry.isIntersecting) {
        autoPausedForCursor.value = null
        return
      }
      if (!options.visible.value) return
      void runLoad('observer')
    },
    {
      root: options.scrollEl,
      rootMargin: `${marginPx}px 0px 0px 0px`,
      threshold: 0,
    },
  )

  let lastViewportHeight = 0
  useResizeObserver(options.scrollEl, () => {
    const height = options.scrollEl.value?.clientHeight ?? 0
    if (height <= 0 || height === lastViewportHeight) return
    lastViewportHeight = height
    scheduleRecheck()
  })

  // Async layout settles (e.g. Markstream replacing offscreen intrinsic-size
  // placeholders or collapsible blocks shrinking) can collapse scrollHeight
  // right after initial paint, clamping scrollTop back to 0 and bringing the
  // top sentinel back into range without resizing the viewport or emitting a
  // fresh IntersectionObserver edge.
  let lastContentHeight = 0
  if (options.contentEl) {
    useResizeObserver(options.contentEl, () => {
      const height = options.contentEl?.value?.offsetHeight ?? options.scrollEl.value?.scrollHeight ?? 0
      const shrank = lastContentHeight > 0 && height > 0 && height < lastContentHeight
      lastContentHeight = height
      if (shrank) scheduleRecheck()
    })
  }

  // Upward-scroll safety net: if the user scrolls upward while the sentinel
  // stayed inside rootMargin (so IntersectionObserver emits no new edge), still
  // load older history. Downward scrolls and stationary scrollTop=0 prepends
  // are ignored.
  let lastScrollTop = 0
  watch(options.scrollEl, (el) => {
    lastScrollTop = el?.scrollTop ?? 0
  }, { immediate: true })
  useEventListener(options.scrollEl, 'scroll', () => {
    const viewport = options.scrollEl.value
    if (!viewport) return
    const nextTop = viewport.scrollTop
    const movedUp = nextTop < lastScrollTop
    lastScrollTop = nextTop
    if (!movedUp) return
    if (isOlderHistorySentinelInRange(viewport, options.sentinelEl.value, marginPx)) {
      void runLoad('observer')
    }
  }, { passive: true })

  watch(options.sessionKey, () => {
    autoPausedForCursor.value = null
    lastContentHeight = 0
    lastScrollTop = options.scrollEl.value?.scrollTop ?? 0
    cancelScheduledRecheck()
    scheduleRecheck()
  })

  watch(
    [
      options.visible,
      options.loadingInitial,
      options.scrollLocked,
      () => Boolean(options.cursor.value),
      options.hasMoreOlder,
      options.scrollEl,
      options.sentinelEl,
    ],
    ([visible, loadingInitial, scrollLocked, hasCursor, hasMoreOlder]) => {
      if (!visible || loadingInitial || scrollLocked || !hasCursor || !hasMoreOlder) return
      scheduleRecheck()
    },
    { flush: 'post' },
  )

  function retryOlderLoad() {
    void runLoad('manual')
  }

  onScopeDispose(() => {
    disposed = true
    cancelScheduledRecheck()
  })

  return {
    retryOlderLoad,
    scheduleRecheck,
  }
}
