import { parseTimestampMs } from '@memohai/core/sidebar'
import { useVirtualizer } from '@tanstack/react-virtual'
import { Check, ChevronRight } from 'lucide-react'
import { useEffect, useRef, useState } from 'react'
import {
  PopoverContent,
  PopoverTrigger,
  SearchInput,
  SelectChevron,
  cn,
  menuRowClass,
  menuSeparatorClass,
  touchFeedback,
  useIsMobileViewport,
} from '@memohai/ui'
import { useSessionsQuery, type BotSummary } from '@/data'
import { type Messages, useMessages } from '@/infra/i18n'
import { useChatPicker } from '@/shared/routing/mobile-layer'
import { BotAvatar, useRetainedValue } from '@/shared'
import { ChatPickerPopover, keepEditorFocus, mobilePickerContent } from '../ChatPickerPopover'
import { SingleBotPicker } from '../composer-ui/SingleBotPicker'
import { normalizeSessions, type SessionListEntry } from '../session/session-history'
import './session-elapsed.css'

const MOBILE_PICKER = 'flex max-h-[min(26rem,var(--available-height))] w-[min(20rem,calc(100vw-16px))] flex-col overflow-y-auto overscroll-contain rounded-(--phone-menu-radius)'
const CAPSULE = 'flex h-10 min-w-0 items-center gap-2 rounded-full border border-card-border bg-capsule py-[3px] pr-4 pl-[6px] text-left shadow-[var(--capsule-shadow)] outline-none hover:bg-capsule-hover pointer-fine:enabled:active:bg-press-layer focus-visible:bg-capsule-hover data-[popup-open]:bg-capsule-hover max-md:max-w-[calc(100vw-var(--chat-header-reserve,124px))]'
const MAX_VISIBLE_ROWS = 10

