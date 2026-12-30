import {
  Button,
  CalloutBanner,
  SearchableSelect,
  SettingsSection,
  TargetScope,
  type SearchableSelectOption,
} from '@memohai/ui'
import {
  fetchCapabilityQueries,
  modelProduces,
  searchCapabilityQueries,
  speechCapabilityQueries,
  transcriptionCapabilityQueries,
  useModelsQuery,
  useProvidersQuery,
  videoCapabilityQueries,
} from '@/data'
import { useMessages } from '@/infra/i18n'
import { SearchProviderLogo } from '@/shared/icons'
import type { ModelSelectItem, ModelSelectProvider } from '@/shared/model-select'
import { TargetLink } from '@/shared/targets'
import { BotPreferenceRow, type PreferenceSource } from './BotPreferenceRow'
import { BotModelSelect } from './model/BotModelSelect'
import { DefaultModelRow } from './model/DefaultModelRow'
import { useBotPreferences, type BotPreferences } from './use-bot-preferences'

export interface ModelPromptSettingsPanelProps {
  readonly botId: string
  readonly teamId?: string
}

function mediaCatalog(
  providers: readonly (ModelSelectProvider & { enable?: boolean })[] = [],
  models: readonly ModelSelectItem[] = [],
) {
  const enabled = providers.filter(provider => provider.enable !== false)
  const providerIds = new Set(enabled.map(provider => provider.id))
  return {
    providers: enabled,
    models: models.filter(model => providerIds.has(model.provider_id) && model.enable !== false),
  }
}

