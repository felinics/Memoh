import type { ChatSystemTurn } from '@memohai/core/chat-engine'
import { CircleDot } from 'lucide-react'
import { cn } from '@memohai/ui'
import { type Messages, useMessages } from '@/infra/i18n'

export interface SystemMessageItemProps {
  readonly message: ChatSystemTurn
}

function resolveBackgroundTaskLabel(status: string, m: Messages): string {
  const normalized = status.trim().toLowerCase()
  switch (normalized) {
    case 'running':
      return m.chat_backgroundTask_running()
    case 'queued':
      return m.chat_backgroundTask_queued()
    case 'completed':
    case 'done':
    case 'exited':
      return m.chat_backgroundTask_completed()
    case 'failed':
    case 'error':
      return m.chat_backgroundTask_failed()
    case 'killed':
    case 'canceled':
    case 'cancelled':
      return m.chat_backgroundTask_killed()
    default:
      return m.chat_backgroundTask_updated()
  }
}

export function SystemMessageItem({ message }: SystemMessageItemProps) {
  const m = useMessages()
  const task = message.backgroundTask
  const status = task.status?.trim().toLowerCase() ?? ''
  const isError = status === 'failed' || status === 'error'
  const isOk = status === 'completed' || status === 'done' || status === 'exited'
  const isRunning = status === 'running' || status === 'queued'

  return (
    <div
      data-msg-row={message.id}
      className="flex items-center gap-2 py-2 text-[13.5px] text-ink-3"
    >
      <CircleDot
        size={13}
        className={cn(
          'shrink-0',
          isError ? 'text-danger' : isOk ? 'text-status-ok' : 'text-accent',
        )}
        aria-hidden="true"
      />
      <span className={cn('shrink-0', isRunning && 'tool-shimmer-text')}>
        {task.stalled ? m.chat_backgroundTask_stalled() : resolveBackgroundTaskLabel(task.status, m)}
      </span>
      {task.command && (
        <span className="min-w-0 truncate font-mono text-[12.5px] text-ink-2">
          {task.command}
        </span>
      )}
    </div>
  )
}
