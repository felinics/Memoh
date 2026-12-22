import { parseTimestampMs } from '@memohai/core/sidebar'
import {
  Dialog,
  DialogContent,
  ScrollArea,
  SearchInput,
  cn,
  menuRowClass,
  menuSeparatorClass,
  useIsMobileViewport,
} from '@memohai/ui'
import { MessageSquare } from 'lucide-react'
import { useRef, useState, type KeyboardEvent } from 'react'
import {
  DEFAULT_SESSIONS_PAGE_LIMIT,
  type TeamSessionsQuery,
  type BotSummary,
  type SessionRecord,
} from '@/data'
import { useLocale, useMessages } from '@/infra/i18n'
import { SessionListFooter } from '@/modules/chat/session-list/SessionListFooter'
import { useMobileBackHandler } from '@/infra/mobile-back-stack'
import { BotAvatar } from '@/shared'
import { formatRelativeTime } from '@/shared/format'

interface SessionSearchData {
  readonly botById: ReadonlyMap<string, BotSummary>
  readonly sessions: TeamSessionsQuery
}

export interface SearchDialogProps extends SessionSearchData {
  readonly open: boolean
  readonly onOpenChange: (open: boolean) => void
  readonly onSelectSession: (botId: string, sessionId: string) => void
}

interface SearchableSession {
  readonly id: string
  readonly botId: string
  readonly title: string
  readonly botName: string
  readonly bot: BotSummary | undefined
  readonly updatedAt: number
  readonly session: SessionRecord
}

