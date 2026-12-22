import { GitFork } from 'lucide-react'
import { toast } from 'sonner'
import { cn } from '@memohai/ui'
import type { SessionRecord } from '@/data'
import { useMessages } from '@/infra/i18n'
import {
  extractForkAnchorFromMetadata,
  hasForkedFromMetadata,
} from '../session/useSessionFork'

export interface ForkSourceInfo {
  readonly sourceSessionId: string | null
  readonly sourceTitle: string | null
  readonly anchorMessageId: string | null
}

export function extractForkSourceInfo(
  metadata: Record<string, unknown> | undefined,
): ForkSourceInfo | null {
  if (!hasForkedFromMetadata(metadata)) return null
  const record = metadata?.forked_from as Record<string, unknown>
  const rawSessionId = record.session_id ?? record.source_session_id
  const rawTitle = record.session_title ?? record.title ?? record.source_title
  return {
    sourceSessionId:
      typeof rawSessionId === 'string' && rawSessionId.trim() ? rawSessionId.trim() : null,
    sourceTitle: typeof rawTitle === 'string' && rawTitle.trim() ? rawTitle.trim() : null,
    anchorMessageId: extractForkAnchorFromMetadata(metadata),
  }
}

export interface ForkSourceDividerProps {
  readonly metadata: Record<string, unknown> | undefined
  readonly sessions?: readonly SessionRecord[]
  readonly onSelectSession?: (sessionId: string) => void
  readonly className?: string
}

export function ForkSourceDivider({
  metadata,
  sessions,
  onSelectSession,
  className,
}: ForkSourceDividerProps) {
  const m = useMessages()
  const info = extractForkSourceInfo(metadata)
  if (!info) return null

  const matchedSession = info.sourceSessionId
    ? sessions?.find((item) => item.id?.trim() === info.sourceSessionId)
    : undefined
  const displayTitle =
    matchedSession?.title?.trim() || info.sourceTitle || m.chat_untitledSession()
  const canNavigate = Boolean(info.sourceSessionId && onSelectSession)

  function handleClick(): void {
    if (info?.sourceSessionId && onSelectSession) {
      onSelectSession(info.sourceSessionId)
      return
    }
    toast.info(m.chat_forkSourceUnavailable())
  }

  return (
    <div
      data-fork-source-divider
      className={cn('my-4 flex items-center gap-3 text-[12px] text-ink-3 select-none', className)}
    >
      <span className="h-px flex-1 bg-line" aria-hidden="true" />
      <button
        type="button"
        onClick={handleClick}
        className={cn(
          'inline-flex max-w-[320px] items-center gap-1.5 rounded-full border border-line bg-surface px-2.5 py-0.5 text-[12px] text-ink-3 outline-none transition-colors focus-visible:ring-2 focus-visible:ring-accent',
          canNavigate
            ? 'cursor-pointer hover:border-card-border-hover hover:bg-hover-soft hover:text-ink-2'
            : 'cursor-default',
        )}
      >
        <GitFork size={11.5} strokeWidth={1.8} className="shrink-0" aria-hidden="true" />
        <span className="truncate">{m.chat_forkedFrom({ session: displayTitle })}</span>
      </button>
      <span className="h-px flex-1 bg-line" aria-hidden="true" />
    </div>
  )
}
