// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { effectScope, nextTick, ref } from 'vue'
import {
  canSentinelLeaveObserverRange,
  didOlderHistoryLoadMakeProgress,
  isOlderHistorySentinelInRange,
  isViewportNearBottom,
  shouldLoadOlderHistory,
  useOlderHistoryPagination,
} from './useOlderHistoryPagination'

interface LayoutState {
  clientHeight: number
  scrollHeight: number
  scrollTop: number
  sentinelTopInContent: number
}

function createMockScrollContainer(initial: LayoutState) {
  const state = { ...initial }
  const viewport = document.createElement('div')
  const sentinel = document.createElement('div')
  viewport.append(sentinel)
  document.body.append(viewport)

  Object.defineProperty(viewport, 'clientHeight', {
    configurable: true,
    get: () => state.clientHeight,
  })
  Object.defineProperty(viewport, 'scrollHeight', {
    configurable: true,
    get: () => state.scrollHeight,
  })
  Object.defineProperty(viewport, 'scrollTop', {
    configurable: true,
    get: () => state.scrollTop,
    set: (value: number) => {
      state.scrollTop = value
    },
  })

  viewport.getBoundingClientRect = () => ({
    top: 0,
    bottom: state.clientHeight,
    left: 0,
    right: 800,
    width: 800,
    height: state.clientHeight,
    x: 0,
    y: 0,
    toJSON: () => ({}),
  })
  sentinel.getBoundingClientRect = () => {
    const top = state.sentinelTopInContent - state.scrollTop
    return {
      top,
      bottom: top + 1,
      left: 0,
      right: 800,
      width: 800,
      height: 1,
      x: 0,
      y: top,
      toJSON: () => ({}),
    }
  }

  return {
    viewport,
    sentinel,
    state,
    cleanup: () => viewport.remove(),
  }
}

async function flushFrames() {
  for (let i = 0; i < 4; i += 1) {
    await nextTick()
    await new Promise(resolve => setTimeout(resolve, 0))
  }
}

describe('useOlderHistoryPagination pure helpers', () => {
  it('checks whether the top sentinel sits inside the 200px top rootMargin', () => {
    const mock = createMockScrollContainer({
      clientHeight: 500,
      scrollHeight: 624,
      scrollTop: 124,
      sentinelTopInContent: 24,
    })
    try {
      // Sentinel is at y = 24 - 124 = -100, still inside [-200, 500].
      expect(isOlderHistorySentinelInRange(mock.viewport, mock.sentinel)).toBe(true)

      // Long list scrolled to bottom: sentinel at y = 24 - 1500 = -1476 < -200.
      mock.state.scrollHeight = 2000
      mock.state.scrollTop = 1500
      expect(isOlderHistorySentinelInRange(mock.viewport, mock.sentinel)).toBe(false)

      // Unmeasured/hidden viewport returns false.
      mock.state.clientHeight = 0
      mock.state.scrollTop = 0
      expect(isOlderHistorySentinelInRange(mock.viewport, mock.sentinel)).toBe(false)
    } finally {
      mock.cleanup()
    }
  })

  it('detects whether scrolling to the bottom can move the sentinel outside observer range', () => {
    const mock = createMockScrollContainer({
      clientHeight: 500,
      scrollHeight: 624,
      scrollTop: 124,
      sentinelTopInContent: 24,
    })
    try {
      // At bottom (scrollTop=124), sentinel bottom is 25 - 124 = -99 >= -200 -> cannot leave.
      expect(canSentinelLeaveObserverRange(mock.viewport, mock.sentinel)).toBe(false)

      // Content fits viewport -> cannot leave.
      mock.state.scrollHeight = 300
      mock.state.scrollTop = 0
      expect(canSentinelLeaveObserverRange(mock.viewport, mock.sentinel)).toBe(false)

      // At bottom (scrollTop=230), sentinel bottom is 25 - 230 = -205 < -200 -> can leave.
      mock.state.scrollHeight = 730
      mock.state.scrollTop = 0
      expect(canSentinelLeaveObserverRange(mock.viewport, mock.sentinel)).toBe(true)
    } finally {
      mock.cleanup()
    }
  })

  it('checks near-bottom threshold and load progress guards', () => {
    const mock = createMockScrollContainer({
      clientHeight: 500,
      scrollHeight: 600,
      scrollTop: 100,
      sentinelTopInContent: 24,
    })
    try {
      expect(isViewportNearBottom(mock.viewport)).toBe(true)
      mock.state.scrollTop = 0
      expect(isViewportNearBottom(mock.viewport)).toBe(false)
    } finally {
      mock.cleanup()
    }

    expect(shouldLoadOlderHistory({
      visible: true,
      loadingInitial: false,
      scrollLocked: false,
      loadingOlder: false,
      hasMoreOlder: true,
      olderLoadFailed: false,
      cursor: 'msg-1',
      autoPausedForCursor: null,
    })).toBe(true)
    expect(shouldLoadOlderHistory({
      visible: true,
      loadingInitial: false,
      scrollLocked: false,
      loadingOlder: false,
      hasMoreOlder: true,
      olderLoadFailed: true,
      cursor: 'msg-1',
      autoPausedForCursor: null,
    })).toBe(false)
    expect(shouldLoadOlderHistory({
      visible: true,
      loadingInitial: false,
      scrollLocked: false,
      loadingOlder: false,
      hasMoreOlder: true,
      olderLoadFailed: false,
      cursor: 'msg-1',
      autoPausedForCursor: 'msg-1',
    })).toBe(false)

    expect(didOlderHistoryLoadMakeProgress({
      loadedCount: 0,
      previousCursor: 'msg-1',
      currentCursor: 'msg-1',
    })).toBe(false)
    expect(didOlderHistoryLoadMakeProgress({
      loadedCount: 2,
      previousCursor: 'msg-1',
      currentCursor: 'msg-1',
    })).toBe(true)
    expect(didOlderHistoryLoadMakeProgress({
      loadedCount: 0,
      previousCursor: 'msg-2',
      currentCursor: 'msg-1',
    })).toBe(true)
  })
})

