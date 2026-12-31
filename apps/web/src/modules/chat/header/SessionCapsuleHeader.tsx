import { parseTimestampMs } from '@memohai/core/sidebar'
import { useQuery } from '@tanstack/react-query'
import { Pin, PinOff } from 'lucide-react'
import { useEffect, useState } from 'react'
import {
  ActionSheet,
  Menu,
  MenuContent,
  MenuItem,
  MenuTrigger,
  SelectChevron,
  cn,
  touchFeedback,
  useIsMobileViewport,
} from '@memohai/ui'
import { useSessionPreferences, useSidebarCollapse, type TeamSessionsQuery } from '@/data'
import { fetchSessions } from '@/data/chat/sessions.queries'
import { type Messages, useMessages } from '@/infra/i18n'
import { useRetainedValue } from '@/shared'
import { buildSidebarSessionViews } from '../session-list/session-list-model'
import { useSessionActions } from '../session-list/session-actions'
import './session-elapsed.css'

const CAPSULE = 'flex h-10 min-w-0 items-center gap-2 rounded-full border border-card-border bg-capsule py-[3px] px-4 text-left shadow-[var(--capsule-shadow)] outline-none hover:bg-capsule-hover pointer-fine:enabled:active:bg-press-layer focus-visible:bg-capsule-hover data-[popup-open]:bg-capsule-hover max-md:max-w-[calc(100vw-var(--chat-header-reserve,124px))]'

export interface SessionCapsuleHeaderProps {
  readonly sessions: TeamSessionsQuery
  readonly sessionId: string | null
  readonly sessionTitle?: string
  readonly teamId?: string
  readonly runStartedAt?: string | number | null
  readonly isRunning?: boolean
  readonly onSessionDeleted?: (botId: string, sessionId: string) => void
  readonly className?: string
}

function formatElapsedDuration(ms: number, m: Messages): string {
  const totalSeconds = Math.max(0, Math.floor(ms / 1000))
  const hours = Math.floor(totalSeconds / 3600)
  const minutes = Math.floor((totalSeconds % 3600) / 60)
  const seconds = totalSeconds % 60
  if (hours > 0) {
    return m.v15_time_hoursMinutesShort({ hours, minutes })
  }
  return `${minutes}:${String(seconds).padStart(2, '0')}`
}

function SessionElapsed({ label }: { readonly label: string | null }) {
  // Keep the last time and its intrinsic width until the slot has folded away.
  const retained = useRetainedValue(label)
  return (
    <span
      className="session-elapsed ui-reveal-x -ml-2 shrink-0 text-[13px] text-ink-3 tabular-nums"
      data-open={label !== null}
      aria-hidden={label === null}
    >
      <span>
        <span className="block w-max pl-2 whitespace-nowrap">{retained}</span>
      </span>
    </span>
  )
}

