import {
  useEffect,
  useRef,
  useState,
  type MouseEvent as ReactMouseEvent,
  type PointerEvent as ReactPointerEvent,
} from 'react'
import {
  SIDEBAR_AUTO_SCROLL_EDGE_PX,
  SIDEBAR_AUTO_SCROLL_MAX_STEP_PX,
  SIDEBAR_DRAG_ACTIVATION_PX,
  clampFloatingCardTop,
  findScrollContainer,
  type SidebarDragRowRect,
  type SidebarDragSnapshotBase,
} from './geometry'

export interface SidebarDragCaptureContext {
  readonly listEl: HTMLElement
  readonly rowEl: HTMLElement
  readonly scrollEl: HTMLElement | null
  readonly scrollRectTop: number
  readonly scrollTop: number
  readonly toContentY: (clientY: number) => number
  readonly buildBaseMetrics: (draggedRect: SidebarDragRowRect) => SidebarDragSnapshotBase
}

export interface ActiveSidebarDrag<TItem, TSnapshot extends SidebarDragSnapshotBase, TTarget> {
  readonly item: TItem
  readonly snapshot: TSnapshot
  readonly target: TTarget
}

export interface UseSidebarListDragOptions<
  TSnapshot extends SidebarDragSnapshotBase,
  TTarget extends object,
> {
  readonly disabled: boolean
  readonly ignoreSelector: string
  readonly resolveTarget: (snapshot: TSnapshot, current: TTarget, pointerContentY: number) => TTarget
  readonly areTargetsEqual?: (a: TTarget, b: TTarget) => boolean
  readonly onDragStart?: () => void
}

export interface StartSidebarDragParams<
  TItem,
  TSnapshot extends SidebarDragSnapshotBase,
  TTarget,
> {
  readonly item: TItem
  readonly capture: (
    ctx: SidebarDragCaptureContext,
  ) => { readonly snapshot: TSnapshot; readonly initialTarget: TTarget } | null
  readonly onCommit: (snapshot: TSnapshot, target: TTarget) => void
}

export interface SidebarListDragHandle<
  TItem,
  TSnapshot extends SidebarDragSnapshotBase,
  TTarget,
> {
  readonly activeDrag: ActiveSidebarDrag<TItem, TSnapshot, TTarget> | null
  readonly attachListRoot: (el: HTMLDivElement | null) => void
  readonly attachOverlay: (el: HTMLDivElement | null) => void
  readonly startDrag: (
    event: ReactPointerEvent<HTMLElement>,
    params: StartSidebarDragParams<TItem, TSnapshot, TTarget>,
  ) => void
  readonly handleClickCapture: (event: ReactMouseEvent<HTMLElement>) => void
}

function shallowEqualTargets<T extends object>(a: T, b: T): boolean {
  const aRec = a as Record<string, unknown>
  const bRec = b as Record<string, unknown>
  const keys = Object.keys(aRec)
  return keys.length === Object.keys(bRec).length && keys.every((key) => aRec[key] === bRec[key])
}

function computeAutoScrollStep(scrollEl: HTMLElement, clientY: number): number {
  const rect = scrollEl.getBoundingClientRect()
  const edge = SIDEBAR_AUTO_SCROLL_EDGE_PX
  if (clientY < rect.top + edge && scrollEl.scrollTop > 0) {
    const ratio = Math.min(1, Math.max(0, (rect.top + edge - clientY) / edge))
    return -Math.round(ratio * ratio * SIDEBAR_AUTO_SCROLL_MAX_STEP_PX + 2)
  }
  if (clientY > rect.bottom - edge && scrollEl.scrollTop + scrollEl.clientHeight < scrollEl.scrollHeight) {
    const ratio = Math.min(1, Math.max(0, (clientY - (rect.bottom - edge)) / edge))
    return Math.round(ratio * ratio * SIDEBAR_AUTO_SCROLL_MAX_STEP_PX + 2)
  }
  return 0
}

export function useSidebarListDrag<
  TItem,
  TSnapshot extends SidebarDragSnapshotBase,
  TTarget extends object,
