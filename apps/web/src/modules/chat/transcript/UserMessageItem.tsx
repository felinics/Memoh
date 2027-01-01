import type { ChatUserTurn } from '@memohai/core/chat-engine'
import { Check, Copy, Ellipsis } from 'lucide-react'
import { memo, useLayoutEffect, useRef, useState } from 'react'
import { ActionMenu, IconButton, cn, useCopyFeedback, type MenuAction } from '@memohai/ui'
import { useChatImage } from '@/data/chat/transcript'
import { useMessages } from '@/infra/i18n'
import { FileCard } from '../file-card'

export interface UserMessageItemProps {
  readonly message: ChatUserTurn
  readonly historyActions?: MenuAction[]
  readonly teamId?: string
  readonly afterReply?: boolean
}

function ChatImage({ attachment, teamId }: { attachment: ChatUserTurn['attachments'][number]; teamId: string }) {
  const image = useChatImage(teamId, attachment.storage_key!)
  return <FileCard attachment={attachment} url={image.data} />
}

// Isolated via React.memo because ChatTranscriptScopedBody opts out of React Compiler (useVirtualizer).
export const UserMessageItem = memo(function UserMessageItem({
  historyActions,
  message,
  teamId,
  afterReply = false,
}: UserMessageItemProps) {
  const m = useMessages()
  const bubbleRef = useRef<HTMLDivElement>(null)
  const [wrapped, setWrapped] = useState(() => message.text.includes('\n'))
  const { copied, copy } = useCopyFeedback(1200)

  useLayoutEffect(() => {
    const el = bubbleRef.current
    if (!el) return
    const measure = () => {
      if (el.clientHeight <= 0) return
      const cs = getComputedStyle(el)
      const lineHeight = parseFloat(cs.lineHeight)
      const contentHeight =
        el.clientHeight - (parseFloat(cs.paddingTop) || 0) - (parseFloat(cs.paddingBottom) || 0)
      const nextWrapped =
        Number.isFinite(lineHeight) && lineHeight > 0 ? contentHeight > lineHeight * 1.5 : false
      setWrapped((prev) => (prev === nextWrapped ? prev : nextWrapped))
    }
    measure()
    if (typeof ResizeObserver === 'undefined') return
    const observer = new ResizeObserver(measure)
    observer.observe(el)
    return () => observer.disconnect()
  }, [message.text])

  function handleCopy() {
    void copy(message.text)
  }

  const bubbleRadius = wrapped ? 'rounded-[20px]' : 'rounded-full'
  const attachments = message.attachments ?? []

  return (
    <div
      data-msg-row={message.id}
      className={cn(
        'group/user flex flex-col items-end gap-2 pb-[10.4px]',
        afterReply && 'pt-[10px]',
      )}
    >
      {attachments.length > 0 && (
        <div className="flex max-w-[85%] flex-wrap justify-end gap-2">
          {attachments.map((att, index) => att.storage_key && !att.url && att.type === 'image' && teamId ? (
            <ChatImage key={`${teamId}:${att.storage_key}:${index}`} attachment={att} teamId={teamId} />
          ) : (
            <FileCard
              key={index}
              attachment={att}
            />
          ))}
        </div>
      )}

      {message.text ? (
        <div
          ref={bubbleRef}
          data-msg-bubble={message.id}
          className={cn(
            'relative w-fit max-w-[70%] bg-mine px-[18px] py-3 text-[16px] leading-[1.48] whitespace-pre-wrap break-words text-mine-ink select-text',
            bubbleRadius,
          )}
        >
          <span data-msg-text={message.id} className="relative z-[1] block">
            {message.text}
          </span>
        </div>
      ) : null}

      <div
        data-msg-actions
        className="-mt-1 transition-[margin] duration-200 ease-[var(--ease-drawer)]"
      >
        <div className="flex items-center gap-0.5 opacity-0 transition-opacity duration-[180ms] group-hover/user:opacity-100 focus-within:opacity-100 [@media(hover:none)]:opacity-100">
          {message.text && (
            <IconButton
              size="md"
              className="max-md:size-(--phone-hit-target)"
              quiet
              tip={false}
              label={copied ? m.chat_errorActions_copied() : m.chat_actions_copy()}
              title={copied ? m.chat_errorActions_copied() : m.chat_actions_copy()}
              onClick={handleCopy}
            >
              {copied ? (
                <Check size={15} strokeWidth={1.75} aria-hidden="true" />
              ) : (
                <Copy size={15} strokeWidth={1.65} aria-hidden="true" />
              )}
            </IconButton>
          )}
          {historyActions && <ActionMenu items={historyActions} content={{ width: 'w-[200px]' }} trigger={
            <IconButton size="md" quiet label={m.chat_actions_more()}><Ellipsis size={16} /></IconButton>
          } />}
        </div>
      </div>
    </div>
  )
})