export interface SessionCapsuleHeaderProps {
  readonly bot: BotSummary | null | undefined
  readonly bots?: readonly BotSummary[]
  readonly sessionId: string | null | undefined
  readonly sessionTitle?: string | null
  readonly isDraft?: boolean
  readonly isMainDraft?: boolean
  readonly runStartedAt?: string | number | null
  readonly isRunning?: boolean
  readonly teamId?: string
  readonly canManageBot?: boolean
  readonly onSelectBot?: (botId: string) => void
  readonly onSelectSession: (sessionId: string) => void
  readonly onOpenBotSettings?: () => void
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

function formatShortRelativeTime(atMs: number | null, nowMs: number, m: Messages): string {
  if (atMs === null) return ''
  const diffMs = Math.max(0, nowMs - atMs)
  const diffMin = Math.floor(diffMs / 60_000)
  if (diffMin < 1) return m.v15_time_lessThanMinute()
  if (diffMin < 60) return m.v15_time_minutesShort({ count: diffMin })
  const diffHours = Math.floor(diffMin / 60)
  if (diffHours < 24) return m.v15_time_hoursShort({ count: diffHours })

  const date = new Date(atMs)
  const today = new Date(nowMs)
  if (date.getFullYear() === today.getFullYear()) {
    return `${date.getMonth() + 1}-${date.getDate()}`
  }
  return `${date.getFullYear()}-${date.getMonth() + 1}-${date.getDate()}`
}

interface SessionHistoryVirtualListProps {
  readonly entries: readonly SessionListEntry[]
  readonly activeSessionId: string
  readonly nowMs: number
  readonly onSelect: (sessionId: string) => void
}

function SessionHistoryVirtualList({
  entries,
  activeSessionId,
  nowMs,
  onSelect,
}: SessionHistoryVirtualListProps) {
  const m = useMessages()
  const rowHeight = useIsMobileViewport() ? 48 : 32
  const scrollElementRef = useRef<HTMLDivElement>(null)
  // eslint-disable-next-line react-hooks/incompatible-library
  const virtualizer = useVirtualizer({
    count: entries.length,
    getScrollElement: () => scrollElementRef.current,
    estimateSize: () => rowHeight,
    getItemKey: (index) => entries[index]?.id ?? index,
    overscan: 6,
  })

  const visibleHeight = Math.min(entries.length, MAX_VISIBLE_ROWS) * rowHeight

  return (
    <div
      ref={scrollElementRef}
      style={{ height: visibleHeight }}
      className="scroll-thin min-h-0 overflow-y-auto overscroll-contain"
      role="listbox"
      aria-label={m.chat_sessions()}
    >
      <div
        className="relative w-full"
        style={{ height: virtualizer.getTotalSize() }}
      >
        {virtualizer.getVirtualItems().map((virtualRow) => {
          const entry = entries[virtualRow.index]
          if (!entry) return null
          const isCurrent = entry.id === activeSessionId
          return (
            <button
              {...touchFeedback}
              key={entry.id}
              type="button"
              role="option"
              aria-selected={isCurrent}
              onClick={() => onSelect(entry.id)}
              style={{
                height: rowHeight,
                transform: `translateY(${virtualRow.start}px)`,
              }}
              className={cn(
                menuRowClass,
                'absolute inset-x-0 top-0 text-[14px] max-md:text-[15px] hover:bg-hover-soft focus-visible:bg-hover-soft',
              )}
            >
              <span className="min-w-0 flex-1 truncate">{entry.title}</span>
              {isCurrent ? (
                <Check
                  size={14}
                  strokeWidth={1.75}
                  className="shrink-0 text-ink-2"
                  aria-hidden="true"
                />
              ) : (
                <span className="shrink-0 text-[12px] text-ink-3 tabular-nums">
                  {formatShortRelativeTime(entry.updatedAtMs, nowMs, m)}
                </span>
              )}
            </button>
          )
        })}
      </div>
    </div>
  )
}

export function SessionCapsuleHeader({
  bot,
  bots,
  sessionId,
  sessionTitle,
  isDraft = false,
  isMainDraft = false,
  runStartedAt,
  isRunning = false,
  teamId,
  canManageBot = true,
  onSelectBot,
  onSelectSession,
  onOpenBotSettings,
  className,
}: SessionCapsuleHeaderProps) {
  const m = useMessages()
  const isMobile = useIsMobileViewport()
  const [open, setOpen] = useChatPicker('chat-switcher', isMobile)
  const [query, setQuery] = useState('')
  const [nowMs, setNowMs] = useState(() => Date.now())
  const searchInputRef = useRef<HTMLInputElement>(null)

  const startedAtMs = parseTimestampMs(runStartedAt)
  const showElapsed = Boolean(isRunning && startedAtMs !== null)

  useEffect(() => {
    if (!showElapsed) return
    // A resumed run can already be several seconds old when the capsule opens.
    const tick = () => setNowMs(Date.now())
    tick()
    const timer = setInterval(tick, 1000)
    return () => clearInterval(timer)
  }, [showElapsed, startedAtMs])

  const botId = bot?.id?.trim() ?? ''
  const activeSessionId = sessionId?.trim() ?? ''
  const sessionsQuery = useSessionsQuery(
    botId,
    { limit: 200 },
    { enabled: open && !isDraft && Boolean(botId), teamId },
  )

  // On mobile draft/welcome screens, host the bot switcher in the top capsule so
  // the composer action bar stays a clean single row without wrapping.
  if ((isMobile || isMainDraft) && isDraft && bot && botId) {
    const botList = bots && bots.length > 0 ? bots : [bot]
    const canSwitchBot = Boolean(isMobile && onSelectBot && botList.length > 1)
    const botLabel = bot.name.trim() || bot.id

    const identity = (
      <>
        <BotAvatar bot={bot} size={26} />
        <span className="min-w-0 truncate text-[15px] font-medium text-ink">{botLabel}</span>
      </>
    )
    return (
      <div className={cn('relative flex min-w-0 items-center justify-center', className)}>
        {canSwitchBot ? (
          <SingleBotPicker
            bots={botList}
            selectedBotId={botId}
            onSelectBot={id => {
              if (id === botId) setOpen(false)
              else onSelectBot?.(id)
            }}
            trigger={
              <button
                {...touchFeedback}
                type="button"
                data-gaze-zone
                data-mobile-layer-trigger
                aria-label={m.chat_selectBot()}
                onMouseDown={keepEditorFocus}
                className={CAPSULE}
              >
                {identity}
                <SelectChevron />
              </button>
            }
            renderWeb={(trigger, items) => (
              <ChatPickerPopover open={open} onOpenChange={setOpen}>
                <PopoverTrigger render={trigger} />
                <PopoverContent
                  {...mobilePickerContent}
                  aria-label={m.chat_selectBot()}
                  align="center"
                  initialFocus={kind => kind === 'keyboard'}
                  className={MOBILE_PICKER}
                >
                  <div role="listbox" aria-label={m.chat_selectBot()}>
                    {items.map(item => (
                      <button
                        {...touchFeedback}
                        key={item.id}
                        type="button"
                        role="option"
                        aria-selected={item.checked}
                        onClick={item.onSelect}
                        className="menu-item flex min-h-(--phone-row-min-height) w-full items-center gap-3 px-3 py-2 text-left outline-none focus-visible:bg-press pointer-fine:active:bg-press"
                      >
                        {item.icon}
                        <span className={cn('min-w-0 flex-1 truncate text-[15px] text-ink', item.checked && 'font-medium')}>
                          {item.label}
                        </span>
                        {item.checked && <Check size={18} className="shrink-0 text-ink" aria-hidden />}
                      </button>
                    ))}
                  </div>
                </PopoverContent>
              </ChatPickerPopover>
            )}
          />
        ) : <div className={cn(CAPSULE, 'pointer-events-none select-none')}>{identity}</div>}
      </div>
    )
  }

  if (isDraft || !activeSessionId || !botId || !bot) {
    return null
  }

  const botDisplayName = bot.name.trim()
  const resolvedTitle = sessionTitle?.trim() || botDisplayName || m.chat_newChat()
  const elapsedLabel = showElapsed && startedAtMs !== null
    ? formatElapsedDuration(nowMs - startedAtMs, m)
    : null

  const allEntries = normalizeSessions(sessionsQuery.data?.items, m, activeSessionId, resolvedTitle)
  const normalizedQuery = query.trim().toLowerCase()
  const filteredEntries = normalizedQuery
    ? allEntries.filter((entry) => entry.title.toLowerCase().includes(normalizedQuery))
    : allEntries

  function handleOpenChange(nextOpen: boolean) {
    setOpen(nextOpen)
    if (nextOpen) {
      setQuery('')
      setNowMs(Date.now())
    }
  }

  const search = (
    <SearchInput
      ref={searchInputRef}
      variant={isMobile ? 'field' : 'menu'}
      value={query}
      onValueChange={setQuery}
      placeholder={m.v15_chat_searchSessions()}
    />
  )

  return (
    <div className={cn('relative flex min-w-0 items-center justify-center', className)}>
      <ChatPickerPopover open={open} onOpenChange={handleOpenChange}>
        <PopoverTrigger
          {...touchFeedback}
          data-gaze-zone
          data-mobile-layer-trigger={isMobile || undefined}
          data-session-capsule={open ? 'open' : 'closed'}
          onMouseDown={isMobile ? keepEditorFocus : undefined}
          className={CAPSULE}
        >
          <BotAvatar bot={bot} size={26} />
          <span className="max-w-[220px] truncate text-[15px] font-medium text-ink sm:max-w-[340px]">
            {resolvedTitle}
          </span>
          <SessionElapsed key={activeSessionId} label={elapsedLabel} />
        </PopoverTrigger>

        <PopoverContent
          width={isMobile ? MOBILE_PICKER : 'w-[300px]'}
          aria-label={botDisplayName || resolvedTitle}
          align="center"
          side="bottom"
          sideOffset={8}
          aria-busy={sessionsQuery.isLoading}
          initialFocus={isMobile ? false : searchInputRef}
          {...isMobile && mobilePickerContent}
        >
          {search}
          <div role="separator" className={menuSeparatorClass} />

          {sessionsQuery.isLoading ? (
            <div className="px-2.5 py-2.5 text-[13px] text-ink-3">
              {m.common_loading()}
            </div>
          ) : filteredEntries.length > 0 ? (
            <SessionHistoryVirtualList
              key={normalizedQuery}
              entries={filteredEntries}
              activeSessionId={activeSessionId}
              nowMs={nowMs}
              onSelect={(nextSessionId) => {
                // A new chat replaces the picker history entry on mobile.
                if (nextSessionId === activeSessionId) return setOpen(false)
                onSelectSession(nextSessionId)
                if (!isMobile) setOpen(false)
              }}
            />
          ) : (
            <div className="px-2.5 py-2.5 text-[13px] text-ink-3">
              {normalizedQuery ? m.chat_noSearchResults() : m.chat_noSessions()}
            </div>
          )}

          {canManageBot && onOpenBotSettings && (
            <>
              <div className={menuSeparatorClass} />
              <button
                {...touchFeedback}
                type="button"
                onClick={() => {
                  onOpenBotSettings()
                  if (!isMobile) setOpen(false)
                }}
                className={cn(
                  menuRowClass,
                  'shrink-0 hover:bg-hover-soft focus-visible:bg-hover-soft',
                )}
              >
                <span className="min-w-0 flex-1 truncate">{m.chat_botSettings()}</span>
                <ChevronRight
                  size={14}
                  strokeWidth={1.65}
                  className="-mr-0.5 shrink-0 text-ink-3"
                  aria-hidden="true"
                />
              </button>
            </>
          )}
        </PopoverContent>
      </ChatPickerPopover>
    </div>
  )
}
