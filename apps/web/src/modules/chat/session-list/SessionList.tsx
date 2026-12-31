import { projectSessionList } from '@memohai/core/sidebar'
import {
  ActionSheet,
  Collapse,
  CollapsibleSectionHeader,
  Menu,
  MenuContent,
  MenuItem,
  cn,
  useIsMobileViewport,
} from '@memohai/ui'
import { NewSessionButton } from './NewSessionButton'
import { Pin, PinOff } from 'lucide-react'
import {
  useId,
  useState,
  type PointerEvent as ReactPointerEvent,
} from 'react'
import {
  useSessionPreferences,
  useSidebarCollapse,
  DEFAULT_SESSIONS_PAGE_LIMIT,
} from '@/data'
import { useMessages } from '@/infra/i18n'
import { useRetainedValue } from '@/shared/dialog/useRetainedValue'
import {
  SidebarDragDashedSlot,
  SidebarDragOverlay,
  getSidebarDragStyle,
  measureDragRowRects,
  useSidebarContextMenu,
  useSidebarListDrag,
  type SidebarDragCaptureContext,
} from '@/shared/sidebar-dnd'
import { SessionListFooter } from './SessionListFooter'
import { SessionListMenu } from './SessionListMenu'
import { SessionRow } from './SessionRow'
import { useSessionActions } from './session-actions'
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
  activeBotId,
  activeSessionId,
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
  const [mobileSheetSessionId, setMobileSheetSessionId] = useState<string | null>(null)
  const menu = useSidebarContextMenu()
  const sessionActionMenu = useSessionActions({ teamId, onSessionDeleted })
  const {
    activeDrag: dragSession,
    attachListRoot,
    attachOverlay,
    startDrag,
    handleClickCapture,
  } = useSidebarListDrag<SidebarSessionView, SessionDragSnapshot, LiveSessionDropTarget>({
    disabled: isMobile || menu.isOpen,
    ignoreSelector: '[data-session-row-actions], input, textarea',
    resolveTarget: resolveNextSessionDropTarget,
  })

  const preferenceOptions = teamId ? { scope: { teamId } } : undefined

  const {
    pinned,
    viewPrefs: storedViewPrefs,
    pinSession,
    unpinSession,
    togglePinSession,
    reorderPinned,
    reorderSessions,
    setGroupBy,
    setSortBy,
    setCompactList,
  } = useSessionPreferences(preferenceOptions)

  // Older preferences may request a timestamp the directory does not expose.
  const viewPrefs = storedViewPrefs.sortBy === 'last_prompted'
    ? { ...storedViewPrefs, sortBy: 'updated_at' as const } : storedViewPrefs
  const sidebarCollapse = useSidebarCollapse(preferenceOptions)
  const pinnedCollapsed = sidebarCollapse.isSectionCollapsed('pinned')
  const sessionsCollapsed = sidebarCollapse.isSectionCollapsed('sessions')
  const pinnedContentId = `${instanceId}-pinned`
  const sessionsContentId = `${instanceId}-sessions`

  const { items, isLoading } = sessions
  const [rowLimit, setRowLimit] = useState(DEFAULT_SESSIONS_PAGE_LIMIT)
  const pinnedIdSet = new Set(pinned.map((ref) => ref.sessionId))
  const sessionViews = buildSidebarSessionViews({
    items,
    pinnedIdSet,
    runningSessionIds,
    pendingSessionIds,
    m,
  })

  const projection = projectSessionList(sessionViews, pinned, viewPrefs)
  const rowSpacing = isMobile && viewPrefs.compactList ? 'space-y-0' : 'space-y-0.5'
  const visibleUnpinnedItems = projection.sections.flatMap((section) => section.items)
  // Keep the full order for drag-and-drop. Only mount the rows requested by the reader.
  const renderedSections = []
  let expandedRowCount = 0
  for (const section of projection.sections) {
    if (expandedRowCount >= rowLimit) break
    const label = resolveGroupSectionLabel(viewPrefs.groupBy, section.key, m)
    const collapsed = Boolean(label && sidebarCollapse.isSessionGroupCollapsed(viewPrefs.groupBy, section.key))
    const items = section.items.slice(0, rowLimit - expandedRowCount)
    renderedSections.push({ ...section, label, collapsed, items })
    if (!collapsed) expandedRowCount += section.items.length
  }
  const hasHiddenRows = expandedRowCount > rowLimit || renderedSections.length < projection.sections.length
  const hasPinned = projection.pinned.length > 0
  const hasAnyVisibleSessions = hasPinned || visibleUnpinnedItems.length > 0
  const activeMenuItem = menu.state
    ? (sessionViews.find((view) => view.id === menu.state!.id) ?? null)
    : null
  const retainedSheetId = useRetainedValue(mobileSheetSessionId)
  const activeMobileSheetItem = retainedSheetId
    ? (sessionViews.find((view) => view.id === retainedSheetId) ?? null)
    : null

  function isSessionSelected(item: SidebarSessionView): boolean {
    if (!activeSessionId || activeSessionId !== item.id) return false
    if (activeBotId && activeBotId !== item.botId) return false
    return true
  }

  function handleTogglePin(item: SidebarSessionView) {
    if (item.session.archived) return
    const result = togglePinSession({ sessionId: item.id, botId: item.botId })
    if (result.changed && !item.isPinned && pinnedCollapsed) {
      sidebarCollapse.toggleSectionCollapsed('pinned', false)
    }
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

  function commitSessionDrop(
    snapshot: SessionDragSnapshot,
    target: LiveSessionDropTarget,
  ) {
    if (target.targetZone === 'pinned') {
      if (!sessionViews.some(item => item.id === snapshot.draggedId && !item.session.archived)) return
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
    if (item.session.archived) return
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
        isSelected={isSessionSelected(item)}
        isDragging={isDraggedItem}
        showDashedSlot={isDraggedItem && Boolean(dragShifts?.showSourceDashedSlot)}
        dragStyle={getSidebarDragStyle(Boolean(dragSession), shiftPx)}
        isMenuOpen={activeMenuItem?.id === item.id}
        isMoreMenuOpen={menu.isButtonOpen(item.id)}
        compactList={viewPrefs.compactList}
        onSelect={onSelectSession}
        onTogglePin={handleTogglePin}
        onOpenMoreMenu={handleOpenMoreMenu}
        onOpenContextMenu={handleOpenContextMenu}
        onLongPress={isMobile ? (target) => setMobileSheetSessionId(target.id) : undefined}
        onPointerDownSession={handlePointerDownSession}
      />
    )
  }

  return (
    <div
      ref={attachListRoot}
      onClickCapture={handleClickCapture}
      className={cn('flex w-full min-w-0 flex-col', className)}
    >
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
                includeArchived={sessions.includeArchived}
                onIncludeArchivedChange={sessions.setIncludeArchived}
                onGroupByChange={setGroupBy}
                onSortByChange={setSortBy}
                onCompactListChange={setCompactList}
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
                  const subGroupContentId = `${instanceId}-group-${sectionIdx}`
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
                    emptyLabel={hasAnyVisibleSessions ? undefined : m.chat_noSessions()}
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
            isSelected={isSessionSelected(dragSession.item)}
            isDragging={false}
            isOverlay
            compactList={viewPrefs.compactList}
            onSelect={onSelectSession}
            onTogglePin={handleTogglePin}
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
            {!activeMenuItem.session.archived && <MenuItem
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
            </MenuItem>}
            {sessionActionMenu.getActions(activeMenuItem).map(action => (
              <MenuItem key={action.id} icon={action.icon} disabled={action.disabled} danger={action.destructive}
                onClick={action.onSelect}>{action.label}</MenuItem>
            ))}
          </MenuContent>
        )}
      </Menu>

      {isMobile && activeMobileSheetItem && (
        <ActionSheet
          presentationKey={activeMobileSheetItem.id}
          open={mobileSheetSessionId !== null}
          onOpenChange={() => setMobileSheetSessionId(null)}
          title={activeMobileSheetItem.title}
          items={[
            !activeMobileSheetItem.session.archived && {
              id: 'pin',
              label: activeMobileSheetItem.isPinned ? m.common_unpin() : m.common_pin(),
              icon: activeMobileSheetItem.isPinned ? <PinOff size={19} strokeWidth={1.7} /> : <Pin size={19} strokeWidth={1.7} />,
              onSelect: () => handleTogglePin(activeMobileSheetItem),
            },
            ...sessionActionMenu.getActions(activeMobileSheetItem),
          ]}
        />
      )}
      {sessionActionMenu.dialogs}
    </div>
  )
}
