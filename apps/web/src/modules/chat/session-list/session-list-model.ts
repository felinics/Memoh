import {
  DEFAULT_SESSION_VIEW_PREFS,
  basenameOfPath,
  parseTimestampMs,
  type SessionGroupBy,
  type SessionSortBy,
  type SessionViewPrefs,
  type SidebarSessionItem,
} from '@memohai/core/sidebar'
import type { BotSummary, TeamSessionItem, TeamSessionsQuery } from '@/data'
import { getMessages, type Messages } from '@/infra/i18n'
import {
  computeCrossSlotTopPx,
  computeIntraRowShifts,
  resolveCrossInsertIndex,
  resolveIntraTargetIndex,
  shiftRowsFrom,
  type SidebarCrossSlot,
  type SidebarDragRowRect,
  type SidebarDragSnapshotBase,
} from '@/shared/sidebar-dnd'

export const SESSION_DRAG_MIME = 'application/x-memoh-session-drag'

export type SessionDropZone = 'pinned' | 'sessions'

export interface SessionDragPayload {
  readonly sessionId: string
  readonly botId: string
  readonly sourceZone: SessionDropZone
}

export interface SessionListProps {
  readonly bots: readonly BotSummary[]
  readonly activeBotId?: string | null
  readonly activeSessionId?: string | null
  readonly primarySessionIdByBot?: Readonly<Record<string, string>>
  readonly unreadSessionIds?: ReadonlySet<string>
  readonly runningSessionIds?: ReadonlySet<string>
  readonly pendingSessionIds?: ReadonlySet<string>
  readonly sessions: TeamSessionsQuery
  readonly teamId?: string
  readonly className?: string
  readonly onSelectSession: (botId: string, sessionId: string) => void
  readonly onNewSession: () => void
  readonly onSessionDeleted?: (botId: string, sessionId: string) => void
}

export type SessionStateKey = 'running' | 'pending' | 'idle'
export type SessionTypeKey = 'native' | 'scheduled' | 'acp' | 'subagent' | 'discuss'

export interface SidebarSessionView extends SidebarSessionItem {
  readonly title: string
  readonly rawTitle: string
  readonly bot: BotSummary | undefined
  readonly botName: string
  readonly projectLabel: string | null
  readonly stateKey: SessionStateKey
  readonly typeKey: SessionTypeKey
  readonly isRunning: boolean
  readonly isPending: boolean
  readonly isPinned: boolean
  readonly session: TeamSessionItem['session']
}

function readMetadataString(
  metadata: Record<string, unknown> | null | undefined,
  keys: readonly string[],
): string | null {
  if (!metadata) return null
  for (const key of keys) {
    const value = metadata[key]
    if (typeof value === 'string') {
      const trimmed = value.trim()
      if (trimmed) return trimmed
    }
  }
  return null
}

function resolveSessionProjectLabel(
  session: TeamSessionItem['session'],
  projectNameByWorkdirId?: Readonly<Record<string, string>>,
): string | null {
  const workdirId = session.workdir_id?.trim() ?? ''
  if (workdirId && projectNameByWorkdirId?.[workdirId]) {
    const mapped = projectNameByWorkdirId[workdirId].trim()
    if (mapped) return mapped
  }

  const namedFromMeta =
    readMetadataString(session.metadata, ['project_name', 'workdir_name', 'folder'])
    ?? readMetadataString(session.runtime_metadata, ['project_name', 'workdir_name', 'folder'])
  if (namedFromMeta) return namedFromMeta

  const pathFromMeta =
    readMetadataString(session.metadata, ['project_path', 'workdir_path'])
    ?? readMetadataString(session.runtime_metadata, ['project_path', 'workdir_path'])
  if (pathFromMeta) {
    return basenameOfPath(pathFromMeta)
  }

  return workdirId || null
}

function resolveSessionTypeKey(session: TeamSessionItem['session']): SessionTypeKey {
  const rawType = session.type?.trim().toLowerCase() ?? ''
  const runtimeType = session.runtime_type?.trim().toLowerCase() ?? ''

  if (rawType === 'schedule') return 'scheduled'
  if (rawType === 'subagent') return 'subagent'
  if (rawType === 'discuss') return 'discuss'
  if (
    rawType === 'acp_agent'
    || (runtimeType.length > 0 && runtimeType !== 'model' && runtimeType !== 'native')
  ) {
    return 'acp'
  }
  return 'native'
}

