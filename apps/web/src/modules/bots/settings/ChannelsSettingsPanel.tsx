import {
  Button,
  CalloutBanner,
  InlineLoadingRow,
  SettingsRow,
  SettingsSection,
  TargetScope,
  useUiTarget,
} from '@memohai/ui'
import { ChevronRight } from 'lucide-react'
import { useState } from 'react'
import {
  useBotChannelsQuery,
  useChannelsCatalogQuery,
} from '@/data'
import { useMessages } from '@/infra/i18n'
import { ErrorCorrelation } from '@/shared/errors'
import { formatLocalizedApiError } from '@/shared/feedback/toast-error'
import { ChannelIcon } from '@/shared/icons'
import { useTargetOrchestrator } from '@/shared/targets'
import { BotPreferenceSwitch } from './BotPreferenceRow'
import { useBotPreferences } from './use-bot-preferences'
import { ChannelDetailView } from './channels/ChannelDetailView'
import {
  type BotChannelItem,
  isChannelEnabled,
  mergeAndSortBotChannels,
  resolveChannelDisplayName,
  sortConfiguredChannels,
} from './channels/types'
import type { BotSettingsSectionId } from './types'

export interface ChannelsSettingsPanelProps {
  readonly botId: string
  readonly teamId?: string
  readonly onNavigateSettings?: (section: BotSettingsSectionId) => void
}

function ChannelsSettingsContent({
  botId,
  teamId,
  onNavigateSettings,
}: ChannelsSettingsPanelProps) {
  const m = useMessages()
  const targetOrchestrator = useTargetOrchestrator()
  const catalogQuery = useChannelsCatalogQuery({ teamId })
  const botChannelsQuery = useBotChannelsQuery(botId, { teamId })
  const preferences = useBotPreferences(botId, teamId)
  const { ref: listTargetRef, targetProps: listTargetProps } = useUiTarget<HTMLDivElement>(
    'bot.channels.list',
    { absolute: true },
  )

  const [selectedType, setSelectedType] = useState<string | null>(null)

  const allChannels = mergeAndSortBotChannels(catalogQuery.data, botChannelsQuery.data?.items)
  const configuredChannels = sortConfiguredChannels(allChannels)
  const unconfiguredChannels = allChannels.filter((item) => !item.configured)

  const isLoading = catalogQuery.isLoading || botChannelsQuery.isLoading
  const loadError = catalogQuery.error ?? botChannelsQuery.error ?? null
  const loadErrorDetail = loadError ? formatLocalizedApiError(loadError, '', { m }).message : ''

  const { settings } = preferences
  const needsChatModel = Boolean(
    settings
    && (settings.chat_runtime ?? 'model') === 'model'
    && !settings.chat_model_id?.trim(),
  )

  const selectedItem = selectedType
    ? (allChannels.find((item) => item.meta.type === selectedType) ?? null)
    : null

  function handleRetry() {
    void catalogQuery.refetch()
    void botChannelsQuery.refetch()
  }

  function handleSaved() {
    void botChannelsQuery.refetch()
  }

  function handleDeleted() {
    setSelectedType(null)
    void botChannelsQuery.refetch()
  }

  if (selectedType && selectedItem) {
    return (
      <ChannelDetailView
        key={`${botId}:${selectedType}`}
        botId={botId}
        teamId={teamId}
        channelItem={selectedItem}
        onBack={() => setSelectedType(null)}
        onSaved={handleSaved}
        onDeleted={handleDeleted}
      />
    )
  }

  function renderChannel(item: BotChannelItem) {
    const type = item.meta.type ?? ''
    return (
      <SettingsRow
        key={type}
        label={resolveChannelDisplayName(type, item.meta.display_name, m)}
        leading={<ChannelIcon channel={type} size={18} />}
        inset="left-11"
        onClick={() => setSelectedType(type)}
      >
        <span className="flex items-center gap-2 text-[13.5px] text-ink-2">
          {item.configured && (isChannelEnabled(item)
            ? m.bots_channels_statusActive()
            : m.bots_channels_statusInactive())}
          <ChevronRight size={14} strokeWidth={1.7} className="text-ink-3" aria-hidden />
        </span>
      </SettingsRow>
    )
  }

  return (
    <div ref={listTargetRef} {...listTargetProps} className="space-y-5 md:space-y-7">
      {needsChatModel && (
        <CalloutBanner
          tone="warning"
          title={m.bots_channels_modelRequiredTitle()}
          description={m.bots_channels_modelRequiredDescription()}
          onClick={
            targetOrchestrator || onNavigateSettings
              ? () => {
                  if (targetOrchestrator) {
                    targetOrchestrator.invokeTarget({ target: 'bot.model.chat-model' })
                    return
                  }
                  onNavigateSettings?.('model')
                }
              : undefined
          }
        />
      )}

      {isLoading && !configuredChannels.length ? (
        <SettingsSection>
          <InlineLoadingRow surface="card-row">{m.common_loading()}</InlineLoadingRow>
        </SettingsSection>
      ) : loadError ? (
        <CalloutBanner
          tone="danger"
          title={m.common_loadFailed()}
          description={loadErrorDetail || undefined}
          details={<ErrorCorrelation error={loadError} compact />}
          action={
            <Button variant="secondary" size="xs" onClick={handleRetry}>
              {m.common_retry()}
            </Button>
          }
        />
      ) : allChannels.length === 0 ? (
        <SettingsSection>
          <SettingsRow label={m.bots_channels_emptyTitle()} />
        </SettingsSection>
      ) : (
        <>
          {configuredChannels.length > 0 && (
            <SettingsSection title={m.bots_channels_configured()}>
              {configuredChannels.map(renderChannel)}
            </SettingsSection>
          )}
          {unconfiguredChannels.length > 0 && (
            <SettingsSection title={m.bots_channels_addChannel()}>
              {unconfiguredChannels.map(renderChannel)}
            </SettingsSection>
          )}
        </>
      )}

      <BotPreferenceSwitch
        preferences={preferences}
        field="show_tool_calls_in_im"
        label={m.bots_settings_showToolCallsInIM()}
      />
    </div>
  )
}

export function ChannelsSettingsPanel({
  botId,
  teamId,
  onNavigateSettings,
}: ChannelsSettingsPanelProps) {
  return (
    <TargetScope prefix="bot.channels">
      <ChannelsSettingsContent
        key={botId}
        botId={botId}
        teamId={teamId}
        onNavigateSettings={onNavigateSettings}
      />
    </TargetScope>
  )
}
