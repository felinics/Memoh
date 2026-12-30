import { useRef, useState, type ReactNode } from 'react'
import { ChevronUp, CircleCheck, CornerDownLeft, GripVertical, Trash2 } from 'lucide-react'
import { BottomSheet, Button, IconButton, Input, cn, composerSurfaceClass, useIsMobileViewport, touchFeedback } from '@memohai/ui'
import {
  deleteFollowUpQueueItem,
  deleteSteerQueueItem,
  fetchSessionQueues,
  promoteFollowUpQueueItemToSteer,
  reorderFollowUpQueue,
  reorderSteerQueue,
  updateFollowUpQueueItem,
  updateSteerQueueItem,
} from '@/data'
import { useMessages } from '@/infra/i18n'
import { toastApiError } from '@/shared/feedback/toast-error'
import { isImeComposing } from '../composer/useComposerFocusController'
import {
  useSessionFollowUpQueue,
  type EditableFollowUpQueueItem,
  type SessionFollowUpQueueApi,
} from '../queue/useSessionFollowUpQueue'
import { useChatRuntimeStore } from '../runtime/chat-runtime-store'
import { useQueueDrag } from './useQueueDrag'

export interface ComposerQueueBarProps {
  readonly botId: string
  readonly sessionId: string | null
  readonly active?: boolean
  readonly teamId?: string
  readonly className?: string
}

function createQueueApi(teamId?: string): SessionFollowUpQueueApi {
  return {
    fetchQueues: (botId, sessionId) => fetchSessionQueues(botId, sessionId, teamId),
    updateSteer: (botId, sessionId, itemId, text) =>
      updateSteerQueueItem(botId, sessionId, itemId, text, teamId),
    updateFollowUp: (botId, sessionId, itemId, text) =>
      updateFollowUpQueueItem(botId, sessionId, itemId, text, teamId),
    deleteSteer: (botId, sessionId, itemId) =>
      deleteSteerQueueItem(botId, sessionId, itemId, teamId),
    deleteFollowUp: (botId, sessionId, itemId) =>
      deleteFollowUpQueueItem(botId, sessionId, itemId, teamId),
    promoteToSteer: (botId, sessionId, itemId) =>
      promoteFollowUpQueueItemToSteer(botId, sessionId, itemId, teamId),
    reorderSteer: (botId, sessionId, itemId, beforeItemId) =>
      reorderSteerQueue(botId, sessionId, itemId, beforeItemId, teamId),
    reorderFollowUp: (botId, sessionId, itemId, beforeItemId) =>
      reorderFollowUpQueue(botId, sessionId, itemId, beforeItemId, teamId),
  }
}

interface QueueItemRowProps {
  readonly item: EditableFollowUpQueueItem
  readonly busy: boolean
  readonly handle?: ReactNode
  readonly dragging: boolean
  readonly offset: number | undefined
  readonly steerSupported: boolean
  readonly onSave: (item: EditableFollowUpQueueItem, nextText: string) => void
  readonly onPromote: (item: EditableFollowUpQueueItem, nextText: string) => void
  readonly onRemove: (item: EditableFollowUpQueueItem) => void
}

