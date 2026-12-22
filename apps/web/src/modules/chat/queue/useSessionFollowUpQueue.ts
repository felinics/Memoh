import { useEffect, useEffectEvent, useLayoutEffect, useRef, useState } from 'react'
import {
  useVisiblePoll,
  type SessionQueueItem,
  type SessionQueuesResponse,
} from '@/data'

export type { SessionQueueItem, SessionQueuesResponse }

export const QUEUE_FALLBACK_REFRESH_MS = 10_000

export interface EditableFollowUpQueueItem extends SessionQueueItem {
  text: string
  queueKind: 'follow-up' | 'steer'
}

export interface SessionFollowUpQueueApi {
  fetchQueues: (botId: string, sessionId: string) => Promise<SessionQueuesResponse>
  updateSteer: (botId: string, sessionId: string, itemId: string, text: string) => Promise<SessionQueueItem>
  updateFollowUp: (botId: string, sessionId: string, itemId: string, text: string) => Promise<SessionQueueItem>
  deleteSteer: (botId: string, sessionId: string, itemId: string) => Promise<void>
  deleteFollowUp: (botId: string, sessionId: string, itemId: string) => Promise<void>
  promoteToSteer: (botId: string, sessionId: string, itemId: string) => Promise<SessionQueueItem>
  reorderSteer: (botId: string, sessionId: string, itemId: string, beforeItemId: string) => Promise<SessionQueueItem[]>
  reorderFollowUp: (botId: string, sessionId: string, itemId: string, beforeItemId: string) => Promise<SessionQueueItem[]>
}

export interface UseSessionFollowUpQueueOptions {
  botId: string | null | undefined
  sessionId: string | null | undefined
  active?: boolean
  changeSignal?: unknown
  api: SessionFollowUpQueueApi
  fallbackIntervalMs?: number
}

const EMPTY_ITEMS: EditableFollowUpQueueItem[] = []
const EMPTY_BUSY_IDS: ReadonlySet<string> = new Set()

interface QueueScopeState {
  scopeEpoch: number
  items: EditableFollowUpQueueItem[]
  steerSupported: boolean
  busyIds: ReadonlySet<string>
  loadFailed: boolean
}

function queueItemText(item: SessionQueueItem): string {
  if (typeof item.text === 'string') return item.text
  if (typeof item.content === 'string') return item.content
  return ''
}

function toEditable(
  item: SessionQueueItem,
  queueKind: EditableFollowUpQueueItem['queueKind'],
): EditableFollowUpQueueItem {
  return {
    ...item,
    text: queueItemText(item),
    queueKind,
  }
}

export function mergeSessionQueues(
  steers: readonly SessionQueueItem[],
  followUps: readonly SessionQueueItem[],
): EditableFollowUpQueueItem[] {
  return [
    ...steers.map((item) => toEditable(item, 'steer')),
    ...followUps.map((item) => toEditable(item, 'follow-up')),
  ]
}

