import type { ReactNode } from 'react'
import { Button, SettingsRow, SettingsSection, Switch, cn } from '@memohai/ui'
import { useMessages } from '@/infra/i18n'
import type { BotPreferences } from './use-bot-preferences'

export interface PreferenceSource {
  isError: boolean
  isPending: boolean
  isFetching: boolean
  refetch: () => Promise<unknown>
}

interface BotPreferenceRowProps {
  readonly label: string
  readonly description?: ReactNode
  readonly target?: string
  readonly compact?: boolean
  readonly sources: readonly PreferenceSource[]
  readonly children: ReactNode
}

export function BotPreferenceRow({ label, description, target, compact, sources, children }: BotPreferenceRowProps) {
  const m = useMessages()
  const failed = sources.filter(source => source.isError)
  const control = (
    <div className="flex min-w-14 flex-1 items-center justify-end text-[13.5px] text-ink-2">
      {failed.length > 0 ? (
        <Button
          type="button"
          variant="secondary"
          size="xs"
          aria-label={`${m.common_loadFailed()}, ${m.common_retry()}`}
          disabled={failed.some(source => source.isFetching)}
          onClick={() => {
            for (const source of failed) void source.refetch()
          }}
        >
          {m.common_retry()}
        </Button>
      ) : sources.some(source => source.isPending) ? (
        <span role="status" className="h-3 w-16 rounded-full bg-hover" aria-label={m.common_loading()} />
      ) : children}
    </div>
  )

  if (description) {
    return (
      <SettingsRow target={target} label={label} description={description}>
        {control}
      </SettingsRow>
    )
  }

  return (
    <SettingsRow target={target} className={cn('gap-2', compact && 'md:min-h-[42px] md:py-1')}>
      <span className="min-w-0">{label}</span>
      {control}
    </SettingsRow>
  )
}

interface BotPreferenceSwitchProps {
  readonly preferences: BotPreferences
  readonly field: 'memory_enabled' | 'show_tool_calls_in_im'
  readonly label: string
  readonly description?: string
}

export function BotPreferenceSwitch({ preferences, field, label, description }: BotPreferenceSwitchProps) {
  return (
    <SettingsSection>
      <BotPreferenceRow label={label} description={description} sources={[preferences.query]}>
        <Switch
          aria-label={label}
          checked={preferences.settings?.[field] ?? false}
          disabled={preferences.disabled}
          onCheckedChange={(checked) => preferences.save({ [field]: checked })}
        />
      </BotPreferenceRow>
    </SettingsSection>
  )
}
