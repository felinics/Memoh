import { Check, Copy } from 'lucide-react'
import { useEffect, useRef, type ReactNode } from 'react'
import { cn } from './cn'
import { IconButton } from './IconButton'
import { ScrollArea } from './ScrollArea'
import { useUiLabels } from './ui-labels'
import { useCopyFeedback } from './useCopyFeedback'

export interface CopyFieldProps {
  readonly value: string
  readonly displayValue?: ReactNode
  readonly mono?: boolean
  readonly copyLabel?: string
  readonly copiedLabel?: string
  readonly onCopy?: (value: string) => void
  readonly leading?: ReactNode
  readonly className?: string
}

/**
 * Compact single-line framed read-only value with integrated one-click copy
 * feedback (`/link <code>`, TOTP secret, webhook callback URL).
 * For borderless inline IDs, use `InlineCopyText`.
 */
export function CopyField({
  value,
  displayValue,
  mono = true,
  copyLabel,
  copiedLabel,
  onCopy,
  leading,
  className,
}: CopyFieldProps) {
  const labels = useUiLabels()
  const { copied, copy } = useCopyFeedback(1500)
  const effectiveCopyLabel = copyLabel ?? labels.copy
  const effectiveCopiedLabel = copiedLabel ?? labels.copied

  async function handleCopy() {
    if (!value) return
    const ok = await copy(value)
    if (ok) {
      onCopy?.(value)
    }
  }

  return (
    <div
      data-slot="copy-field"
      className={cn(
        'flex h-9 min-w-0 items-center gap-2 rounded-control border border-control-border bg-control pr-1.5 pl-3 text-[13px] text-ink',
        className,
      )}
    >
      {leading && <span className="flex shrink-0 items-center text-ink-3">{leading}</span>}
      <span
        title={value}
        className={cn(
          'min-w-0 flex-1 truncate select-all',
          mono && 'font-mono text-[12.5px]',
        )}
      >
        {displayValue ?? value}
      </span>
      <IconButton
        label={copied ? effectiveCopiedLabel : effectiveCopyLabel}
        size="xs"
        quiet={!copied}
        disabled={!value}
        onClick={() => {
          void handleCopy()
        }}
      >
        {copied ? (
          <Check size={13.5} strokeWidth={1.85} className="text-status-ok" aria-hidden="true" />
        ) : (
          <Copy size={13.5} strokeWidth={1.65} aria-hidden="true" />
        )}
      </IconButton>
    </div>
  )
}

export interface CodePanelProps {
  readonly code: string
  readonly title?: ReactNode
  readonly wrap?: boolean
  readonly copyable?: boolean
  readonly copyLabel?: string
  readonly copiedLabel?: string
  readonly onCopy?: (code: string) => void
  readonly maxHeight?: string
  readonly className?: string
  readonly codeClassName?: string
}

/**
 * Multi-line monospace code/command block with optional header and one-click copy.
 */
export function CodePanel({
  code,
  title,
  wrap = true,
  copyable = true,
  copyLabel,
  copiedLabel,
  onCopy,
  maxHeight,
  className,
  codeClassName,
}: CodePanelProps) {
  const labels = useUiLabels()
  const { copied, copy } = useCopyFeedback(1500)
  const effectiveCopyLabel = copyLabel ?? labels.copy
  const effectiveCopiedLabel = copiedLabel ?? labels.copied

  async function handleCopy() {
    const ok = await copy(code)
    if (ok) {
      onCopy?.(code)
    }
  }

  return (
    <div
      data-slot="code-panel"
      className={cn(
        'relative overflow-hidden rounded-inset border border-inset-border bg-code text-ink',
        className,
      )}
    >
      {title && (
        <div className="flex items-center justify-between gap-2 border-b border-line px-3 py-1.5 text-[12px] text-ink-3">
          <span className="truncate font-medium">{title}</span>
          {copyable && (
            <button
              type="button"
              disabled={!code}
              onClick={() => {
                void handleCopy()
              }}
              className="inline-flex shrink-0 items-center gap-1 rounded-md px-1.5 py-0.5 text-[12px] text-ink-2 outline-none hover:bg-hover hover:text-ink focus-visible:bg-hover disabled:pointer-events-none disabled:opacity-40"
            >
              {copied ? (
                <Check size={12.5} strokeWidth={1.85} className="text-status-ok" aria-hidden="true" />
              ) : (
                <Copy size={12.5} strokeWidth={1.65} aria-hidden="true" />
              )}
              <span>{copied ? effectiveCopiedLabel : effectiveCopyLabel}</span>
            </button>
          )}
        </div>
      )}

      {!title && copyable && (
        <div className="absolute top-2 right-2.5 z-10">
          <IconButton
            label={copied ? effectiveCopiedLabel : effectiveCopyLabel}
            size="xs"
            disabled={!code}
            className="bg-surface/90 backdrop-blur-xs"
            onClick={() => {
              void handleCopy()
            }}
          >
            {copied ? (
              <Check size={13.5} strokeWidth={1.85} className="text-status-ok" aria-hidden="true" />
            ) : (
              <Copy size={13.5} strokeWidth={1.65} aria-hidden="true" />
            )}
          </IconButton>
        </div>
      )}

      <ScrollArea orientation={wrap ? 'vertical' : 'both'} viewportClassName={maxHeight}>
        <pre
          className={cn(
            'm-0 px-3.5 py-3 font-mono text-[12.5px] leading-relaxed text-ink select-text',
            wrap ? 'break-normal [overflow-wrap:anywhere] whitespace-pre-wrap' : 'whitespace-pre',
            !title && copyable && 'pr-12',
            codeClassName,
          )}
        >
          <code>{code}</code>
        </pre>
      </ScrollArea>
    </div>
  )
}