export function ModelPromptSettingsPanel({ botId, teamId }: ModelPromptSettingsPanelProps) {
  const m = useMessages()
  const preferences = useBotPreferences(botId, teamId)
  const { query, settings, disabled, save } = preferences
  const modelsQuery = useModelsQuery({ teamId })
  const providersQuery = useProvidersQuery({ teamId })
  const searchProvidersQuery = searchCapabilityQueries.useListQuery({ teamId })
  const fetchProvidersQuery = fetchCapabilityQueries.useListQuery({ teamId })
  const speechProvidersQuery = speechCapabilityQueries.useListQuery({ teamId })
  const speechModelsQuery = speechCapabilityQueries.useModelsQuery({ teamId })
  const transcriptionProvidersQuery = transcriptionCapabilityQueries.useListQuery({ teamId })
  const transcriptionModelsQuery = transcriptionCapabilityQueries.useModelsQuery({ teamId })
  const videoProvidersQuery = videoCapabilityQueries.useListQuery({ teamId })
  const videoModelsQuery = videoCapabilityQueries.useModelsQuery({ teamId })

  const searchProviderId = settings?.search_provider_id ?? ''
  const fetchProviderId = settings?.fetch_provider_id ?? ''

  const searchProviders = (searchProvidersQuery.data ?? []).filter(
    (p) => p.enable !== false,
  )
  const fetchProviders = (fetchProvidersQuery.data ?? []).filter(
    (p) => p.enable !== false || p.provider === 'native' || p.id === fetchProviderId,
  )
  const nativeFetchProvider = fetchProviders.find((p) => p.provider === 'native')

  const searchOptions: SearchableSelectOption<string>[] = [
    {
      value: '',
      label: m.bots_settings_notSet(),
      keywords: [m.bots_settings_notSet()],
    },
    ...searchProviders
      .filter((p) => Boolean(p.id))
      .map((provider) => ({
        value: provider.id!,
        label: provider.name || provider.id!,
        description: provider.provider,
        leading: <SearchProviderLogo provider={provider.provider ?? ''} size="xs" />,
        keywords: [provider.name ?? '', provider.provider ?? ''],
      })),
  ]

  const fetchOptions: SearchableSelectOption<string>[] = fetchProviders
    .filter((p) => Boolean(p.id))
    .map((provider) => ({
      value: provider.id!,
      label: provider.name || provider.id!,
      description: provider.enable === false ? m.common_disabled() : provider.provider,
      leading: <SearchProviderLogo provider={provider.provider ?? ''} size="xs" />,
      keywords: [
        provider.name ?? '',
        provider.provider ?? '',
        provider.enable === false ? m.common_disabled() : '',
      ],
    }))

  const effectiveFetchValue = fetchProviderId || nativeFetchProvider?.id || ''

  const web = [
    {
      field: 'search_provider_id',
      label: m.bots_settings_searchProvider(),
      source: searchProvidersQuery,
      value: searchProviderId,
      options: searchOptions,
      emptyHint: searchProvidersQuery.isSuccess && searchProviders.length === 0 ? (
        <span>
          {m.webSearch_empty()}{' '}
          <TargetLink targetKey="settings.providers.capabilities.search">
            {m.targets_actions_addProvider()}
          </TargetLink>
        </span>
      ) : undefined,
      empty: (
        <span>
          {m.webSearch_empty()}{' '}
          <TargetLink targetKey="settings.providers.capabilities.search">
            {m.targets_actions_addProvider()}
          </TargetLink>
        </span>
      ),
    },
    {
      field: 'fetch_provider_id',
      label: m.bots_settings_fetchProvider(),
      source: fetchProvidersQuery,
      value: effectiveFetchValue,
      options: fetchOptions,
      emptyHint: fetchProvidersQuery.isSuccess && fetchProviders.length === 0 ? (
        <span>
          {m.webSearch_emptyFetch()}{' '}
          <TargetLink targetKey="settings.providers.capabilities.fetch">
            {m.targets_actions_addProvider()}
          </TargetLink>
        </span>
      ) : undefined,
      empty: (
        <span>
          {m.webSearch_emptyFetch()}{' '}
          <TargetLink targetKey="settings.providers.capabilities.fetch">
            {m.targets_actions_addProvider()}
          </TargetLink>
        </span>
      ),
    },
  ] as const

  return (
    <TargetScope prefix="bot.model">
      {query.isError ? (
        <CalloutBanner
          tone="danger"
          title={m.common_loadFailed()}
          action={
            <Button size="xs" variant="secondary" disabled={query.isFetching} onClick={() => void query.refetch()}>
              {m.common_retry()}
            </Button>
          }
        />
      ) : (
        <div className="space-y-5 md:space-y-7">
          <SettingsSection target="model">
            <DefaultModelRow
              target="chat-model"
              preferences={preferences}
              modelsQuery={modelsQuery}
              providersQuery={providersQuery}
            />
          </SettingsSection>

          <SettingsSection title={m.bots_settings_blocks_context()} target="context">
            {web.map(({ field, label, source, value, options, empty, emptyHint }) => {
              const selected = options.find(option => option.value === value)
              const display = selected?.label ?? (value ? m.common_unavailableOption() : m.bots_settings_notSet())
              return (
                <BotPreferenceRow key={field} label={label} description={emptyHint} sources={[query, source]}>
                  <SearchableSelect
                    value={value}
                    options={options}
                    aria-label={label}
                    searchPlaceholder={m.webSearch_searchPlaceholder()}
                    emptyText={empty}
                    variant="quiet"
                    renderValue={() => <span title={display}>{display}</span>}
                    showGroupHeaders={false}
                    disabled={disabled}
                    onValueChange={(next) => {
                      if (next !== value) save({ [field]: next })
                    }}
                  />
                </BotPreferenceRow>
              )
            })}
          </SettingsSection>

          <SettingsSection title={m.bots_settings_blocks_multimedia()} target="multimedia">
            <MediaModelRow
              target="tts"
              field="tts_model_id"
              label={m.bots_settings_generateSpeech()}
              preferences={preferences}
              sources={[speechProvidersQuery, speechModelsQuery]}
              {...mediaCatalog(speechProvidersQuery.data, speechModelsQuery.data)}
            />
            <MediaModelRow
              target="transcription"
              field="transcription_model_id"
              label={m.bots_settings_transcribeAudio()}
              preferences={preferences}
              sources={[transcriptionProvidersQuery, transcriptionModelsQuery]}
              {...mediaCatalog(transcriptionProvidersQuery.data, transcriptionModelsQuery.data)}
            />
            <MediaModelRow
              target="image"
              field="image_model_id"
              label={m.bots_settings_imageModel()}
              preferences={preferences}
              sources={[providersQuery, modelsQuery]}
              providers={providersQuery.data ?? []}
              models={(modelsQuery.data ?? []).filter(
                model => model.enable !== false && modelProduces(model.config, 'image'),
              )}
            />
            <MediaModelRow
              target="video"
              field="video_model_id"
              label={m.bots_settings_videoModel()}
              preferences={preferences}
              sources={[videoProvidersQuery, videoModelsQuery]}
              {...mediaCatalog(videoProvidersQuery.data, videoModelsQuery.data)}
            />
          </SettingsSection>
        </div>
      )}
    </TargetScope>
  )
}

interface MediaModelRowProps {
  readonly target: string
  readonly field: 'tts_model_id' | 'transcription_model_id' | 'image_model_id' | 'video_model_id'
  readonly label: string
  readonly preferences: BotPreferences
  readonly sources: readonly PreferenceSource[]
  readonly models: readonly ModelSelectItem[]
  readonly providers: readonly ModelSelectProvider[]
}

function MediaModelRow({
  target,
  field,
  label,
  preferences,
  sources,
  models,
  providers,
}: MediaModelRowProps) {
  const { query, settings, disabled, save } = preferences
  const value = settings?.[field] ?? ''

  return (
    <BotPreferenceRow target={target} label={label} sources={[query, ...sources]}>
      <BotModelSelect
        aria-label={label}
        providerTab={field === 'video_model_id' ? 'video' : field === 'image_model_id' ? 'models' : 'voice'}
        value={value}
        models={models}
        providers={providers}
        disabled={disabled}
        onValueChange={(next) => save({ [field]: next })}
      />
    </BotPreferenceRow>
  )
}
