import { processBlockKey, type ProcessBlockIdentity } from './process-collapse'

const MAX_TIMINGS = 2048

interface ReasoningTiming {
  startedAt?: number
  durationMs?: number
}

export function createReasoningTimingStore(
  now: () => number = Date.now,
  maxEntries = MAX_TIMINGS,
) {
  const timings = new Map<string, ReasoningTiming>()
  const listenersByKey = new Map<string, Set<() => void>>()

  function retain(key: string, timing: ReasoningTiming): void {
    timings.delete(key)
    timings.set(key, timing)
    while (timings.size > maxEntries) {
      const oldest = timings.keys().next().value
      if (oldest === undefined) break
      timings.delete(oldest)
    }
  }

  function notifyKey(key: string): void {
    const listeners = listenersByKey.get(key)
    if (!listeners) return
    for (const listener of listeners) {
      listener()
    }
  }

  return {
    markSeen(messageId: string, block: ProcessBlockIdentity): void {
      const key = processBlockKey(messageId, block)
      if (!key || timings.has(key)) return
      retain(key, { startedAt: now() })
    },

    finalize(messageId: string, block: ProcessBlockIdentity): void {
      const key = processBlockKey(messageId, block)
      if (!key) return
      const timing = timings.get(key)
      if (timing?.startedAt === undefined || timing.durationMs !== undefined) return
      retain(key, { durationMs: Math.max(1, now() - timing.startedAt) })
      notifyKey(key)
    },

    getDurationMs(messageId: string, block: ProcessBlockIdentity): number {
      const key = processBlockKey(messageId, block)
      return key ? (timings.get(key)?.durationMs ?? 0) : 0
    },

    subscribe(messageId: string, block: ProcessBlockIdentity, listener: () => void): () => void {
      const key = processBlockKey(messageId, block)
      if (!key) return () => {}
      let set = listenersByKey.get(key)
      if (!set) {
        set = new Set()
        listenersByKey.set(key, set)
      }
      set.add(listener)
      return () => {
        const current = listenersByKey.get(key)
        if (!current) return
        current.delete(listener)
        if (current.size === 0) {
          listenersByKey.delete(key)
        }
      }
    },
  }
}

const timingStore = createReasoningTimingStore()

export function markReasoningSeen(messageId: string, block: ProcessBlockIdentity): void {
  timingStore.markSeen(messageId, block)
}

export function finalizeReasoning(messageId: string, block: ProcessBlockIdentity): void {
  timingStore.finalize(messageId, block)
}

export function getReasoningDurationMs(messageId: string, block: ProcessBlockIdentity): number {
  return timingStore.getDurationMs(messageId, block)
}

export function subscribeReasoningTiming(
  messageId: string,
  block: ProcessBlockIdentity,
  listener: () => void,
): () => void {
  return timingStore.subscribe(messageId, block, listener)
}
