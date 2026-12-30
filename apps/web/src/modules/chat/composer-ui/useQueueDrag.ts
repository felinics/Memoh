import { useLayoutEffect, useRef, useState, type PointerEvent } from 'react'
import { clampFloatingCardTop, findScrollContainer } from '@/shared/sidebar-dnd/geometry'
import type { EditableFollowUpQueueItem } from '../queue/useSessionFollowUpQueue'

interface QueueDrag {
  from: number
  to: number
  offset: number
  step: number
}

export function useQueueDrag(items: readonly EditableFollowUpQueueItem[]) {
  const [drag, setDrag] = useState<QueueDrag>()
  const cancelDrag = useRef<() => void>(null)

  // A run may consume a row mid-drag. Invalidate the measured slots only
  // when their order changes, not on a refresh with the same pending items.
  const order = JSON.stringify(items.map(item => [item.queueKind, item.item_id]))
  useLayoutEffect(() => () => cancelDrag.current?.(), [order])

  function startDrag(event: PointerEvent<HTMLButtonElement>, from: number, commit: (to: number) => void) {
    if (event.button !== 0 || !event.isPrimary || cancelDrag.current) return
    const handle: HTMLButtonElement = event.currentTarget
    const row = handle.closest<HTMLElement>('[data-queue-item]')
    const list = row?.parentElement
    if (!row || !list) return

    const { pointerId, clientY: startY } = event
    const scroll = findScrollContainer(row)
    const startScroll = scroll?.scrollTop ?? 0
    // All rows are single-line editors. Measure the actual desktop or touch
    // stride before applying transforms so gaps are valid drop positions too.
    const { top, height } = row.getBoundingClientRect()
    const step = height + parseFloat(getComputedStyle(list).rowGap)
    const kind = items[from]!.queueKind
    const minOffset = (items.findIndex(item => item.queueKind === kind) - from) * step
    const maxOffset = (items.findLastIndex(item => item.queueKind === kind) - from) * step
    const controller = new AbortController()
    const { signal } = controller
    let y: number | undefined
    let frame = 0

    function position() {
      // A partially visible handle can be clicked without dragging its row.
      if (y === undefined) return { from, to: from, offset: 0, step }
      const visibleTop = clampFloatingCardTop(top + y - startY, height, scroll)
      const delta = visibleTop - top + (scroll?.scrollTop ?? 0) - startScroll
      const offset = Math.max(minOffset, Math.min(maxOffset, delta))
      const slots = Math.sign(offset) * Math.round(Math.abs(offset) / step)
      return { from, to: from + slots, offset, step }
    }

    function update() {
      frame = 0
      const next = position()
      setDrag(next)
      if (y !== undefined && scroll && scroll.scrollHeight > scroll.clientHeight) {
        const { top, bottom } = scroll.getBoundingClientRect()
        const direction = y < top + 16 ? -1 : y > bottom - 16 ? 1 : 0
        const before = scroll.scrollTop
        if ((direction < 0 && next.offset > minOffset) || (direction > 0 && next.offset < maxOffset)) {
          scroll.scrollTop += direction * 6
          if (before !== scroll.scrollTop) frame = requestAnimationFrame(update)
        }
      }
    }

    function cancel() {
      controller.abort()
      cancelAnimationFrame(frame)
      if (handle.hasPointerCapture(pointerId)) handle.releasePointerCapture(pointerId)
      cancelDrag.current = null
      setDrag(undefined)
    }

    event.preventDefault()
    handle.setPointerCapture(pointerId)
    cancelDrag.current = cancel
    setDrag(position())
    handle.addEventListener('pointermove', move => {
      if (move.pointerId !== pointerId) return
      if (y === undefined && Math.abs(move.clientY - startY) < 3) return
      y = move.clientY
      if (!frame) frame = requestAnimationFrame(update)
    }, { signal })
    handle.addEventListener('pointerup', up => {
      if (up.pointerId !== pointerId) return
      if (y !== undefined) y = up.clientY
      const { to } = position()
      cancel()
      commit(to)
    }, { signal })
    handle.addEventListener('lostpointercapture', cancel, { signal })
    handle.addEventListener('pointercancel', cancel, { signal })
    window.addEventListener('blur', cancel, { signal })
    window.addEventListener('keydown', key => {
      if (key.key === 'Escape') {
        key.preventDefault()
        cancel()
      }
    }, { signal })
  }

  function offsetFor(index: number) {
    if (!drag) return undefined
    const { from, to, offset, step } = drag
    if (index === from) return offset
    if (index > from && index <= to) return -step
    if (index < from && index >= to) return step
    return 0
  }

  return { startDrag, dragging: drag?.from, offsetFor }
}
