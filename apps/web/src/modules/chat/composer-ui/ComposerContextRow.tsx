import { useState } from 'react'
import type { RequestedSkillSelection } from '@memohai/core/chat-engine'
import { ChevronRight, Sparkles, X } from 'lucide-react'
import {
  Popover,
  PopoverContent,
  PopoverTrigger,
  cn,
  menuRowClass,
  touchFeedback,
} from '@memohai/ui'
import {
  useModelsQuery,
  useServerCapabilitiesQuery,
  useSessionStatusQuery,
} from '@/data'
import { useMessages } from '@/infra/i18n'
import {
  ContextLifecycleDialog,
  computeContextMetrics,
} from '../context-inspector'

import {
  formatCompactTokens, mapContextUsageToInput, readPositiveNumber, resolveCategoryLabel,
} from '../context-inspector/context-usage'

export interface ContextUsageRingProps {
  readonly botId: string
  readonly sessionId: string
  readonly modelId: string
  readonly teamId?: string
}

export function useComposerUsage({
  botId,
  sessionId,
  modelId,
  teamId,
}: ContextUsageRingProps) {
  const m = useMessages()
  const statusQuery = useSessionStatusQuery(botId, sessionId, { teamId })
  const modelsQuery = useModelsQuery({ teamId })
  const capabilitiesQuery = useServerCapabilitiesQuery({ teamId })

  const contextUsage = statusQuery.data?.context_usage
  if (!contextUsage) return null

  const chatModels = (modelsQuery.data ?? []).filter(
    (item) => item.type === 'chat' && item.enable !== false,
  )
  const resolvedModelRef =
    modelId
    || capabilitiesQuery.data?.defaultChatModel?.trim()
    || chatModels[0]?.id?.trim()
    || ''
  const matchedModel = resolvedModelRef
    ? (chatModels.find(
        (item) => item.id?.trim() === resolvedModelRef || item.model_id?.trim() === resolvedModelRef,
      )
      ?? (modelsQuery.data ?? []).find(
        (item) => item.id?.trim() === resolvedModelRef || item.model_id?.trim() === resolvedModelRef,
      ))
    : undefined
  const fallbackContextWindow = readPositiveNumber(matchedModel?.config?.context_window)

  const metrics = computeContextMetrics(
    mapContextUsageToInput(contextUsage, fallbackContextWindow),
  )
  if (metrics.contextWindow <= 0 && metrics.usedTokens <= 0) return null

  const percent = Math.round(metrics.utilizationRatio * 100)
  const formattedUsed = formatCompactTokens(metrics.usedTokens)
  const hasWindow = metrics.contextWindow > 0
  const usageTitle = hasWindow ? m.chat_contextUsedPercent({ percent }) : m.models_contextWindow()
  const tokenCount = hasWindow
    ? m.chat_contextUsedTokens({ used: formattedUsed, window: formatCompactTokens(metrics.contextWindow) })
    : m.chat_contextTokenCount({ used: formattedUsed })

  return { metrics, percent, hasWindow, usageTitle, tokenCount }
}

