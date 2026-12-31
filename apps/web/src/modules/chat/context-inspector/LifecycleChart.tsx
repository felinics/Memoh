// Adapted from 1.0 context-lifecycle-dialog.vue (bd3fb57f1).
import { useLayoutEffect, useRef, useState, type ReactNode } from 'react'
import { Badge, cn } from '@memohai/ui'
import { useLocale, useMessages, type Messages } from '@/infra/i18n'
import { formatCalendarTime } from '@/shared/format'
import type { ContextLifecycleTurn } from './ContextLifecycleDialog'
import { contextCells, contextPressureToneClass, formatTokenCount, turnComposition } from './context-chart'

function resolveTurnStatusBadge(
  status: string | undefined,
  m: Messages,
): { readonly label: string; readonly variant: 'warning' | 'danger' | 'neutral' } | null {
  switch (status?.trim().toLowerCase()) {
    case 'fallback':
      return { label: m.chat_lifecycle_statusFallback(), variant: 'warning' }
    case 'failed_budget':
      return { label: m.chat_lifecycle_statusFailedBudget(), variant: 'danger' }
    case 'failed_provider':
      return { label: m.chat_lifecycle_statusFailedProvider(), variant: 'danger' }
    case 'aborted':
      return { label: m.chat_lifecycle_statusAborted(), variant: 'neutral' }
    default:
      return null
  }
}

function resolveDropReasonLabel(rawReason: string, m: Messages): string {
  switch (rawReason.trim().toLowerCase()) {
    case 'history_budget':
      return m.chat_lifecycle_reasonHistoryBudget()
    case 'system_budget':
    case 'system_budget_marker':
      return m.chat_lifecycle_reasonSystemBudget()
    case 'protected_context_overflow':
    case 'protected_overflow':
      return m.chat_lifecycle_reasonProtectedOverflow()
    case 'summary_coverage':
      return m.chat_lifecycle_reasonSummaryCoverage()
    case 'budget':
      return m.chat_lifecycle_reasonBudget()
    default:
      return m.chat_lifecycle_reasonOther()
  }
}

function dayLabel(date: Date, locale: string) {
  const startOfDay = (d: Date) => new Date(d.getFullYear(), d.getMonth(), d.getDate()).getTime()
  const diff = Math.round((startOfDay(date) - startOfDay(new Date())) / 86_400_000)
  if (diff === 0 || diff === -1) {
    const day = new Intl.RelativeTimeFormat(locale, { numeric: 'auto' }).format(diff, 'day')
    return `${day.charAt(0).toUpperCase()}${day.slice(1)}`
  }
  return date.toLocaleDateString(locale, { month: 'short', day: 'numeric' })
}

export function rangeLabel(turns: ContextLifecycleTurn[], locale: string) {
  const first = turns[0]?.created_at
  const last = turns[turns.length - 1]?.created_at
  if (!first || !last) return ''
  const from = new Date(first)
  const to = new Date(last)
  if (!Number.isFinite(from.getTime()) || !Number.isFinite(to.getTime())) return ''
  if (from.toDateString() === to.toDateString()) {
    const time = (d: Date) => d.toLocaleTimeString(locale, { hour: 'numeric', minute: '2-digit' })
    return `${time(from)} ~ ${time(to)}`
  }
  return `${dayLabel(from, locale)} ~ ${dayLabel(to, locale)}`
}

