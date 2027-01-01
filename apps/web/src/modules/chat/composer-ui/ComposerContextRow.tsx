import { useState } from 'react'
import { Popover, PopoverContent, PopoverTrigger, cn, touchFeedback } from '@memohai/ui'
import { useMessages } from '@/infra/i18n'

function formatCompactTokens(value: number): string {
  if (value >= 1_000_000) return `${(value / 1_000_000).toFixed(1).replace(/\.0$/, '')}M`
  if (value >= 1_000) return `${(value / 1_000).toFixed(1).replace(/\.0$/, '')}k`
  return String(value)
}

export function ConversationUsageRing({ contextWindow, usedTokens }: { contextWindow: number; usedTokens: number }) {
  const m = useMessages()
  const [popoverOpen, setPopoverOpen] = useState(false)
  const hasWindow = contextWindow > 0
  if (!hasWindow && usedTokens <= 0) return null

  const ratio = hasWindow ? Math.min(1, usedTokens / contextWindow) : 0
  const percent = Math.round(ratio * 100)
  const formattedUsed = formatCompactTokens(usedTokens)
  const usageTitle = hasWindow ? m.chat_contextUsedPercent({ percent }) : m.models_contextWindow()
  const tokenCount = hasWindow
    ? m.chat_contextUsedTokens({ used: formattedUsed, window: formatCompactTokens(contextWindow) })
    : m.chat_contextTokenCount({ used: formattedUsed })
  const radius = 6.5
  const circumference = 2 * Math.PI * radius
  const dashOffset = circumference * (1 - ratio)
  const pressureToneClass = ratio >= 0.9 ? 'text-danger' : ratio >= 0.75 ? 'text-status-warning' : 'text-ink-2'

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
                className={cn('h-full rounded-full bg-current', ratio < 0.75 ? 'text-ink/85' : pressureToneClass)}
                style={{ width: `${ratio * 100}%` }}
              />
            </div>
          )}
          {usedTokens > 0 && (
            <dl className="text-[13px] leading-5">
              <div className="flex items-baseline justify-between gap-3">
                <dt className="text-ink-2">{m.chat_contextGroup_conversation()}</dt>
                <dd className="text-ink">{formattedUsed}</dd>
              </div>
            </dl>
          )}
        </div>
      </PopoverContent>
    </Popover>
  )
}
