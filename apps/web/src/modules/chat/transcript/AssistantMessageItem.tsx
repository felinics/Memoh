import type {
  ChatAssistantTurn,
  ContentBlock,
  ErrorBlock,
} from '@memohai/core/chat-engine'
import { Check, CircleAlert, Copy, Ellipsis } from 'lucide-react'
import { memo, useEffect, useLayoutEffect, useState } from 'react'
import {
  Button,
  CalloutBanner,
  Collapse,
  IconButton,
  ActionMenu,
  type MenuAction,
  cn,
  prefersReducedMotion,
  useCopyFeedback,
} from '@memohai/ui'
import { useMessages } from '@/infra/i18n'
import { formatTurnTimestamp } from './format-time'
import { MarkdownContent } from './MarkdownContent'
import { finalizeReasoning, markReasoningSeen } from './reasoning-timing'
import { ToolCallGroup, type ProcessBlock } from './ToolCallBlocks'

type GroupedAssistantItem =
  | {
      readonly kind: 'process'
      readonly key: string
      readonly blocks: readonly ProcessBlock[]
      readonly lastBlockIndex: number
    }
  | {
      readonly kind: 'block'
      readonly key: string
      readonly block: Exclude<ContentBlock, ProcessBlock>
      readonly blockIndex: number
    }

function isVisibleAssistantBlock(block: ContentBlock): boolean {
  if (block.type === 'tool' || block.type === 'reasoning') return true
  return block.content.length > 0
}

function groupAssistantBlocks(blocks: readonly ContentBlock[]): GroupedAssistantItem[] {
  const result: GroupedAssistantItem[] = []
  let activeRun: {
    readonly key: string
    readonly blocks: ProcessBlock[]
    lastBlockIndex: number
  } | null = null

  for (let index = 0; index < blocks.length; index += 1) {
    const block = blocks[index]
    if (!block || !isVisibleAssistantBlock(block)) continue

    if (block.type === 'tool' || block.type === 'reasoning') {
      if (!activeRun) {
        const firstKey = block.type === 'tool'
          ? (block.toolCallId || `t-${block.id}`)
          : `r-${block.id}`
        activeRun = {
          key: `process-${firstKey}`,
          blocks: [block],
          lastBlockIndex: index,
        }
        result.push({
          kind: 'process',
          key: activeRun.key,
          blocks: activeRun.blocks,
          lastBlockIndex: index,
        })
      } else {
        activeRun.blocks.push(block)
        activeRun.lastBlockIndex = index
        const currentGroup = result[result.length - 1]
        if (currentGroup?.kind === 'process') {
          result[result.length - 1] = {
            ...currentGroup,
            lastBlockIndex: index,
          }
        }
      }
      continue
    }

    activeRun = null
    result.push({
      kind: 'block',
      key: `${block.type}-${block.id}-${index}`,
      block,
      blockIndex: index,
    })
  }

  return result
}

function extractAssistantCopyText(turn: ChatAssistantTurn): string {
  return turn.messages
    .filter((block) => block.type === 'text' && block.content.trim().length > 0)
    .map((block) => (block.type === 'text' ? block.content : ''))
    .join('\n\n')
}

interface ErrorCalloutBlockProps {
  readonly block: ErrorBlock
  readonly reveal?: boolean
}