>({
  disabled,
  ignoreSelector,
  resolveTarget,
  areTargetsEqual,
  onDragStart,
}: UseSidebarListDragOptions<TSnapshot, TTarget>): SidebarListDragHandle<TItem, TSnapshot, TTarget> {
  const [activeDrag, setActiveDrag] = useState<ActiveSidebarDrag<TItem, TSnapshot, TTarget> | null>(null)
  const listRootRef = useRef<HTMLDivElement | null>(null)
  const overlayRef = useRef<HTMLDivElement | null>(null)
  const suppressClickRef = useRef(false)
  const cleanupDragRef = useRef<(() => void) | null>(null)

  useEffect(() => () => { cleanupDragRef.current?.() }, [])

  function attachListRoot(el: HTMLDivElement | null) {
    listRootRef.current = el
  }

  function attachOverlay(el: HTMLDivElement | null) {
    overlayRef.current = el
  }

  function handleClickCapture(event: ReactMouseEvent<HTMLElement>) {
    if (suppressClickRef.current) {
      event.preventDefault()
      event.stopPropagation()
    }
  }

  function startDrag(
    event: ReactPointerEvent<HTMLElement>,
    params: StartSidebarDragParams<TItem, TSnapshot, TTarget>,
  ) {
    if (disabled || event.button !== 0 || event.pointerType === 'touch') return
    if (event.target instanceof Element && event.target.closest(ignoreSelector)) return

    const listEl = listRootRef.current
    if (!listEl) return
    const rowEl = event.currentTarget

    cleanupDragRef.current?.()
    suppressClickRef.current = false

    const startX = event.clientX
    const startY = event.clientY
    let lastClientY = startY
    let activeSnapshot: TSnapshot | null = null
    let activeTarget: TTarget | null = null
    let scrollEl: HTMLElement | null = null
    let autoScrollFrame = 0
    let prevUserSelect = ''
    let prevCursor = ''
    const isTargetEqual = areTargetsEqual ?? shallowEqualTargets

    const updateTargetFromClientY = (clientY: number) => {
      if (!activeSnapshot || !activeTarget) return
      const scrollRect = scrollEl?.getBoundingClientRect() ?? listEl.getBoundingClientRect()
      const pointerContentY = clientY - scrollRect.top + (scrollEl?.scrollTop ?? 0)
      const nextTarget = resolveTarget(activeSnapshot, activeTarget, pointerContentY)
      if (!isTargetEqual(activeTarget, nextTarget)) {
        activeTarget = nextTarget
        const snapshotCopy = activeSnapshot
        setActiveDrag((prev) => (prev ? { ...prev, snapshot: snapshotCopy, target: nextTarget } : null))
      }
    }

    const tickAutoScroll = () => {
      if (!activeSnapshot || !scrollEl) {
        autoScrollFrame = 0
        return
      }
      const step = computeAutoScrollStep(scrollEl, lastClientY)
      if (step !== 0) {
        const prevTop = scrollEl.scrollTop
        scrollEl.scrollTop = prevTop + step
        if (scrollEl.scrollTop !== prevTop) updateTargetFromClientY(lastClientY)
      }
      autoScrollFrame = requestAnimationFrame(tickAutoScroll)
    }

    const releaseClickSuppression = () => {
      const clear = () => { suppressClickRef.current = false }
      if (typeof requestAnimationFrame === 'function') {
        requestAnimationFrame(() => setTimeout(clear, 0))
      } else {
        setTimeout(clear, 0)
      }
    }

    const cleanup = () => {
      if (autoScrollFrame !== 0) {
        cancelAnimationFrame(autoScrollFrame)
        autoScrollFrame = 0
      }
      window.removeEventListener('pointermove', handlePointerMove)
      window.removeEventListener('pointerup', handlePointerUp)
      window.removeEventListener('pointercancel', handleCancel)
      window.removeEventListener('keydown', handleKeyDown)
      window.removeEventListener('blur', handleCancel)
      if (activeSnapshot) {
        document.body.style.userSelect = prevUserSelect
        document.body.style.cursor = prevCursor
      }
      if (cleanupDragRef.current === cleanup) cleanupDragRef.current = null
    }

    const handlePointerMove = (moveEvent: PointerEvent) => {
      lastClientY = moveEvent.clientY

      if (!activeSnapshot) {
        if (Math.hypot(moveEvent.clientX - startX, moveEvent.clientY - startY) < SIDEBAR_DRAG_ACTIVATION_PX) {
          return
        }
        scrollEl = findScrollContainer(listEl)
        const listRect = listEl.getBoundingClientRect()
        const rowRect = rowEl.getBoundingClientRect()
        if (rowRect.height <= 0 || listRect.width <= 0) {
          cleanup()
          return
        }
        const scrollRect = scrollEl?.getBoundingClientRect() ?? listRect
        const scrollTop = scrollEl?.scrollTop ?? 0
        const toContentY = (clientY: number) => clientY - scrollRect.top + scrollTop
        const grabOffsetY = startY - rowRect.top
        const left = Math.max(listRect.left, Math.min(rowRect.left, listRect.right - rowRect.width))
        const width = Math.min(rowRect.width, listRect.width)

        const captured = params.capture({
          listEl,
          rowEl,
          scrollEl,
          scrollRectTop: scrollRect.top,
          scrollTop,
          toContentY,
          buildBaseMetrics: (draggedRect) => ({
            draggedHeight: draggedRect.height,
            draggedSpan: draggedRect.span,
            grabOffsetY,
            grabOffsetFromCenter: grabOffsetY - rowRect.height / 2,
            initialTop: clampFloatingCardTop(moveEvent.clientY - grabOffsetY, draggedRect.height, scrollEl),
            left,
            width,
          }),
        })
        if (!captured) {
          cleanup()
          return
        }

        activeSnapshot = captured.snapshot
        activeTarget = resolveTarget(activeSnapshot, captured.initialTarget, toContentY(moveEvent.clientY))
        suppressClickRef.current = true
        onDragStart?.()
        window.getSelection()?.removeAllRanges()
        prevUserSelect = document.body.style.userSelect
        prevCursor = document.body.style.cursor
        document.body.style.userSelect = 'none'
        document.body.style.cursor = 'grabbing'
        setActiveDrag({ item: params.item, snapshot: activeSnapshot, target: activeTarget })
        autoScrollFrame = requestAnimationFrame(tickAutoScroll)
        return
      }

      if (overlayRef.current) {
        const cardTop = clampFloatingCardTop(
          moveEvent.clientY - activeSnapshot.grabOffsetY,
          activeSnapshot.draggedHeight,
          scrollEl,
        )
        overlayRef.current.style.transform = `translate3d(0, ${cardTop - activeSnapshot.initialTop}px, 0)`
      }
      updateTargetFromClientY(moveEvent.clientY)
    }

    const handlePointerUp = () => {
      const committedSnapshot = activeSnapshot
      const committedTarget = activeTarget
      cleanup()
      if (committedSnapshot && committedTarget) {
        setActiveDrag(null)
        params.onCommit(committedSnapshot, committedTarget)
        releaseClickSuppression()
      }
    }

    const handleCancel = () => {
      const hadActiveDrag = activeSnapshot !== null
      cleanup()
      if (hadActiveDrag) {
        setActiveDrag(null)
        releaseClickSuppression()
      }
    }

    const handleKeyDown = (keyEvent: KeyboardEvent) => {
      if (keyEvent.key === 'Escape') {
        keyEvent.preventDefault()
        handleCancel()
      }
    }

    cleanupDragRef.current = cleanup
    window.addEventListener('pointermove', handlePointerMove)
    window.addEventListener('pointerup', handlePointerUp)
    window.addEventListener('pointercancel', handleCancel)
    window.addEventListener('keydown', handleKeyDown)
    window.addEventListener('blur', handleCancel)
  }

  return { activeDrag, attachListRoot, attachOverlay, startDrag, handleClickCapture }
}
