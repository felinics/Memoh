import { Button, Spinner, touchFeedback } from '@memohai/ui'
import { ChevronRight } from 'lucide-react'
import { useState } from 'react'
import type { BotSummary, SessionRecord } from '@/data'
import { useMessages } from '@/infra/i18n'
import { BotAvatar } from '@/shared/bot-avatar'
import { normalizeSessions } from './session-history'
import { useMainSession } from './useMainSession'

interface MainChatHistoryProps {
  readonly bot: BotSummary
  readonly sessions: readonly SessionRecord[]
  readonly teamId?: string
}

const PREVIEW_COUNT = 3

export function MainChatHistory({ bot, sessions, teamId }: MainChatHistoryProps) {
  const m = useMessages()
  const [expanded, setExpanded] = useState(false)
  const main = useMainSession(teamId)
  const entries = normalizeSessions(sessions, m)

  return (
    <section className="mx-auto my-auto w-full max-w-[440px] min-w-0 py-6">
      <div className="flex flex-col items-center text-center">
        <BotAvatar bot={bot} size={76} gazeScope="window" clickToPoke />
        <h1 className="mt-3.5 max-w-full text-[22px] leading-snug font-semibold tracking-[-0.015em] text-balance text-ink">
          {m.chat_mainWelcome()}
        </h1>
      </div>
      <div className="mt-8">
        <div className="mb-1.5 flex items-center justify-between px-4">
          <h2 className="text-[12.5px] font-medium text-ink-3">{m.chat_recentChats()}</h2>
          {entries.length > PREVIEW_COUNT && (
            <Button
              variant="ghost"
              size="sm"
              className="-mr-2 h-7 px-2 text-[12.5px] font-normal text-ink-3 hover:text-ink"
              aria-expanded={expanded}
              onClick={() => setExpanded(!expanded)}
            >
              {expanded ? m.chat_showLess() : m.chat_showMoreSessions()}
            </Button>
          )}
        </div>
        <div className="rounded-inset border border-inset-border bg-inset p-1">
          {(expanded ? entries : entries.slice(0, PREVIEW_COUNT)).map(entry => {
            const promoting = main.pendingSessionId === entry.id
            return (
              <button
                key={entry.id}
                type="button"
                disabled={main.pending}
                aria-busy={promoting || undefined}
                {...touchFeedback}
                onClick={() => main.select(bot.id, entry.id)}
                className="group flex min-h-10 max-md:min-h-11 w-full items-center gap-3 rounded-item px-3 text-left text-[14px] text-ink outline-none enabled:hover:bg-hover-layer focus-visible:bg-hover-layer disabled:opacity-60"
              >
                <span className="flex-1 truncate">{entry.title}</span>
                {promoting ? (
                  <Spinner size="xs" className="shrink-0 text-ink-3" aria-hidden="true" />
                ) : (
                  <ChevronRight size={14} strokeWidth={1.75} className="shrink-0 text-ink-3 group-hover:text-ink-2" aria-hidden="true" />
                )}
              </button>
            )
          })}
        </div>
      </div>
    </section>
  )
}