function QueueItemRow({
  item,
  busy,
  handle,
  dragging,
  offset,
  steerSupported,
  onSave,
  onPromote,
  onRemove,
}: QueueItemRowProps) {
  const m = useMessages()
  const [draft, setDraft] = useState(item.text)
  const [syncedSource, setSyncedSource] = useState(item.text)
  if (syncedSource !== item.text) {
    setSyncedSource(item.text)
    setDraft(item.text)
  }

  const skipBlurSaveRef = useRef(false)
  const isSteer = item.queueKind === 'steer'

  function commit(promote = false) {
    if (busy) return
    const text = draft.trim()
    if (!text) {
      setDraft(item.text)
      return
    }
    if (promote) onPromote(item, text)
    else if (text !== item.text.trim()) onSave(item, text)
  }

  return (
    <div
      data-queue-item={item.item_id}
      style={offset ? { transform: `translateY(${offset}px)` } : undefined}
      className={cn(
        'flex min-w-0 shrink-0 items-center gap-1 rounded-xl px-2 max-md:rounded-lg max-md:px-1.5 max-md:py-1',
        dragging
          ? 'relative z-10 bg-raised ring-1 ring-inset ring-composer-border'
          : 'md:pointer-fine:not-hover:not-focus-within:[&>button]:opacity-0 hover:bg-hover-soft focus-within:bg-hover-soft max-md:bg-hover-soft',
        offset !== undefined && !dragging && 'motion-safe:transition-transform motion-safe:duration-150',
      )}
    >
      <Input
        size="sm"
        placeholder={isSteer ? m.chat_queue_steer() : m.chat_queue_followUp()}
        value={draft}
        disabled={busy}
        aria-label={isSteer ? m.chat_queue_steer() : m.chat_queue_followUp()}
        onChange={(event) => setDraft(event.target.value)}
        onBlur={() => {
          if (!skipBlurSaveRef.current) commit()
        }}
        onKeyDown={(event) => {
          if (isImeComposing(event)) return
          if (event.key === 'Enter' && !event.shiftKey) {
            event.preventDefault()
            event.currentTarget.blur()
          } else if (event.key === 'Escape') {
            event.preventDefault()
            event.stopPropagation()
            skipBlurSaveRef.current = true
            setDraft(item.text)
            event.currentTarget.blur()
            skipBlurSaveRef.current = false
          }
        }}
        className="min-w-0 flex-1 border-0 bg-transparent px-1 text-[16px] leading-[24px] max-md:h-(--phone-hit-target) max-md:px-1.5"
      />

      {handle}
      {isSteer ? (
        <span
          role="img"
          aria-label={m.chat_queue_steerQueued()}
          title={m.chat_queue_steerQueued()}
          className="grid size-7 shrink-0 place-items-center text-ink-3 max-md:size-(--phone-hit-target)"
        >
          <CircleCheck size={14} aria-hidden="true" />
        </span>
      ) : (
        <IconButton
          size="sm"
          quiet
          disabled={busy || !steerSupported}
          label={m.chat_queue_switchToSteer()}
          title={m.chat_queue_switchToSteer()}
          onMouseDown={(event) => event.preventDefault()}
          onClick={() => commit(true)}
        >
          <CornerDownLeft size={14} strokeWidth={1.7} aria-hidden="true" />
        </IconButton>
      )}

      <IconButton
        size="sm"
        quiet
        disabled={busy}
        label={m.chat_queue_remove()}
        title={m.chat_queue_remove()}
        onMouseDown={(event) => event.preventDefault()}
        onClick={() => onRemove(item)}
      >
        <Trash2 size={14} strokeWidth={1.7} aria-hidden="true" />
      </IconButton>
    </div>
  )
}

