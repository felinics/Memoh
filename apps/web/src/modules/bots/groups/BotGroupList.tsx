import { projectBotGroups } from '@memohai/core/sidebar'
import {
  ActionSheet,
  Button,
  Collapse,
  Menu,
  MenuContent,
  MenuItem,
  MenuSeparator,
  MenuSubmenu,
  MenuSubmenuContent,
  MenuSubmenuTrigger,
  TextEditBottomSheet,
  cn,
  useIsMobileViewport,
} from '@memohai/ui'
import { useQueryClient } from '@tanstack/react-query'
import { Check, ChevronRight, Folder, FolderPlus, Pencil, Settings } from 'lucide-react'
import {
  useId,
  useState,
  type DragEvent,
  type PointerEvent as ReactPointerEvent,
} from 'react'
import {
  botKeys,
  toBotSummaries,
  useBotGroups,
  useBotsQuery,
  useCurrentTeamId,
  useSidebarCollapse,
  useUpdateBotMutation,
  type BotSummary,
} from '@/data'
import { useMessages } from '@/infra/i18n'
import { useRetainedValue } from '@/shared/dialog/useRetainedValue'
import { toastApiError } from '@/shared/feedback/toast-error'
import {
  SidebarDragDashedSlot,
  SidebarDragOverlay,
  computeCrossSlotTopPx,
  computeIntraRowShifts,
  getSidebarDragStyle,
  measureDragRowRects,
  resolveCrossInsertIndex,
  resolveIntraTargetIndex,
  resolveUnshiftedCrossIndex,
  shiftRowsFrom,
  useSidebarContextMenu,
  useSidebarListDrag,
  type SidebarCrossSlot,
  type SidebarDragCaptureContext,
  type SidebarDragRowRect,
  type SidebarDragSnapshotBase,
} from '@/shared/sidebar-dnd'
import { canManageBotPermissions } from '../shared/permissions'
import {
  createBotGroupId,
  hasBotDragMime,
  readBotDragTransfer,
  reorderIdToSlot,
  reorderSubsetInOrder,
  resolveDropSlotIndex,
  resolveOrderedBotIds,
  resolveRelativeY,
} from './bot-drag'
import { BotGroupHeader } from './BotGroupHeader'
import { BotRow } from './BotRow'

const UNASSIGNED_SYSTEM_ID = '__unassigned__'
const FLAT_SECTION_ID = '__flat__'

type BotSectionKind = 'flat' | 'group' | 'unassigned'

interface BotDragSectionSnapshot {
  readonly id: string
  readonly kind: BotSectionKind
  readonly allowMerge: boolean
  readonly collapsed: boolean
  readonly headerTop: number | null
  readonly headerBottom: number | null
  readonly sectionBottom: number
  readonly listTop: number
  readonly rows: readonly SidebarDragRowRect[]
}

interface BotDragSnapshot extends SidebarDragSnapshotBase {
  readonly isGrouped: boolean
  readonly sourceSectionId: string
  readonly sourceIndex: number
  readonly draggedBotId: string
  readonly sections: readonly BotDragSectionSnapshot[]
}

interface LiveBotDropTarget {
  readonly targetSectionId: string
  readonly targetIndex: number
  readonly dropIntoHeader: boolean
  readonly mergeTargetBotId: string | null
}

interface BotDragItem {
  readonly bot: BotSummary
  readonly currentGroupId: string | null
}

interface BotDragShifts {
  readonly sectionShifts: Readonly<Record<string, number>>
  readonly rowShifts: Readonly<Record<string, number>>
  readonly crossSlot: (SidebarCrossSlot & { readonly sectionId: string }) | null
  readonly showSourceDashedSlot: boolean
}

function computeBotSectionLayout(snapshot: BotDragSnapshot, target: LiveBotDropTarget) {
  const { sections } = snapshot
  const srcSecIdx = sections.findIndex((s) => s.id === snapshot.sourceSectionId)
  const isCrossOpen =
    !target.dropIntoHeader
    && target.mergeTargetBotId === null
    && target.targetSectionId !== snapshot.sourceSectionId
  const tgtSecIdx = isCrossOpen ? sections.findIndex((s) => s.id === target.targetSectionId) : -1
  const secShifts = sections.map((_sec, idx) => {
    let delta = 0
    if (isCrossOpen && srcSecIdx !== -1 && idx > srcSecIdx) delta -= snapshot.draggedSpan
    if (isCrossOpen && tgtSecIdx !== -1 && idx > tgtSecIdx) delta += snapshot.draggedSpan
    return delta
  })
  return { srcSecIdx, tgtSecIdx, isCrossOpen, secShifts }
}

function computeOtherBotRowShift(
  snapshot: BotDragSnapshot,
  target: LiveBotDropTarget,
  sectionId: string,
  rowIndex: number,
): number {
  if (target.dropIntoHeader) return 0
  if (snapshot.sourceSectionId === sectionId && target.targetSectionId === sectionId) {
    const f = snapshot.sourceIndex
    const t = target.targetIndex
    if (t > f && rowIndex > f && rowIndex <= t) return -snapshot.draggedSpan
    if (t < f && rowIndex >= t && rowIndex < f) return snapshot.draggedSpan
    return 0
  }
  if (target.mergeTargetBotId !== null) return 0
  if (snapshot.sourceSectionId === sectionId && target.targetSectionId !== sectionId) {
    return rowIndex > snapshot.sourceIndex ? -snapshot.draggedSpan : 0
  }
  if (snapshot.sourceSectionId !== sectionId && target.targetSectionId === sectionId) {
    return rowIndex >= target.targetIndex ? snapshot.draggedSpan : 0
  }
  return 0
}