export interface BuildSidebarSessionViewsInput {
  readonly items: readonly TeamSessionItem[]
  readonly botById: ReadonlyMap<string, BotSummary>
  readonly pinnedIdSet: ReadonlySet<string>
  readonly primarySessionIdByBot?: Readonly<Record<string, string>>
  readonly unreadSessionIds?: ReadonlySet<string>
  readonly runningSessionIds?: ReadonlySet<string>
  readonly pendingSessionIds?: ReadonlySet<string>
  readonly projectNameByWorkdirId?: Readonly<Record<string, string>>
  readonly pendingTitleById?: Readonly<Record<string, string>>
  readonly m?: Messages
}

export function buildSidebarSessionViews({
  items,
  botById,
  pinnedIdSet,
  primarySessionIdByBot,
  unreadSessionIds,
  runningSessionIds,
  pendingSessionIds,
  projectNameByWorkdirId,
  pendingTitleById,
  m = getMessages(),
}: BuildSidebarSessionViewsInput): SidebarSessionView[] {
  const result: SidebarSessionView[] = []

  for (const item of items) {
    const primarySessionId = primarySessionIdByBot?.[item.botId]?.trim()
    if (primarySessionId === item.id) continue

    const bot = botById.get(item.botId)
    const botName = bot?.name.trim() ?? ''
    const optimisticTitle = pendingTitleById?.[item.id]?.trim() ?? ''
    const rawTitle = optimisticTitle || item.session.title?.trim() || ''
    const title = rawTitle || m.chat_untitledSession()
    const updatedAt =
      parseTimestampMs(item.session.updated_at) ?? parseTimestampMs(item.session.created_at) ?? 0
    const lastPromptedAtRaw =
      parseTimestampMs(
        readMetadataString(item.session.metadata, [
          'last_prompted_at',
          'last_user_message_at',
          'last_prompt_at',
        ]),
      )
      ?? parseTimestampMs(item.session.attention_at)
      ?? 0
    const isRunning = Boolean(runningSessionIds?.has(item.id))
    const isPending = Boolean(
      pendingSessionIds?.has(item.id) || item.session.attention_kind === 'needs_input',
    )
    const unread = Boolean(item.session.unread || unreadSessionIds?.has(item.id))
    const projectLabel = resolveSessionProjectLabel(item.session, projectNameByWorkdirId)
    const stateKey: SessionStateKey = isRunning ? 'running' : isPending ? 'pending' : 'idle'
    const typeKey = resolveSessionTypeKey(item.session)

    result.push({
      id: item.id,
      botId: item.botId,
      updatedAt,
      lastPromptedAt: lastPromptedAtRaw > 0 ? lastPromptedAtRaw : undefined,
      unread,
      projectKey: projectLabel,
      stateKey,
      typeKey,
      title,
      rawTitle,
      bot,
      botName,
      projectLabel,
      isRunning,
      isPending,
      isPinned: pinnedIdSet.has(item.id),
      session: item.session,
    })
  }

  return result
}

export function resolveGroupByLabel(
  groupBy: SessionGroupBy,
  m: Messages = getMessages(),
): string {
  switch (groupBy) {
    case 'project':
      return m.v15_sessions_groupProject()
    case 'state':
      return m.v15_sessions_groupState()
    case 'type':
      return m.v15_sessions_groupType()
    case 'bot':
      return m.v15_sessions_groupBot()
    case 'off':
      return m.v15_sessions_groupOff()
  }
}

export function resolveSortByLabel(
  sortBy: SessionSortBy,
  m: Messages = getMessages(),
): string {
  switch (sortBy) {
    case 'updated_at':
      return m.v15_sessions_sortLastUpdated()
    case 'last_prompted':
      return m.v15_sessions_sortLastPrompted()
    case 'manual':
      return m.v15_sessions_sortManual()
  }
}

