export interface BatchDeleteSessionItem {
  readonly botId: string
  readonly id: string
}

export function toggleSessionSelectionKey(
  selectedKeys: ReadonlySet<string>,
  key: string,
): Set<string> {
  const next = new Set(selectedKeys)
  if (next.has(key)) next.delete(key)
  else next.add(key)
  return next
}

function isActiveSession<T extends BatchDeleteSessionItem>(
  item: T,
  activeBotId?: string | null,
  activeSessionId?: string | null,
): boolean {
  return Boolean(
    activeSessionId && item.id === activeSessionId && (!activeBotId || item.botId === activeBotId),
  )
}

export function orderSessionsForBatchDelete<T extends BatchDeleteSessionItem>(
  items: readonly T[],
  activeBotId?: string | null,
  activeSessionId?: string | null,
): T[] {
  const active: T[] = []
  const rest: T[] = []
  for (const item of items) {
    if (isActiveSession(item, activeBotId, activeSessionId)) active.push(item)
    else rest.push(item)
  }
  return [...rest, ...active]
}

export interface RunBatchSessionDeleteOptions<T extends BatchDeleteSessionItem> {
  readonly items: readonly T[]
  readonly activeBotId?: string | null
  readonly activeSessionId?: string | null
  readonly isCurrentScope?: () => boolean
  readonly deleteOne: (item: T) => Promise<void>
  readonly concurrency?: number
  readonly onProgress?: (completed: number, total: number) => void
}

export async function runBatchSessionDelete<T extends BatchDeleteSessionItem>({
  items,
  activeBotId,
  activeSessionId,
  isCurrentScope = () => true,
  deleteOne,
  concurrency = 3,
  onProgress,
}: RunBatchSessionDeleteOptions<T>): Promise<{
  deleted: T[]
  failed: T[]
  firstError: unknown
  aborted: boolean
}> {
  const ordered = orderSessionsForBatchDelete(items, activeBotId, activeSessionId)
  const nonActive = ordered.filter(item => !isActiveSession(item, activeBotId, activeSessionId))
  const activeOnly = ordered.filter(item => isActiveSession(item, activeBotId, activeSessionId))
  const indexOfItem = new Map<T, number>(ordered.map((item, index) => [item, index]))
  const outcomeByIndex = new Map<number, { ok: boolean; error?: unknown }>()

  let cursor = 0
  let completed = 0
  let aborted = false

  async function runOne(item: T): Promise<void> {
    try {
      await deleteOne(item)
      outcomeByIndex.set(indexOfItem.get(item)!, { ok: true })
    } catch (error) {
      outcomeByIndex.set(indexOfItem.get(item)!, { ok: false, error })
    }
    completed += 1
    onProgress?.(completed, ordered.length)
  }

  async function worker(): Promise<void> {
    while (true) {
      if (!isCurrentScope()) {
        aborted = true
        return
      }
      const current = cursor++
      if (current >= nonActive.length) return
      await runOne(nonActive[current])
    }
  }

  const workerCount = Math.max(1, Math.min(concurrency, nonActive.length))
  await Promise.all(Array.from({ length: workerCount }, () => worker()))

  if (!isCurrentScope()) aborted = true
  for (const item of activeOnly) {
    if (!isCurrentScope()) {
      aborted = true
      break
    }
    await runOne(item)
  }

  const deleted: T[] = []
  const failed: T[] = []
  let firstError: unknown
  let hasFirstError = false
  ordered.forEach((item) => {
    const outcome = outcomeByIndex.get(indexOfItem.get(item)!)
    if (!outcome) return
    if (outcome.ok) {
      deleted.push(item)
    } else {
      failed.push(item)
      if (!hasFirstError) {
        firstError = outcome.error
        hasFirstError = true
      }
    }
  })

  return { deleted, failed, firstError, aborted }
}
