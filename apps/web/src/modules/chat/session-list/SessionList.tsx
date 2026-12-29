import { buildLayoutSessionKey, projectSessionList } from '@memohai/core/sidebar'
import {
  ActionSheet,
  Collapse,
  CollapsibleSectionHeader,
  Menu,
  MenuContent,
  MenuItem,
  MenuSeparator,
  TextEditBottomSheet,
  cn,
  useIsMobileViewport,
} from '@memohai/ui'
import { NewSessionButton } from './NewSessionButton'
import { Folder, ListChecks, MessageCircle, Pencil, Pin, PinOff, Trash2 } from 'lucide-react'
import { toast } from 'sonner'
import {
  useContext,
  useEffect,
  useId,
  useLayoutEffect,
  useRef,
  useState,
  type PointerEvent as ReactPointerEvent,
} from 'react'
import {
  currentWorkspaceSessionKey,
  getAuthRequestVersion,
  useCurrentTeamId,
  useDeleteSessionMutation,
  useRenameSessionMutation,
  useSessionPreferences,
  useSidebarCollapse,
  DEFAULT_SESSIONS_PAGE_LIMIT,
  useTeamWorkdirsQuery,
} from '@/data'
import { FileEditGuard } from '@/embeds/file-preview/file-edit'
import { useMessages } from '@/infra/i18n'
import {
  activeKeyboardDialog,
  focusIsInTextInput,
  isImeComposingEvent,
} from '@/infra/keyboard-context'
import { hasOpenTransientOverlay, useMobileBackHandler } from '@/infra/mobile-back-stack'
import { BotAvatar } from '@/shared'
import { canReadBotWorkspace } from '@/modules/bots/shared/permissions'
import { useRetainedValue } from '@/shared/dialog/useRetainedValue'
import { formatLocalizedApiError, toastApiError } from '@/shared/feedback/toast-error'
import {
  SidebarDragDashedSlot,
  SidebarDragOverlay,
  getSidebarDragStyle,
  measureDragRowRects,
  useSidebarContextMenu,
  useSidebarListDrag,
  type SidebarDragCaptureContext,
} from '@/shared/sidebar-dnd'
import { forgetMessageEdits } from '../composer/useUserEditDraft'
import { getChatRuntimeHost } from '../runtime/runtime-host'
import { SessionDeleteDialog } from './SessionDeleteDialog'
import { canSelectMain, useMainSession } from '../session/useMainSession'
import { SessionListFooter } from './SessionListFooter'
import { SessionListMenu } from './SessionListMenu'
import { SessionRow } from './SessionRow'
import {
  SessionBatchDeleteDialog,
  SessionSelectionBar,
  type BatchDeleteDialogSnapshot,
} from './SessionSelectionBar'
import { runBatchSessionDelete, toggleSessionSelectionKey } from './session-selection-model'
import {
  buildSidebarSessionViews,
  computeSessionDragShifts,
  resolveGroupSectionLabel,
  resolveNextSessionDropTarget,
  resolveSessionGroupKey,
  type DragSectionSnapshot,
  type LiveSessionDropTarget,
  type SessionDragSnapshot,
  type SessionDropZone,
  type SessionListProps,
  type SidebarSessionView,
} from './session-list-model'

function captureSessionDragSnapshot(params: SidebarDragCaptureContext & {
  readonly item: SidebarSessionView
  readonly sourceZone: SessionDropZone
  readonly sourceSectionKey: string
  readonly hasPinned: boolean
  readonly pinnedCollapsed: boolean
  readonly sessionsCollapsed: boolean
  readonly groupBy: Parameters<typeof resolveSessionGroupKey>[1]
  readonly sectionCollapsedByKey: Readonly<Record<string, boolean>>
}): SessionDragSnapshot | null {
  const {
    listEl,
    scrollRectTop,
    scrollTop,
    toContentY,
    buildBaseMetrics,
    item,
    sourceZone,
    sourceSectionKey,
    hasPinned,
    pinnedCollapsed,
    sessionsCollapsed,
    groupBy,
    sectionCollapsedByKey,
  } = params

  const getSessionRowId = (el: HTMLElement) => el.dataset.row ?? ''
  const pinnedHeaderEl = listEl.querySelector<HTMLElement>('[data-collapsible-header="section:pinned"]')
  const pinnedListEl = listEl.querySelector<HTMLElement>('[data-pinned-list]')
  const pinnedRowEls = pinnedListEl
    ? Array.from(pinnedListEl.querySelectorAll<HTMLElement>('[data-row][data-zone="pinned"]'))
    : []
  const pinnedRows = measureDragRowRects(pinnedRowEls, getSessionRowId, scrollRectTop, scrollTop)
  const pinnedHeaderBottom = pinnedHeaderEl ? toContentY(pinnedHeaderEl.getBoundingClientRect().bottom) : null
  const pinnedListTop = pinnedListEl ? toContentY(pinnedListEl.getBoundingClientRect().top) : 0

  const sessionsHeaderRect =
    listEl.querySelector<HTMLElement>('[data-collapsible-header="section:sessions"]')?.getBoundingClientRect()
    ?? null
  const sessionsHeaderTop = sessionsHeaderRect ? toContentY(sessionsHeaderRect.top) : null

  const sessionSections: DragSectionSnapshot[] = Array.from(
    listEl.querySelectorAll<HTMLElement>('[data-session-group-rows]'),
  )
    .filter((el) => !el.closest('[inert]'))
    .map((container) => {
      const key = container.dataset.sessionGroupRows ?? 'all'
      const collapsed = Boolean(sectionCollapsedByKey[key])
      const rows = collapsed
        ? []
        : measureDragRowRects(
            Array.from(container.querySelectorAll<HTMLElement>('[data-row][data-zone="sessions"]')),
            getSessionRowId,
            scrollRectTop,
            scrollTop,
          )
      return {
        key,
        collapsed,
        listTop: toContentY(container.getBoundingClientRect().top),
        rows,
      }
    })

  const sourceRows =
    sourceZone === 'pinned'
      ? pinnedRows
      : (sessionSections.find((s) => s.key === sourceSectionKey)?.rows ?? [])
  const sourceIndex = sourceRows.findIndex((r) => r.id === item.id)
  if (sourceIndex === -1) return null

  return {
    ...buildBaseMetrics(sourceRows[sourceIndex]!),
    sourceZone,
    sourceSectionKey,
    sourceIndex,
    draggedId: item.id,
    draggedBotId: item.botId,
    draggedGroupKey: resolveSessionGroupKey(item, groupBy),
    hasPinned,
    pinnedCollapsed,
    pinnedHeaderBottom,
    pinnedListTop,
    pinnedRows,
    sessionsCollapsed,
    sessionsHeaderTop,
    sessionSections,
  }
}

