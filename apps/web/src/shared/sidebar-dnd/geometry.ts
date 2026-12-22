import type { CSSProperties } from 'react'

export const SIDEBAR_DRAG_ACTIVATION_PX = 5
export const SIDEBAR_AUTO_SCROLL_EDGE_PX = 44
export const SIDEBAR_AUTO_SCROLL_MAX_STEP_PX = 12
export const SIDEBAR_DISPLACEMENT_TRANSITION = 'transform 180ms cubic-bezier(0.2, 0, 0, 1)'

export interface SidebarDragRowRect {
  readonly id: string
  readonly contentTop: number
  readonly contentBottom: number
  readonly height: number
  readonly mid: number
  readonly span: number
}

export interface SidebarDragSnapshotBase {
  readonly draggedHeight: number
  readonly draggedSpan: number
  readonly grabOffsetY: number
  readonly grabOffsetFromCenter: number
  readonly initialTop: number
  readonly left: number
  readonly width: number
}

export interface SidebarCrossSlot {
  readonly topPx: number
  readonly height: number
}

export function findScrollContainer(el: HTMLElement | null): HTMLElement | null {
  for (let cur = el?.parentElement ?? null; cur; cur = cur.parentElement) {
    const { overflowY } = getComputedStyle(cur)
    if (overflowY === 'auto' || overflowY === 'scroll') return cur
  }
  return document.scrollingElement instanceof HTMLElement ? document.scrollingElement : null
}

export function clampFloatingCardTop(
  rawTop: number,
  cardHeight: number,
  scrollEl: HTMLElement | null,
): number {
  if (!scrollEl) return Math.max(0, Math.min(rawTop, window.innerHeight - cardHeight))
  const rect = scrollEl.getBoundingClientRect()
  return Math.max(rect.top, Math.min(rawTop, Math.max(rect.top, rect.bottom - cardHeight)))
}

export function measureDragRowRects(
  rowEls: readonly HTMLElement[],
  getRowId: (el: HTMLElement) => string,
  scrollRectTop: number,
  scrollTop: number,
  defaultGap = 2,
): SidebarDragRowRect[] {
  const visible: Omit<SidebarDragRowRect, 'span'>[] = []
  for (const el of rowEls) {
    if (el.closest('[inert]')) continue
    const id = getRowId(el)
    const rect = el.getBoundingClientRect()
    if (!id || rect.height <= 0) continue
    const contentTop = rect.top - scrollRectTop + scrollTop
    const contentBottom = rect.bottom - scrollRectTop + scrollTop
    visible.push({ id, contentTop, contentBottom, height: rect.height, mid: (contentTop + contentBottom) / 2 })
  }
  const fallbackGap = visible.length >= 2
    ? Math.max(0, visible[1]!.contentTop - visible[0]!.contentBottom)
    : defaultGap
  return visible.map((entry, idx) => {
    const next = visible[idx + 1]
    const gap = next ? Math.max(0, next.contentTop - entry.contentBottom) : fallbackGap
    return { ...entry, span: entry.height + gap }
  })
}

export function resolveIntraTargetIndex(
  rows: readonly SidebarDragRowRect[],
  fromIndex: number,
  currentIndex: number,
  y: number,
): number {
  const n = rows.length
  const draggedRow = rows[fromIndex]
  if (n <= 1 || !draggedRow) return 0
  const draggedSpan = draggedRow.span
  let t = Math.max(0, Math.min(currentIndex, n - 1))
  const start = t

  const visualMidAt = (slot: number): number => (
    slot < t
      ? (slot < fromIndex ? rows[slot]!.mid : rows[slot + 1]!.mid - draggedSpan)
      : (slot <= fromIndex ? rows[slot - 1]!.mid + draggedSpan : rows[slot]!.mid)
  )

  while (t < n - 1 && y > visualMidAt(t + 1)) t += 1
  if (t === start) {
    while (t > 0 && y < visualMidAt(t - 1)) t -= 1
  }
  return t
}

export function resolveCrossInsertIndex(
  rows: readonly SidebarDragRowRect[],
  draggedSpan: number,
  baseOffsetY: number,
  currentIndex: number,
  y: number,
): number {
  const m = rows.length
  if (m === 0) return 0
  let t = Math.max(0, Math.min(currentIndex, m))
  const start = t
  while (t < m && y > rows[t]!.mid + baseOffsetY + draggedSpan) t += 1
  if (t === start) {
    while (t > 0 && y < rows[t - 1]!.mid + baseOffsetY) t -= 1
  }
  return t
}

export function resolveUnshiftedCrossIndex(
  rows: readonly SidebarDragRowRect[],
  baseOffsetY: number,
  y: number,
): number {
  let index = 0
  while (index < rows.length && y > rows[index]!.mid + baseOffsetY) index += 1
  return index
}

export function computeIntraRowShifts(
  rows: readonly SidebarDragRowRect[],
  draggedId: string,
  fromIndex: number,
  toIndex: number,
  draggedSpan: number,
  targetShifts: Record<string, number>,
): void {
  if (toIndex === fromIndex) return
  const down = toIndex > fromIndex
  const lo = down ? fromIndex + 1 : toIndex
  const hi = down ? toIndex : fromIndex - 1
  const rowDelta = down ? -draggedSpan : draggedSpan
  let draggedShift = 0
  for (let i = lo; i <= hi; i += 1) {
    const row = rows[i]
    if (!row) continue
    targetShifts[row.id] = rowDelta
    draggedShift += down ? row.span : -row.span
  }
  targetShifts[draggedId] = draggedShift
}

export function shiftRowsFrom(
  rows: readonly SidebarDragRowRect[],
  startIndex: number,
  delta: number,
  targetShifts: Record<string, number>,
): void {
  for (let i = startIndex; i < rows.length; i += 1) {
    targetShifts[rows[i]!.id] = delta
  }
}

export function computeCrossSlotTopPx(
  rows: readonly SidebarDragRowRect[],
  targetIndex: number,
  listTop: number,
): number {
  const lastRow = rows[rows.length - 1]
  return targetIndex < rows.length
    ? rows[targetIndex]!.contentTop - listTop
    : lastRow
      ? lastRow.contentTop + lastRow.span - listTop
      : 2
}

export function getSidebarDragStyle(
  isDragging: boolean,
  shiftPx: number | undefined,
): CSSProperties | undefined {
  if (!isDragging) return undefined
  return {
    transform: `translate3d(0, ${shiftPx ?? 0}px, 0)`,
    transition: SIDEBAR_DISPLACEMENT_TRANSITION,
  }
}