function SearchDialogBody({
  mobile = false,
  onClose,
  onSelectSession,
  botById,
  sessions,
}: SessionSearchData & {
  readonly mobile?: boolean
  readonly onClose: () => void
  readonly onSelectSession: (botId: string, sessionId: string) => void
}) {
  const m = useMessages()
  const { locale } = useLocale()
  const inputRef = useRef<HTMLInputElement>(null)
  const listRef = useRef<HTMLDivElement>(null)
  const [query, setQuery] = useState('')
  const [activeIndex, setActiveIndex] = useState(0)

  const [rowLimit, setRowLimit] = useState(DEFAULT_SESSIONS_PAGE_LIMIT)

  function updateQuery(value: string) {
    setQuery(value)
    setActiveIndex(0)
    setRowLimit(DEFAULT_SESSIONS_PAGE_LIMIT)
  }

  const normalizedQuery = query.trim().toLowerCase()

  const matches: SearchableSession[] = sessions.items
    .map((entry) => {
      const bot = botById.get(entry.botId)
      const title = entry.session.title?.trim() || m.chat_untitledSession()
      const botName = bot?.name || ''
      const updatedAt = parseTimestampMs(entry.session.updated_at || entry.session.created_at) ?? 0
      return {
        id: entry.id,
        botId: entry.botId,
        title,
        botName,
        bot,
        updatedAt,
        session: entry.session,
      }
    })
    .filter((item) => {
      if (!normalizedQuery) return true
      return (
        item.title.toLowerCase().includes(normalizedQuery)
        || item.botName.toLowerCase().includes(normalizedQuery)
      )
    })
    .sort((a, b) => b.updatedAt - a.updatedAt || a.id.localeCompare(b.id))

  const matchedSessions = matches.slice(0, rowLimit)
  const footer = (
    <SessionListFooter
      sessions={sessions}
      hasHiddenRows={matches.length > rowLimit}
      showMoreRows={() => setRowLimit(matchedSessions.length + DEFAULT_SESSIONS_PAGE_LIMIT)}
    />
  )
  const emptyMessage = sessions.isLoading || sessions.isError ? null : m.v15_sessions_noMatching()
  const scopeHint = sessions.hasMore && (
    <p className="px-3 py-1.5 text-[12px] text-ink-3">{m.chat_searchLoadedSessions()}</p>
  )

  const clampedIndex =
    matchedSessions.length === 0
      ? -1
      : Math.min(Math.max(0, activeIndex), matchedSessions.length - 1)

  function scrollResultIntoView(nextIndex: number) {
    if (!listRef.current) return
    const targetEl = listRef.current.querySelector<HTMLElement>(
      `[data-search-index="${nextIndex}"]`,
    )
    targetEl?.scrollIntoView({ block: 'nearest' })
  }

  function activateSession(session: SearchableSession) {
    onClose()
    onSelectSession(session.botId, session.id)
  }

  function handleKeyDown(event: KeyboardEvent<HTMLInputElement>) {
    if (event.nativeEvent.isComposing || event.keyCode === 229) return
    if (matchedSessions.length === 0) return

    if (event.key === 'ArrowDown') {
      event.preventDefault()
      const next = clampedIndex < matchedSessions.length - 1 ? clampedIndex + 1 : 0
      setActiveIndex(next)
      scrollResultIntoView(next)
      return
    }

    if (event.key === 'ArrowUp') {
      event.preventDefault()
      const next = clampedIndex > 0 ? clampedIndex - 1 : matchedSessions.length - 1
      setActiveIndex(next)
      scrollResultIntoView(next)
      return
    }

    if (event.key === 'Enter') {
      const selected = matchedSessions[clampedIndex]
      if (!selected) return
      event.preventDefault()
      activateSession(selected)
    }
  }

  const search = (
    <SearchInput
      ref={inputRef}
      variant={mobile ? 'field' : 'menu'}
      className={mobile ? 'min-w-0 flex-1' : undefined}
      role="combobox"
      aria-expanded={matchedSessions.length > 0}
      aria-controls={matchedSessions.length > 0 ? 'global-search-listbox' : undefined}
      aria-activedescendant={clampedIndex >= 0 ? `search-option-${clampedIndex}` : undefined}
      autoFocus
      value={query}
      onValueChange={updateQuery}
      onKeyDown={handleKeyDown}
      placeholder={m.v15_chat_searchSessions()}
      trailing={!mobile && (
        <span className="text-[12px] tabular-nums">
          {m.v15_sessions_count({ count: matches.length })}
        </span>
      )}
    />
  )

  if (mobile) {
    return (
      <div className="flex h-full min-h-0 flex-col bg-modal text-ink">
        <div className="shrink-0 border-b border-line bg-modal pt-[var(--safe-top)]">
          <div className="flex min-h-[var(--phone-bar-height,52px)] items-center gap-2 px-3 py-1.5">
            {search}
            <button
              type="button"
              onClick={onClose}
              className="inline-flex min-h-11 shrink-0 items-center px-2 text-[15px] font-medium text-ink-2 outline-none active:text-ink"
            >
              {m.common_cancel()}
            </button>
          </div>
        </div>

        {scopeHint}
        <ScrollArea
          overscroll="y"
          className="min-h-0 flex-1"
          viewportClassName="pb-[calc(var(--safe-bottom)+16px)]"
        >
          {matchedSessions.length > 0 ? (
            <div
              ref={listRef}
              id="global-search-listbox"
              role="listbox"
              aria-label={m.v15_chat_searchSessions()}
              className="py-1"
            >
              {matchedSessions.map((session, idx) => {
                const isActive = idx === clampedIndex
                const relativeTime = formatRelativeTime(
                  session.session.updated_at || session.session.created_at,
                  { locale, fallback: '', m },
                )
                const metaLine = [session.botName, relativeTime].filter(Boolean).join(', ')
                return (
                  <button
                    key={`${session.botId}:${session.id}`}
                    id={`search-option-${idx}`}
                    type="button"
                    role="option"
                    aria-selected={isActive}
                    data-search-index={idx}
                    onClick={() => activateSession(session)}
                    className="relative flex min-h-[56px] w-full items-center gap-3 px-4 py-3 text-left text-[15.5px] text-ink outline-none active:bg-hover-soft"
                  >
                    {idx > 0 && (
                      <span
                        aria-hidden="true"
                        className="pointer-events-none absolute top-0 right-4 left-[52px] h-px bg-line"
                      />
                    )}
                    {session.bot ? (
                      <BotAvatar bot={session.bot} name={session.botName} size={24} />
                    ) : (
                      <span
                        className="grid size-6 shrink-0 place-items-center text-ink-3"
                        aria-hidden="true"
                      >
                        <MessageSquare size={16} strokeWidth={1.65} />
                      </span>
                    )}
                    <span className="min-w-0 flex-1">
                      <span className="block truncate leading-snug">{session.title}</span>
                      {metaLine && (
                        <span className="mt-0.5 block truncate text-[12.5px] text-ink-3">
                          {metaLine}
                        </span>
                      )}
                    </span>
                  </button>
                )
              })}
            </div>
          ) : (
            <div role="status" className="px-6 py-6 text-center text-[14.5px] text-ink-3">{emptyMessage}</div>
          )}
          {footer}
        </ScrollArea>
      </div>
    )
  }

  return (
    <div className="flex flex-col">
      {search}
      <div role="separator" className={menuSeparatorClass} />

      {scopeHint}
      {matchedSessions.length > 0 ? (
        <ScrollArea
          className="max-h-[min(360px,56dvh)]"
          viewportClassName="max-h-[min(360px,56dvh)]"
        >
          <div
            ref={listRef}
            id="global-search-listbox"
            role="listbox"
            aria-label={m.v15_chat_searchSessions()}
          >
            {matchedSessions.map((session, idx) => {
              const isActive = idx === clampedIndex
              const relativeTime = formatRelativeTime(
                session.session.updated_at || session.session.created_at,
                { locale, fallback: '', m },
              )
              const trailingMeta = [session.botName, relativeTime].filter(Boolean).join(', ')
              return (
                <button
                  key={`${session.botId}:${session.id}`}
                  id={`search-option-${idx}`}
                  type="button"
                  role="option"
                  aria-selected={isActive}
                  data-search-index={idx}
                  onMouseEnter={() => setActiveIndex(idx)}
                  onClick={() => activateSession(session)}
                  className={cn(
                    menuRowClass,
                    'h-10 px-3 text-[14px]',
                    isActive ? 'bg-hover-soft' : 'hover:bg-hover-soft focus-visible:bg-hover-soft',
                  )}
                >
                  {session.bot ? (
                    <BotAvatar bot={session.bot} name={session.botName} size={20} />
                  ) : (
                    <span
                      className="grid size-5 shrink-0 place-items-center text-ink-3"
                      aria-hidden="true"
                    >
                      <MessageSquare size={14} strokeWidth={1.65} />
                    </span>
                  )}
                  <span className="min-w-0 flex-1 truncate">{session.title}</span>
                  {trailingMeta && (
                    <span className="shrink-0 text-[12px] text-ink-3 tabular-nums">
                      {trailingMeta}
                    </span>
                  )}
                </button>
              )
            })}
          </div>
          {footer}
        </ScrollArea>
      ) : (
        <div className="px-3 py-3 text-[13.5px] text-ink-3">
          <div role="status">{emptyMessage}</div>
          {footer}
        </div>
      )}
    </div>
  )
}