function ErrorCalloutBlock({ block, reveal = false }: ErrorCalloutBlockProps) {
  const m = useMessages()
  const { copied, copy } = useCopyFeedback(1500)
  const [unrolled, setUnrolled] = useState(() => !reveal || prefersReducedMotion())

  useEffect(() => {
    if (unrolled) return
    let raf2 = 0
    const raf1 = requestAnimationFrame(() => {
      raf2 = requestAnimationFrame(() => {
        setUnrolled(true)
      })
    })
    return () => {
      cancelAnimationFrame(raf1)
      if (raf2) cancelAnimationFrame(raf2)
    }
  }, [unrolled])

  const description = block.content

  return (
    <div
      className={cn(
        'grid transition-[grid-template-rows] duration-[400ms] ease-[cubic-bezier(0.16,1,0.3,1)] motion-reduce:transition-none',
        unrolled ? 'grid-rows-[1fr]' : 'grid-rows-[0fr]',
      )}
    >
      <div className="min-h-0 overflow-hidden">
        <div
          role="alert"
          className="w-full max-w-[480px] overflow-hidden rounded-2xl border border-card-border bg-surface px-5 py-4"
        >
          <div className="flex items-start gap-2 text-[15px] leading-[22px] tracking-[-0.01em]">
            <span className="flex h-[1lh] shrink-0 items-center text-danger">
              <CircleAlert size={18} strokeWidth={1.75} aria-hidden="true" />
            </span>
            <span className="min-w-0 font-semibold text-ink">{m.chat_errorActions_titles_default()}</span>
          </div>

          {description && (
            <p className="mt-1.5 text-[13.5px] leading-5 font-normal break-words whitespace-pre-wrap text-ink-2 select-text">
              {description}
            </p>
          )}

          <div className="mt-3.5 flex flex-wrap items-center justify-between gap-2">
            <div className="flex flex-wrap items-center gap-1.5">
              {description && (
                <Button
                  type="button"
                  size="sm"
                  variant="ghost"
                  onClick={() => {
                    void copy(description)
                  }}
                >
                  {copied ? m.chat_errorActions_copied() : m.chat_errorActions_copy()}
                </Button>
              )}
            </div>
          </div>
        </div>
      </div>
    </div>
  )
}

interface ReplyActionsProps {
  readonly historyActions?: MenuAction[]
  readonly copyText: string
  readonly timestamp: string
  readonly isLatest: boolean
  readonly isBusy: boolean
}

function ReplyActions({
  historyActions,
  copyText,
  timestamp,
  isLatest,
  isBusy,
}: ReplyActionsProps) {
  const m = useMessages()
  const { copied, copy } = useCopyFeedback(1200)
  const [menuOpen, setMenuOpen] = useState(false)

  function handleCopy() {
    if (!copyText) return
    void copy(copyText)
  }

  const formattedTime = formatTurnTimestamp(timestamp)
  const showMore = Boolean(formattedTime || historyActions?.length)
  const alwaysVisible = isLatest || menuOpen
  const actionButtonClass =
    'transition-[color,background-color] duration-150 max-md:size-(--phone-hit-target) md:active:scale-[0.92]'

  return (
    <Collapse open={!isBusy} className="-ml-1.5">
      <div
        data-reply-actions
        className={cn(
          'flex items-center gap-0.5 pt-1 transition-opacity duration-[180ms]',
          alwaysVisible
            ? 'opacity-100'
            : 'opacity-0 group-hover/turn:opacity-100 focus-within:opacity-100 [@media(hover:none)]:opacity-100',
        )}
      >
        {copyText && (
          <IconButton
            size="md"
            quiet
            className={actionButtonClass}
            label={copied ? m.chat_errorActions_copied() : m.chat_actions_copy()}
            onClick={handleCopy}
          >
            {copied ? (
              <Check size={15} strokeWidth={1.75} aria-hidden="true" />
            ) : (
              <Copy size={15} strokeWidth={1.65} aria-hidden="true" />
            )}
          </IconButton>
        )}

        {showMore && (
          <ActionMenu
            onOpenChange={setMenuOpen}
            trigger={
              <IconButton
                size="md"
                quiet
                active={menuOpen}
                className={actionButtonClass}
                label={m.chat_actions_more()}
                tipDisabled={menuOpen}
              >
                <Ellipsis size={16} strokeWidth={1.65} aria-hidden />
              </IconButton>
            }
            title={formattedTime || undefined}
            content={{ width: 'w-[200px]' }}
            items={historyActions ?? []}
          />
        )}
      </div>
    </Collapse>
  )
}

