import { useEffect, useRef, useState, type MouseEvent, type PointerEvent } from 'react'

export interface UseLongPressOptions {
  /** Whether long-press detection is enabled. Defaults to `true`. */
  readonly enabled?: boolean
  /** Hold duration in ms before triggering. Defaults to `450`. */
  readonly delay?: number
  /** Pointer movement threshold in px that cancels the gesture. Defaults to `8`. */
  readonly slop?: number
  /** Only trigger on touch/pen pointers (ignoring desktop mouse holds). Defaults to `true`. */
  readonly touchOnly?: boolean
  /** Callback invoked when the long-press completes. */
  readonly onLongPress: () => void
}

export interface LongPressHandlers {
  readonly onPointerDown: (event: PointerEvent<HTMLElement>) => void
  readonly onPointerMove: (event: PointerEvent<HTMLElement>) => void
  readonly onPointerUp: (event: PointerEvent<HTMLElement>) => void
  readonly onPointerCancel: (event: PointerEvent<HTMLElement>) => void
  readonly onClickCapture: (event: MouseEvent<HTMLElement>) => void
  readonly onContextMenu: (event: MouseEvent<HTMLElement>) => void
}

export interface UseLongPressResult {
  readonly pressing: boolean
  readonly handlers: LongPressHandlers
}

const CLICK_SUPPRESS_WINDOW_MS = 600

export function useLongPress({
  enabled = true,
  delay = 450,
  slop = 8,
  touchOnly = true,
  onLongPress,
}: UseLongPressOptions): UseLongPressResult {
  const [pressing, setPressing] = useState(false)
  const callbackRef = useRef(onLongPress)
  const timerRef = useRef<ReturnType<typeof setTimeout> | null>(null)
  const originRef = useRef<{ x: number; y: number; pointerId: number } | null>(null)
  const suppressClickUntilRef = useRef(0)
  const scrollCleanupRef = useRef<(() => void) | null>(null)

  useEffect(() => {
    callbackRef.current = onLongPress
  }, [onLongPress])

  function clearPending() {
    if (timerRef.current !== null) {
      clearTimeout(timerRef.current)
      timerRef.current = null
    }
    if (scrollCleanupRef.current) {
      scrollCleanupRef.current()
      scrollCleanupRef.current = null
    }
    originRef.current = null
    setPressing(false)
  }

  useEffect(() => {
    if (!enabled) {
      if (timerRef.current !== null) {
        clearTimeout(timerRef.current)
        timerRef.current = null
      }
      if (scrollCleanupRef.current) {
        scrollCleanupRef.current()
        scrollCleanupRef.current = null
      }
      originRef.current = null
    }
    return () => {
      if (timerRef.current !== null) {
        clearTimeout(timerRef.current)
        timerRef.current = null
      }
      if (scrollCleanupRef.current) {
        scrollCleanupRef.current()
        scrollCleanupRef.current = null
      }
    }
  }, [enabled])

  function handlePointerDown(event: PointerEvent<HTMLElement>) {
    if (!enabled) return
    if (touchOnly && event.pointerType === 'mouse') return
    if (event.button !== 0 && event.pointerType === 'mouse') return

    clearPending()
    originRef.current = {
      x: event.clientX,
      y: event.clientY,
      pointerId: event.pointerId,
    }
    setPressing(true)

    const onScroll = () => {
      clearPending()
    }
    window.addEventListener('scroll', onScroll, { capture: true, passive: true })
    scrollCleanupRef.current = () => {
      window.removeEventListener('scroll', onScroll, { capture: true })
    }

    timerRef.current = setTimeout(() => {
      timerRef.current = null
      if (scrollCleanupRef.current) {
        scrollCleanupRef.current()
        scrollCleanupRef.current = null
      }
      originRef.current = null
      setPressing(false)
      suppressClickUntilRef.current = Date.now() + CLICK_SUPPRESS_WINDOW_MS
      if (typeof navigator !== 'undefined' && typeof navigator.vibrate === 'function') {
        try {
          navigator.vibrate(10)
        } catch {
          // Ignore vibrate errors on restricted browsers.
        }
      }
      callbackRef.current()
    }, delay)
  }

  function handlePointerMove(event: PointerEvent<HTMLElement>) {
    const origin = originRef.current
    if (!origin || origin.pointerId !== event.pointerId) return
    const dx = event.clientX - origin.x
    const dy = event.clientY - origin.y
    if (dx * dx + dy * dy > slop * slop) {
      clearPending()
    }
  }

  function handlePointerUp(event: PointerEvent<HTMLElement>) {
    const origin = originRef.current
    if (origin && origin.pointerId === event.pointerId) {
      clearPending()
    }
  }

  function handlePointerCancel() {
    clearPending()
  }

  function handleClickCapture(event: MouseEvent<HTMLElement>) {
    if (Date.now() <= suppressClickUntilRef.current) {
      suppressClickUntilRef.current = 0
      event.preventDefault()
      event.stopPropagation()
    }
  }

  function handleContextMenu(event: MouseEvent<HTMLElement>) {
    if (!enabled) return
    if (originRef.current || Date.now() <= suppressClickUntilRef.current) {
      event.preventDefault()
    }
  }

  return {
    pressing: enabled && pressing,
    handlers: {
      onPointerDown: handlePointerDown,
      onPointerMove: handlePointerMove,
      onPointerUp: handlePointerUp,
      onPointerCancel: handlePointerCancel,
      onClickCapture: handleClickCapture,
      onContextMenu: handleContextMenu,
    },
  }
}
