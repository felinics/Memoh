import type { DragEvent } from 'react'

/** Isolated MIME type for bot and bot-group drags; never collides with Sessions drags. */
export const BOT_DRAG_MIME = 'application/x-memoh-bot-drag'

export type BotDragPayload =
  | { readonly kind: 'bot'; readonly botId: string }
  | { readonly kind: 'group'; readonly groupId: string }

export type BotDropTarget =
  | { readonly kind: 'flat-slot'; readonly index: number }
  | { readonly kind: 'merge-bot'; readonly targetBotId: string }
  | { readonly kind: 'group-reorder'; readonly index: number }
  | { readonly kind: 'group-into'; readonly groupId: string }
  | { readonly kind: 'group-slot'; readonly groupId: string; readonly index: number }
  | { readonly kind: 'unassigned-into' }
  | { readonly kind: 'unassigned-slot'; readonly index: number }

function parseBotDragPayload(raw: string): BotDragPayload | null {
  if (!raw) return null
  try {
    const parsed: unknown = JSON.parse(raw)
    if (!parsed || typeof parsed !== 'object') return null
    const record = parsed as Record<string, unknown>
    if (record.kind === 'bot' && typeof record.botId === 'string' && record.botId.trim()) {
      return { kind: 'bot', botId: record.botId.trim() }
    }
    if (record.kind === 'group' && typeof record.groupId === 'string' && record.groupId.trim()) {
      return { kind: 'group', groupId: record.groupId.trim() }
    }
    return null
  } catch {
    return null
  }
}

export function hasBotDragMime(dataTransfer: DataTransfer | null): boolean {
  if (!dataTransfer) return false
  return Array.from(dataTransfer.types).includes(BOT_DRAG_MIME)
}

export function writeBotDragTransfer(event: DragEvent, payload: BotDragPayload): void {
  event.dataTransfer.setData(BOT_DRAG_MIME, JSON.stringify(payload))
  event.dataTransfer.effectAllowed = 'move'
}

export function readBotDragTransfer(
  event: DragEvent,
  fallback: BotDragPayload | null,
): BotDragPayload | null {
  return parseBotDragPayload(event.dataTransfer.getData(BOT_DRAG_MIME)) ?? fallback
}

export function resolveRelativeY(clientY: number, rect: DOMRect): number {
  if (rect.height <= 0) return 0.5
  const raw = (clientY - rect.top) / rect.height
  return Math.max(0, Math.min(1, raw))
}

export function resolveDropSlotIndex(
  relY: number,
  threshold: number,
  index: number,
  listIds: readonly string[],
  draggedId: string,
): number | null {
  const slotIndex = relY < threshold ? index : index + 1
  const fromIndex = listIds.indexOf(draggedId)
  if (fromIndex !== -1 && (slotIndex === fromIndex || slotIndex === fromIndex + 1)) {
    return null
  }
  return slotIndex
}

/**
 * Merges a locally reordered list of bot IDs with the authoritative bot list from the server,
 * preserving user order for known bots and appending newly created bots in server order.
 */
export function resolveOrderedBotIds(
  authoritativeIds: readonly string[],
  preferredOrder: readonly string[],
): string[] {
  if (preferredOrder.length === 0) return [...authoritativeIds]
  const validSet = new Set(authoritativeIds)
  const seen = new Set<string>()
  const ordered: string[] = []

  for (const id of preferredOrder) {
    if (validSet.has(id) && !seen.has(id)) {
      seen.add(id)
      ordered.push(id)
    }
  }
  for (const id of authoritativeIds) {
    if (!seen.has(id)) {
      seen.add(id)
      ordered.push(id)
    }
  }
  return ordered
}

export function reorderIdToSlot(
  orderedIds: readonly string[],
  sourceId: string,
  slotIndex: number,
): string[] {
  const fromIndex = orderedIds.indexOf(sourceId)
  if (fromIndex === -1) return [...orderedIds]
  const adjustedTo = fromIndex < slotIndex ? slotIndex - 1 : slotIndex
  const clampedTo = Math.max(0, Math.min(adjustedTo, orderedIds.length - 1))
  if (fromIndex === clampedTo) return [...orderedIds]

  const next = [...orderedIds]
  const [moved] = next.splice(fromIndex, 1)
  if (moved !== undefined) {
    next.splice(clampedTo, 0, moved)
  }
  return next
}

/**
 * Places `sourceId` at `targetSubsetIndex` within `subsetIds` (e.g. Unassigned) and rebuilds
 * the full ordering vector so `projectBotGroups` preserves the exact dropped slot.
 */
export function reorderSubsetInOrder(
  fullOrder: readonly string[],
  subsetIds: readonly string[],
  sourceId: string,
  targetSubsetIndex?: number,
): string[] {
  const fromSubsetIdx = subsetIds.indexOf(sourceId)
  const nextSubset = subsetIds.filter((id) => id !== sourceId)

  if (targetSubsetIndex === undefined) {
    nextSubset.push(sourceId)
  } else {
    const adjusted =
      fromSubsetIdx !== -1 && fromSubsetIdx < targetSubsetIndex
        ? targetSubsetIndex - 1
        : targetSubsetIndex
    const clamped = Math.max(0, Math.min(adjusted, nextSubset.length))
    nextSubset.splice(clamped, 0, sourceId)
  }

  const subsetSet = new Set(nextSubset)
  const rest = fullOrder.filter((id) => !subsetSet.has(id))
  return [...rest, ...nextSubset]
}

export function createBotGroupId(): string {
  if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
    return `grp-${crypto.randomUUID()}`
  }
  return `grp-${Date.now()}-${Math.random().toString(36).slice(2, 8)}`
}