export function SessionList({
  bots,
  activeBotId,
  activeSessionId,
  primarySessionIdByBot,
  unreadSessionIds,
  runningSessionIds,
  pendingSessionIds,
  sessions,
  teamId,
  className,
  onSelectSession,
  onNewSession,
  onSessionDeleted,
}: SessionListProps) {
  const m = useMessages()
  const isMobile = useIsMobileViewport()
  const instanceId = useId()
  const { hasChanges } = useContext(FileEditGuard)
  const { teamId: activeTeamId } = useCurrentTeamId()
  const effectiveTeamId = teamId ?? activeTeamId

  const listRootRef = useRef<HTMLDivElement | null>(null)
  const onSessionDeletedRef = useRef(onSessionDeleted)
  useLayoutEffect(() => {
    onSessionDeletedRef.current = onSessionDeleted
  })

  const [editingSessionId, setEditingSessionId] = useState<string | null>(null)
  const [deletingSession, setDeletingSession] = useState<SidebarSessionView | null>(null)
  const [mobileSheetSessionId, setMobileSheetSessionId] = useState<string | null>(null)
  const [mobileRenamingSession, setMobileRenamingSession] = useState<SidebarSessionView | null>(null)
  const [isDeleting, setIsDeleting] = useState(false)
  const [selectedKeys, setSelectedKeys] = useState<ReadonlySet<string>>(() => new Set())
  const [batchDeleteOpen, setBatchDeleteOpen] = useState(false)
  const [batchDeleteSnapshot, setBatchDeleteSnapshot] = useState<BatchDeleteDialogSnapshot | null>(null)
  const [isBatchDeleting, setIsBatchDeleting] = useState(false)
  const [batchProgress, setBatchProgress] = useState<{ completed: number; total: number } | null>(null)
  const [pendingTitleById, setPendingTitleById] = useState<Record<string, string>>({})
  const menu = useSidebarContextMenu()
  const {
    activeDrag: dragSession,
    attachListRoot,
    attachOverlay,
    startDrag,
    handleClickCapture,
  } = useSidebarListDrag<SidebarSessionView, SessionDragSnapshot, LiveSessionDropTarget>({
    disabled: isMobile || editingSessionId !== null || menu.isOpen || selectedKeys.size > 0,
    ignoreSelector: '[data-session-row-actions], input, textarea',
    resolveTarget: resolveNextSessionDropTarget,
  })

  const preferenceOptions = teamId ? { scope: { teamId } } : undefined

  const {
    pinned,
    viewPrefs,
    pinSession,
    unpinSession,
    togglePinSession,
    reorderPinned,
    reorderSessions,
    setGroupBy,
    setSortBy,
    setUnreadOnly,
    setHideScheduledRuns,
    setCompactList,
    setShowBotAvatar,
  } = useSessionPreferences(preferenceOptions)

  const sidebarCollapse = useSidebarCollapse(preferenceOptions)
  const pinnedCollapsed = sidebarCollapse.isSectionCollapsed('pinned')
  const sessionsCollapsed = sidebarCollapse.isSectionCollapsed('sessions')
  const pinnedContentId = `${instanceId}-pinned`
  const sessionsContentId = `${instanceId}-sessions`

  const botById = new Map(bots.map((bot) => [bot.id, bot]))
  const { items, isLoading } = sessions
  const [rowLimit, setRowLimit] = useState(DEFAULT_SESSIONS_PAGE_LIMIT)
  const workdirBotIds = viewPrefs.groupBy === 'project' || !viewPrefs.compactList
    ? items.flatMap(({ botId, session }) => {
        const bot = botById.get(botId)
        return session.workdir_id && bot && canReadBotWorkspace(bot.current_user_permissions) ? [botId] : []
      })
    : []
  const { projectNameByWorkdirId } = useTeamWorkdirsQuery(workdirBotIds, { teamId })

  const renameSessionMutation = useRenameSessionMutation()
  const main = useMainSession(effectiveTeamId)
  const deleteSessionMutation = useDeleteSessionMutation()

  const pinnedIdSet = new Set(pinned.map((ref) => ref.sessionId))
  const sessionViews = buildSidebarSessionViews({
    items,
    botById,
    pinnedIdSet,
    primarySessionIdByBot,
    unreadSessionIds,
    runningSessionIds,
    pendingSessionIds,
    projectNameByWorkdirId,
    pendingTitleById,
    m,
  })

  const projection = projectSessionList(sessionViews, pinned, viewPrefs)
  const rowSpacing = isMobile && viewPrefs.compactList ? 'space-y-0' : 'space-y-0.5'
  const visibleUnpinnedItems = projection.sections.flatMap((section) => section.items)
  // Keep the full order for drag-and-drop. Only mount the rows requested
  // by the reader, including when several bots each return a full page.
  const renderedSections = []
  let expandedRowCount = 0
  for (const section of projection.sections) {
    if (expandedRowCount >= rowLimit) break
    const label = resolveGroupSectionLabel(viewPrefs.groupBy, section.key, botById, m)
    const collapsed = Boolean(label && sidebarCollapse.isSessionGroupCollapsed(viewPrefs.groupBy, section.key))
    const items = section.items.slice(0, rowLimit - expandedRowCount)
    renderedSections.push({ ...section, label, collapsed, items })
    if (!collapsed) expandedRowCount += section.items.length
  }
  const hasHiddenRows = expandedRowCount > rowLimit || renderedSections.length < projection.sections.length
  const hasPinned = projection.pinned.length > 0
  const hasAnyVisibleSessions = hasPinned || visibleUnpinnedItems.length > 0
  const hasActiveFilter = Boolean(viewPrefs.unreadOnly || viewPrefs.hideScheduledRuns || viewPrefs.filterBotId)
  const activeMenuItem = menu.state
    ? (sessionViews.find((view) => view.id === menu.state!.id) ?? null)
    : null
  const retainedSheetId = useRetainedValue(mobileSheetSessionId)
  const activeMobileSheetItem = retainedSheetId
    ? (sessionViews.find((view) => view.id === retainedSheetId) ?? null)
    : null

  const filterResetKey = `${viewPrefs.groupBy}|${viewPrefs.sortBy}|${viewPrefs.unreadOnly}|${viewPrefs.hideScheduledRuns}|${viewPrefs.filterBotId ?? ''}`
  const [appliedFilterResetKey, setAppliedFilterResetKey] = useState(filterResetKey)
  if (appliedFilterResetKey !== filterResetKey) {
    setAppliedFilterResetKey(filterResetKey)
    if (!isBatchDeleting) {
      setBatchDeleteOpen(false)
      setSelectedKeys(new Set())
    }
  }

  const projectedItems = [...projection.pinned, ...visibleUnpinnedItems]
  const selectedItems = projectedItems.filter(item =>
    selectedKeys.has(buildLayoutSessionKey(item.botId, item.id)),
  )
  if (!isBatchDeleting && selectedKeys.size > 0 && selectedItems.length < selectedKeys.size) {
    setSelectedKeys(new Set(selectedItems.map(item => buildLayoutSessionKey(item.botId, item.id))))
    if (selectedItems.length === 0) setBatchDeleteOpen(false)
  }

  const isMultiSelectMode = isBatchDeleting ? selectedKeys.size > 0 : selectedItems.length > 0

  function startSelection(item: SidebarSessionView | null) {
    if (!item) return
    setEditingSessionId(null)
    setBatchDeleteOpen(false)
    setSelectedKeys(new Set([buildLayoutSessionKey(item.botId, item.id)]))
  }

  function toggleSessionChecked(item: SidebarSessionView) {
    setSelectedKeys(prev => toggleSessionSelectionKey(prev, buildLayoutSessionKey(item.botId, item.id)))
  }

  function clearSelection() {
    if (isBatchDeleting) return
    setBatchDeleteOpen(false)
    setSelectedKeys(new Set())
  }

  function handleOpenBatchDelete() {
    if (isBatchDeleting || selectedItems.length === 0) return
    setBatchDeleteSnapshot({
      targets: selectedItems.map(item => ({ botId: item.botId, id: item.id })),
      titles: selectedItems.map(item => item.title),
      dirty: selectedItems.some(item => hasChanges(buildLayoutSessionKey(item.botId, item.id))),
    })
    setBatchDeleteOpen(true)
  }

  useMobileBackHandler(
    () => {
      const listRoot = listRootRef.current
      if (!listRoot || listRoot.closest('[inert], [aria-hidden="true"]')) return false
      if (isBatchDeleting) return true
      clearSelection()
      return true
    },
    isMobile && isMultiSelectMode && !batchDeleteOpen,
    15,
  )

  useEffect(() => {
    if (!isMultiSelectMode || batchDeleteOpen || editingSessionId) return
    const handleKeyDown = (event: KeyboardEvent) => {
      if (
        event.key !== 'Escape'
        || event.defaultPrevented
        || event.repeat
        || event.metaKey
        || event.ctrlKey
        || event.altKey
        || event.shiftKey
        || isImeComposingEvent(event)
      ) {
        return
      }
      const listRoot = listRootRef.current
      if (!listRoot || listRoot.closest('[inert], [aria-hidden="true"]')) return
      const dialog = activeKeyboardDialog()
      if (
        hasOpenTransientOverlay()
        || (dialog && !dialog.contains(listRoot))
        || focusIsInTextInput(document)
      ) {
        return
      }
      event.preventDefault()
      setBatchDeleteOpen(false)
      setSelectedKeys(new Set())
    }
    window.addEventListener('keydown', handleKeyDown, true)
    return () => window.removeEventListener('keydown', handleKeyDown, true)
  }, [isMultiSelectMode, batchDeleteOpen, editingSessionId])

  function handleConfirmBatchDelete() {
    if (isBatchDeleting || !batchDeleteSnapshot || batchDeleteSnapshot.targets.length === 0) return
    const targets = batchDeleteSnapshot.targets
    const version = getAuthRequestVersion()
    const scope = currentWorkspaceSessionKey(effectiveTeamId)
    const isCurrentScope = () =>
      version === getAuthRequestVersion() && scope === currentWorkspaceSessionKey()
    if (!scope || !isCurrentScope()) return

    setIsBatchDeleting(true)
    setBatchProgress({ completed: 0, total: targets.length })
    void (async () => {
      try {
        const result = await runBatchSessionDelete({
          items: targets,
          activeBotId,
          activeSessionId,
          isCurrentScope,
          concurrency: 3,
          onProgress: (completed, total) => {
            if (isCurrentScope()) setBatchProgress({ completed, total })
          },
          deleteOne: async (target) => {
            await deleteSessionMutation.mutateAsync({
              botId: target.botId,
              sessionId: target.id,
              teamId: effectiveTeamId,
            })
            if (!isCurrentScope()) return
            const transcript = getChatRuntimeHost().engine.getTranscript(target.botId, target.id)
            if (transcript) forgetMessageEdits(transcript)
          },
        })
        if (result.aborted || !isCurrentScope()) {
          setBatchDeleteOpen(false)
          return
        }
        setBatchDeleteOpen(false)
        setSelectedKeys(new Set(result.failed.map(item => buildLayoutSessionKey(item.botId, item.id))))
        for (const item of result.deleted) {
          if (editingSessionId === item.id) setEditingSessionId(null)
          onSessionDeletedRef.current?.(item.botId, item.id)
        }
        if (result.failed.length > 0) {
          toast.error(m.chat_deleteSessionsFailed({ count: result.failed.length }), {
            description: result.firstError
              ? formatLocalizedApiError(result.firstError, m.common_deleteFailed(), { m }).message
              : m.common_deleteFailed(),
          })
        }
      } finally {
        setIsBatchDeleting(false)
        setBatchProgress(null)
      }
    })()
  }

  function isSessionSelected(item: SidebarSessionView): boolean {
    if (!activeSessionId || activeSessionId !== item.id) return false
    if (activeBotId && activeBotId !== item.botId) return false
    return true
  }

  function handleTogglePin(item: SidebarSessionView) {
    const result = togglePinSession({ sessionId: item.id, botId: item.botId })
    if (result.changed && !item.isPinned && pinnedCollapsed) {
      sidebarCollapse.toggleSectionCollapsed('pinned', false)
    }
  }

  function handleStartRename(item: SidebarSessionView) {
    setEditingSessionId(item.id)
  }

  function handleCancelRename() {
    setEditingSessionId(null)
  }

  function handleOpenMoreMenu(item: SidebarSessionView, anchorEl: HTMLButtonElement) {
    menu.openButtonMenu(item.id, anchorEl)
  }

  function handleOpenContextMenu(
    item: SidebarSessionView,
    clientX: number,
    clientY: number,
    returnFocusEl: HTMLButtonElement | null,
  ) {
    menu.openContextMenu(item.id, clientX, clientY, returnFocusEl)
  }

  function handleCommitRename(item: SidebarSessionView, nextTitle: string) {
    setEditingSessionId(null)
    const trimmed = nextTitle.trim()
    if (!trimmed || trimmed === (item.rawTitle || item.title)) return

    setPendingTitleById((prev) => ({ ...prev, [item.id]: trimmed }))
    void (async () => {
      try {
        await renameSessionMutation.mutateAsync({
          botId: item.botId,
          sessionId: item.id,
          title: trimmed,
          teamId,
        })
      } catch (error) {
        toastApiError(error, m.chat_renameSessionFailed())
      } finally {
        setPendingTitleById((prev) => {
          if (!(item.id in prev)) return prev
          const next = { ...prev }
          delete next[item.id]
          return next
        })
      }
    })()
  }

  function handleConfirmDelete() {
    if (!deletingSession || isDeleting) return
    const target = deletingSession
    const version = getAuthRequestVersion()
    const scope = currentWorkspaceSessionKey(effectiveTeamId)
    const isCurrentScope = () =>
      version === getAuthRequestVersion() && scope === currentWorkspaceSessionKey()
    if (!scope || !isCurrentScope()) return

    setIsDeleting(true)
    void (async () => {
      try {
        await deleteSessionMutation.mutateAsync({
          botId: target.botId,
          sessionId: target.id,
          teamId: effectiveTeamId,
        })
        if (!isCurrentScope()) return
        const transcript = getChatRuntimeHost().engine.getTranscript(target.botId, target.id)
        if (transcript) forgetMessageEdits(transcript)
        setDeletingSession(null)
        if (editingSessionId === target.id) setEditingSessionId(null)
        onSessionDeleted?.(target.botId, target.id)
      } catch (error) {
        if (!isCurrentScope()) return
        toastApiError(error, m.common_deleteFailed())
      } finally {
        setIsDeleting(false)
      }
    })()
  }

  function commitSessionDrop(
    snapshot: SessionDragSnapshot,
    target: LiveSessionDropTarget,
  ) {
    if (target.targetZone === 'pinned') {
      if (target.dropIntoCollapsed) {
        sidebarCollapse.toggleSectionCollapsed('pinned', false)
      }

      if (snapshot.sourceZone === 'pinned') {
        if (target.targetIndex === snapshot.sourceIndex) return
        const fromIndex = pinned.findIndex((ref) => ref.sessionId === snapshot.draggedId)
        if (fromIndex === -1) return

        const visibleWithout = projection.pinned.filter((entry) => entry.id !== snapshot.draggedId)
        const nextVisible = visibleWithout[target.targetIndex] ?? null

        let toIndex: number
        if (nextVisible) {
          const beforeIndex = pinned.findIndex((ref) => ref.sessionId === nextVisible.id)
          if (beforeIndex === -1) return
          toIndex = fromIndex < beforeIndex ? beforeIndex - 1 : beforeIndex
        } else {
          const lastVisible = visibleWithout[visibleWithout.length - 1]
          const lastVisibleIndex = lastVisible
            ? pinned.findIndex((ref) => ref.sessionId === lastVisible.id)
            : pinned.length - 1
          if (lastVisibleIndex === -1) return
          toIndex =
            fromIndex < lastVisibleIndex
              ? lastVisibleIndex
              : Math.min(lastVisibleIndex + 1, pinned.length - 1)
        }

        if (toIndex !== fromIndex) {
          reorderPinned(fromIndex, toIndex)
        }
        return
      }

      if (!target.dropIntoCollapsed && target.targetIndex < projection.pinned.length) {
        const beforeItem = projection.pinned[target.targetIndex]
        const beforeIndex = beforeItem
          ? pinned.findIndex((ref) => ref.sessionId === beforeItem.id)
          : -1
        if (beforeIndex >= 0 && beforeIndex < pinned.length) {
          pinSession(
            { sessionId: snapshot.draggedId, botId: snapshot.draggedBotId },
            { atIndex: beforeIndex },
          )
          return
        }
      }

      const pinResult = pinSession({
        sessionId: snapshot.draggedId,
        botId: snapshot.draggedBotId,
      })
      if (pinResult.changed && pinResult.pinned.length > 1) {
        const lastVisible = projection.pinned[projection.pinned.length - 1]
        const lastVisibleIndex = lastVisible
          ? pinResult.pinned.findIndex((ref) => ref.sessionId === lastVisible.id)
          : pinResult.pinned.length - 1
        const targetIndex = lastVisibleIndex >= 0 ? lastVisibleIndex : pinResult.pinned.length - 1
        if (targetIndex > 0) {
          reorderPinned(0, targetIndex)
        }
      }
      return
    }

    if (target.dropIntoCollapsed) {
      sidebarCollapse.toggleSectionCollapsed('sessions', false)
      if (snapshot.sourceZone === 'pinned') {
        unpinSession(snapshot.draggedId)
      }
      return
    }

    const visibleIds = visibleUnpinnedItems.map((entry) => entry.id)

    if (snapshot.sourceZone === 'sessions') {
      const fromIndex = visibleIds.indexOf(snapshot.draggedId)
      if (fromIndex === -1) return
      const targetSection =
        projection.sections.find((sec) => sec.key === target.targetSectionKey)
        ?? projection.sections[0]
      const sectionItems = targetSection?.items ?? []
      const sectionStart = sectionItems[0] ? visibleIds.indexOf(sectionItems[0].id) : 0
      if (sectionStart === -1) return
      const toIndex = Math.max(
        0,
        Math.min(sectionStart + target.targetIndex, visibleIds.length - 1),
      )
      if (toIndex !== fromIndex) {
        reorderSessions(visibleIds, fromIndex, toIndex)
      }
      return
    }

    unpinSession(snapshot.draggedId)
    if (visibleIds.length === 0) return

    const targetSection = projection.sections.find(
      (sec) => sec.key === 'all' || sec.key === target.targetSectionKey,
    )
    if (!targetSection) {
      if (viewPrefs.sortBy === 'manual') {
        const withUnpinned = [...visibleIds, snapshot.draggedId]
        reorderSessions(withUnpinned, withUnpinned.length - 1, withUnpinned.length - 1)
      }
      return
    }

    const sectionStart = targetSection.items[0]
      ? visibleIds.indexOf(targetSection.items[0].id)
      : visibleIds.length
    const insertIndex = Math.max(
      0,
      Math.min(sectionStart + target.targetIndex, visibleIds.length),
    )
    const withUnpinned = [...visibleIds, snapshot.draggedId]
    const fromIndex = withUnpinned.length - 1
    if (insertIndex < visibleIds.length || viewPrefs.sortBy === 'manual') {
      reorderSessions(withUnpinned, fromIndex, insertIndex)
    }
  }

  function handlePointerDownSession(
    item: SidebarSessionView,
    zone: SessionDropZone,
    sectionKey: string,
    event: ReactPointerEvent<HTMLDivElement>,
  ) {
    const sectionCollapsedByKey: Record<string, boolean> = {}
    if (viewPrefs.groupBy !== 'off') {
      for (const sec of projection.sections) {
        sectionCollapsedByKey[sec.key] = sidebarCollapse.isSessionGroupCollapsed(
          viewPrefs.groupBy,
          sec.key,
        )
      }
    }

    startDrag(event, {
      item,
      capture: (ctx) => {
        const snapshot = captureSessionDragSnapshot({
          ...ctx,
          item,
          sourceZone: zone,
          sourceSectionKey: sectionKey,
          hasPinned,
          pinnedCollapsed,
          sessionsCollapsed,
          groupBy: viewPrefs.groupBy,
          sectionCollapsedByKey,
        })
        if (!snapshot) return null
        return {
          snapshot,
          initialTarget: {
            targetZone: zone,
            targetSectionKey: sectionKey,
            targetIndex: snapshot.sourceIndex,
            dropIntoCollapsed: false,
          },
        }
      },
      onCommit: commitSessionDrop,
    })
  }

  const dragShifts = dragSession
    ? computeSessionDragShifts(dragSession.snapshot, dragSession.target)
    : null

  function renderSessionRow(
    item: SidebarSessionView,
    zone: SessionDropZone,
    sectionKey: string,
    shiftPx: number | undefined,
  ) {
    const isDraggedItem = dragSession?.snapshot.draggedId === item.id
    return (
      <SessionRow
        key={item.id}
        item={item}
        zone={zone}
        sectionKey={sectionKey}
        groupBy={viewPrefs.groupBy}
        isSelected={isSessionSelected(item)}
        isMultiSelectMode={isMultiSelectMode}
        isChecked={selectedKeys.has(buildLayoutSessionKey(item.botId, item.id))}
        onToggleChecked={toggleSessionChecked}
        isEditing={editingSessionId === item.id}
        isDragging={isDraggedItem}
        showDashedSlot={isDraggedItem && Boolean(dragShifts?.showSourceDashedSlot)}
        dragStyle={getSidebarDragStyle(Boolean(dragSession), shiftPx)}
        isMenuOpen={activeMenuItem?.id === item.id}
        isMoreMenuOpen={menu.isButtonOpen(item.id)}
        compactList={viewPrefs.compactList}
        showBotAvatar={viewPrefs.showBotAvatar}
        onSelect={onSelectSession}
        onTogglePin={handleTogglePin}
        onCommitRename={handleCommitRename}
        onCancelRename={handleCancelRename}
        onOpenMoreMenu={handleOpenMoreMenu}
        onOpenContextMenu={handleOpenContextMenu}
        onLongPress={isMobile ? (target) => setMobileSheetSessionId(target.id) : undefined}
        onPointerDownSession={handlePointerDownSession}
      />
    )
  }

  function setListRoot(node: HTMLDivElement | null) {
    listRootRef.current = node
    attachListRoot(node)
  }

  return (
    <div
      ref={setListRoot}
      onClickCapture={handleClickCapture}
      className={cn('flex w-full min-w-0 flex-col', className)}
    >
      {isMultiSelectMode && (
        <SessionSelectionBar
          count={isBatchDeleting ? (batchProgress?.total ?? batchDeleteSnapshot?.targets.length ?? selectedItems.length) : selectedItems.length}
          isPending={isBatchDeleting}
          onCancel={clearSelection}
          onRequestDelete={handleOpenBatchDelete}
        />
      )}
      {hasPinned && (
        <section data-section="pinned" aria-label={m.v15_sessions_pinned()} className="min-w-0">
          <CollapsibleSectionHeader
            label={m.v15_sessions_pinned()}
            collapsed={pinnedCollapsed}
            contentId={pinnedContentId}
            variant="section"
            dataHeaderId="section:pinned"
            isDropInto={
              Boolean(
                dragSession
                && pinnedCollapsed
                && dragSession.target.targetZone === 'pinned'
                && dragSession.target.dropIntoCollapsed,
              )
            }
            onToggle={() => sidebarCollapse.toggleSectionCollapsed('pinned')}
          />
          <Collapse
            open={!pinnedCollapsed}
            id={pinnedContentId}
            unmountOnClose
            className={dragSession && !pinnedCollapsed ? '[&>*]:overflow-visible' : undefined}
          >
            <div
              data-pinned-list=""
              className={cn('relative rounded-xl pt-0.5', rowSpacing)}
            >
              {dragShifts?.crossZoneSlot?.zone === 'pinned' && (
                <SidebarDragDashedSlot slot={dragShifts.crossZoneSlot} />
              )}
              {projection.pinned.map((item) =>
                renderSessionRow(item, 'pinned', 'pinned', dragShifts?.pinnedRowShifts[item.id]),
              )}
            </div>
          </Collapse>
        </section>
      )}

      <section
        data-section="sessions"
        aria-label={m.chat_sessions()}
        style={getSidebarDragStyle(Boolean(dragSession), dragShifts?.sessionsSectionShift)}
        className={cn('min-w-0', hasPinned && 'mt-3.5')}
      >
        <CollapsibleSectionHeader
          label={m.chat_sessions()}
          collapsed={sessionsCollapsed}
          contentId={sessionsContentId}
          variant="section"
          dataHeaderId="section:sessions"
          isDropInto={
            Boolean(
              dragSession
              && sessionsCollapsed
              && dragSession.target.targetZone === 'sessions'
              && dragSession.target.dropIntoCollapsed,
            )
          }
          onToggle={() => sidebarCollapse.toggleSectionCollapsed('sessions')}
          actions={
            <>
              <SessionListMenu
                viewPrefs={viewPrefs}
                onGroupByChange={setGroupBy}
                onSortByChange={setSortBy}
                onUnreadOnlyChange={setUnreadOnly}
                onHideScheduledRunsChange={setHideScheduledRuns}
                onCompactListChange={setCompactList}
                onShowBotAvatarChange={setShowBotAvatar}
              />
              {!isMobile && <NewSessionButton onClick={onNewSession} />}
            </>
          }
        />

        <Collapse
          open={!sessionsCollapsed}
          id={sessionsContentId}
          unmountOnClose
          className={dragSession && !sessionsCollapsed ? '[&>*]:overflow-visible' : undefined}
        >
          <div
            className={cn(
              'relative min-h-24 rounded-xl pt-0.5',
              dragShifts?.highlightSessionsContainer && 'bg-hover-soft ring-1 ring-inset ring-line-strong/60',
            )}
          >
            {isLoading && items.length === 0 ? (
              <div className="space-y-1 px-1 py-1" aria-busy="true">
                <div className="h-8 rounded-xl bg-rail-hover" />
                <div className="h-8 rounded-xl bg-rail-hover" />
                <div className="h-8 rounded-xl bg-rail-hover" />
              </div>
            ) : (
              <>
                {visibleUnpinnedItems.length === 0 && dragShifts?.crossZoneSlot?.zone === 'sessions' && (
                  <SidebarDragDashedSlot slot={dragShifts.crossZoneSlot} />
                )}

                {renderedSections.map((section, sectionIdx) => {
                  const { label: sectionLabel, collapsed: subGroupCollapsed } = section
                  const groupBot = viewPrefs.groupBy === 'bot' ? botById.get(section.key) : undefined
                  const subGroupContentId = `${instanceId}-group-${sectionIdx}`
                  const leadingIcon =
                    viewPrefs.groupBy === 'project' ? (
                      <Folder
                        size={12.5}
                        strokeWidth={1.65}
                        className="shrink-0 opacity-75"
                        aria-hidden="true"
                      />
                    ) : viewPrefs.groupBy === 'bot' && groupBot ? (
                      <BotAvatar bot={groupBot} size={14} />
                    ) : undefined

                  const hasCrossSlotInSection =
                    dragShifts?.crossZoneSlot?.zone === 'sessions'
                    && dragShifts.crossZoneSlot.sectionKey === section.key

                  const rowsContent = (
                    <div
                      data-session-group-rows={section.key}
                      className={cn('relative', rowSpacing, sectionLabel && 'pt-0.5')}
                    >
                      {hasCrossSlotInSection && dragShifts?.crossZoneSlot && (
                        <SidebarDragDashedSlot slot={dragShifts.crossZoneSlot} />
                      )}
                      {section.items.map((item) =>
                        renderSessionRow(item, 'sessions', section.key, dragShifts?.sessionRowShifts[item.id]),
                      )}
                    </div>
                  )

                  return (
                    <div
                      key={section.key}
                      data-session-group={
                        sectionLabel ? `${viewPrefs.groupBy}:${section.key}` : undefined
                      }
                      style={getSidebarDragStyle(Boolean(dragSession), dragShifts?.sessionGroupShifts[section.key])}
                      className={sectionLabel ? 'pt-1.5 first:pt-0' : undefined}
                    >
                      {sectionLabel ? (
                        <>
                          <CollapsibleSectionHeader
                            label={sectionLabel}
                            collapsed={subGroupCollapsed}
                            contentId={subGroupContentId}
                            variant="subgroup"
                            dataHeaderId={`session-group:${viewPrefs.groupBy}:${section.key}`}
                            leading={leadingIcon}
                            onToggle={() =>
                              sidebarCollapse.toggleSessionGroupCollapsed(
                                viewPrefs.groupBy,
                                section.key,
                              )
                            }
                          />
                          <Collapse
                            open={!subGroupCollapsed}
                            id={subGroupContentId}
                            unmountOnClose
                            className={
                              dragSession && !subGroupCollapsed ? '[&>*]:overflow-visible' : undefined
                            }
                          >
                            {rowsContent}
                          </Collapse>
                        </>
                      ) : (
                        rowsContent
                      )}
                    </div>
                  )
                })}

                <div style={getSidebarDragStyle(Boolean(dragSession), dragShifts?.sessionsFooterShift)}>
                  <SessionListFooter
                    sessions={sessions}
                    filterBotId={viewPrefs.filterBotId}
                    emptyLabel={hasAnyVisibleSessions ? undefined : hasActiveFilter ? m.v15_sessions_noMatching() : m.chat_noSessions()}
                    hasHiddenRows={hasHiddenRows}
                    showMoreRows={() => setRowLimit(Math.min(rowLimit, expandedRowCount) + DEFAULT_SESSIONS_PAGE_LIMIT)}
                  />
                </div>
              </>
            )}
          </div>
        </Collapse>
      </section>

      {dragSession && (
        <SidebarDragOverlay
          attachOverlay={attachOverlay}
          left={dragSession.snapshot.left}
          top={dragSession.snapshot.initialTop}
          width={dragSession.snapshot.width}
        >
          <SessionRow
            item={dragSession.item}
            zone={dragSession.snapshot.sourceZone}
            sectionKey={dragSession.snapshot.sourceSectionKey}
            groupBy={viewPrefs.groupBy}
            isSelected={isSessionSelected(dragSession.item)}
            isEditing={false}
            isDragging={false}
            isOverlay
            compactList={viewPrefs.compactList}
            showBotAvatar={viewPrefs.showBotAvatar}
            onSelect={onSelectSession}
            onTogglePin={handleTogglePin}
            onCommitRename={handleCommitRename}
            onCancelRename={handleCancelRename}
            onOpenMoreMenu={handleOpenMoreMenu}
            onOpenContextMenu={handleOpenContextMenu}
          />
        </SidebarDragOverlay>
      )}

      <Menu
        open={Boolean(activeMenuItem && menu.state)}
        onOpenChange={(nextOpen) => {
          if (!nextOpen) menu.close()
        }}
      >
        {activeMenuItem && menu.state && (
          <MenuContent
            anchor={menu.state.anchor}
            side="bottom"
            align={menu.state.mode === 'button' ? 'end' : 'start'}
            sideOffset={menu.state.mode === 'button' ? 4 : 2}
            width="w-[184px]"
            finalFocus={menu.handleFinalFocus}
          >
            <MenuItem
              icon={
                activeMenuItem.isPinned ? (
                  <PinOff size={15} strokeWidth={1.65} />
                ) : (
                  <Pin size={15} strokeWidth={1.65} />
                )
              }
              onClick={() => handleTogglePin(activeMenuItem)}
            >
              {activeMenuItem.isPinned ? m.common_unpin() : m.common_pin()}
            </MenuItem>
            {canSelectMain(activeMenuItem.session, activeMenuItem.bot, main.userId) && (
              <MenuItem
                icon={<MessageCircle size={15} strokeWidth={1.65} />}
                disabled={main.pending}
                onClick={() => main.select(activeMenuItem.botId, activeMenuItem.id, primarySessionIdByBot?.[activeMenuItem.botId])}
              >
                {m.chat_setMain()}
              </MenuItem>
            )}
            <MenuItem
              icon={<Pencil size={15} strokeWidth={1.65} />}
              onClick={() => {
                menu.close({ skipFocusRestore: true })
                handleStartRename(activeMenuItem)
              }}
            >
              {m.common_rename()}
            </MenuItem>
            <MenuItem
              icon={<ListChecks size={15} strokeWidth={1.65} />}
              onClick={() => {
                menu.close({ skipFocusRestore: true })
                startSelection(activeMenuItem)
              }}
            >
              {m.chat_selectSessions()}
            </MenuItem>
            <MenuSeparator />
            <MenuItem
              danger
              icon={<Trash2 size={15} strokeWidth={1.65} />}
              onClick={() => {
                menu.close({ skipFocusRestore: true })
                setDeletingSession(activeMenuItem)
              }}
            >
              {m.common_delete()}
            </MenuItem>
          </MenuContent>
        )}
      </Menu>

      <SessionDeleteDialog
        session={deletingSession}
        isPending={isDeleting || deleteSessionMutation.isPending}
        onOpenChange={(nextOpen) => {
          if (!nextOpen) setDeletingSession(null)
        }}
        onConfirm={handleConfirmDelete}
      />

      <SessionBatchDeleteDialog
        open={batchDeleteOpen}
        snapshot={batchDeleteSnapshot}
        isPending={isBatchDeleting}
        progress={batchProgress}
        onOpenChange={(nextOpen) => {
          if (!isBatchDeleting) setBatchDeleteOpen(nextOpen)
        }}
        onConfirm={handleConfirmBatchDelete}
      />

      {isMobile && (
        <>
          {activeMobileSheetItem && (
            <ActionSheet
              presentationKey={activeMobileSheetItem.id}
              open={mobileSheetSessionId !== null}
              onOpenChange={() => setMobileSheetSessionId(null)}
              title={activeMobileSheetItem.title}
              items={[
                {
                  id: 'pin',
                  label: activeMobileSheetItem.isPinned ? m.common_unpin() : m.common_pin(),
                  icon: activeMobileSheetItem.isPinned ? <PinOff size={19} strokeWidth={1.7} /> : <Pin size={19} strokeWidth={1.7} />,
                  onSelect: () => handleTogglePin(activeMobileSheetItem),
                },
                ...canSelectMain(activeMobileSheetItem.session, activeMobileSheetItem.bot, main.userId) ? [{
                  id: 'main',
                  label: m.chat_setMain(),
                  disabled: main.pending,
                  icon: <MessageCircle size={19} strokeWidth={1.7} />,
                  onSelect: () => main.select(activeMobileSheetItem.botId, activeMobileSheetItem.id, primarySessionIdByBot?.[activeMobileSheetItem.botId]),
                }] : [],
                {
                  id: 'rename',
                  label: m.common_rename(),
                  icon: <Pencil size={19} strokeWidth={1.7} />,
                  onSelect: () => setMobileRenamingSession(activeMobileSheetItem),
                },
                {
                  id: 'select',
                  label: m.chat_selectSessions(),
                  icon: <ListChecks size={19} strokeWidth={1.7} />,
                  onSelect: () => startSelection(activeMobileSheetItem),
                },
                {
                  id: 'delete',
                  label: m.common_delete(),
                  icon: <Trash2 size={19} strokeWidth={1.7} />,
                  destructive: true,
                  separate: true,
                  onSelect: () => setDeletingSession(activeMobileSheetItem),
                },
              ]}
            />
          )}

          <TextEditBottomSheet
            open={mobileRenamingSession !== null}
            onOpenChange={(nextOpen) => {
              if (!nextOpen) setMobileRenamingSession(null)
            }}
            title={m.chat_renameSession()}
            value={mobileRenamingSession?.rawTitle || mobileRenamingSession?.title || ''}
            placeholder={m.chat_renameSession()}
            cancelLabel={m.common_cancel()}
            saveLabel={m.common_save()}
            onSave={(nextTitle) => {
              if (!mobileRenamingSession) return
              handleCommitRename(mobileRenamingSession, nextTitle)
              setMobileRenamingSession(null)
            }}
          />
        </>
      )}
    </div>
  )
}