export function useSessionFollowUpQueue(options: UseSessionFollowUpQueueOptions) {
  const {
    botId,
    sessionId,
    active = false,
    changeSignal,
    api,
    fallbackIntervalMs = QUEUE_FALLBACK_REFRESH_MS,
  } = options

  const normalizedBotId = String(botId ?? '').trim()
  const normalizedSessionId = String(sessionId ?? '').trim()
  const scopeKey = normalizedBotId && normalizedSessionId
    ? `${normalizedBotId}\u0000${normalizedSessionId}`
    : ''

  const [scopeTracker, setScopeTracker] = useState({ key: scopeKey, epoch: 0 })
  if (scopeTracker.key !== scopeKey) {
    setScopeTracker({ key: scopeKey, epoch: scopeTracker.epoch + 1 })
  }
  const scopeEpoch = scopeTracker.key === scopeKey ? scopeTracker.epoch : scopeTracker.epoch + 1

  const [state, setState] = useState<QueueScopeState>({
    scopeEpoch: -1,
    items: EMPTY_ITEMS,
    steerSupported: false,
    busyIds: EMPTY_BUSY_IDS,
    loadFailed: false,
  })

  const scopeVersionRef = useRef(0)
  const requestVersionRef = useRef(0)
  const itemsRef = useRef<EditableFollowUpQueueItem[]>(EMPTY_ITEMS)
  const inFlightIdsRef = useRef<Set<string>>(new Set())

  const isCurrentScope = state.scopeEpoch === scopeEpoch
  const items = isCurrentScope ? state.items : EMPTY_ITEMS
  const loading = Boolean(scopeKey) && !isCurrentScope
  const loadFailed = isCurrentScope && state.loadFailed
  const steerSupported = isCurrentScope ? state.steerSupported : false
  const busyIds = isCurrentScope ? state.busyIds : EMPTY_BUSY_IDS

  function commitItems(nextScopeEpoch: number, nextItems: EditableFollowUpQueueItem[], nextSteerSupported?: boolean) {
    itemsRef.current = nextItems
    setState((prev) => ({
      scopeEpoch: nextScopeEpoch,
      items: nextItems,
      steerSupported: nextSteerSupported ?? (prev.scopeEpoch === nextScopeEpoch ? prev.steerSupported : false),
      busyIds: prev.scopeEpoch === nextScopeEpoch ? prev.busyIds : EMPTY_BUSY_IDS,
      loadFailed: false,
    }))
  }

  function markBusy(id: string, busy: boolean) {
    const ids = inFlightIdsRef.current
    if (busy) ids.add(id)
    else ids.delete(id)
    const next = new Set(ids)
    setState((prev) => ({ ...prev, busyIds: next }))
  }

  async function refresh() {
    const bot = normalizedBotId
    const session = normalizedSessionId
    const currentEpoch = scopeEpoch
    const scope = scopeVersionRef.current
    const version = ++requestVersionRef.current

    if (!bot || !session) {
      itemsRef.current = EMPTY_ITEMS
      return
    }

    try {
      const response = await api.fetchQueues(bot, session)
      if (scope !== scopeVersionRef.current || version !== requestVersionRef.current) return
      const merged = mergeSessionQueues(response.steer ?? [], response.follow_up ?? [])
      commitItems(currentEpoch, merged, response.steer_supported === true)
    } catch (error) {
      if (scope === scopeVersionRef.current && version === requestVersionRef.current) {
        setState((prev) => prev.scopeEpoch === currentEpoch
          ? { ...prev, loadFailed: true }
          : {
              scopeEpoch: currentEpoch,
              items: EMPTY_ITEMS,
              steerSupported: false,
              busyIds: EMPTY_BUSY_IDS,
              loadFailed: true,
            })
      }
      throw error
    }
  }

  async function refreshSafely() {
    try {
      await refresh()
    } catch {
      // Background/rollback queue fetches stay non-fatal and never mask mutation errors.
    }
  }

  const runEffectRefresh = useEffectEvent(() => {
    void refreshSafely()
  })

  useLayoutEffect(() => {
    const ids = inFlightIdsRef.current
    return () => {
      scopeVersionRef.current += 1
      requestVersionRef.current += 1
      itemsRef.current = EMPTY_ITEMS
      ids.clear()
    }
  }, [scopeEpoch])

  useEffect(() => {
    if (scopeKey) runEffectRefresh()
  }, [scopeKey, scopeEpoch, changeSignal])

  useVisiblePoll(
    async () => {
      await refreshSafely()
    },
    fallbackIntervalMs,
    {
      enabled: active && items.length > 0 && Boolean(scopeKey),
      immediate: false,
      immediateOnResume: true,
    },
  )

  async function mutate(
    item: EditableFollowUpQueueItem,
    run: (id: string, current: () => boolean) => Promise<void>,
  ) {
    const id = item.item_id?.trim()
    if (!scopeKey || !id || inFlightIdsRef.current.has(id)) return
    const scope = scopeVersionRef.current
    const current = () => scope === scopeVersionRef.current
    markBusy(id, true)
    try {
      await run(id, current)
    } catch (error) {
      if (!current()) return
      await refreshSafely()
      if (current()) throw error
    } finally {
      if (current()) markBusy(id, false)
    }
  }

  function save(item: EditableFollowUpQueueItem, text: string, promote: boolean) {
    return mutate(item, async (id, current) => {
      const saved = itemsRef.current.find((entry) => entry.item_id === id && entry.queueKind === item.queueKind)
      if (!text) return refresh()
      if (!saved) return

      if (text !== saved.text.trim()) {
        const update = item.queueKind === 'steer' ? api.updateSteer : api.updateFollowUp
        const updated = await update(normalizedBotId, normalizedSessionId, id, text)
        if (!current()) return
        const next = toEditable(updated, item.queueKind)
        requestVersionRef.current += 1
        commitItems(scopeEpoch, itemsRef.current.map((entry) => entry.item_id === id ? next : entry))
      }
      if (!promote) return

      // The promotion endpoint accepts only the item id. Never promote before the edit is committed.
      const promoted = await api.promoteToSteer(normalizedBotId, normalizedSessionId, id)
      if (!current()) return
      requestVersionRef.current += 1
      const rest = itemsRef.current.filter((entry) => entry.item_id !== id && entry.item_id !== promoted.item_id)
      commitItems(scopeEpoch, [
        ...rest.filter((entry) => entry.queueKind === 'steer'),
        toEditable(promoted, 'steer'),
        ...rest.filter((entry) => entry.queueKind === 'follow-up'),
      ])
      await refreshSafely()
    })
  }

  function update(item: EditableFollowUpQueueItem) {
    return save(item, item.text.trim(), false)
  }

  function promote(item: EditableFollowUpQueueItem, text = item.text) {
    return save(item, text.trim(), true)
  }

  function remove(item: EditableFollowUpQueueItem) {
    return mutate(item, async (id, current) => {
      const removeItem = item.queueKind === 'steer' ? api.deleteSteer : api.deleteFollowUp
      await removeItem(normalizedBotId, normalizedSessionId, id)
      if (!current()) return
      requestVersionRef.current += 1
      commitItems(scopeEpoch, itemsRef.current.filter((entry) => entry.item_id !== id))
    })
  }

  async function reorder(oldIndex: number, newIndex: number) {
    const snapshot = itemsRef.current
    const moved = snapshot[oldIndex]
    if (!moved?.item_id || oldIndex === newIndex) return

    return mutate(moved, async (id, current) => {
      const reordered = snapshot.slice()
      reordered.splice(oldIndex, 1)
      reordered.splice(newIndex, 0, moved)
      requestVersionRef.current += 1
      commitItems(scopeEpoch, reordered)
      const beforeId = reordered.slice(newIndex + 1)
        .find((entry) => entry.queueKind === moved.queueKind)?.item_id ?? ''
      const isSteer = moved.queueKind === 'steer'
      const reorderItems = isSteer ? api.reorderSteer : api.reorderFollowUp
      try {
        const updated = await reorderItems(normalizedBotId, normalizedSessionId, id, beforeId)
        if (!current()) return
        requestVersionRef.current += 1
        const other = itemsRef.current.filter((entry) => entry.queueKind !== moved.queueKind)
        commitItems(scopeEpoch, isSteer ? mergeSessionQueues(updated, other) : mergeSessionQueues(other, updated))
      } catch (error) {
        if (current() && itemsRef.current === reordered) commitItems(scopeEpoch, snapshot)
        throw error
      }
    })
  }

  return {
    items,
    hasItems: items.length > 0,
    loading,
    loadFailed,
    retry: refreshSafely,
    steerSupported,
    busyIds,
    refresh,
    update,
    remove,
    promote,
    reorder,
  }
}
