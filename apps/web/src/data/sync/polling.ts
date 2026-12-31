import { useCallback, useEffect, useRef, useState } from 'react'
import { abortableDelay } from '../transport/stream-operation'

export interface UseVisiblePollOptions {
  enabled?: boolean
  immediate?: boolean
  immediateOnResume?: boolean
}

export interface VisiblePollHandle {
  isActive: boolean
  pause: () => void
  resume: () => void
  trigger: () => Promise<void>
}

function isDocumentVisible(): boolean {
  if (typeof document === 'undefined') return true
  return document.visibilityState !== 'hidden'
}

export function useVisiblePoll(
  fn: (signal: AbortSignal) => unknown | Promise<unknown>,
  intervalMs: number,
  options: UseVisiblePollOptions = {},
): VisiblePollHandle {
  const { enabled = true, immediate = false, immediateOnResume = true } = options
  const [manuallyPaused, setManuallyPaused] = useState(false)
  const [visible, setVisible] = useState(isDocumentVisible)
  const fnRef = useRef(fn)
  const inFlightRef = useRef<Promise<void> | null>(null)
  const abortRef = useRef<AbortController | null>(null)
  const mountedRef = useRef(true)
  const prevVisibleRef = useRef(visible)
  const prevEnabledRef = useRef(enabled)

  useEffect(() => {
    fnRef.current = fn
  }, [fn])

  useEffect(() => {
    mountedRef.current = true
    if (typeof document === 'undefined') return
    const onVisibilityChange = () => {
      setVisible(isDocumentVisible())
    }
    document.addEventListener('visibilitychange', onVisibilityChange)
    return () => {
      mountedRef.current = false
      document.removeEventListener('visibilitychange', onVisibilityChange)
      abortRef.current?.abort()
      abortRef.current = null
    }
  }, [])

  const trigger = useCallback((): Promise<void> => {
    if (!mountedRef.current) return Promise.resolve()
    if (inFlightRef.current) return inFlightRef.current

    const controller = new AbortController()
    abortRef.current = controller

    let result: unknown
    try {
      result = fnRef.current(controller.signal)
    } catch (error) {
      if (abortRef.current === controller) abortRef.current = null
      return Promise.reject(error)
    }

    const tracked = Promise.resolve(result)
      .then(() => undefined)
      .finally(() => {
        if (inFlightRef.current === tracked) inFlightRef.current = null
        if (abortRef.current === controller) abortRef.current = null
      })

    inFlightRef.current = tracked
    return tracked
  }, [])

  const shouldPoll = !manuallyPaused && visible && enabled

  useEffect(() => {
    if (!shouldPoll) {
      abortRef.current?.abort()
      abortRef.current = null
      return
    }
    const timer = setInterval(() => {
      void trigger().catch(() => {})
    }, intervalMs)
    return () => {
      clearInterval(timer)
    }
  }, [shouldPoll, intervalMs, trigger])

  useEffect(() => {
    const resumedVisible = visible && !prevVisibleRef.current
    const enabledTurnedOn = enabled && !prevEnabledRef.current
    prevVisibleRef.current = visible
    prevEnabledRef.current = enabled

    if (!shouldPoll) return
    if (resumedVisible && immediateOnResume) {
      void trigger().catch(() => {})
    } else if (enabledTurnedOn && immediate) {
      void trigger().catch(() => {})
    }
  }, [visible, enabled, shouldPoll, immediate, immediateOnResume, trigger])

  useEffect(() => {
    if (immediate && shouldPoll) {
      void trigger().catch(() => {})
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps -- Poll once on mount; the separate transition effect handles resume and enable changes.
  }, [])

  const pause = useCallback(() => {
    setManuallyPaused(true)
    abortRef.current?.abort()
    abortRef.current = null
  }, [])

  const resume = useCallback(() => {
    setManuallyPaused(false)
  }, [])

  return {
    isActive: shouldPoll,
    pause,
    resume,
    trigger,
  }
}

export interface PollUntilResult<T> {
  done: boolean
  value?: T
}

export interface PollUntilOptions<T> {
  check: (signal: AbortSignal, attempt: number) => Promise<PollUntilResult<T>>
  intervalMs: number | ((attempt: number) => number)
  timeoutMs: number
  signal?: AbortSignal
  isCurrent?: () => boolean
  immediate?: boolean
}

export type PollUntilOutcome<T> =
  | { status: 'resolved'; value: T | undefined; attempts: number }
  | { status: 'timeout'; attempts: number }
  | { status: 'aborted'; attempts: number }
  | { status: 'stale'; attempts: number }

export async function pollUntil<T>(options: PollUntilOptions<T>): Promise<PollUntilOutcome<T>> {
  const controller = new AbortController()
  const onExternalAbort = () => controller.abort()
  if (options.signal) {
    if (options.signal.aborted) {
      return { status: 'aborted', attempts: 0 }
    }
    options.signal.addEventListener('abort', onExternalAbort, { once: true })
  }

  const deadline = Date.now() + options.timeoutMs
  let attempts = 0

  try {
    while (true) {
      if (controller.signal.aborted) return { status: 'aborted', attempts }
      if (options.isCurrent && !options.isCurrent()) return { status: 'stale', attempts }

      if (attempts > 0 || options.immediate === false) {
        const delay = typeof options.intervalMs === 'function'
          ? options.intervalMs(attempts)
          : options.intervalMs
        const remaining = deadline - Date.now()
        if (remaining <= 0) return { status: 'timeout', attempts }
        await abortableDelay(Math.min(delay, remaining), controller.signal)
        if (controller.signal.aborted) return { status: 'aborted', attempts }
        if (options.isCurrent && !options.isCurrent()) return { status: 'stale', attempts }
      }

      attempts += 1
      const result = await options.check(controller.signal, attempts)
      if (controller.signal.aborted) return { status: 'aborted', attempts }
      if (options.isCurrent && !options.isCurrent()) return { status: 'stale', attempts }
      if (result.done) {
        return { status: 'resolved', value: result.value, attempts }
      }
      if (Date.now() >= deadline) {
        return { status: 'timeout', attempts }
      }
    }
  } finally {
    options.signal?.removeEventListener('abort', onExternalAbort)
  }
}