export function resolveGroupSectionLabel(
  groupBy: SessionGroupBy,
  sectionKey: string,
  botById: ReadonlyMap<string, BotSummary>,
  m: Messages = getMessages(),
): string {
  switch (groupBy) {
    case 'off':
      return ''
    case 'project':
      return sectionKey === 'none' ? m.chat_runtimeProject_none() : sectionKey
    case 'state':
      if (sectionKey === 'running') return m.chat_process_phase_run_ing()
      if (sectionKey === 'pending') return m.bots_overview_remindersTitle()
      return m.bots_terminal_status_idle()
    case 'type':
      if (sectionKey === 'scheduled') return m.chat_sessionTypeSchedule()
      if (sectionKey === 'acp') return m.chat_sessionTypeACPAgent()
      if (sectionKey === 'subagent') return m.chat_sessionTypeSubagent()
      if (sectionKey === 'discuss') return m.chat_sessionTypeDiscuss()
      return m.chat_sessionTypeChat()
    case 'bot':
      return botById.get(sectionKey)?.name.trim() || m.v15_botGroups_unassigned()
  }
}

export function hasCustomSessionViewPrefs(prefs: SessionViewPrefs): boolean {
  return (
    prefs.groupBy !== DEFAULT_SESSION_VIEW_PREFS.groupBy
    || prefs.sortBy !== DEFAULT_SESSION_VIEW_PREFS.sortBy
    || prefs.unreadOnly !== DEFAULT_SESSION_VIEW_PREFS.unreadOnly
    || prefs.hideScheduledRuns !== DEFAULT_SESSION_VIEW_PREFS.hideScheduledRuns
    || prefs.compactList !== DEFAULT_SESSION_VIEW_PREFS.compactList
    || prefs.showBotAvatar !== DEFAULT_SESSION_VIEW_PREFS.showBotAvatar
    || prefs.filterBotId !== DEFAULT_SESSION_VIEW_PREFS.filterBotId
  )
}

export function resolveSessionGroupKey(
  item: SidebarSessionView,
  groupBy: SessionGroupBy,
): string {
  switch (groupBy) {
    case 'off':
      return 'all'
    case 'project':
      return item.projectKey?.trim() || 'none'
    case 'state':
      return item.stateKey?.trim() || 'idle'
    case 'type':
      return item.typeKey?.trim() || 'web'
    case 'bot':
      return item.botId
  }
}

export interface DragSectionSnapshot {
  readonly key: string
  readonly collapsed: boolean
  readonly listTop: number
  readonly rows: readonly SidebarDragRowRect[]
}

export interface SessionDragSnapshot extends SidebarDragSnapshotBase {
  readonly sourceZone: SessionDropZone
  readonly sourceSectionKey: string
  readonly sourceIndex: number
  readonly draggedId: string
  readonly draggedBotId: string
  readonly draggedGroupKey: string
  readonly hasPinned: boolean
  readonly pinnedCollapsed: boolean
  readonly pinnedHeaderBottom: number | null
  readonly pinnedListTop: number
  readonly pinnedRows: readonly SidebarDragRowRect[]
  readonly sessionsCollapsed: boolean
  readonly sessionsHeaderTop: number | null
  readonly sessionSections: readonly DragSectionSnapshot[]
}

export interface LiveSessionDropTarget {
  readonly targetZone: SessionDropZone
  readonly targetSectionKey: string
  readonly targetIndex: number
  readonly dropIntoCollapsed: boolean
}

export interface SessionDragShifts {
  readonly pinnedRowShifts: Readonly<Record<string, number>>
  readonly sessionsSectionShift: number
  readonly sessionGroupShifts: Readonly<Record<string, number>>
  readonly sessionRowShifts: Readonly<Record<string, number>>
  readonly sessionsFooterShift: number
  readonly crossZoneSlot: (SidebarCrossSlot & {
    readonly zone: SessionDropZone
    readonly sectionKey: string
  }) | null
  readonly showSourceDashedSlot: boolean
  readonly highlightSessionsContainer: boolean
}