export function ContextUsageRing({
  botId,
  sessionId,
  modelId,
  teamId,
}: ContextUsageRingProps) {
  const m = useMessages()
  const [popoverOpen, setPopoverOpen] = useState(false)
  const [inspectorOpen, setInspectorOpen] = useState(false)
  const usage = useComposerUsage({ botId, sessionId, modelId, teamId })
  if (!usage) return null
  const { metrics, percent, hasWindow, usageTitle, tokenCount } = usage
  const radius = 6.5
  const circumference = 2 * Math.PI * radius
  const dashOffset = circumference * (1 - metrics.utilizationRatio)
  const pressureToneClass =
    metrics.pressure === 'critical'
      ? 'text-danger'
      : metrics.pressure === 'warning'
        ? 'text-status-warning'
        : 'text-ink-2'

  return (
    <>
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
                'mt-1 ml-auto flex h-8 shrink-0 items-center justify-center gap-1 rounded-full text-ink-2 max-md:h-(--phone-hit-target) max-md:min-w-(--phone-hit-target) outline-none transition-colors hover:bg-hover-soft focus-visible:ring-2 focus-visible:ring-accent',
                hasWindow ? 'px-2.5' : 'w-8 max-md:w-10',
                popoverOpen && 'bg-hover-soft',
              )}
            />
          }
        >
          <svg viewBox="0 0 18 18" className="size-[17px] -rotate-90" aria-hidden="true">
            <circle
              cx="9"
              cy="9"
              r={radius}
              fill="none"
              stroke="currentColor"
              strokeWidth="2"
              className="text-line-strong"
            />
            <circle
              cx="9"
              cy="9"
              r={radius}
              fill="none"
              stroke="currentColor"
              strokeWidth="2"
              strokeLinecap="round"
              strokeDasharray={circumference}
              strokeDashoffset={dashOffset}
              className={cn('transition-[stroke-dashoffset] duration-200', pressureToneClass)}
            />
          </svg>
          {hasWindow && (
            <span className={cn('text-[12px] leading-none tabular-nums', pressureToneClass)}>{percent}%</span>
          )}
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
              <span className="text-[14px] leading-5 font-medium text-ink">
                {usageTitle}
              </span>
              <span className="text-[12.5px] leading-5 whitespace-nowrap text-ink-2">
                {tokenCount}
              </span>
            </div>

            {hasWindow && (
              <div aria-hidden="true" className="h-1.5 overflow-hidden rounded-full bg-ink/10">
                <div
                  className={cn(
                    'h-full rounded-full bg-current',
                    metrics.pressure === 'normal' ? 'text-ink/85' : pressureToneClass,
                  )}
                  style={{ width: `${metrics.utilizationRatio * 100}%` }}
                />
              </div>
            )}

            {metrics.segments.length > 0 && (
              <dl className="space-y-1.5 text-[13px] leading-5">
                {metrics.segments.map((segment) => (
                  <div key={segment.key} className="flex items-baseline justify-between gap-3">
                    <dt className="text-ink-2">{resolveCategoryLabel(segment.key, m)}</dt>
                    <dd className="text-ink">{formatCompactTokens(segment.tokens)}</dd>
                  </div>
                ))}
              </dl>
            )}
          </div>

          {botId && sessionId && (
            <>
              <div className="mx-2.5 my-[var(--menu-pad)] h-px bg-line" />
              <button
                {...touchFeedback}
                type="button"
                onClick={() => {
                  setPopoverOpen(false)
                  setInspectorOpen(true)
                }}
                className={cn(
                  menuRowClass,
                  'justify-between text-[13px] transition-colors hover:bg-hover-soft focus-visible:bg-hover-soft',
                )}
              >
                <span>{m.chat_lifecycle_title()}</span>
                <ChevronRight size={15} strokeWidth={1.7} className="shrink-0 text-ink-2" aria-hidden="true" />
              </button>
            </>
          )}
        </PopoverContent>
      </Popover>

      {botId && sessionId && (
        <ContextLifecycleDialog
          open={inspectorOpen}
          onOpenChange={setInspectorOpen}
          botId={botId}
          sessionId={sessionId}
          teamId={teamId}
        />
      )}
    </>
  )
}

export function ComposerSkills({
  requestedSkills,
  onRemoveSkill,
  disabled,
}: {
  requestedSkills: readonly RequestedSkillSelection[]
  onRemoveSkill: (skillName: string) => void
  disabled?: boolean
}) {
  const m = useMessages()
  if (!requestedSkills.length) return null
  return (
    <div data-no-pager-drag className="mb-1.5 flex flex-wrap items-center gap-1 px-1 max-md:mb-0 max-md:shrink-0 max-md:flex-nowrap">
      {requestedSkills.map((skill) => {
        const label = skill.display_name?.trim() || skill.name
        return (
          <span
            key={skill.name}
            className="inline-flex h-6 max-w-[180px] items-center gap-1 rounded-full bg-selected px-2 text-[12px] text-ink max-md:h-auto max-md:pr-0"
          >
            <Sparkles size={11.5} strokeWidth={1.8} className="shrink-0 text-accent" aria-hidden="true" />
            <span className="truncate">{label}</span>
            <button
              {...touchFeedback}
              type="button"
              disabled={disabled}
              aria-label={m.chat_slash_removeSkill({ name: label })}
              onClick={() => onRemoveSkill(skill.name)}
              className="grid size-4 shrink-0 place-items-center rounded-full text-ink-3 transition-colors hover:bg-hover hover:text-ink focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-accent max-md:size-(--phone-hit-target)"
            >
              <X size={11} strokeWidth={2} aria-hidden="true" />
            </button>
          </span>
        )
      })}
    </div>
  )
}
