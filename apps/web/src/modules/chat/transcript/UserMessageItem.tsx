import type { ChatUserTurn } from '@memohai/core/chat-engine'
import { Check, Copy, Ellipsis, Info, PencilLine } from 'lucide-react'
import { memo, useEffect, useLayoutEffect, useRef, useState } from 'react'
import { ActionMenu, Button, IconButton, Spinner, Textarea, Tooltip, cn, useCopyFeedback, type MenuAction } from '@memohai/ui'
import { useChatImage } from '@/data/chat/transcript'
import { useMessages } from '@/infra/i18n'
import { runtimeGoalObjective } from '../composer/runtime-commands'
import { isImeComposing } from '../composer/useComposerFocusController'
import { FileCard, resolveFileCardImageItem } from '../file-card'

export interface UserMessageItemProps {
  readonly message: ChatUserTurn
  readonly historyActions?: MenuAction[]
  readonly runtimeType?: string
  readonly uploading?: boolean
  readonly botId?: string
  readonly teamId?: string
  readonly dense?: boolean
  readonly afterReply?: boolean
  readonly canEdit?: boolean
  readonly isEditing?: boolean
  readonly editPending?: boolean
  readonly editDraftText?: string
  readonly onBeginEdit?: (turnId: string, currentText: string) => void
  readonly onChangeEditText?: (turnId: string, nextText: string) => void
  readonly onCancelEdit?: (turnId: string) => void
  readonly onSubmitEdit?: (turnId: string, nextText: string) => void
  readonly onLocateReply?: (externalId: string) => void
  readonly onOpenFile?: (path: string) => void
}

function ChatImage({ attachment, teamId }: { attachment: ChatUserTurn['attachments'][number]; teamId: string }) {
  const image = useChatImage(teamId, attachment.storage_key!)
  return <FileCard attachment={attachment} teamId={teamId} url={image.data} />
}

function MessageReference({
  message,
  botId,
  teamId,
  onLocateReply,
}: Pick<UserMessageItemProps, 'message' | 'botId' | 'teamId' | 'onLocateReply'>) {
  const m = useMessages()
  const { reply, forward } = message
  if (!reply && !forward) return null

  const sender = forward?.sender || forward?.from_conversation_id || forward?.from_user_id
  const image = reply?.attachments?.find((item) => item.type === 'image' || item.mime?.startsWith('image/'))
  // An embedded preview must not open the original provider's URL on load.
  const thumbnail = image?.content_hash && botId
    ? resolveFileCardImageItem({ attachment: image, botId, teamId, url: '' })
    : null
  const detail = reply?.preview || (image && m.chat_replyPhoto()) || reply?.attachments?.[0]?.name
  const id = reply?.message_id
  const label = reply && (
    <>
      <span className="min-w-0">
        <span className="block truncate font-medium">
          {m.chat_replyTo({ sender: reply.sender || id || m.chat_unknownMessage() })}
        </span>
        {detail && <span className="line-clamp-2 break-words text-ink-2">{detail}</span>}
      </span>
      {thumbnail && (
        <img src={thumbnail.src} alt="" loading="lazy" className="size-10 shrink-0 rounded-md object-cover" />
      )}
    </>
  )
  const style = 'flex max-w-[85%] items-center gap-3 border-s-2 border-line ps-2.5 text-start text-[13px] text-ink-2'
  return (
    <>
      {forward && (
        <span className="max-w-[85%] truncate text-[13px] text-ink-2">
          {m.chat_forwardedFrom({ sender: sender || m.chat_unknownMessage() })}
        </span>
      )}
      {label && (onLocateReply && id ? (
        <button type="button" className={cn(style, 'hover:text-ink-1')} onClick={() => onLocateReply(id)}>
          {label}
        </button>
      ) : <div className={style}>{label}</div>)}
    </>
  )
}

