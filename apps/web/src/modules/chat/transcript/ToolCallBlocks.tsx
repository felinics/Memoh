import type { ThinkingBlock, ToolCallBlock } from '@memohai/core/chat-engine'
import { ChevronRight } from 'lucide-react'
import { memo, useState, useSyncExternalStore, type ReactNode } from 'react'
import { Collapse, cn } from '@memohai/ui'
import { useMessages } from '@/infra/i18n'
import { ChatCodeBlock } from '@/shared/markdown'
import {
  getCollapseOpen,
  groupCollapseKey,
  reasoningCollapseKey,
  setCollapseOpen,
  toolCollapseKey,
} from './process-collapse'
import {
  getReasoningDurationMs,
  subscribeReasoningTiming,
} from './reasoning-timing'
import { summarizeTools, toolViews, type ToolView } from './tool-view'

export type ProcessBlock = ToolCallBlock | ThinkingBlock

function ExpandChevron({ open, className }: { readonly open: boolean; readonly className?: string }) {
  return (
    <ChevronRight
      size={14}
      strokeWidth={1.65}
      className={cn(
        'shrink-0 transition-[transform,opacity] duration-[280ms] ease-[var(--ease-out)] group-hover:opacity-100',
        open ? 'rotate-90 opacity-100' : 'opacity-40',
        className,
      )}
      aria-hidden="true"
    />
  )
}

function ToolHeaderRow({
  open,
  onToggle,
  children,
}: {
  readonly open: boolean
  readonly onToggle: () => void
  readonly children: ReactNode
}) {
  return (
    <button
      type="button"
      aria-expanded={open}
      onClick={onToggle}
      className="tool-header-row group flex w-full items-center gap-1.5 py-px text-left text-cop-title outline-none transition-colors duration-150 select-none hover:text-ink focus-visible:text-ink"
    >
      {children}
    </button>
  )
}

// The status colors are tuned for icons. Mixing in the text color makes them readable as small text.
function DiffCounts({ added, removed }: { readonly added: number; readonly removed: number }) {
  if (added === 0 && removed === 0) return null
  return (
    <span className="shrink-0 space-x-1 font-mono text-[12.5px] tabular-nums">
      {added > 0 && <span className="text-[color-mix(in_srgb,var(--status-ok)_70%,var(--ink))]">+{added}</span>}
      {removed > 0 && <span className="text-[color-mix(in_srgb,var(--danger)_80%,var(--ink))]">-{removed}</span>}
    </span>
  )
}

type ToolHeader = Pick<ToolView, 'title' | 'added' | 'removed'> & { readonly path?: string }

function ToolLabel({ header, shimmer }: { readonly header: ToolHeader; readonly shimmer: boolean }) {
  return (
    <>
      <span title={header.path || undefined} className={cn('min-w-0 truncate', shimmer && 'tool-shimmer-text')}>{header.title}</span>
      <DiffCounts added={header.added} removed={header.removed} />
    </>
  )
}

export interface ToolCallInlineProps {
  readonly block: ToolCallBlock
  readonly messageId?: string
}

export function ToolCallInline({ block, messageId = '' }: ToolCallInlineProps) {
  const key = toolCollapseKey(messageId, block)
  return toolViews(block).map((view, index) => (
    <ToolRow key={index} view={view} done={block.done} collapseKey={key && `${key}/${index}`} />
  ))
}

function ToolRow({ view, done, collapseKey }: {
  readonly view: ToolView
  readonly done: boolean
  readonly collapseKey: string
}) {
  const [open, setOpen] = useState(() => getCollapseOpen(collapseKey) ?? false)
  const [prevCollapseKey, setPrevCollapseKey] = useState(collapseKey)
  if (collapseKey !== prevCollapseKey) {
    setPrevCollapseKey(collapseKey)
    setOpen(getCollapseOpen(collapseKey) ?? false)
  }

  function handleToggle() {
    setCollapseOpen(collapseKey, !open)
    setOpen(!open)
  }

  const expandable = Boolean(view.input || view.output)
  const label = <ToolLabel header={view} shimmer={!done} />

  return (
    <div className="text-[0.9375rem] font-[400]">
      {expandable ? (
        <ToolHeaderRow open={open} onToggle={handleToggle}>
          {label}
          <ExpandChevron open={open} className="ml-0.5" />
        </ToolHeaderRow>
      ) : (
        <div className="flex w-full items-center gap-1.5 py-px text-cop-title select-none">{label}</div>
      )}
      {expandable && (
        <Collapse open={open} unmountOnClose>
          <ChatCodeBlock
            code={view.input}
            language={view.language}
            lineKinds={view.lineKinds}
            output={view.output}
            className="my-1 rounded-md border-0"
          />
        </Collapse>
      )}
    </div>
  )
}

export interface ToolCallGroupProps {
  readonly blocks: readonly ProcessBlock[]
  readonly messageId?: string
  readonly active?: boolean
}

