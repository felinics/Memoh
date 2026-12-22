import { Progress, SettingsRow, Skeleton } from '@memohai/ui'
import { useBotAgentQuotaQuery } from '@/data'
import { useLocale, useMessages } from '@/infra/i18n'
import { formatLocalizedApiError } from '@/shared/feedback/toast-error'
import {
  agentQuotaResetTime,
  agentQuotaWindowLabel,
  type AgentQuotaWindow,
} from './agent-helpers'

export interface AgentQuotaRowsProps {
  readonly botId: string
  readonly botAgentId: string
  readonly teamId?: string
}

export function AgentQuotaRows({ botId, botAgentId, teamId }: AgentQuotaRowsProps) {
  const m = useMessages()
  const { locale } = useLocale()
  const usageQuery = useBotAgentQuotaQuery(botId, botAgentId, { teamId })

  function windowDescription(window: AgentQuotaWindow): string | undefined {
    const exhausted = window.used_percent >= 100
    if (!window.resets_at) {
      return exhausted ? m.bots_agent_usage_exhaustedNoReset() : undefined
    }
    const time = agentQuotaResetTime(window.resets_at, locale)
    return exhausted
      ? m.bots_agent_usage_exhausted({ time })
      : m.bots_agent_usage_resets({ time })
  }

  if (usageQuery.isLoading && !usageQuery.data) {
    return (
      <>
        {[0, 1].map((index) => (
          <SettingsRow key={index} stack="sm">
            <div className="min-w-0 flex-1 space-y-1.5">
              <Skeleton className="h-4 w-24 rounded-md" />
              <Skeleton className="h-3 w-32 rounded-md" />
            </div>
            <Skeleton className="h-1.5 w-full rounded-full @[420px]/settings-card:w-44" />
          </SettingsRow>
        ))}
      </>
    )
  }

  if (usageQuery.error && !usageQuery.data) {
    return (
      <SettingsRow
        label={m.bots_agent_usage_window_unknown()}
        description={
          formatLocalizedApiError(
            usageQuery.error,
            m.errors_agent_credential_usage_unavailable(),
            { m },
          ).message
        }
      />
    )
  }

  const windows = usageQuery.data?.windows ?? []

  return (
    <>
      {windows.map((window) => {
        const label = agentQuotaWindowLabel(window, m)
        const clamped = Math.min(window.used_percent, 100)
        const tone = window.used_percent >= 100 ? 'danger' : 'accent'
        return (
          <SettingsRow
            key={`${window.window_minutes}:${window.model ?? ''}`}
            label={label}
            description={windowDescription(window)}
            stack="sm"
          >
            <div className="flex w-full items-center gap-3 @[420px]/settings-card:w-44">
              <Progress value={clamped} tone={tone} aria-label={label} />
              <span className="w-9 shrink-0 text-right text-[13px] text-ink-3 tabular-nums">
                {window.used_percent}%
              </span>
            </div>
          </SettingsRow>
        )
      })}
    </>
  )
}