// Isolated via React.memo because ChatTranscriptScopedBody opts out of React Compiler (useVirtualizer).
export const UserMessageItem = memo(function UserMessageItem({
  historyActions,
  message,
  runtimeType,
  uploading,
  botId,
  teamId,
  dense = false,
  afterReply = false,
  canEdit = false,
  isEditing = false,
  editPending = false,
  editDraftText,
  onBeginEdit,
  onChangeEditText,
  onCancelEdit,
  onSubmitEdit,
  onOpenFile,
  onLocateReply,
}: UserMessageItemProps) {
  const m = useMessages()
  const bubbleRef = useRef<HTMLDivElement>(null)
  const textareaRef = useRef<HTMLTextAreaElement>(null)
  const [wrapped, setWrapped] = useState(() => message.text.includes('\n'))
  const { copied, copy } = useCopyFeedback(1200)

  const editTurnId = (message.turnId ?? '').trim()
  const objective = runtimeGoalObjective(message.text, runtimeType)
  const draftValue = editDraftText ?? message.text
  const allowEdit = Boolean(canEdit && editTurnId && !message.__optimistic && onBeginEdit)

  useLayoutEffect(() => {
    const el = isEditing ? textareaRef.current : bubbleRef.current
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
  }, [message.text, dense, isEditing, draftValue])

  useEffect(() => {
    if (!isEditing) return
    const el = textareaRef.current
    if (!el) return
    el.focus()
    el.setSelectionRange(el.value.length, el.value.length)
  }, [isEditing])

  function handleCopy() {
    void copy(message.text)
  }

  function handleSubmit() {
    const trimmed = draftValue.trim()
    if (editPending || !trimmed || !editTurnId) return
    onSubmitEdit?.(editTurnId, trimmed)
  }

  const bubblePad = dense
    ? 'px-3.5 py-2 text-[15px] leading-[1.5]'
    : 'px-[18px] py-3 text-[16px] leading-[1.48]'
  const bubbleRadius = wrapped ? 'rounded-[20px]' : 'rounded-full'
  const attachments = message.attachments ?? []

  return (
    <div
      data-msg-row={message.id}
      className={cn(
        'group/user flex flex-col items-end gap-2',
        dense ? 'pb-1' : 'pb-[10.4px]',
        afterReply && (dense ? 'pt-1' : 'pt-[10px]'),
      )}
    >
      {(message.reply || message.forward) && (
        <MessageReference message={message} botId={botId} teamId={teamId} onLocateReply={onLocateReply} />
      )}
      {attachments.length > 0 && (
        <div className="flex max-w-[85%] flex-wrap justify-end gap-2">
          {uploading && (
            <span role="status" className="flex items-center gap-1.5 self-center text-[12px] text-ink-2">
              <Spinner size="xs" aria-hidden="true" />
              {m.chat_uploadingAttachments()}
            </span>
          )}
          {attachments.map((att, index) => att.storage_key && !att.url && att.type === 'image' && teamId ? (
            <ChatImage key={`${teamId}:${att.storage_key}:${index}`} attachment={att} teamId={teamId} />
          ) : (
            <FileCard
              key={att.id ?? att.content_hash ?? att.path ?? index}
              attachment={att}
              botId={botId}
              teamId={teamId}
              onOpenFile={onOpenFile}
            />
          ))}
        </div>
      )}

      {isEditing && editTurnId ? (
        <Textarea
          ref={textareaRef}
          autoResize
          rows={1}
          value={draftValue}
          readOnly={editPending}
          aria-label={m.chat_actions_edit()}
          onChange={(event) => onChangeEditText?.(editTurnId, event.target.value)}
          onKeyDown={(event) => {
            if (editPending || isImeComposing(event)) return
            if ((event.metaKey || event.ctrlKey) && event.key === 'Enter') {
              event.preventDefault()
              handleSubmit()
            } else if (event.key === 'Escape') {
              event.preventDefault()
              event.stopPropagation()
              onCancelEdit?.(editTurnId)
            }
          }}
          className={cn(
            'block min-h-0 w-auto min-w-[3ch] max-w-[70%] break-words border-0 bg-mine text-mine-ink caret-current shadow-[inset_0_0_0_1px_transparent] transition-[box-shadow] duration-75 ease-out placeholder:text-mine-ink/60 focus:border-0 focus:shadow-[inset_0_0_0_1px_var(--mine-edit-edge)]',
            bubbleRadius,
            bubblePad,
          )}
        />
      ) : message.text ? (
        <div
          ref={bubbleRef}
          data-msg-bubble={message.id}
          className={cn(
            'relative w-fit max-w-[70%] bg-mine whitespace-pre-wrap break-words text-mine-ink select-text',
            bubbleRadius,
            bubblePad,
          )}
        >
          {objective && (
            <span className="mb-1 block text-[12px] font-medium opacity-80">{m.chat_goal_sentAsGoal()}</span>
          )}
          <span data-msg-text={message.id} className="relative z-[1] block">
            {objective ?? message.text}
          </span>
        </div>
      ) : null}

      <div
        data-msg-actions
        className={cn(
          'transition-[margin] duration-200 ease-[var(--ease-drawer)]',
          isEditing ? 'mt-1' : '-mt-1',
        )}
      >
        {isEditing && editTurnId ? (
          <div className="ui-fade-in flex items-center justify-end gap-1.5">
            <Tooltip
              label={m.chat_actions_editHint()}
              side="bottom"
              align="end"
              delay={0}
              className="max-w-60 text-balance"
              render={
                <span
                  tabIndex={0}
                  role="img"
                  aria-label={m.chat_actions_editHint()}
                  className="relative inline-flex shrink-0 cursor-default rounded-full text-ink-3 outline-none after:absolute after:-inset-1.5 after:content-[''] focus-visible:ring-2 focus-visible:ring-accent/40"
                >
                  <Info size={14} strokeWidth={1.65} aria-hidden="true" />
                </span>
              }
            />
            <Button
              size="sm"
              variant="ghost"
              className="h-8 px-3 text-[14px] max-md:h-(--phone-hit-target)"
              disabled={editPending}
              onClick={() => onCancelEdit?.(editTurnId)}
            >
              {m.common_cancel()}
            </Button>
            <Button
              size="sm"
              variant="bot-accent"
              className="h-8 px-3.5 text-[14px] max-md:h-(--phone-hit-target)"
              loading={editPending}
              disabled={editPending || !draftValue.trim()}
              onClick={handleSubmit}
            >
              {m.common_save()}
            </Button>
          </div>
        ) : (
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
            {allowEdit && (
              <IconButton
                size="md"
                className="max-md:size-(--phone-hit-target)"
                quiet
                tip={false}
                label={m.chat_actions_edit()}
                title={m.chat_actions_edit()}
                onClick={() => onBeginEdit?.(editTurnId, message.text)}
              >
                <PencilLine size={15} strokeWidth={1.65} aria-hidden="true" />
              </IconButton>
            )}
          </div>
        )}
      </div>
    </div>
  )
})