function resolveNextBotDropTarget(
  snapshot: BotDragSnapshot,
  current: LiveBotDropTarget,
  pointerContentY: number,
): LiveBotDropTarget {
  const { sections } = snapshot
  const { srcSecIdx, tgtSecIdx, isCrossOpen, secShifts } = computeBotSectionLayout(snapshot, current)

  let chosenIdx = 0
  if (snapshot.isGrouped) {
    chosenIdx = sections.length - 1
    for (let i = 0; i < sections.length; i += 1) {
      const sec = sections[i]!
      const bottomShift =
        (secShifts[i] ?? 0)
        + (isCrossOpen && i === srcSecIdx ? -snapshot.draggedSpan : 0)
        + (isCrossOpen && i === tgtSecIdx ? snapshot.draggedSpan : 0)
      if (pointerContentY <= sec.sectionBottom + bottomShift) {
        chosenIdx = i
        break
      }
    }
  }

  const sec = sections[chosenIdx]!
  const secShift = secShifts[chosenIdx] ?? 0

  if (snapshot.isGrouped && sec.id !== snapshot.sourceSectionId) {
    const inHeader =
      sec.collapsed
      || (sec.headerTop !== null
        && sec.headerBottom !== null
        && pointerContentY >= sec.headerTop + secShift
        && pointerContentY <= sec.headerBottom + secShift)
    if (inHeader) {
      return {
        targetSectionId: sec.id,
        targetIndex: 0,
        dropIntoHeader: true,
        mergeTargetBotId: null,
      }
    }
  }

  if (sec.collapsed) return current

  if (sec.allowMerge) {
    for (let k = 0; k < sec.rows.length; k += 1) {
      const row = sec.rows[k]!
      if (row.id === snapshot.draggedBotId) continue
      const visTop = row.contentTop + secShift + computeOtherBotRowShift(snapshot, current, sec.id, k)
      const rel = (pointerContentY - visTop) / row.height
      if (rel >= 0.25 && rel <= 0.75) {
        return {
          targetSectionId: sec.id,
          targetIndex:
            current.targetSectionId === sec.id && !current.dropIntoHeader
              ? current.targetIndex
              : Math.min(k, sec.rows.length),
          dropIntoHeader: false,
          mergeTargetBotId: row.id,
        }
      }
    }
  }

  if (sec.id === snapshot.sourceSectionId) {
    const prevIdx =
      current.targetSectionId === sec.id && !current.dropIntoHeader
        ? current.targetIndex
        : snapshot.sourceIndex
    return {
      targetSectionId: sec.id,
      targetIndex: resolveIntraTargetIndex(sec.rows, snapshot.sourceIndex, prevIdx, pointerContentY),
      dropIntoHeader: false,
      mergeTargetBotId: null,
    }
  }

  const nextIdx =
    isCrossOpen && current.targetSectionId === sec.id
      ? resolveCrossInsertIndex(sec.rows, snapshot.draggedSpan, secShift, current.targetIndex, pointerContentY)
      : resolveUnshiftedCrossIndex(sec.rows, secShift, pointerContentY)
  return {
    targetSectionId: sec.id,
    targetIndex: nextIdx,
    dropIntoHeader: false,
    mergeTargetBotId: null,
  }
}

function computeBotDragShifts(
  snapshot: BotDragSnapshot,
  target: LiveBotDropTarget,
): BotDragShifts {
  const sectionShifts: Record<string, number> = {}
  const rowShifts: Record<string, number> = {}
  let crossSlot: BotDragShifts['crossSlot'] = null
  const showSourceDashedSlot =
    !target.dropIntoHeader
    && target.mergeTargetBotId === null
    && target.targetSectionId === snapshot.sourceSectionId

  const { sections } = snapshot
  const { srcSecIdx, tgtSecIdx, isCrossOpen, secShifts } = computeBotSectionLayout(snapshot, target)

  for (let i = 0; i < sections.length; i += 1) {
    const delta = secShifts[i] ?? 0
    if (delta !== 0) sectionShifts[sections[i]!.id] = delta
  }

  if (!target.dropIntoHeader) {
    const sourceSec = sections[srcSecIdx]
    if (sourceSec && target.targetSectionId === snapshot.sourceSectionId) {
      computeIntraRowShifts(
        sourceSec.rows,
        snapshot.draggedBotId,
        snapshot.sourceIndex,
        target.targetIndex,
        snapshot.draggedSpan,
        rowShifts,
      )
    } else if (isCrossOpen) {
      if (sourceSec) {
        shiftRowsFrom(sourceSec.rows, snapshot.sourceIndex + 1, -snapshot.draggedSpan, rowShifts)
      }
      const targetSec = sections[tgtSecIdx]
      if (targetSec) {
        shiftRowsFrom(targetSec.rows, target.targetIndex, snapshot.draggedSpan, rowShifts)
        crossSlot = {
          sectionId: targetSec.id,
          topPx: computeCrossSlotTopPx(targetSec.rows, target.targetIndex, targetSec.listTop),
          height: snapshot.draggedHeight,
        }
      }
    }
  }

  return { sectionShifts, rowShifts, crossSlot, showSourceDashedSlot }
}