export function LifecycleChart({ turns, pagination }: {
  turns: ContextLifecycleTurn[]
  pagination: ReactNode
}) {
  const m = useMessages()
  const { locale } = useLocale()
  const [selectedKey, setSelectedKey] = useState('')
  const strip = useRef<HTMLDivElement>(null)
  const [slots, setSlots] = useState(0)
  const labels = {
    instructions: m.chat_contextGroup_instructions(),
    tools: m.chat_contextGroup_tools(),
    conversation: m.chat_contextGroup_conversation(),
  }
  const rows = turns.map((turn, index) => {
    const { groups, tokens } = turnComposition(turn.snapshot)
    const window = turn.snapshot?.budget_plan?.window
    const used = formatTokenCount(tokens)
    return {
      key: turn.run_id || turn.assistant_message_id || turn.created_at || String(index),
      timeLabel: formatCalendarTime(turn.created_at, { locale, invalidFallback: '' }),
      tokensLabel: window && window > 0
        ? m.chat_infoContextTokensEstimate({ used, window: formatTokenCount(window) })
        : m.chat_infoContextTokensEstimateNoWindow({ used }),
      percent: window && window > 0 ? tokens / window * 100 : null,
      tokens, groups, turn,
    }
  })
  const selected = rows.find(row => row.key === selectedKey) ?? rows.at(-1)!
  const pageMaxTokens = Math.max(1, ...rows.map(row => row.tokens))

  useLayoutEffect(() => {
    const el = strip.current
    if (!el) return
    const observer = new ResizeObserver(([entry]) => {
      if (!entry) return
      // Match the strip's w-6 bars and gap-0.5 at the current root font scale.
      const rem = Number.parseFloat(getComputedStyle(document.documentElement).fontSize)
      setSlots(Math.floor((entry.contentRect.width / rem + 0.125) / 1.625))
    })
    observer.observe(el)
    return () => observer.disconnect()
  }, [])

  useLayoutEffect(() => {
    const el = strip.current
    if (!el) return
    const active = el.querySelector<HTMLElement>('[aria-pressed="true"]')
    if (active) el.scrollLeft = active.offsetLeft + active.offsetWidth - el.clientWidth
  }, [turns.length])

  const { turn, percent, groups, tokens, tokensLabel, timeLabel } = selected
  const status = resolveTurnStatusBadge(turn.status, m)
  const selection = turn.snapshot?.selection
  const dropped = selection?.dropped ?? 0
  const trimmed = selection?.trimmed ?? 0
  const droppedTokens = selection?.drop_reason_tokens
    ? Object.values(selection.drop_reason_tokens).reduce((sum, n) => sum + n, 0)
    : null
  return (
    <div className="flex min-w-0 flex-col gap-6 text-[12px] leading-4 text-ink-2 tabular-nums">
      <section className="flex min-w-0 flex-col gap-2">
        <div ref={strip} className="relative flex h-16 gap-0.5 overflow-x-auto">
          {rows.map(row => (
            <button
              key={row.key}
              type="button"
              className="flex h-full w-6 shrink-0 cursor-pointer flex-col-reverse overflow-hidden rounded-[3px] bg-ink/5 transition-opacity outline-none aria-[pressed=false]:opacity-50 aria-[pressed=false]:hover:opacity-100 aria-[pressed=false]:focus-visible:opacity-100 focus-visible:ring-2 focus-visible:ring-accent focus-visible:ring-inset motion-reduce:transition-none"
              aria-label={`${row.timeLabel}, ${row.tokensLabel}`}
              aria-pressed={row === selected}
              onClick={() => setSelectedKey(row.key)}
            >
              {row.groups.map(group => (
                <span
                  key={group.id}
                  className={cn('w-full shrink-0', group.colorClass)}
                  style={{ height: `${group.tokens / pageMaxTokens * 100}%` }}
                />
              ))}
            </button>
          ))}
          {Array.from({ length: Math.max(0, slots - rows.length) }, (_, index) => (
            <span key={index} aria-hidden="true" className="h-full w-6 shrink-0 rounded-[3px] bg-ink/5 opacity-50" />
          ))}
        </div>
        {pagination}
      </section>

      <section className="flex min-w-0 flex-col gap-4">
        <div className="flex min-w-0 flex-wrap items-baseline gap-x-2 gap-y-1">
          {percent != null && (
            <span className={cn('text-[14px] font-medium leading-5', contextPressureToneClass(percent, 'text'))}>
              {Math.round(percent)}%
            </span>
          )}
          <span>{tokensLabel}</span>
          <span className="ml-auto min-w-0 truncate max-sm:ml-0 max-sm:basis-full">
            {[timeLabel, turn.snapshot?.model].filter(Boolean).join(', ')}
          </span>
          {status && <Badge variant={status.variant} size="xs">{status.label}</Badge>}
        </div>
        {percent != null && (
          <div className="grid grid-cols-50 gap-0.5" aria-hidden="true">
            {contextCells(percent, groups).map((color, index) => (
              <span key={index} className={cn('aspect-square rounded-[3px] max-sm:rounded-[1px]', color)} />
            ))}
          </div>
        )}
        {groups.length > 0 && (
          <ul className="flex flex-wrap gap-x-6 gap-y-1">
            {groups.map(group => (
              <li key={group.id} className="flex items-center gap-2">
                <span className={cn('size-2 shrink-0 rounded-[3px]', group.colorClass)} />
                <span>{labels[group.id]}</span>
                <span className="text-ink">{formatTokenCount(group.tokens)}</span>
                <span>{Math.round(group.tokens / tokens * 100)}%</span>
              </li>
            ))}
          </ul>
        )}
        {(dropped > 0 || trimmed > 0) && (
          <div className="space-y-1">
            {dropped > 0 && (
              <p className="text-ink">{droppedTokens != null
                ? m.chat_lifecycle_leftOut({ n: dropped, tokens: formatTokenCount(droppedTokens) })
                : m.chat_lifecycle_leftOutCount({ n: dropped })}</p>
            )}
            {Object.entries(selection?.drop_reasons ?? {}).map(([reason, count]) => count > 0 && (
              <p key={reason}>{resolveDropReasonLabel(reason, m)} {count}</p>
            ))}
            {trimmed > 0 && <p>{m.chat_lifecycle_trimmed({ n: trimmed })}</p>}
          </div>
        )}
      </section>
    </div>
  )
}