export function ComposerQueueBar({
  botId,
  sessionId,
  active = false,
  teamId,
  className,
}: ComposerQueueBarProps) {
  const m = useMessages()
  const normalizedSessionId = sessionId?.trim() || null
  const queueVersion = useChatRuntimeStore((state) =>
    normalizedSessionId ? (state.queueVersionBySession[normalizedSessionId] ?? 0) : 0,
  )

  const api = createQueueApi(teamId)
  const queue = useSessionFollowUpQueue({
    botId,
    sessionId: normalizedSessionId,
    active,
    changeSignal: queueVersion,
    api,
  })

  const drag = useQueueDrag(queue.items)
  if (!normalizedSessionId || (!queue.hasItems && !queue.loadFailed)) return null

  function reorderHandle(item: EditableFollowUpQueueItem, index: number) {
    const adjacent = (offset: number) => queue.items[index + offset]?.queueKind === item.queueKind
    if (!adjacent(-1) && !adjacent(1)) return null

    function move(to: number) {
      if (queue.busyIds.size || index === to || queue.items[to]?.queueKind !== item.queueKind) return
      void queue.reorder(index, to).catch((error) => toastApiError(error, m.common_saveFailed()))
    }

    return (
      <IconButton
        size="xs"
        quiet
        label={m.chat_queue_reorder()}
        aria-keyshortcuts="ArrowUp ArrowDown"
        disabled={queue.busyIds.size > 0}
        focusableWhenDisabled
        data-no-pager-drag
        data-base-ui-swipe-ignore
        className="touch-none cursor-grab active:cursor-grabbing max-md:order-first"
        onPointerDown={(event) => drag.startDrag(event, index, move)}
        onKeyDown={(event) => {
          if (event.key !== 'ArrowUp' && event.key !== 'ArrowDown') return
          event.preventDefault()
          event.stopPropagation()
          move(index + (event.key === 'ArrowUp' ? -1 : 1))
        }}
      >
        <GripVertical size={14} aria-hidden="true" />
      </IconButton>
    )
  }

  function handleSave(item: EditableFollowUpQueueItem, nextText: string) {
    void queue.update({ ...item, text: nextText }).catch((error) => {
      toastApiError(error, m.common_saveFailed())
    })
  }

  function handlePromote(item: EditableFollowUpQueueItem, nextText: string) {
    void queue.promote(item, nextText).catch((error) => {
      toastApiError(error, m.chat_queue_steerFailed())
    })
  }

  function handleRemove(item: EditableFollowUpQueueItem) {
    void queue.remove(item).catch((error) => {
      toastApiError(error, m.common_saveFailed())
    })
  }

  const list = (
    <section
      role="region"
      aria-label={m.chat_queue_followUp()}
      data-session-follow-up-queue
      className={cn(
        'flex min-w-0 shrink-0 flex-col gap-1 md:max-h-[min(10rem,25cqh)] md:overflow-y-auto md:overscroll-contain',
        'max-md:[&_[data-queue-item]_button]:size-(--phone-hit-target)',
        className,
      )}
    >
      {queue.loadFailed && (
        <div role="alert" className="flex items-center justify-between gap-2 px-2 text-sm text-ink-2">
          <span>{m.chat_queue_followUp()}: {m.common_loadFailed()}</span>
          <Button size="xs" variant="secondary" className="max-md:h-(--phone-hit-target)" onClick={queue.retry}>
            {m.common_retry()}
          </Button>
        </div>
      )}
      {queue.items.map((item, index) => (
        <QueueItemRow
          key={`${item.queueKind}:${item.item_id}`}
          item={item}
          handle={reorderHandle(item, index)}
          dragging={drag.dragging === index}
          offset={drag.offsetFor(index)}
          busy={Boolean(item.item_id && queue.busyIds.has(item.item_id))}
          steerSupported={queue.steerSupported}
          onSave={handleSave}
          onPromote={handlePromote}
          onRemove={handleRemove}
        />
      ))}
    </section>
  )

  if (!queue.hasItems) return <div className={cn(composerSurfaceClass(true), 'mb-3 p-3 max-md:mb-1.5 max-md:p-1')}>{list}</div>
  return (
    <QueuePreview items={queue.items} loadFailed={queue.loadFailed}>
      {list}
    </QueuePreview>
  )
}

function QueuePreview({ items, loadFailed, children }: {
  readonly items: readonly EditableFollowUpQueueItem[]
  readonly loadFailed: boolean
  readonly children: ReactNode
}) {
  const m = useMessages()
  const isMobile = useIsMobileViewport()
  const [open, setOpen] = useState(false)
  // Keep an open editor mounted across rotation until the user dismisses it.
  if (!isMobile && !open) {
    return (
      <div className={cn(composerSurfaceClass(true), 'mb-3 px-2 pb-2')}>
        <p className="flex h-10 items-center px-3 text-[13px] text-ink-3 dark:text-ink-2">
          {m.chat_queue_count({ count: items.length })}
        </p>
        {children}
      </div>
    )
  }

  const steers = items.filter(item => item.queueKind === 'steer').length
  const followUps = items.length - steers
  const title = [
    steers && `${m.chat_queue_steer()} ${steers}`,
    followUps && `${m.chat_queue_followUp()} ${followUps}`,
  ].filter(Boolean).join(', ')

  return (
    <>
      <button
        {...touchFeedback}
        type="button"
        aria-haspopup="dialog"
        aria-expanded={open}
        onClick={() => setOpen(true)}
        className="mb-1.5 flex min-h-(--phone-hit-target) w-full items-center gap-2 rounded-2xl border border-composer-border bg-composer px-3 text-[13px] text-ink-2"
      >
        <span className="max-w-full truncate font-medium">{title}</span>
        <span className={cn('flex-1 truncate text-left text-ink-3', loadFailed && 'text-danger')}>
          {loadFailed ? m.common_loadFailed() : items[0]?.text}
        </span>
        <ChevronUp size={14} className="shrink-0" aria-hidden="true" />
      </button>
      <BottomSheet
        open={open}
        onOpenChange={setOpen}
        title={title}
        contentClassName="px-2 pb-2"
        headerAction={
          <Button variant="ghost" className="h-(--phone-hit-target)" onClick={() => setOpen(false)}>
            {m.v15_avatar_done()}
          </Button>
        }
      >
        {children}
      </BottomSheet>
    </>
  )
}
