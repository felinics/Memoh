export const MAX_STREAM_LOG_LINES = 2000

const activeBotOperationLocks = new Map<string, Set<string>>()

export function registerActiveBotOperation(botId: string, lockId: string): void {
  const bid = botId.trim()
  if (!bid || !lockId) return
  let locks = activeBotOperationLocks.get(bid)
  if (!locks) {
    locks = new Set()
    activeBotOperationLocks.set(bid, locks)
  }
  locks.add(lockId)
}

export function unregisterActiveBotOperation(botId: string, lockId: string): void {
  const bid = botId.trim()
  const locks = activeBotOperationLocks.get(bid)
  if (!locks) return
  locks.delete(lockId)
  if (locks.size === 0) {
    activeBotOperationLocks.delete(bid)
  }
}

export function hasActiveBotOperation(botId: string, excludeLockId?: string): boolean {
  const locks = activeBotOperationLocks.get(botId.trim())
  if (!locks || locks.size === 0) return false
  if (!excludeLockId) return true
  for (const lockId of locks) {
    if (lockId !== excludeLockId) return true
  }
  return false
}

export function clearActiveBotOperationsByPrefix(prefix: string): void {
  for (const [bid, locks] of activeBotOperationLocks.entries()) {
    for (const lockId of Array.from(locks)) {
      if (lockId.startsWith(prefix)) {
        locks.delete(lockId)
      }
    }
    if (locks.size === 0) {
      activeBotOperationLocks.delete(bid)
    }
  }
}

export type StreamOperationStatus = 'running' | 'done' | 'error' | 'unknown'

export interface StreamLogLine {
  id: number
  stream: 'stdout' | 'stderr' | 'status'
  data: string
}

export function abortableDelay(ms: number, signal: AbortSignal): Promise<void> {
  if (signal.aborted) return Promise.resolve()
  return new Promise((resolve) => {
    const onAbort = () => {
      clearTimeout(timer)
      resolve()
    }
    const timer = setTimeout(() => {
      signal.removeEventListener('abort', onAbort)
      resolve()
    }, ms)
    signal.addEventListener('abort', onAbort, { once: true })
  })
}

export async function pollUntilReconciled(options: {
  intervalMs: number
  maxMs: number
  signal: AbortSignal
  check: () => Promise<boolean>
}): Promise<boolean> {
  const deadline = Date.now() + options.maxMs
  while (Date.now() < deadline && !options.signal.aborted) {
    await abortableDelay(options.intervalMs, options.signal)
    if (options.signal.aborted) return false
    if (await options.check()) return true
  }
  return false
}