export function SearchDialog({
  open,
  onOpenChange,
  onSelectSession,
  botById,
  sessions,
}: SearchDialogProps) {
  const m = useMessages()
  const isMobile = useIsMobileViewport()
  const [prevOpen, setPrevOpen] = useState(open)
  const [openCount, setOpenCount] = useState(0)
  if (open !== prevOpen) {
    setPrevOpen(open)
    if (open) {
      setOpenCount((count) => count + 1)
    }
  }

  useMobileBackHandler(
    () => {
      if (!open) return false
      onOpenChange(false)
      return true
    },
    isMobile && open,
    35,
  )

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent
        placement="top"
        mobilePresentation="fullscreen"
        viewportClassName={isMobile ? 'p-0 items-stretch' : 'p-0 pt-[14vh]'}
        aria-label={m.v15_chat_searchSessions()}
        className={
          isMobile ? undefined : 'w-[min(560px,calc(100vw-32px))] max-w-none rounded-panel border border-menu-border bg-raised p-[var(--menu-pad)] shadow-[var(--menu-shadow)]'
        }
      >
        <SearchDialogBody
          key={openCount}
          mobile={isMobile}
          onClose={() => onOpenChange(false)}
          onSelectSession={onSelectSession}
          botById={botById}
          sessions={sessions}
        />
      </DialogContent>
    </Dialog>
  )
}