export function SessionCapsuleHeader({
  sessions,
  sessionId,
  sessionTitle,
  teamId,
  runStartedAt,
  isRunning = false,
  onSessionDeleted,
  className,
}: SessionCapsuleHeaderProps) {
  const m = useMessages()
  const isMobile = useIsMobileViewport()
  const [open, setOpen] = useState(false)
  const [nowMs, setNowMs] = useState(() => Date.now())
  const preferenceOptions = teamId ? { scope: { teamId } } : undefined
  const { pinned, togglePinSession } = useSessionPreferences(preferenceOptions)
  const sidebarCollapse = useSidebarCollapse(preferenceOptions)
  const actions = useSessionActions({ teamId, onSessionDeleted })

  const startedAtMs = parseTimestampMs(runStartedAt)
  const showElapsed = Boolean(isRunning && startedAtMs !== null)

  useEffect(() => {
    if (!showElapsed) return
    const tick = () => setNowMs(Date.now())
    tick()
    const timer = setInterval(tick, 1000)
    return () => clearInterval(timer)
  }, [showElapsed, startedAtMs])

  const inDirectory = Boolean(sessionId && sessions.items.some((entry) => entry.id === sessionId))
  const archivedLookup = useQuery({
    queryKey: ['v2', teamId, 'capsuleSessionLookup', sessionId] as const,
    queryFn: ({ signal }) => fetchSessions('default', { cursor: '', limit: 100, includeArchived: true }, signal, teamId ?? ''),
    enabled: Boolean(sessionId && teamId && !inDirectory),
    staleTime: 0,
    gcTime: 0,
    refetchOnMount: 'always',
  })

  // This capsule operates on the current persisted conversation only. Switching
  // sessions lives in the sidebar, and unsent drafts have no session actions yet.
  if (!sessionId) return null

  const sourceItems = inDirectory
    ? sessions.items.filter((entry) => entry.id === sessionId)
    : (archivedLookup.data?.items ?? [])
        .filter((s) => s.id === sessionId)
        .map((s) => ({ id: s.id, botId: 'default', session: s }))
  const pinnedIdSet = new Set(pinned.map((ref) => ref.sessionId))
  const item = buildSidebarSessionViews({
    items: sourceItems,
    pinnedIdSet,
    runningSessionIds: isRunning ? new Set([sessionId]) : undefined,
    m,
  })[0]
  const title = item?.title || sessionTitle || m.chat_untitledSession()

  if (!item) {
    return (
      <div className={cn('relative flex min-w-0 items-center justify-center', className)}>
        <div className={CAPSULE} aria-busy="true" data-session-capsule="closed">
          <span className="max-w-[220px] truncate text-[15px] font-medium text-ink sm:max-w-[340px]">{title}</span>
        </div>
      </div>
    )
  }

  function togglePin() {
    if (!item || item.session.archived) return
    const result = togglePinSession({ sessionId: item.id, botId: item.botId })
    if (result.changed && !item.isPinned && sidebarCollapse.isSectionCollapsed('pinned')) {
      sidebarCollapse.toggleSectionCollapsed('pinned', false)
    }
  }

  const elapsedLabel = showElapsed && startedAtMs !== null
    ? formatElapsedDuration(nowMs - startedAtMs, m)
    : null
  const menuItems = [
    ...(item.session.archived ? [] : [{
      id: 'pin',
      label: item.isPinned ? m.common_unpin() : m.common_pin(),
      icon: item.isPinned ? <PinOff size={15} strokeWidth={1.65} /> : <Pin size={15} strokeWidth={1.65} />,
      onSelect: togglePin,
    }]),
    ...actions.getActions(item),
  ]

  const trigger = (
    <button
      {...touchFeedback}
      type="button"
      data-session-capsule={open ? 'open' : 'closed'}
      aria-label={`${item.title} ${m.chat_sessionActions()}`}
      aria-haspopup="menu"
      aria-expanded={open}
      className={CAPSULE}
      onClick={isMobile ? () => { setNowMs(Date.now()); setOpen(true) } : undefined}
    >
      <span className="max-w-[220px] truncate text-[15px] font-medium text-ink sm:max-w-[340px]">
        {item.title}
      </span>
      <SessionElapsed key={sessionId} label={elapsedLabel} />
      <SelectChevron />
    </button>
  )

  return (
    <div className={cn('relative flex min-w-0 items-center justify-center', className)}>
      {isMobile ? (
        <>
          {trigger}
          <ActionSheet
            presentationKey={sessionId}
            open={open}
            onOpenChange={setOpen}
            title={item.title}
            items={menuItems}
          />
        </>
      ) : (
        <Menu open={open} onOpenChange={(nextOpen) => { if (nextOpen) setNowMs(Date.now()); setOpen(nextOpen) }}>
          <MenuTrigger render={trigger} />
          <MenuContent side="bottom" align="center" sideOffset={8} width="w-[184px]" aria-label={item.title}>
            {menuItems.map((entry) => (
              <MenuItem
                key={entry.id}
                icon={entry.icon}
                danger={entry.destructive}
                disabled={entry.disabled}
                onClick={entry.onSelect}
              >
                {entry.label}
              </MenuItem>
            ))}
          </MenuContent>
        </Menu>
      )}
      {actions.dialogs}
    </div>
  )
}
