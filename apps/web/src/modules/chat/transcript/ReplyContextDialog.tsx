import type { TranscriptController, UITurn } from '@memohai/core/chat-engine'
import { Button, Dialog, DialogContent, DialogHeader, DialogTitle, Spinner } from '@memohai/ui'
import { useReplyContextQuery } from '@/data'
import { useMessages } from '@/infra/i18n'
import { AssistantMessageItem } from './AssistantMessageItem'
import { SystemMessageItem } from './SystemMessageItem'
import { UserMessageItem } from './UserMessageItem'

interface ReplyContextDialogProps {
  teamId: string
  botId: string
  sessionId: string
  externalId: string
  transcript: TranscriptController
  onClose: () => void
}

// A distant window can be separated from loaded history by thousands of
// messages. Keep it read-only and out of the main transcript's paging cursor.
export function ReplyContextDialog({
  teamId, botId, sessionId, externalId, transcript, onClose,
}: ReplyContextDialogProps) {
  const m = useMessages()
  const query = useReplyContextQuery(teamId, botId, sessionId, externalId, (result) => ({
    target: result.target_id,
    messages: transcript.normalizeTurns(result.items as unknown as UITurn[]),
  }))
  const context = query.data
  return (
    <Dialog open onOpenChange={(open) => { if (!open) onClose() }}>
      <DialogContent size="lg" className="max-h-[80dvh] overflow-y-auto">
        <DialogHeader>
          <DialogTitle>{m.chat_history()}</DialogTitle>
        </DialogHeader>
        {query.isFetching ? (
          <div role="status" className="flex items-center gap-2 py-4 text-ink-2">
            <Spinner size="sm" aria-hidden="true" /> {m.common_loading()}
          </div>
        ) : query.isError || !context ? (
          <div role="alert" className="flex items-center justify-between gap-3 py-4 text-ink-2">
            {m.chat_locateMessageFailed()}
            <Button variant="secondary" size="sm" onClick={() => void query.refetch()}>{m.common_retry()}</Button>
          </div>
        ) : (
          context.messages.map((message) => {
            const selected = message.id === context.target
            return (
              <div
                key={message.id}
                aria-current={selected || undefined}
                ref={selected ? (row) => row?.scrollIntoView({ block: 'center' }) : undefined}
                className="min-w-0 rounded-xl px-3 py-2 aria-current:bg-card"
              >
                {message.role === 'user' ? (
                  <UserMessageItem message={message} botId={botId} teamId={teamId} dense />
                ) : message.role === 'assistant' ? (
                  <AssistantMessageItem message={message} botId={botId} teamId={teamId} dense />
                ) : <SystemMessageItem message={message} />}
              </div>
            )
          })
        )}
      </DialogContent>
    </Dialog>
  )
}