export function resolveNextSessionDropTarget(
  snapshot: SessionDragSnapshot,
  current: LiveSessionDropTarget,
  pointerContentY: number,
): LiveSessionDropTarget {
  const cardCenterContentY = pointerContentY - snapshot.grabOffsetFromCenter
  let targetZone: SessionDropZone = 'sessions'

  if (snapshot.hasPinned) {
    const shTop = snapshot.sessionsHeaderTop ?? snapshot.pinnedHeaderBottom ?? 0
    const visualShift =
      current.targetZone === 'pinned' && snapshot.sourceZone === 'sessions' && !snapshot.pinnedCollapsed
        ? snapshot.draggedSpan
        : current.targetZone === 'sessions' && snapshot.sourceZone === 'pinned'
          ? -snapshot.draggedSpan
          : 0
    targetZone = pointerContentY < shTop + visualShift ? 'pinned' : 'sessions'
  }

  if (targetZone === 'pinned' && snapshot.pinnedCollapsed) {
    return {
      targetZone: 'pinned',
      targetSectionKey: 'pinned',
      targetIndex: 0,
      dropIntoCollapsed: true,
    }
  }

  if (targetZone === 'sessions' && snapshot.sessionsCollapsed) {
    return {
      targetZone: 'sessions',
      targetSectionKey: snapshot.sourceSectionKey,
      targetIndex: 0,
      dropIntoCollapsed: true,
    }
  }

  if (targetZone === 'pinned') {
    if (snapshot.sourceZone === 'pinned') {
      const prevIdx = current.targetZone === 'pinned' ? current.targetIndex : snapshot.sourceIndex
      return {
        targetZone: 'pinned',
        targetSectionKey: 'pinned',
        targetIndex: resolveIntraTargetIndex(
          snapshot.pinnedRows,
          snapshot.sourceIndex,
          prevIdx,
          cardCenterContentY,
        ),
        dropIntoCollapsed: false,
      }
    }

    const prevIdx = current.targetZone === 'pinned' ? current.targetIndex : snapshot.pinnedRows.length
    return {
      targetZone: 'pinned',
      targetSectionKey: 'pinned',
      targetIndex: resolveCrossInsertIndex(
        snapshot.pinnedRows,
        snapshot.draggedSpan,
        0,
        prevIdx,
        cardCenterContentY,
      ),
      dropIntoCollapsed: false,
    }
  }

  if (snapshot.sourceZone === 'sessions') {
    const sourceSection = snapshot.sessionSections.find((s) => s.key === snapshot.sourceSectionKey)
    if (!sourceSection || sourceSection.rows.length === 0) {
      return {
        targetZone: 'sessions',
        targetSectionKey: snapshot.sourceSectionKey,
        targetIndex: 0,
        dropIntoCollapsed: false,
      }
    }
    const prevIdx = current.targetZone === 'sessions' ? current.targetIndex : snapshot.sourceIndex
    return {
      targetZone: 'sessions',
      targetSectionKey: sourceSection.key,
      targetIndex: resolveIntraTargetIndex(
        sourceSection.rows,
        snapshot.sourceIndex,
        prevIdx,
        cardCenterContentY,
      ),
      dropIntoCollapsed: false,
    }
  }

  const targetSection =
    snapshot.sessionSections.find(
      (s) => (s.key === 'all' || s.key === snapshot.draggedGroupKey) && !s.collapsed,
    ) ?? null

  if (!targetSection) {
    return {
      targetZone: 'sessions',
      targetSectionKey: snapshot.draggedGroupKey,
      targetIndex: 0,
      dropIntoCollapsed: false,
    }
  }

  const prevIdx =
    current.targetZone === 'sessions' && current.targetSectionKey === targetSection.key
      ? current.targetIndex
      : 0
  return {
    targetZone: 'sessions',
    targetSectionKey: targetSection.key,
    targetIndex: resolveCrossInsertIndex(
      targetSection.rows,
      snapshot.draggedSpan,
      -snapshot.draggedSpan,
      prevIdx,
      cardCenterContentY,
    ),
    dropIntoCollapsed: false,
  }
}

