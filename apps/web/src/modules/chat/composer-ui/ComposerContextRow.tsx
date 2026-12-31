import { useState } from 'react'
import { Popover, PopoverContent, PopoverTrigger, cn, touchFeedback } from '@memohai/ui'
import { useMessages } from '@/infra/i18n'
import { computeContextMetrics } from '../context-inspector/context-metrics'
import { formatCompactTokens, mapContextUsageToInput, resolveCategoryLabel } from '../context-inspector/context-usage'

export function ConversationUsageRing({ contextWindow, usedTokens }: { contextWindow: number; usedTokens: number }) {
  const m = useMessages()
  const [popoverOpen, setPopoverOpen] = useState(false)
  const metrics = computeContextMetrics(mapContextUsageToInput({ context_window: contextWindow, used_tokens: usedTokens }))
  if (metrics.contextWindow <= 0 && metrics.usedTokens <= 0) return null

  const percent = Math.round(metrics.utilizationRatio * 100)
  const formattedUsed = formatCompactTokens(metrics.usedTokens)
  const hasWindow = metrics.contextWindow > 0
  const usageTitle = hasWindow ? m.chat_contextUsedPercent({ percent }) : m.models_contextWindow()
  const tokenCount = hasWindow
    ? m.chat_contextUsedTokens({ used: formattedUsed, window: formatCompactTokens(metrics.contextWindow) })
    : m.chat_contextTokenCount({ used: formattedUsed })
  const radius = 6.5
  const circumference = 2 * Math.PI * radius
  const dashOffset = circumference * (1 - metrics.utilizationRatio)
  const pressureToneClass = metrics.pressure === 'critical'
    ? 'text-danger' : metrics.pressure === 'warning' ? 'text-status-warning' : 'text-ink-2'

  return (
    <Popover open={popoverOpen} onOpenChange={setPopoverOpen}>
      <PopoverTrigger
        render={
          <button
            {...touchFeedback}
            type="button"
            aria-label={hasWindow ? m.chat_sessionInfoRingAriaUsage({ percent }) : m.chat_sessionInfoRingAria()}
            data-composer-ring
            title={usageTitle}
            className={cn(
              'mt-1 ml-auto flex h-8 shrink-0 items-center justify-center gap-1 rounded-full text-ink-2 max-md:mt-0 max-md:h-(--phone-hit-target) max-md:min-w-(--phone-hit-target) outline-none transition-colors hover:bg-hover-soft focus-visible:ring-2 focus-visible:ring-accent',
              hasWindow ? 'px-2.5' : 'w-8 max-md:w-10',
              popoverOpen && 'bg-hover-soft',
            )}
          />
        }
      >
        <svg viewBox="0 0 18 18" className="size-[17px] -rotate-90" aria-hidden="true">
          <circle cx="9" cy="9" r={radius} fill="none" stroke="currentColor" strokeWidth="2" className="text-line-strong" />
          <circle
            cx="9" cy="9" r={radius} fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round"
            strokeDasharray={circumference}
            strokeDashoffset={dashOffset}
            className={cn('transition-[stroke-dashoffset] duration-200', pressureToneClass)}
          />
        </svg>
        {hasWindow && <span className={cn('text-[12px] leading-none tabular-nums', pressureToneClass)}>{percent}%</span>}
      </PopoverTrigger>
      <PopoverContent
        side="top"
        align="end"
        sideOffset={8}
        width="w-[304px] max-w-[calc(100vw-24px)]"
        className="max-h-[var(--available-height)] overflow-y-auto"
      >
        <div className="space-y-3 px-2.5 pt-2.5 pb-2 tabular-nums">
          <div className="flex flex-wrap items-baseline justify-between gap-x-2 gap-y-0.5">
            <span className="text-[14px] leading-5 font-medium text-ink">{usageTitle}</span>
            <span className="text-[12.5px] leading-5 whitespace-nowrap text-ink-2">{tokenCount}</span>
          </div>
          {hasWindow && (
            <div aria-hidden="true" className="h-1.5 overflow-hidden rounded-full bg-ink/10">
              <div
                className={cn('h-full rounded-full bg-current', metrics.pressure === 'normal' ? 'text-ink/85' : pressureToneClass)}
                style={{ width: `${metrics.utilizationRatio * 100}%` }}
              />
            </div>
          )}
          {metrics.segments.length > 0 && (
            <dl className="space-y-1.5 text-[13px] leading-5">
              {metrics.segments.map(segment => (
                <div key={segment.key} className="flex items-baseline justify-between gap-3">
                  <dt className="text-ink-2">{resolveCategoryLabel(segment.key, m)}</dt>
                  <dd className="text-ink">{formatCompactTokens(segment.tokens)}</dd>
                </div>
              ))}
            </dl>
          )}
        </div>
      </PopoverContent>
    </Popover>
  )
}