function WaitingStatusSlot({
  label,
  delayAfterSend,
}: {
  readonly label: string
  readonly delayAfterSend: boolean
}) {
  const [shouldDelay] = useState(() => delayAfterSend && !prefersReducedMotion())
  const [revealed, setRevealed] = useState(() => !shouldDelay)

  useEffect(() => {
    if (!shouldDelay || revealed) return
    const raf = requestAnimationFrame(() => {
      setRevealed(true)
    })
    return () => {
      cancelAnimationFrame(raf)
    }
  }, [shouldDelay, revealed])

  return (
    <div
      data-open={revealed ? 'true' : 'false'}
      data-after-user={shouldDelay ? 'true' : 'false'}
      className="chat-typing-slot"
    >
      <div>
        <div className="flex items-center gap-1.5 py-px pb-[0.85rem] text-[0.9375rem] text-cop-title select-none">
          <span className="tool-shimmer-text">{label}</span>
        </div>
      </div>
    </div>
  )
}

export interface AssistantMessageItemProps {
  readonly historyActions?: MenuAction[]
  readonly message: ChatAssistantTurn
  readonly isLatest?: boolean
  readonly isSessionStreaming?: boolean
}

// Isolated via React.memo because ChatTranscriptScopedBody opts out of React Compiler (useVirtualizer).
export const AssistantMessageItem = memo(function AssistantMessageItem({
  historyActions,
  message,
  isLatest = false,
  isSessionStreaming = false,
}: AssistantMessageItemProps) {
  const m = useMessages()
  const grouped = groupAssistantBlocks(message.messages)
  const lastVisibleIndex = message.messages.findLastIndex(isVisibleAssistantBlock)
  const hasRunningTools = message.messages.some((block) => block.type === 'tool' && !block.done)
  const isTurnBusy = message.streaming || hasRunningTools || (isLatest && isSessionStreaming)
  const copyText = extractAssistantCopyText(message)

  useLayoutEffect(() => {
    if (isTurnBusy) {
      message.messages.forEach((block, index) => {
        if (block.type !== 'reasoning') return
        markReasoningSeen(message.id, block)
        if (index < lastVisibleIndex) {
          finalizeReasoning(message.id, block)
        }
      })
    } else {
      message.messages.forEach((block) => {
        if (block.type === 'reasoning') {
          finalizeReasoning(message.id, block)
        }
      })
    }
  }, [isTurnBusy, lastVisibleIndex, message.id, message.messages])

  const hasVisibleContent = lastVisibleIndex >= 0
  const showWaitingStatus = !hasVisibleContent && isTurnBusy

  return (
    <div
      data-msg-row={message.id}
      className={cn(
        'group/turn flex min-w-0 flex-col',
        showWaitingStatus ? 'min-h-px' : 'pb-[0.85rem]',
      )}
    >
      <div className="flex min-w-0 flex-col gap-[0.85rem]">
        {showWaitingStatus && (
          <WaitingStatusSlot
            label={m.chat_process_starting()}
            delayAfterSend={message.__optimistic === true}
          />
        )}

        {grouped.map((item) => {
          if (item.kind === 'process') {
            return (
              <ToolCallGroup
                key={item.key}
                blocks={item.blocks}
                messageId={message.id}
                active={isTurnBusy && item.lastBlockIndex === lastVisibleIndex}
              />
            )
          }

          const { block, blockIndex } = item
          const isLastVisibleBlock = blockIndex === lastVisibleIndex

          switch (block.type) {
            case 'text':
              return (
                <MarkdownContent
                  key={item.key}
                  content={block.content}
                  isStreaming={isTurnBusy && isLastVisibleBlock}
                  allowTargets
                />
              )

            case 'error':
              return (
                <ErrorCalloutBlock
                  key={item.key}
                  block={block}
                  reveal={message.settled !== true && isLatest}
                />
              )

            case 'notice': {
              if (!block.content) return null
              return (
                <CalloutBanner
                  key={item.key}
                  tone="warning"
                  description={block.content}
                  className="select-text"
                />
              )
            }
          }
        })}
      </div>

      {(hasVisibleContent || !isTurnBusy) && (
        <ReplyActions
          historyActions={historyActions}
          copyText={copyText}
          timestamp={message.timestamp}
          isLatest={isLatest}
          isBusy={isTurnBusy}
        />
      )}
    </div>
  )
})