function captureBotDragSnapshot(params: SidebarDragCaptureContext & {
  readonly botId: string
  readonly sourceSectionId: string
  readonly isGrouped: boolean
  readonly groupCollapsedById: Readonly<Record<string, boolean>>
}): BotDragSnapshot | null {
  const {
    listEl,
    scrollRectTop,
    scrollTop,
    toContentY,
    buildBaseMetrics,
    botId,
    sourceSectionId,
    isGrouped,
    groupCollapsedById,
  } = params

  const getBotRowId = (el: HTMLElement) => el.dataset.botRow ?? ''
  const sections: BotDragSectionSnapshot[] = []

  if (!isGrouped) {
    const rowsContainer = listEl.querySelector<HTMLElement>(`[data-bot-rows-container="${FLAT_SECTION_ID}"]`)
    const rowEls = rowsContainer
      ? Array.from(rowsContainer.querySelectorAll<HTMLElement>('[data-bot-row]'))
      : []
    const rows = measureDragRowRects(rowEls, getBotRowId, scrollRectTop, scrollTop)
    const listTop = rowsContainer ? toContentY(rowsContainer.getBoundingClientRect().top) : 0
    sections.push({
      id: FLAT_SECTION_ID,
      kind: 'flat',
      allowMerge: true,
      collapsed: false,
      headerTop: null,
      headerBottom: null,
      sectionBottom: rows[rows.length - 1]?.contentBottom ?? listTop,
      listTop,
      rows,
    })
  } else {
    for (const sectionEl of listEl.querySelectorAll<HTMLElement>('[data-bot-group-section]')) {
      const id = sectionEl.dataset.botGroupSection ?? ''
      if (!id) continue
      const kind: BotSectionKind = id === UNASSIGNED_SYSTEM_ID ? 'unassigned' : 'group'
      const collapsed = Boolean(groupCollapsedById[id])
      const headerRect = sectionEl.querySelector<HTMLElement>(`[data-bot-group="${id}"]`)?.getBoundingClientRect() ?? null
      const rowsContainer = sectionEl.querySelector<HTMLElement>(`[data-bot-rows-container="${id}"]`)
      const rowEls =
        !collapsed && rowsContainer
          ? Array.from(rowsContainer.querySelectorAll<HTMLElement>('[data-bot-row]'))
          : []
      const rows = collapsed ? [] : measureDragRowRects(rowEls, getBotRowId, scrollRectTop, scrollTop)
      const secRect = sectionEl.getBoundingClientRect()
      sections.push({
        id,
        kind,
        allowMerge: kind === 'unassigned',
        collapsed,
        headerTop: headerRect ? toContentY(headerRect.top) : null,
        headerBottom: headerRect ? toContentY(headerRect.bottom) : null,
        sectionBottom: toContentY(secRect.bottom),
        listTop: toContentY((rowsContainer ?? sectionEl).getBoundingClientRect().top),
        rows,
      })
    }
  }

  const sourceSection = sections.find((s) => s.id === sourceSectionId)
  if (!sourceSection) return null
  const sourceIndex = sourceSection.rows.findIndex((r) => r.id === botId)
  if (sourceIndex === -1) return null

  return {
    ...buildBaseMetrics(sourceSection.rows[sourceIndex]!),
    isGrouped,
    sourceSectionId,
    sourceIndex,
    draggedBotId: botId,
    sections,
  }
}

export interface BotGroupListProps {
  readonly compact?: boolean
  readonly activeBotId?: string | null
  readonly unreadByBot?: Record<string, number>
  readonly latestPreviewByBot?: Record<string, string>
  readonly onSelectBot: (botId: string) => void
  readonly onOpenBotSettings?: (botId: string) => void
  readonly onRequestCreateBot: () => void
  readonly onBotRenamed?: (botId: string, name: string) => void
  readonly className?: string
}

type RenamingTarget =
  | { readonly kind: 'bot'; readonly id: string }
  | { readonly kind: 'group'; readonly id: string }

interface BotRowRenderContext {
  readonly currentGroupId: string | null
  readonly sectionId: string
}