// Isolated via React.memo because ChatTranscriptScopedBody opts out of React Compiler (useVirtualizer).
export const ToolCallGroup = memo(function ToolCallGroup({
  blocks,
  messageId = '',
  active = false,
}: ToolCallGroupProps) {
  const m = useMessages()
  const collapseKey = groupCollapseKey(messageId, blocks)
  const [open, setOpen] = useState(() => getCollapseOpen(collapseKey) ?? false)
  const [prevCollapseKey, setPrevCollapseKey] = useState(collapseKey)
  if (collapseKey !== prevCollapseKey) {
    setPrevCollapseKey(collapseKey)
    setOpen(getCollapseOpen(collapseKey) ?? false)
  }

  function handleToggle() {
    setOpen((prev) => {
      const next = !prev
      setCollapseOpen(collapseKey, next)
      return next
    })
  }

  const current = blocks.at(-1)
  if (!current) return null

  if (blocks.length === 1) {
    return current.type === 'reasoning'
      ? <ReasoningBlock block={current} messageId={messageId} active={active} />
      : <ToolCallInline block={current} messageId={messageId} />
  }

  const tools = blocks.filter((block): block is ToolCallBlock => block.type === 'tool')
  const shimmer = active || tools.some((tool) => !tool.done)
  const thinking = active ? m.chat_thinkingInProgress() : m.chat_process_thought()
  const views = tools.flatMap(toolViews)
  const header: ToolHeader = views.length === 1 ? views[0]! : {
    title: views.length === 0 ? thinking : summarizeTools(tools, m),
    added: views.reduce((total, view) => total + view.added, 0),
    removed: views.reduce((total, view) => total + view.removed, 0),
  }
  const ticker = current.type === 'reasoning' ? m.chat_thinkingInProgress() : toolViews(current).at(-1)!.title

  return (
    <div className="text-[0.9375rem] font-[400]">
      <ToolHeaderRow open={open} onToggle={handleToggle}>
        <ToolLabel header={header} shimmer={shimmer} />
        <ExpandChevron open={open} className="ml-0.5" />
      </ToolHeaderRow>

      <div className="grid min-w-0">
        <Collapse
          open={active && !open && ticker !== header.title}
          unmountOnClose
          className="min-w-0 self-start [grid-area:1/1]"
        >
          <div className="now-line pointer-events-none relative mt-1 h-[1lh] overflow-hidden pl-px text-cop-title">
            <div key={`${current.type}-${current.id}`} className="now-roll-enter truncate">
              {ticker}
            </div>
          </div>
        </Collapse>

        <Collapse open={open} unmountOnClose className="min-w-0 self-start [grid-area:1/1]">
          <div className="mt-1 space-y-1">
            {blocks.map((block, index) =>
              block.type === 'tool' ? (
                <ToolCallInline
                  key={block.toolCallId || `tool-${block.id}-${index}`}
                  block={block}
                  messageId={messageId}
                />
              ) : (
                <ReasoningBlock
                  key={`reasoning-${block.id}-${index}`}
                  block={block}
                  messageId={messageId}
                  active={active && index === blocks.length - 1}
                />
              ),
            )}
          </div>
        </Collapse>
      </div>
    </div>
  )
})

export interface ReasoningBlockProps {
  readonly block: ThinkingBlock
  readonly messageId?: string
  readonly active?: boolean
}

export function ReasoningBlock({
  block,
  messageId = '',
  active = false,
}: ReasoningBlockProps) {
  const m = useMessages()
  const collapseKey = reasoningCollapseKey(messageId, block)
  const [open, setOpen] = useState(() => getCollapseOpen(collapseKey) ?? false)
  const [prevCollapseKey, setPrevCollapseKey] = useState(collapseKey)
  if (collapseKey !== prevCollapseKey) {
    setPrevCollapseKey(collapseKey)
    setOpen(getCollapseOpen(collapseKey) ?? false)
  }

  const measuredDurationMs = useSyncExternalStore(
    (listener) => subscribeReasoningTiming(messageId, block, listener),
    () => getReasoningDurationMs(messageId, block),
    () => 0,
  )
  const persistedDurationMs = block.reasoning_timing?.duration_ms
  const durationMs =
    typeof persistedDurationMs === 'number' && Number.isFinite(persistedDurationMs) && persistedDurationMs >= 0
      ? persistedDurationMs
      : measuredDurationMs

  const label = active
    ? m.chat_thinkingInProgress()
    : durationMs >= 1000
      ? m.chat_process_thoughtSeconds({ seconds: Math.max(1, Math.round(durationMs / 1000)) })
      : m.chat_process_thoughtBriefly()

  const bodyText = typeof block.content === 'string' ? block.content.trim() : ''
  const hasContent = bodyText.length > 0

  function handleToggle() {
    if (!hasContent) return
    setOpen((prev) => {
      const next = !prev
      setCollapseOpen(collapseKey, next)
      return next
    })
  }

  return (
    <div className="text-[0.9375rem] font-[400]">
      {hasContent ? (
        <ToolHeaderRow open={open} onToggle={handleToggle}>
          <span className={cn('min-w-0 truncate', active && 'tool-shimmer-text')}>{label}</span>
          <ExpandChevron open={open} className="ml-0.5" />
        </ToolHeaderRow>
      ) : (
        <div className="flex items-center gap-1.5 py-px text-cop-title select-none">
          <span className={cn('min-w-0 truncate', active && 'tool-shimmer-text')}>{label}</span>
        </div>
      )}
      {hasContent && (
        <Collapse open={open} unmountOnClose>
          <div
            className="mt-1.5 border-l border-line-strong pl-3 text-[13.5px] leading-relaxed whitespace-pre-wrap text-ink-3 select-text"
          >
            {bodyText}
          </div>
        </Collapse>
      )}
    </div>
  )
}