export interface LogStreamLine {
  readonly id?: string | number
  readonly text: string
  readonly stream?: 'stdout' | 'stderr' | 'info' | 'system'
  readonly timestamp?: string
}

export interface LogStreamPanelProps {
  readonly lines: readonly LogStreamLine[]
  readonly title?: ReactNode
  readonly emptyText?: ReactNode
  readonly copyable?: boolean
  readonly copyLabel?: string
  readonly copiedLabel?: string
  /** Stick to bottom as new lines arrive unless the user has scrolled up. Defaults to `true`. */
  readonly autoScroll?: boolean
  readonly maxHeight?: string
  readonly className?: string
}

const STICK_THRESHOLD_PX = 24

function lineToneClass(stream: LogStreamLine['stream']): string {
  switch (stream) {
    case 'stderr':
      return 'text-danger'
    case 'info':
    case 'system':
      return 'text-ink-3'
    default:
      return 'text-ink'
  }
}

/**
 * Streaming monospace log viewer supporting stdout/stderr differentiation, one-click copy,
 * and smart stick-to-bottom scrolling that yields immediately when the user scrolls up.
 */
export function LogStreamPanel({
  lines,
  title,
  emptyText,
  copyable = true,
  copyLabel,
  copiedLabel,
  autoScroll = true,
  maxHeight = 'max-h-72',
  className,
}: LogStreamPanelProps) {
  const labels = useUiLabels()
  const { copied, copy } = useCopyFeedback(1500)
  const viewportRef = useRef<HTMLDivElement>(null)
  const stickToBottomRef = useRef(true)

  const effectiveCopyLabel = copyLabel ?? labels.copy
  const effectiveCopiedLabel = copiedLabel ?? labels.copied

  function handleScroll() {
    const el = viewportRef.current
    if (!el) return
    const distanceFromBottom = el.scrollHeight - el.scrollTop - el.clientHeight
    stickToBottomRef.current = distanceFromBottom <= STICK_THRESHOLD_PX
  }

  useEffect(() => {
    if (!autoScroll || !stickToBottomRef.current || lines.length === 0) return
    const el = viewportRef.current
    if (!el) return
    el.scrollTop = el.scrollHeight
  }, [autoScroll, lines])

  async function handleCopy() {
    const text = lines.map((line) => line.text).join('\n')
    await copy(text)
  }

  return (
    <div
      data-slot="log-stream-panel"
      className={cn(
        'relative overflow-hidden rounded-inset border border-inset-border bg-code text-ink',
        className,
      )}
    >
      {(title || copyable) && (
        <div className="flex items-center justify-between gap-2 border-b border-line px-3 py-1.5 text-[12px] text-ink-3">
          <span className="truncate font-medium">{title ?? ''}</span>
          {copyable && (
            <button
              type="button"
              disabled={lines.length === 0}
              onClick={() => {
                void handleCopy()
              }}
              className="inline-flex shrink-0 items-center gap-1 rounded-md px-1.5 py-0.5 text-[12px] text-ink-2 outline-none hover:bg-hover hover:text-ink focus-visible:bg-hover disabled:pointer-events-none disabled:opacity-40"
            >
              {copied ? (
                <Check size={12.5} strokeWidth={1.85} className="text-status-ok" aria-hidden="true" />
              ) : (
                <Copy size={12.5} strokeWidth={1.65} aria-hidden="true" />
              )}
              <span>{copied ? effectiveCopiedLabel : effectiveCopyLabel}</span>
            </button>
          )}
        </div>
      )}

      <ScrollArea
        viewportRef={viewportRef}
        onScroll={handleScroll}
        viewportClassName={cn(
          'px-3.5 py-2.5 font-mono text-[12px] leading-relaxed select-text',
          maxHeight,
        )}
      >
        {lines.length === 0 ? (
          <div className="py-4 text-center font-sans text-[12.5px] text-ink-3">
            {emptyText ?? ''}
          </div>
        ) : (
          lines.map((line, idx) => (
            <div
              key={line.id ?? idx}
              data-stream={line.stream ?? 'stdout'}
              className={cn('break-words whitespace-pre-wrap', lineToneClass(line.stream))}
            >
              {line.timestamp && (
                <span className="mr-2 text-ink-3 tabular-nums">{line.timestamp}</span>
              )}
              {line.text}
            </div>
          ))
        )}
      </ScrollArea>
    </div>
  )
}