describe('useOlderHistoryPagination reactive behavior', () => {
  let ioCallback: ((entries: IntersectionObserverEntry[]) => void) | null = null
  const resizeCallbacks = new Map<Element, () => void>()

  beforeEach(() => {
    ioCallback = null
    resizeCallbacks.clear()
    vi.stubGlobal('requestAnimationFrame', (cb: FrameRequestCallback) => {
      return window.setTimeout(() => cb(performance.now()), 0)
    })
    vi.stubGlobal('cancelAnimationFrame', (id: number) => {
      window.clearTimeout(id)
    })
    vi.stubGlobal('IntersectionObserver', class {
      constructor(cb: (entries: IntersectionObserverEntry[]) => void) {
        ioCallback = cb
      }

      observe() {}
      unobserve() {}
      disconnect() {}
    })
    vi.stubGlobal('ResizeObserver', class {
      private cb: () => void
      constructor(cb: () => void) {
        this.cb = cb
      }

      observe(target: Element) {
        resizeCallbacks.set(target, this.cb)
      }

      unobserve(target: Element) {
        resizeCallbacks.delete(target)
      }

      disconnect() {}
    })
  })

  afterEach(() => {
    vi.unstubAllGlobals()
  })

  function emitIntersection(isIntersecting: boolean) {
    ioCallback?.([{ isIntersecting } as IntersectionObserverEntry])
  }

  it('backfills the new preview when the previous session finishes loading late', async () => {
    const mock = createMockScrollContainer({
      clientHeight: 500,
      scrollHeight: 500,
      scrollTop: 0,
      sentinelTopInContent: 24,
    })
    const scope = effectScope()
    const sessionKey = ref('A')
    const loadingInitial = ref(false)
    const cursor = ref<string | null>('a-first')
    const sessions: string[] = []
    const a = Promise.withResolvers<number>()
    const b = Promise.withResolvers<number>()
    try {
      scope.run(() => useOlderHistoryPagination({
        scrollEl: ref(mock.viewport),
        sentinelEl: ref(mock.sentinel),
        visible: ref(true),
        loadingInitial,
        scrollLocked: ref(false),
        loadingOlder: ref(false),
        hasMoreOlder: ref(true),
        olderLoadFailed: ref(false),
        cursor,
        sessionKey,
        loadOlder: () => {
          sessions.push(sessionKey.value)
          return sessionKey.value === 'A' ? a.promise : b.promise
        },
      }))
      await flushFrames()
      emitIntersection(true)
      await flushFrames()
      expect(sessions).toEqual(['A'])

      // Reusing the same preview tab keeps the sentinel in view throughout.
      sessionKey.value = 'B'
      loadingInitial.value = true
      cursor.value = null
      await flushFrames()
      cursor.value = 'b-first'
      loadingInitial.value = false
      await flushFrames()
      expect(sessions).toEqual(['A', 'B'])

      // Finishing A must not unlock B while its first request is pending.
      a.resolve(1)
      await flushFrames()
      emitIntersection(true)
      await flushFrames()
      expect(sessions).toEqual(['A', 'B'])
    } finally {
      scope.stop()
      a.resolve(0)
      b.resolve(0)
      mock.cleanup()
    }
  })

  it('rechecks after initial history settles when the sentinel stayed intersecting from empty state (#1854)', async () => {
    const mock = createMockScrollContainer({
      clientHeight: 500,
      scrollHeight: 24,
      scrollTop: 0,
      sentinelTopInContent: 24,
    })
    const scope = effectScope()
    const scrollEl = ref<HTMLElement | null>(mock.viewport)
    const sentinelEl = ref<HTMLElement | null>(mock.sentinel)
    const visible = ref(true)
    const loadingInitial = ref(true)
    const scrollLocked = ref(true)
    const loadingOlder = ref(false)
    const hasMoreOlder = ref(true)
    const olderLoadFailed = ref(false)
    const cursor = ref<string | null>(null)
    const sessionKey = ref('bot-1\0session-1')
    const onBeforePrependAwayFromBottom = vi.fn()
    const loadOlder = vi.fn(async () => {
      loadingOlder.value = true
      try {
        cursor.value = 'msg-older-1'
        // Prepending brings content past viewport + margin and bottom follow pushes sentinel out.
        mock.state.scrollHeight = 1200
        mock.state.scrollTop = 700
        return 3
      } finally {
        loadingOlder.value = false
      }
    })

    try {
      scope.run(() => useOlderHistoryPagination({
        scrollEl,
        sentinelEl,
        visible,
        loadingInitial,
        scrollLocked,
        loadingOlder,
        hasMoreOlder,
        olderLoadFailed,
        cursor,
        sessionKey,
        loadOlder,
        onBeforePrependAwayFromBottom,
      }))

      // Observer fires once while messages are empty and loading; no second event ever arrives.
      emitIntersection(true)
      await flushFrames()
      expect(loadOlder).not.toHaveBeenCalled()

      // Short initial page commits (3 x 200px = 600px in 500px viewport, scrolled to bottom).
      mock.state.scrollHeight = 624
      mock.state.scrollTop = 124
      cursor.value = 'msg-1'
      loadingInitial.value = false
      scrollLocked.value = false
      await flushFrames()

      expect(loadOlder).toHaveBeenCalledTimes(1)
      // At bottom during short-page backfill -> keeps follow intact instead of escaping.
      expect(onBeforePrependAwayFromBottom).not.toHaveBeenCalled()
    } finally {
      scope.stop()
      mock.cleanup()
    }
  })

  it('does not fetch older history on initial open when a long conversation lands at the bottom', async () => {
    const mock = createMockScrollContainer({
      clientHeight: 500,
      scrollHeight: 24,
      scrollTop: 0,
      sentinelTopInContent: 24,
    })
    const scope = effectScope()
    const loadingInitial = ref(true)
    const scrollLocked = ref(true)
    const cursor = ref<string | null>(null)
    const loadOlder = vi.fn(async () => 0)

    try {
      scope.run(() => useOlderHistoryPagination({
        scrollEl: ref(mock.viewport),
        sentinelEl: ref(mock.sentinel),
        visible: ref(true),
        loadingInitial,
        scrollLocked,
        loadingOlder: ref(false),
        hasMoreOlder: ref(true),
        olderLoadFailed: ref(false),
        cursor,
        sessionKey: ref('bot-1\0session-1'),
        loadOlder,
      }))

      emitIntersection(true)
      await flushFrames()

      // Long conversation lands at bottom (scrollTop=1900, sentinel at -1876 < -200).
      mock.state.scrollHeight = 2400
      mock.state.scrollTop = 1900
      cursor.value = 'msg-1'
      loadingInitial.value = false
      scrollLocked.value = false
      await flushFrames()

      expect(loadOlder).not.toHaveBeenCalled()
    } finally {
      scope.stop()
      mock.cleanup()
    }
  })

  it('continues backfilling short pages while cursor advances until content escapes observer range', async () => {
    const mock = createMockScrollContainer({
      clientHeight: 500,
      scrollHeight: 224,
      scrollTop: 0,
      sentinelTopInContent: 24,
    })
    const scope = effectScope()
    const loadingOlder = ref(false)
    const hasMoreOlder = ref(true)
    const cursor = ref<string | null>(null)
    let page = 0
    const loadOlder = vi.fn(async () => {
      loadingOlder.value = true
      try {
        page += 1
        cursor.value = `msg-page-${page}`
        if (page === 1) {
          // Still shorter than viewport + 200px margin.
          mock.state.scrollHeight = 424
          mock.state.scrollTop = 0
        } else {
          // Now tall enough and bottom-anchored out of observer range.
          mock.state.scrollHeight = 1024
          mock.state.scrollTop = 524
        }
        return 2
      } finally {
        loadingOlder.value = false
      }
    })

    try {
      scope.run(() => useOlderHistoryPagination({
        scrollEl: ref(mock.viewport),
        sentinelEl: ref(mock.sentinel),
        visible: ref(true),
        loadingInitial: ref(false),
        scrollLocked: ref(false),
        loadingOlder,
        hasMoreOlder,
        olderLoadFailed: ref(false),
        cursor,
        sessionKey: ref('bot-1\0session-1'),
        loadOlder,
      }))

      // First settled cursor becomes ready (e.g. after live-only runtime turns settle).
      cursor.value = 'msg-initial'
      await flushFrames()

      expect(loadOlder).toHaveBeenCalledTimes(2)
      expect(cursor.value).toBe('msg-page-2')
    } finally {
      scope.stop()
      mock.cleanup()
    }
  })

  it('does not cascade endless loads on a tall conversation parked at scrollTop=0', async () => {
    const mock = createMockScrollContainer({
      clientHeight: 500,
      scrollHeight: 2000,
      scrollTop: 0,
      sentinelTopInContent: 24,
    })
    const scope = effectScope()
    const loadingOlder = ref(false)
    const cursor = ref<string | null>('msg-20')
    const onBeforePrependAwayFromBottom = vi.fn()
    const loadOlder = vi.fn(async () => {
      loadingOlder.value = true
      try {
        cursor.value = 'msg-10'
        // Even if scrollTop remains 0 (no overflow-anchor at scrollTop=0), content is already tall.
        mock.state.scrollHeight = 3500
        mock.state.scrollTop = 0
        return 10
      } finally {
        loadingOlder.value = false
      }
    })

    try {
      scope.run(() => useOlderHistoryPagination({
        scrollEl: ref(mock.viewport),
        sentinelEl: ref(mock.sentinel),
        visible: ref(true),
        loadingInitial: ref(false),
        scrollLocked: ref(false),
        loadingOlder,
        hasMoreOlder: ref(true),
        olderLoadFailed: ref(false),
        cursor,
        sessionKey: ref('bot-1\0session-1'),
        loadOlder,
        onBeforePrependAwayFromBottom,
      }))

      emitIntersection(true)
      await flushFrames()

      expect(loadOlder).toHaveBeenCalledTimes(1)
      expect(onBeforePrependAwayFromBottom).toHaveBeenCalledTimes(1)
    } finally {
      scope.stop()
      mock.cleanup()
    }
  })

  it('stops automatic retries after a failed older-page fetch and allows manual retry', async () => {
    const mock = createMockScrollContainer({
      clientHeight: 500,
      scrollHeight: 300,
      scrollTop: 0,
      sentinelTopInContent: 24,
    })
    const scope = effectScope()
    const loadingOlder = ref(false)
    const hasMoreOlder = ref(true)
    const olderLoadFailed = ref(false)
    const cursor = ref<string | null>(null)
    let attempt = 0
    const loadOlder = vi.fn(async () => {
      loadingOlder.value = true
      try {
        attempt += 1
        if (attempt === 1) {
          olderLoadFailed.value = true
          return 0
        }
        olderLoadFailed.value = false
        cursor.value = 'msg-older'
        mock.state.scrollHeight = 1200
        mock.state.scrollTop = 700
        return 4
      } finally {
        loadingOlder.value = false
      }
    })

    try {
      const pagination = scope.run(() => useOlderHistoryPagination({
        scrollEl: ref(mock.viewport),
        sentinelEl: ref(mock.sentinel),
        visible: ref(true),
        loadingInitial: ref(false),
        scrollLocked: ref(false),
        loadingOlder,
        hasMoreOlder,
        olderLoadFailed,
        cursor,
        sessionKey: ref('bot-1\0session-1'),
        loadOlder,
      }))!

      cursor.value = 'msg-1'
      await flushFrames()
      expect(loadOlder).toHaveBeenCalledTimes(1)
      expect(olderLoadFailed.value).toBe(true)

      // Resize or observer bounce must not spam automatic retries while failed.
      mock.state.clientHeight = 560
      resizeCallbacks.get(mock.viewport)?.()
      emitIntersection(true)
      await flushFrames()
      expect(loadOlder).toHaveBeenCalledTimes(1)

      // Manual retry recovers cleanly.
      pagination.retryOlderLoad()
      await flushFrames()
      expect(loadOlder).toHaveBeenCalledTimes(2)
      expect(olderLoadFailed.value).toBe(false)
    } finally {
      scope.stop()
      mock.cleanup()
    }
  })

  it('pauses automatic retries if a request makes no cursor progress without ending history', async () => {
    const mock = createMockScrollContainer({
      clientHeight: 500,
      scrollHeight: 300,
      scrollTop: 0,
      sentinelTopInContent: 24,
    })
    const scope = effectScope()
    const cursor = ref<string | null>(null)
    const loadOlder = vi.fn(async () => 0)

    try {
      const pagination = scope.run(() => useOlderHistoryPagination({
        scrollEl: ref(mock.viewport),
        sentinelEl: ref(mock.sentinel),
        visible: ref(true),
        loadingInitial: ref(false),
        scrollLocked: ref(false),
        loadingOlder: ref(false),
        hasMoreOlder: ref(true),
        olderLoadFailed: ref(false),
        cursor,
        sessionKey: ref('bot-1\0session-1'),
        loadOlder,
      }))!

      cursor.value = 'msg-1'
      await flushFrames()
      expect(loadOlder).toHaveBeenCalledTimes(1)

      // Further rechecks for the same stalled cursor are suppressed.
      pagination.scheduleRecheck()
      await flushFrames()
      expect(loadOlder).toHaveBeenCalledTimes(1)

      // Leaving and re-entering the sentinel clears the pause.
      emitIntersection(false)
      emitIntersection(true)
      await flushFrames()
      expect(loadOlder).toHaveBeenCalledTimes(2)
    } finally {
      scope.stop()
      mock.cleanup()
    }
  })

  it('prevents concurrent older-page loads while a fetch is still in flight', async () => {
    const mock = createMockScrollContainer({
      clientHeight: 500,
      scrollHeight: 300,
      scrollTop: 0,
      sentinelTopInContent: 24,
    })
    const scope = effectScope()
    let resolveLoad!: (count: number) => void
    const loadOlder = vi.fn(() => new Promise<number>((resolve) => {
      resolveLoad = resolve
    }))
    const cursor = ref<string | null>('msg-1')

    try {
      scope.run(() => useOlderHistoryPagination({
        scrollEl: ref(mock.viewport),
        sentinelEl: ref(mock.sentinel),
        visible: ref(true),
        loadingInitial: ref(false),
        scrollLocked: ref(false),
        loadingOlder: ref(false),
        hasMoreOlder: ref(true),
        olderLoadFailed: ref(false),
        cursor,
        sessionKey: ref('bot-1\0session-1'),
        loadOlder,
      }))

      emitIntersection(true)
      emitIntersection(true)
      await nextTick()
      expect(loadOlder).toHaveBeenCalledTimes(1)

      mock.state.scrollHeight = 1200
      mock.state.scrollTop = 700
      cursor.value = 'msg-0'
      resolveLoad(2)
      await flushFrames()
      expect(loadOlder).toHaveBeenCalledTimes(1)
    } finally {
      scope.stop()
      mock.cleanup()
    }
  })

  it('rechecks when async content height shrinks back into sentinel range (e.g. Markstream settle)', async () => {
    const mock = createMockScrollContainer({
      clientHeight: 720,
      scrollHeight: 1066,
      scrollTop: 346,
      sentinelTopInContent: 24,
    })
    const contentEl = document.createElement('div')
    let contentHeight = 1066
    Object.defineProperty(contentEl, 'offsetHeight', {
      configurable: true,
      get: () => contentHeight,
    })
    mock.viewport.append(contentEl)

    const scope = effectScope()
    const loadingInitial = ref(true)
    const cursor = ref<string | null>(null)
    const loadOlder = vi.fn(async () => {
      cursor.value = 'msg-older'
      mock.state.scrollHeight = 1400
      mock.state.scrollTop = 680
      contentHeight = 1400
      return 3
    })

    try {
      scope.run(() => useOlderHistoryPagination({
        scrollEl: ref(mock.viewport),
        contentEl: ref(contentEl),
        sentinelEl: ref(mock.sentinel),
        visible: ref(true),
        loadingInitial,
        scrollLocked: ref(false),
        loadingOlder: ref(false),
        hasMoreOlder: ref(true),
        olderLoadFailed: ref(false),
        cursor,
        sessionKey: ref('bot-1\0session-1'),
        loadOlder,
      }))

      // Initial frame is transiently tall (1066px -> sentinel at -322px, out of range).
      resizeCallbacks.get(contentEl)?.()
      cursor.value = 'msg-4'
      loadingInitial.value = false
      await flushFrames()
      expect(loadOlder).not.toHaveBeenCalled()

      // Async layout shrinks content to 720px and clamps scrollTop to 0 -> sentinel re-enters range.
      contentHeight = 720
      mock.state.scrollHeight = 720
      mock.state.scrollTop = 0
      resizeCallbacks.get(contentEl)?.()
      await flushFrames()

      expect(loadOlder).toHaveBeenCalledTimes(1)
    } finally {
      scope.stop()
      mock.cleanup()
    }
  })

  it('loads on upward scroll if the sentinel stayed inside rootMargin without a fresh observer edge', async () => {
    const mock = createMockScrollContainer({
      clientHeight: 500,
      scrollHeight: 680,
      scrollTop: 180,
      sentinelTopInContent: 24,
    })
    const scope = effectScope()
    const cursor = ref<string | null>('msg-4')
    const loadOlder = vi.fn(async () => {
      cursor.value = 'msg-1'
      mock.state.scrollHeight = 1400
      mock.state.scrollTop = 720
      return 3
    })

    try {
      scope.run(() => useOlderHistoryPagination({
        scrollEl: ref(mock.viewport),
        sentinelEl: ref(mock.sentinel),
        visible: ref(true),
        loadingInitial: ref(false),
        scrollLocked: ref(false),
        loadingOlder: ref(false),
        hasMoreOlder: ref(true),
        olderLoadFailed: ref(false),
        cursor,
        sessionKey: ref('bot-1\0session-1'),
        loadOlder,
      }))

      // Scroll upward from 180 -> 100 while sentinel never left [-200, 500].
      mock.state.scrollTop = 100
      mock.viewport.dispatchEvent(new Event('scroll'))
      await flushFrames()

      expect(loadOlder).toHaveBeenCalledTimes(1)
    } finally {
      scope.stop()
      mock.cleanup()
    }
  })
})
