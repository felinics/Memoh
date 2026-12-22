import {
  SearchableSelect,
  StatusDot,
  type SearchableSelectOption,
  type SearchableSelectProps,
  type StatusDotStatus,
} from '@memohai/ui'
import { Layers } from 'lucide-react'
import { useBotsQuery } from '@/data'
import { useMessages } from '@/infra/i18n'
import { BotAvatar } from '@/shared/bot-avatar'

export const ALL_BOTS_VALUE = '__all__'

export interface BotSelectItem {
  readonly id?: string
  readonly display_name?: string
  readonly avatar_url?: string | null
  readonly status?: string
  readonly metadata?: Record<string, unknown>
}

export interface BotSelectProps {
  readonly value: string
  readonly onValueChange: (botId: string) => void
  /** Optional pre-fetched bot list; auto-fetches via `useBotsQuery` when omitted. */
  readonly bots?: readonly BotSelectItem[]
  readonly teamId?: string
  /** Optional leading "All Bots" entry (e.g. Usage filter). Selecting it emits `allValue`. */
  readonly allLabel?: string
  readonly allValue?: string
  /** Show status indicator dot on each bot option. Defaults to `true`. */
  readonly showStatus?: boolean
  readonly placeholder?: string
  readonly disabled?: boolean
  readonly invalid?: boolean
  readonly size?: SearchableSelectProps['size']
  readonly variant?: SearchableSelectProps['variant']
  readonly align?: SearchableSelectProps['align']
  readonly popoverWidth?: string
  readonly id?: string
  readonly 'aria-label'?: string
  readonly className?: string
}

function resolveBotStatusDot(status: string | undefined): StatusDotStatus | null {
  const normalized = status?.trim().toLowerCase()
  if (!normalized) return null
  switch (normalized) {
    case 'active':
    case 'running':
    case 'ready':
      return 'ok'
    case 'creating':
    case 'provisioning':
    case 'updating':
    case 'deleting':
    case 'pending':
      return 'warning'
    case 'error':
    case 'failed':
      return 'danger'
    case 'inactive':
    case 'stopped':
    case 'disabled':
      return 'neutral'
    default:
      return null
  }
}

export function BotSelect({
  value,
  onValueChange,
  bots: providedBots,
  teamId,
  allLabel,
  allValue = ALL_BOTS_VALUE,
  showStatus = true,
  placeholder,
  disabled = false,
  invalid = false,
  size = 'md',
  variant = 'field',
  align = 'start',
  popoverWidth,
  id,
  'aria-label': ariaLabel,
  className,
}: BotSelectProps) {
  const m = useMessages()
  const botsQuery = useBotsQuery({
    enabled: providedBots === undefined,
    teamId,
  })

  const resolvedBots: readonly BotSelectItem[] = providedBots ?? botsQuery.data?.items ?? []

  const options: SearchableSelectOption<string>[] = []

  if (allLabel) {
    options.push({
      value: allValue,
      label: allLabel,
      icon: (
        <span
          aria-hidden="true"
          className="inline-flex size-5 shrink-0 items-center justify-center rounded-full bg-avatar-bg text-ink-3"
        >
          <Layers size={12} strokeWidth={1.75} aria-hidden="true" />
        </span>
      ),
      keywords: ['all', allLabel],
    })
  }

  for (const bot of resolvedBots) {
    const botId = bot.id?.trim() ?? ''
    if (!botId) continue
    // Never expose raw slug (`bot.name`) in BotSelect; always prefer `display_name`.
    const label = bot.display_name?.trim() || botId
    const dotStatus = showStatus ? resolveBotStatusDot(bot.status) : null

    options.push({
      value: botId,
      label,
      icon: (
        <BotAvatar
          bot={{
            id: botId,
            display_name: label,
            avatar_url: bot.avatar_url,
            metadata: bot.metadata,
          }}
          size={20}
          shape="circle"
        />
      ),
      trailing: dotStatus ? <StatusDot status={dotStatus} size="xs" /> : undefined,
      keywords: [label, botId],
    })
  }

  return (
    <SearchableSelect
      id={id}
      value={value}
      onValueChange={onValueChange}
      options={options}
      placeholder={placeholder || m.supermarket_selectBotPlaceholder()}
      searchPlaceholder={m.common_search()}
      disabled={disabled}
      invalid={invalid}
      size={size}
      variant={variant}
      align={align}
      popoverWidth={popoverWidth}
      showGroupHeaders={false}
      aria-label={ariaLabel ?? placeholder ?? m.supermarket_selectBot()}
      className={className}
    />
  )
}