export function BotGroupList({
  compact = false,
  activeBotId,
  unreadByBot,
  latestPreviewByBot,
  onSelectBot,
  onOpenBotSettings,
  onRequestCreateBot,
  onBotRenamed,
  className,
}: BotGroupListProps) {
  const m = useMessages()
  const isMobile = useIsMobileViewport()
  const instanceId = useId()
  const queryClient = useQueryClient()
  const { teamId } = useCurrentTeamId()
  const botsQuery = useBotsQuery()
  const updateBotMutation = useUpdateBotMutation()

  const [renamingTarget, setRenamingTarget] = useState<RenamingTarget | null>(null)
  const [activeBotSheet, setMobileBotSheet] = useState<{
    readonly botId: string
    readonly currentGroupId: string | null
    readonly step: 'actions' | 'move'
  } | null>(null)
  const [mobileRenameTarget, setMobileRenameTarget] = useState<{
    readonly kind: 'bot' | 'group'
    readonly id: string
    readonly value: string
  } | null>(null)
  const [pendingBotNames, setPendingBotNames] = useState<Readonly<Record<string, string>>>({})
  const [draggingGroupId, setDraggingGroupId] = useState<string | null>(null)
  const [groupDropIndex, setGroupDropIndex] = useState<number | null>(null)
  const menu = useSidebarContextMenu<string | null>()
  const {
    activeDrag: botDrag,
    attachListRoot,
    attachOverlay,
    startDrag,
    handleClickCapture,
  } = useSidebarListDrag<BotDragItem, BotDragSnapshot, LiveBotDropTarget>({
    disabled: isMobile || renamingTarget !== null || menu.isOpen,
    ignoreSelector: '[data-bot-row-actions], input, textarea',
    resolveTarget: resolveNextBotDropTarget,
    onDragStart: () => menu.close(),
  })
  const sidebarCollapse = useSidebarCollapse()
  const unassignedCollapsed = sidebarCollapse.unassignedBotsCollapsed

  const summaries = toBotSummaries(botsQuery.data?.items)
  const botMap = new Map<string, BotSummary>()
  const authoritativeBotIds: string[] = []
  for (const summary of summaries) {
    authoritativeBotIds.push(summary.id)
    const pendingName = pendingBotNames[summary.id]
    botMap.set(summary.id, pendingName ? { ...summary, name: pendingName } : summary)
  }

  const botGroups = useBotGroups({
    authoritativeBotIds,
    isAuthoritative: botsQuery.isSuccess,
  })

  const orderedBotIds = resolveOrderedBotIds(authoritativeBotIds, botGroups.looseBotOrder)
  const projection = projectBotGroups(botGroups.groups, orderedBotIds)
  const groupIds = projection.groups.map((g) => g.id)
  const contextBot = menu.state ? (botMap.get(menu.state.id) ?? null) : null
  const canManageContextBot = contextBot
    ? canManageBotPermissions(contextBot.current_user_permissions)
    : false
  const mobileBotSheet = useRetainedValue(activeBotSheet)
  const mobileSheetBot = mobileBotSheet ? (botMap.get(mobileBotSheet.botId) ?? null) : null
  const canManageMobileSheetBot = mobileSheetBot
    ? canManageBotPermissions(mobileSheetBot.current_user_permissions)
    : false

  function handleOpenBotMoreMenu(
    botId: string,
    currentGroupId: string | null,
    anchorEl: HTMLButtonElement,
  ) {
    menu.openButtonMenu(botId, anchorEl, currentGroupId)
  }

  function handleOpenBotContextMenu(
    botId: string,
    currentGroupId: string | null,
    clientX: number,
    clientY: number,
    returnFocusEl: HTMLButtonElement | null,
  ) {
    menu.openContextMenu(botId, clientX, clientY, returnFocusEl, currentGroupId)
  }

  function clearGroupDragState() {
    setDraggingGroupId(null)
    setGroupDropIndex(null)
  }

  function startNewGroup(createAction: (newGroupId: string) => void) {
    const newGroupId = createBotGroupId()
    if (!projection.isGrouped) {
      sidebarCollapse.setUnassignedBotsCollapsed(false)
    }
    createAction(newGroupId)
    if (isMobile) {
      setMobileRenameTarget({
        kind: 'group',
        id: newGroupId,
        value: m.v15_botGroups_newGroup(),
      })
      return
    }
    setRenamingTarget({ kind: 'group', id: newGroupId })
  }

  function handleCreateGroupWithBot(botId: string) {
    startNewGroup((id) =>
      botGroups.createGroup(botId, { id, name: m.v15_botGroups_newGroup(), collapsed: false }),
    )
  }

  function handleMergeBots(sourceBotId: string, targetBotId: string) {
    if (sourceBotId === targetBotId) return
    startNewGroup((id) =>
      botGroups.mergeBots(sourceBotId, targetBotId, {
        id,
        name: m.v15_botGroups_newGroup(),
        collapsed: false,
      }),
    )
  }

  function handleMoveBotToUnassigned(botId: string, targetSlotIndex?: number) {
    botGroups.moveBotToUnassigned(botId)
    botGroups.setLooseBotOrder(
      reorderSubsetInOrder(orderedBotIds, projection.unassignedBotIds, botId, targetSlotIndex),
    )
  }

  function handleCommitGroupRename(groupId: string, nextName: string) {
    setRenamingTarget(null)
    const trimmed = nextName.trim()
    if (trimmed) botGroups.renameGroup(groupId, trimmed)
  }

  function handleUngroup(groupId: string) {
    if (renamingTarget?.kind === 'group' && renamingTarget.id === groupId) {
      setRenamingTarget(null)
    }
    botGroups.ungroup(groupId)
  }

  function handleCommitBotRename(botId: string, nextName: string) {
    setRenamingTarget(null)
    const trimmed = nextName.trim()
    const currentName = botMap.get(botId)?.name
    if (!trimmed || currentName === undefined || trimmed === currentName) return

    setPendingBotNames((prev) => ({ ...prev, [botId]: trimmed }))
    void (async () => {
      try {
        await updateBotMutation.mutateAsync({ botId, teamId, body: { display_name: trimmed } })
        await queryClient.refetchQueries({ queryKey: botKeys.list(teamId), type: 'active' })
        onBotRenamed?.(botId, trimmed)
      } catch (error) {
        toastApiError(error, m.bots_renameFailed())
      } finally {
        setPendingBotNames((prev) => {
          if (!(botId in prev)) return prev
          const next = { ...prev }
          delete next[botId]
          return next
        })
      }
    })()
  }

  function commitBotDrop(snapshot: BotDragSnapshot, target: LiveBotDropTarget) {
    if (target.mergeTargetBotId) {
      handleMergeBots(snapshot.draggedBotId, target.mergeTargetBotId)
      return
    }
    const targetSec = snapshot.sections.find((s) => s.id === target.targetSectionId)
    if (!targetSec) return

    if (target.dropIntoHeader) {
      if (targetSec.kind === 'group') {
        botGroups.moveBotToGroup(snapshot.draggedBotId, targetSec.id)
      } else if (targetSec.kind === 'unassigned') {
        handleMoveBotToUnassigned(snapshot.draggedBotId)
      }
      return
    }

    if (targetSec.kind === 'flat') {
      const slotIndex =
        target.targetIndex > snapshot.sourceIndex ? target.targetIndex + 1 : target.targetIndex
      botGroups.setLooseBotOrder(reorderIdToSlot(orderedBotIds, snapshot.draggedBotId, slotIndex))
      return
    }

    if (targetSec.kind === 'group') {
      if (snapshot.sourceSectionId === targetSec.id) {
        if (target.targetIndex !== snapshot.sourceIndex) {
          botGroups.reorderBotInGroup(targetSec.id, snapshot.sourceIndex, target.targetIndex)
        }
      } else {
        botGroups.moveBotToGroup(snapshot.draggedBotId, targetSec.id, target.targetIndex)
      }
      return
    }

    if (snapshot.sourceSectionId === UNASSIGNED_SYSTEM_ID) {
      const slotIndex =
        target.targetIndex > snapshot.sourceIndex ? target.targetIndex + 1 : target.targetIndex
      handleMoveBotToUnassigned(snapshot.draggedBotId, slotIndex)
    } else {
      handleMoveBotToUnassigned(snapshot.draggedBotId, target.targetIndex)
    }
  }

  function handlePointerDownBot(
    botId: string,
    sectionId: string,
    event: ReactPointerEvent<HTMLDivElement>,
  ) {
    const bot = botMap.get(botId)
    if (!bot) return
    const currentGroupId =
      sectionId !== FLAT_SECTION_ID && sectionId !== UNASSIGNED_SYSTEM_ID ? sectionId : null
    const groupCollapsedById: Record<string, boolean> = {
      [UNASSIGNED_SYSTEM_ID]: unassignedCollapsed,
    }
    for (const group of projection.groups) {
      groupCollapsedById[group.id] = group.collapsed
    }

    startDrag(event, {
      item: { bot, currentGroupId },
      capture: (ctx) => {
        const snapshot = captureBotDragSnapshot({
          ...ctx,
          botId,
          sourceSectionId: sectionId,
          isGrouped: projection.isGrouped,
          groupCollapsedById,
        })
        if (!snapshot) return null
        return {
          snapshot,
          initialTarget: {
            targetSectionId: sectionId,
            targetIndex: snapshot.sourceIndex,
            dropIntoHeader: false,
            mergeTargetBotId: null,
          },
        }
      },
      onCommit: commitBotDrop,
    })
  }

  function bindGroupDropZone(
    resolveIndex: (event: DragEvent<HTMLDivElement>, groupId: string) => number | null,
  ) {
    return {
      onDragOver(event: DragEvent<HTMLDivElement>) {
        if (!hasBotDragMime(event.dataTransfer) || !draggingGroupId) return
        event.preventDefault()
        event.stopPropagation()
        event.dataTransfer.dropEffect = 'move'
        setGroupDropIndex(resolveIndex(event, draggingGroupId))
      },
      onDrop(event: DragEvent<HTMLDivElement>) {
        if (!hasBotDragMime(event.dataTransfer)) return
        const fallback = draggingGroupId ? ({ kind: 'group', groupId: draggingGroupId } as const) : null
        const dragged = readBotDragTransfer(event, fallback)
        if (!dragged || dragged.kind !== 'group') return
        event.preventDefault()
        event.stopPropagation()
        const targetIndex = resolveIndex(event, dragged.groupId)
        clearGroupDragState()
        if (targetIndex === null) return
        const fromIndex = groupIds.indexOf(dragged.groupId)
        if (fromIndex === -1) return
        const adjustedTo = fromIndex < targetIndex ? targetIndex - 1 : targetIndex
        if (fromIndex !== adjustedTo) botGroups.reorderGroups(fromIndex, adjustedTo)
      },
    }
  }

  const botDragShifts = botDrag ? computeBotDragShifts(botDrag.snapshot, botDrag.target) : null

  function renderBotRow(botId: string, context: BotRowRenderContext) {
    const bot = botMap.get(botId)
    if (!bot) return null
    const isDraggedItem = botDrag?.snapshot.draggedBotId === bot.id
    return (
      <BotRow
        key={bot.id}
        compact={compact}
        bot={bot}
        preview={latestPreviewByBot?.[bot.id]}
        unreadCount={unreadByBot?.[bot.id] ?? 0}
        active={activeBotId === bot.id}
        isRenaming={renamingTarget?.kind === 'bot' && renamingTarget.id === bot.id}
        isMenuOpen={contextBot?.id === bot.id}
        isMoreMenuOpen={menu.isButtonOpen(bot.id)}
        currentGroupId={context.currentGroupId}
        sectionId={context.sectionId}
        isMergeTarget={botDrag?.target.mergeTargetBotId === bot.id}
        isDragging={isDraggedItem}
        showDashedSlot={isDraggedItem && Boolean(botDragShifts?.showSourceDashedSlot)}
        dragStyle={getSidebarDragStyle(Boolean(botDrag), botDragShifts?.rowShifts[bot.id])}
        onSelect={onSelectBot}
        onCommitRename={handleCommitBotRename}
        onCancelRename={() => setRenamingTarget(null)}
        onOpenMoreMenu={handleOpenBotMoreMenu}
        onOpenContextMenu={handleOpenBotContextMenu}
        onLongPress={
          isMobile
            ? (id, groupId) => setMobileBotSheet({ botId: id, currentGroupId: groupId, step: 'actions' })
            : undefined
        }
        onPointerDownBot={handlePointerDownBot}
      />
    )
  }

  function renderLooseBotList(botIds: readonly string[], sectionId: string) {
    return botIds.map((botId) =>
      renderBotRow(botId, {
        currentGroupId: null,
        sectionId,
      }),
    )
  }

  if (compact && !authoritativeBotIds.length && !botsQuery.isError) return null

  if (botsQuery.isPending && authoritativeBotIds.length === 0) {
    return (
      <div className={cn('space-y-1', className)} aria-busy="true">
        {[0, 1].map((idx) => (
          <div key={idx} className="flex items-center gap-2.5 rounded-xl px-2.5 py-2">
            <div className="size-9 shrink-0 animate-pulse rounded-full bg-rail-hover" />
            <div className="min-w-0 flex-1 space-y-1.5">
              <div className={cn('h-3.5 animate-pulse rounded bg-rail-hover', idx === 0 ? 'w-24' : 'w-20')} />
              <div className={cn('h-3 animate-pulse rounded bg-rail-hover', idx === 0 ? 'w-36' : 'w-32')} />
            </div>
          </div>
        ))}
      </div>
    )
  }

  if (botsQuery.isError && authoritativeBotIds.length === 0) {
    return (
      <div className={cn('flex flex-col items-start gap-2 px-2.5 py-2.5', className)}>
        <p className="text-[13px] text-ink-3">{m.common_loadFailed()}</p>
        <Button
          type="button"
          variant="ghost"
          size="xs"
          onClick={() => {
            void botsQuery.refetch()
          }}
        >
          {m.common_retry()}
        </Button>
      </div>
    )
  }

  if (authoritativeBotIds.length === 0) {
    return (
      <div className={cn('flex min-h-9 items-center justify-between gap-2 px-2.5 py-1.5', className)}>
        <span className="truncate text-[13px] text-ink-3">{m.bots_emptyTitle()}</span>
        {onRequestCreateBot && (
          <Button
            type="button"
            variant="ghost"
            size="xs"
            className="-mr-1.5 shrink-0 text-ink-2 hover:text-ink max-md:min-h-11"
            onClick={onRequestCreateBot}
          >
            {m.bots_createBot()}
          </Button>
        )}
      </div>
    )
  }

  const unassignedContentId = `${instanceId}-unassigned`
  const unassignedSectionDropZone = bindGroupDropZone((_event, draggedGroupId) => {
    const fromIndex = groupIds.indexOf(draggedGroupId)
    return fromIndex === -1 || fromIndex === groupIds.length - 1 ? null : groupIds.length
  })

  return (
    <div
      ref={attachListRoot}
      data-section="bots"
      onClickCapture={handleClickCapture}
      onDragLeave={(event) => {
        if (!event.currentTarget.contains(event.relatedTarget as Node | null)) {
          setGroupDropIndex(null)
        }
      }}
      onDragEnd={clearGroupDragState}
      className={cn('w-full min-w-0 space-y-0.5', className)}
    >
      {!projection.isGrouped ? (
        <div data-bot-rows-container={FLAT_SECTION_ID} className="relative space-y-0.5">
          {renderLooseBotList(projection.flatBotIds, FLAT_SECTION_ID)}
        </div>
      ) : (
        <>
          {projection.groups.map((group, groupIndex) => {
            const isLastGroup = groupIndex === projection.groups.length - 1
            const contentId = `${instanceId}-group-${group.id}`
            const showGroupLineBefore = groupDropIndex === groupIndex
            const showGroupLineAfter = isLastGroup && groupDropIndex === groupIndex + 1
            const sectionDropZone = bindGroupDropZone((event, draggedGroupId) => {
              const relY = resolveRelativeY(event.clientY, event.currentTarget.getBoundingClientRect())
              return resolveDropSlotIndex(relY, 0.5, groupIndex, groupIds, draggedGroupId)
            })
            const isGroupHeaderDropInto = Boolean(
              botDrag && botDrag.target.dropIntoHeader && botDrag.target.targetSectionId === group.id,
            )

            return (
              <div
                key={group.id}
                data-bot-group-section={group.id}
                style={getSidebarDragStyle(Boolean(botDrag), botDragShifts?.sectionShifts[group.id])}
                onDragOver={sectionDropZone.onDragOver}
                onDrop={sectionDropZone.onDrop}
                className="relative pt-1 first:pt-0"
              >
                {showGroupLineBefore && (
                  <div
                    aria-hidden="true"
                    className="pointer-events-none absolute -top-px right-2 left-2 z-10 h-0.5 rounded-full bg-accent/70"
                  />
                )}

                <div className="sidebar-fold" inert={compact}>
                  <div className="min-h-0 overflow-clip">
                    <BotGroupHeader
                      groupId={group.id}
                      name={group.name}
                      botCount={group.botIds.length}
                      collapsed={group.collapsed}
                      contentId={contentId}
                      isRenaming={renamingTarget?.kind === 'group' && renamingTarget.id === group.id}
                      isDropInto={isGroupHeaderDropInto}
                      onToggle={() => botGroups.toggleCollapsed(group.id)}
                      onStartRename={() => setRenamingTarget({ kind: 'group', id: group.id })}
                      onCommitRename={(next) => handleCommitGroupRename(group.id, next)}
                      onCancelRename={() => setRenamingTarget(null)}
                      onUngroup={() => handleUngroup(group.id)}
                      onDragStartGroup={setDraggingGroupId}
                    />
                  </div>
                </div>

                <Collapse
                  open={compact || !group.collapsed}
                  id={contentId}
                  unmountOnClose
                  className={botDrag && !group.collapsed ? '[&>*]:overflow-visible' : undefined}
                >
                  <div
                    data-bot-rows-container={group.id}
                    className="relative space-y-0.5 pt-0.5"
                  >
                    {botDragShifts?.crossSlot?.sectionId === group.id && (
                      <SidebarDragDashedSlot slot={botDragShifts.crossSlot} />
                    )}
                    {group.botIds.map((botId) =>
                      renderBotRow(botId, {
                        currentGroupId: group.id,
                        sectionId: group.id,
                      }),
                    )}
                  </div>
                </Collapse>

                {showGroupLineAfter && (
                  <div
                    aria-hidden="true"
                    className="pointer-events-none absolute right-2 -bottom-px left-2 z-10 h-0.5 rounded-full bg-accent/70"
                  />
                )}
              </div>
            )
          })}

          {projection.unassignedBotIds.length > 0 && (
            <div
              data-bot-group-section={UNASSIGNED_SYSTEM_ID}
              style={getSidebarDragStyle(Boolean(botDrag), botDragShifts?.sectionShifts[UNASSIGNED_SYSTEM_ID])}
              onDragOver={unassignedSectionDropZone.onDragOver}
              onDrop={unassignedSectionDropZone.onDrop}
              className="relative pt-1"
            >
              <div className="sidebar-fold" inert={compact}>
                <div className="min-h-0 overflow-clip">
                  <BotGroupHeader
                    groupId={UNASSIGNED_SYSTEM_ID}
                    name={m.v15_botGroups_unassigned()}
                    botCount={projection.unassignedBotIds.length}
                    collapsed={unassignedCollapsed}
                    contentId={unassignedContentId}
                    isSystem
                    isDropInto={Boolean(
                      botDrag
                      && botDrag.target.dropIntoHeader
                      && botDrag.target.targetSectionId === UNASSIGNED_SYSTEM_ID,
                    )}
                    onToggle={() => sidebarCollapse.toggleUnassignedBotsCollapsed()}
                  />
                </div>
              </div>

              <Collapse
                open={compact || !unassignedCollapsed}
                id={unassignedContentId}
                unmountOnClose
                className={botDrag && !unassignedCollapsed ? '[&>*]:overflow-visible' : undefined}
              >
                <div
                  data-bot-rows-container={UNASSIGNED_SYSTEM_ID}
                  className="relative space-y-0.5 pt-0.5"
                >
                  {botDragShifts?.crossSlot?.sectionId === UNASSIGNED_SYSTEM_ID && (
                    <SidebarDragDashedSlot slot={botDragShifts.crossSlot} />
                  )}
                  {renderLooseBotList(projection.unassignedBotIds, UNASSIGNED_SYSTEM_ID)}
                </div>
              </Collapse>
            </div>
          )}
        </>
      )}

      {botDrag && (
        <SidebarDragOverlay
          attachOverlay={attachOverlay}
          left={botDrag.snapshot.left}
          top={botDrag.snapshot.initialTop}
          width={botDrag.snapshot.width}
        >
          <BotRow
            bot={botDrag.item.bot}
            preview={latestPreviewByBot?.[botDrag.item.bot.id]}
            unreadCount={unreadByBot?.[botDrag.item.bot.id] ?? 0}
            active={activeBotId === botDrag.item.bot.id}
            currentGroupId={botDrag.item.currentGroupId}
            isOverlay
            onSelect={onSelectBot}
            onCommitRename={handleCommitBotRename}
            onCancelRename={() => setRenamingTarget(null)}
            onOpenMoreMenu={handleOpenBotMoreMenu}
            onOpenContextMenu={handleOpenBotContextMenu}
          />
        </SidebarDragOverlay>
      )}

      <Menu
        open={Boolean(contextBot && menu.state)}
        onOpenChange={(nextOpen) => {
          if (!nextOpen) menu.close()
        }}
      >
        {contextBot && menu.state && (
          <MenuContent
            anchor={menu.state.anchor}
            side="bottom"
            align={menu.state.mode === 'button' ? 'end' : 'start'}
            sideOffset={menu.state.mode === 'button' ? 4 : 2}
            width="w-[196px]"
            finalFocus={menu.handleFinalFocus}
          >
            {projection.groups.length > 0 ? (
              <MenuSubmenu>
                <MenuSubmenuTrigger icon={<Folder size={15} strokeWidth={1.65} />}>
                  {m.v15_botGroups_moveTo()}
                </MenuSubmenuTrigger>
                <MenuSubmenuContent width="w-[192px]">
                  {projection.groups.map((group) => {
                    const isCurrent = menu.state!.payload === group.id
                    return (
                      <MenuItem
                        key={group.id}
                        icon={
                          isCurrent ? (
                            <Check size={14} strokeWidth={1.85} />
                          ) : (
                            <Folder size={14} strokeWidth={1.65} />
                          )
                        }
                        disabled={isCurrent}
                        className={isCurrent ? 'cursor-default text-ink-3' : undefined}
                        onClick={() => {
                          if (!isCurrent) botGroups.moveBotToGroup(contextBot.id, group.id)
                        }}
                      >
                        {group.name}
                      </MenuItem>
                    )
                  })}
                  <MenuItem
                    icon={
                      menu.state.payload === null ? (
                        <Check size={14} strokeWidth={1.85} />
                      ) : (
                        <Folder size={14} strokeWidth={1.65} />
                      )
                    }
                    disabled={menu.state.payload === null}
                    className={
                      menu.state.payload === null
                        ? 'cursor-default text-ink-3'
                        : undefined
                    }
                    onClick={() => {
                      if (menu.state?.payload !== null) {
                        handleMoveBotToUnassigned(contextBot.id)
                      }
                    }}
                  >
                    {m.v15_botGroups_unassigned()}
                  </MenuItem>
                  <MenuSeparator />
                  <MenuItem
                    icon={<FolderPlus size={14} strokeWidth={1.65} />}
                    onClick={() => {
                      menu.close({ skipFocusRestore: true })
                      handleCreateGroupWithBot(contextBot.id)
                    }}
                  >
                    {m.v15_botGroups_createGroup()}
                  </MenuItem>
                </MenuSubmenuContent>
              </MenuSubmenu>
            ) : (
              <MenuItem
                icon={<FolderPlus size={15} strokeWidth={1.65} />}
                onClick={() => {
                  menu.close({ skipFocusRestore: true })
                  handleCreateGroupWithBot(contextBot.id)
                }}
              >
                {m.v15_botGroups_moveToNewGroup()}
              </MenuItem>
            )}

            {canManageContextBot && (
              <MenuItem
                icon={<Pencil size={15} strokeWidth={1.65} />}
                onClick={() => {
                  menu.close({ skipFocusRestore: true })
                  setRenamingTarget({ kind: 'bot', id: contextBot.id })
                }}
              >
                {m.common_rename()}
              </MenuItem>
            )}

            {canManageContextBot && onOpenBotSettings && (
              <>
                <MenuSeparator />
                <MenuItem
                  icon={<Settings size={15} strokeWidth={1.65} />}
                  onClick={() => {
                    menu.close({ skipFocusRestore: true })
                    onOpenBotSettings(contextBot.id)
                  }}
                >
                  {m.chat_botSettings()}
                </MenuItem>
              </>
            )}
          </MenuContent>
        )}
      </Menu>

      {isMobile && (
        <>
          {mobileBotSheet && mobileSheetBot && (
            <ActionSheet
              presentationKey={mobileSheetBot.id + ':' + mobileBotSheet.step}
              open={activeBotSheet !== null}
              onOpenChange={() => setMobileBotSheet(null)}
              title={mobileBotSheet.step === 'move' ? m.v15_botGroups_moveTo() : mobileSheetBot.name}
              onBack={mobileBotSheet.step === 'move'
                ? () => setMobileBotSheet({ ...mobileBotSheet, step: 'actions' })
                : undefined}
              items={mobileBotSheet.step === 'move' ? [
                ...projection.groups.map(group => ({
                  id: 'group:' + group.id,
                  label: group.name,
                  icon: <Folder size={19} strokeWidth={1.7} />,
                  disabled: mobileBotSheet.currentGroupId === group.id,
                  checked: mobileBotSheet.currentGroupId === group.id,
                  onSelect: () => botGroups.moveBotToGroup(mobileSheetBot.id, group.id),
                })),
                {
                  id: 'unassigned',
                  label: m.v15_botGroups_unassigned(),
                  icon: <Folder size={19} strokeWidth={1.7} />,
                  disabled: mobileBotSheet.currentGroupId === null,
                  checked: mobileBotSheet.currentGroupId === null,
                  onSelect: () => handleMoveBotToUnassigned(mobileSheetBot.id),
                },
                {
                  id: 'create',
                  label: m.v15_botGroups_createGroup(),
                  icon: <FolderPlus size={19} strokeWidth={1.7} />,
                  separate: true,
                  onSelect: () => handleCreateGroupWithBot(mobileSheetBot.id),
                },
              ] : [
                projection.groups.length > 0 ? {
                  id: 'move',
                  label: m.v15_botGroups_moveTo(),
                  icon: <Folder size={19} strokeWidth={1.7} />,
                  trailing: <ChevronRight size={17} strokeWidth={1.75} />,
                  onSelect: () => setMobileBotSheet({ ...mobileBotSheet, step: 'move' }),
                } : {
                  id: 'create',
                  label: m.v15_botGroups_moveToNewGroup(),
                  icon: <FolderPlus size={19} strokeWidth={1.7} />,
                  onSelect: () => handleCreateGroupWithBot(mobileSheetBot.id),
                },
                canManageMobileSheetBot && {
                  id: 'rename',
                  label: m.common_rename(),
                  icon: <Pencil size={19} strokeWidth={1.7} />,
                  onSelect: () => setMobileRenameTarget({ kind: 'bot', id: mobileSheetBot.id, value: mobileSheetBot.name }),
                },
                canManageMobileSheetBot && onOpenBotSettings && {
                  id: 'settings',
                  label: m.chat_botSettings(),
                  icon: <Settings size={19} strokeWidth={1.7} />,
                  separate: true,
                  onSelect: () => onOpenBotSettings(mobileSheetBot.id),
                },
              ]}
            />
          )}

          <TextEditBottomSheet
            open={mobileRenameTarget !== null}
            onOpenChange={(nextOpen) => {
              if (!nextOpen) setMobileRenameTarget(null)
            }}
            title={
              mobileRenameTarget?.kind === 'group'
                ? m.v15_botGroups_renameGroup()
                : m.common_rename()
            }
            value={mobileRenameTarget?.value ?? ''}
            placeholder={
              mobileRenameTarget?.kind === 'group'
                ? m.v15_botGroups_groupName()
                : m.common_rename()
            }
            cancelLabel={m.common_cancel()}
            saveLabel={m.common_save()}
            onSave={(nextName) => {
              if (!mobileRenameTarget) return
              if (mobileRenameTarget.kind === 'group') {
                handleCommitGroupRename(mobileRenameTarget.id, nextName)
              } else {
                handleCommitBotRename(mobileRenameTarget.id, nextName)
              }
              setMobileRenameTarget(null)
            }}
          />
        </>
      )}
    </div>
  )
}