export function computeSessionDragShifts(
  snapshot: SessionDragSnapshot,
  target: LiveSessionDropTarget,
): SessionDragShifts {
  const pinnedRowShifts: Record<string, number> = {}
  const sessionGroupShifts: Record<string, number> = {}
  const sessionRowShifts: Record<string, number> = {}
  let sessionsSectionShift = 0
  let sessionsFooterShift = 0
  let crossZoneSlot: SessionDragShifts['crossZoneSlot'] = null
  let highlightSessionsContainer = false

  const showSourceDashedSlot = target.targetZone === snapshot.sourceZone

  if (snapshot.sourceZone === 'pinned' && target.targetZone === 'pinned') {
    computeIntraRowShifts(
      snapshot.pinnedRows,
      snapshot.draggedId,
      snapshot.sourceIndex,
      target.targetIndex,
      snapshot.draggedSpan,
      pinnedRowShifts,
    )
  } else if (snapshot.sourceZone === 'sessions' && target.targetZone === 'sessions') {
    const sourceSection = snapshot.sessionSections.find((s) => s.key === snapshot.sourceSectionKey)
    if (sourceSection) {
      computeIntraRowShifts(
        sourceSection.rows,
        snapshot.draggedId,
        snapshot.sourceIndex,
        target.targetIndex,
        snapshot.draggedSpan,
        sessionRowShifts,
      )
    }
  } else if (snapshot.sourceZone === 'sessions' && target.targetZone === 'pinned') {
    // Collapse the vacated slot in the source session section
    const sourceSecIdx = snapshot.sessionSections.findIndex(
      (s) => s.key === snapshot.sourceSectionKey,
    )
    if (sourceSecIdx !== -1) {
      shiftRowsFrom(
        snapshot.sessionSections[sourceSecIdx]!.rows,
        snapshot.sourceIndex + 1,
        -snapshot.draggedSpan,
        sessionRowShifts,
      )
      for (let s = sourceSecIdx + 1; s < snapshot.sessionSections.length; s += 1) {
        sessionGroupShifts[snapshot.sessionSections[s]!.key] = -snapshot.draggedSpan
      }
    }
    sessionsFooterShift = -snapshot.draggedSpan

    if (!snapshot.pinnedCollapsed) {
      sessionsSectionShift = snapshot.draggedSpan
      shiftRowsFrom(snapshot.pinnedRows, target.targetIndex, snapshot.draggedSpan, pinnedRowShifts)
      crossZoneSlot = {
        zone: 'pinned',
        sectionKey: 'pinned',
        topPx: computeCrossSlotTopPx(snapshot.pinnedRows, target.targetIndex, snapshot.pinnedListTop),
        height: snapshot.draggedHeight,
      }
    }
  } else if (snapshot.sourceZone === 'pinned' && target.targetZone === 'sessions') {
    shiftRowsFrom(snapshot.pinnedRows, snapshot.sourceIndex + 1, -snapshot.draggedSpan, pinnedRowShifts)
    sessionsSectionShift = -snapshot.draggedSpan

    if (!snapshot.sessionsCollapsed) {
      const targetSecIdx = snapshot.sessionSections.findIndex(
        (s) => s.key === target.targetSectionKey && !s.collapsed,
      )
      if (targetSecIdx !== -1) {
        const targetSection = snapshot.sessionSections[targetSecIdx]!
        shiftRowsFrom(targetSection.rows, target.targetIndex, snapshot.draggedSpan, sessionRowShifts)
        for (let s = targetSecIdx + 1; s < snapshot.sessionSections.length; s += 1) {
          sessionGroupShifts[snapshot.sessionSections[s]!.key] = snapshot.draggedSpan
        }
        sessionsFooterShift = snapshot.draggedSpan
        crossZoneSlot = {
          zone: 'sessions',
          sectionKey: targetSection.key,
          topPx: computeCrossSlotTopPx(targetSection.rows, target.targetIndex, targetSection.listTop),
          height: snapshot.draggedHeight,
        }
      } else if (snapshot.sessionSections.length === 0) {
        crossZoneSlot = {
          zone: 'sessions',
          sectionKey: target.targetSectionKey,
          topPx: 2,
          height: snapshot.draggedHeight,
        }
      } else {
        highlightSessionsContainer = true
      }
    }
  }

  return {
    pinnedRowShifts,
    sessionsSectionShift,
    sessionGroupShifts,
    sessionRowShifts,
    sessionsFooterShift,
    crossZoneSlot,
    showSourceDashedSlot,
    highlightSessionsContainer,
  }
}
