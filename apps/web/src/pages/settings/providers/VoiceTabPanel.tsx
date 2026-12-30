import { NativePanel, settings } from '@/shared/settings/native-panel'
import { providerGroup, useNativeProvider } from './native-providers'
import {
  BackendCard,
  BackendCardGrid,
  BackendCardGridSkeleton,
  Button,
  EmptyState,
  TargetScope,
} from '@memohai/ui'
import { Plus } from 'lucide-react'
import { useState } from 'react'
import {
  isTemplateConfigured,
  providerDraftFromTemplate,
  speechCapabilityQueries,
  transcriptionCapabilityQueries,
  useProviderTemplatesQuery,
} from '@/data'
import { useMessages } from '@/infra/i18n'
import { useSettingsPages } from '@/shared/routing'
import { ProviderIcon } from '@/shared/icons'
import { ProviderDetailPane } from './ProviderDetailPane'
import { MediaProviderDialog } from './AddProviderDialog'
import { avatarInitials, type ProviderRecord } from './gallery-sections'
import {
  MobileProviderList,
  MobileProviderListSkeleton,
  type MobileProviderListItem,
} from './MobileProviderList'
import { ProviderSectionGroup } from './ProviderSectionGroup'
import {
  VoiceDetailView,
  type AudioDomain,
  type TemplateAudioProvider,
} from './VoiceDetailView'

function sortByEnabled<T extends { readonly enable?: boolean }>(list: readonly T[]): T[] {
  return [...list].sort((a, b) => Number(b.enable !== false) - Number(a.enable !== false))
}

function parseVoiceDetailKey(
  detailKey: string | undefined,
): { readonly kind: AudioDomain; readonly value: string } | null {
  if (!detailKey) return null
  if (detailKey.startsWith('speech:')) {
    return { kind: 'speech', value: detailKey.slice('speech:'.length) }
  }
  if (detailKey.startsWith('transcription:')) {
    return { kind: 'transcription', value: detailKey.slice('transcription:'.length) }
  }
  return null
}

function buildVoiceDetailKey(kind: AudioDomain, provider: TemplateAudioProvider): string {
  return `${kind}:${provider.id ? provider.id : `template:${provider.provider_template_id ?? ''}`}`
}

export interface VoiceTabPanelProps {
  readonly searchQuery: string
  readonly detailKey?: string
  readonly onOpenDetail: (key: string) => void
  readonly onCloseDetail: () => void
  readonly addSpeechOpen: boolean
  readonly onAddSpeechOpenChange: (open: boolean) => void
}

export function VoiceTabPanel({
  searchQuery,
  detailKey,
  onOpenDetail,
  onCloseDetail,
  addSpeechOpen,
  onAddSpeechOpenChange,
}: VoiceTabPanelProps) {
  const m = useMessages()
  const native = useNativeProvider()
  const isMobile = useSettingsPages()
  const speechListQuery = speechCapabilityQueries.useListQuery()
  const transcriptionListQuery = transcriptionCapabilityQueries.useListQuery()
  const speechTemplatesQuery = useProviderTemplatesQuery({ domain: 'speech' })
  const transcriptionTemplatesQuery = useProviderTemplatesQuery({ domain: 'transcription' })
  const importSpeechMutation = speechCapabilityQueries.useImportModelsMutation()
  const importTranscriptionMutation = transcriptionCapabilityQueries.useImportModelsMutation()

  const [addTranscriptionOpen, setAddTranscriptionOpen] = useState(false)
  const [optimisticSpeech, setOptimisticSpeech] = useState<TemplateAudioProvider | null>(null)
  const [optimisticTranscription, setOptimisticTranscription] =
    useState<TemplateAudioProvider | null>(null)
  const [localDetail, setLocalDetail] = useState<TemplateAudioProvider | null>(null)
  const [localDetailOwnerKey, setLocalDetailOwnerKey] = useState<string | undefined>(detailKey)
  const [materializedAlias, setMaterializedAlias] = useState<{
    readonly fromKey: string
    readonly toKey: string
  } | null>(null)
  const [detailDirty, setDetailDirty] = useState(false)

  const isMaterializedMatch =
    Boolean(materializedAlias)
    && (detailKey === materializedAlias!.fromKey || detailKey === materializedAlias!.toKey)

  if (materializedAlias && !isMaterializedMatch) {
    setMaterializedAlias(null)
  }

  if (detailKey !== localDetailOwnerKey) {
    const isMaterializingTransition =
      Boolean(materializedAlias)
      && detailKey === materializedAlias!.fromKey
      && localDetailOwnerKey === materializedAlias!.toKey
    if (!isMaterializingTransition) {
      setLocalDetailOwnerKey(detailKey)
      setLocalDetail(null)
      setDetailDirty(false)
    }
  }

  const speechProviders = sortByEnabled(speechListQuery.data ?? [])
  const transcriptionProviders = sortByEnabled(transcriptionListQuery.data ?? [])
  const speechTemplates = speechTemplatesQuery.data ?? []
  const transcriptionTemplates = transcriptionTemplatesQuery.data ?? []

  const activeOptimisticSpeech =
    optimisticSpeech?.id && !speechProviders.some((item) => item.id === optimisticSpeech.id)
      ? optimisticSpeech
      : null
  const activeOptimisticTranscription =
    optimisticTranscription?.id
    && !transcriptionProviders.some((item) => item.id === optimisticTranscription.id)
      ? optimisticTranscription
      : null

  const catalogSpeechProviders: TemplateAudioProvider[] = activeOptimisticSpeech
    ? sortByEnabled([activeOptimisticSpeech, ...speechProviders])
    : speechProviders
  const catalogTranscriptionProviders: TemplateAudioProvider[] = activeOptimisticTranscription
    ? sortByEnabled([activeOptimisticTranscription, ...transcriptionProviders])
    : transcriptionProviders

  const speechTemplateDrafts: TemplateAudioProvider[] = speechTemplates
    .filter(
      (template) =>
        !isTemplateConfigured(template)
        && template.id !== activeOptimisticSpeech?.provider_template_id,
    )
    .map((template) => providerDraftFromTemplate(template) as TemplateAudioProvider)

  const transcriptionTemplateDrafts: TemplateAudioProvider[] = transcriptionTemplates
    .filter(
      (template) =>
        !isTemplateConfigured(template)
        && template.id !== activeOptimisticTranscription?.provider_template_id,
    )
    .map((template) => providerDraftFromTemplate(template) as TemplateAudioProvider)

  const parsedDetail = parseVoiceDetailKey(detailKey)

  function resolveVoiceDetail(): TemplateAudioProvider | null {
    if (!parsedDetail) return null
    const list =
      parsedDetail.kind === 'speech' ? catalogSpeechProviders : catalogTranscriptionProviders
    const drafts =
      parsedDetail.kind === 'speech' ? speechTemplateDrafts : transcriptionTemplateDrafts

    if (parsedDetail.value.startsWith('template:')) {
      const tplId = parsedDetail.value.slice('template:'.length)
      const opt =
        parsedDetail.kind === 'speech' ? activeOptimisticSpeech : activeOptimisticTranscription
      if (opt && opt.provider_template_id === tplId) return opt
      return drafts.find((item) => item.provider_template_id === tplId) ?? null
    }
    return list.find((item) => item.id === parsedDetail.value) ?? null
  }

  const resolvedDetail = resolveVoiceDetail()
  const effectiveDetail =
    localDetail
    && (localDetailOwnerKey === detailKey
      || (isMaterializedMatch && localDetailOwnerKey === materializedAlias?.toKey))
      ? localDetail
      : resolvedDetail

  if (detailKey) {
    const stableDetailKey = isMaterializedMatch ? materializedAlias!.fromKey : detailKey
    const detailLoading =
      !effectiveDetail
      && Boolean(parsedDetail)
      && (parsedDetail?.kind === 'speech'
        ? speechListQuery.isLoading || speechTemplatesQuery.isLoading
        : transcriptionListQuery.isLoading || transcriptionTemplatesQuery.isLoading)

    return (
      <ProviderDetailPane
        nativeKey={stableDetailKey}
        nativeEmpty={!effectiveDetail && settings.group(undefined, settings.info(m.voice_empty()))}
        backLabel={m.voice_title()}
        title={isMobile ? (effectiveDetail?.name || undefined) : undefined}
        dirty={detailDirty}
        loading={detailLoading}
        onBack={() => {
          setDetailDirty(false)
          setMaterializedAlias(null)
          onCloseDetail()
        }}
      >
        {parsedDetail && effectiveDetail ? (
          <VoiceDetailView
            key={stableDetailKey}
            domain={parsedDetail.kind}
            provider={effectiveDetail}
            onProviderChange={(next) => {
              setLocalDetailOwnerKey(
                next.id ? buildVoiceDetailKey(parsedDetail.kind, next) : detailKey,
              )
              setLocalDetail(next)
            }}
            onMaterialized={(created: ProviderRecord) => {
              const typed = created as TemplateAudioProvider
              if (parsedDetail.kind === 'speech') {
                setOptimisticSpeech(typed)
              } else {
                setOptimisticTranscription(typed)
              }
              const nextKey = buildVoiceDetailKey(parsedDetail.kind, typed)
              setMaterializedAlias({ fromKey: stableDetailKey, toKey: nextKey })
              setLocalDetailOwnerKey(nextKey)
              setLocalDetail(typed)
              onOpenDetail(nextKey)
            }}
            onDeleted={() => {
              if (parsedDetail.kind === 'speech') setOptimisticSpeech(null)
              else setOptimisticTranscription(null)
              setMaterializedAlias(null)
              setLocalDetail(null)
              onCloseDetail()
            }}
            onDirtyChange={setDetailDirty}
          />
        ) : (
          <EmptyState
            bordered
            title={m.voice_empty()}
            action={
              <Button variant="secondary" size="sm" onClick={onCloseDetail}>
                {m.common_back()}
              </Button>
            }
          />
        )}
      </ProviderDetailPane>
    )
  }

  const keyword = searchQuery.trim().toLowerCase()
  function filterByName<T extends { readonly name?: string }>(items: readonly T[]): T[] {
    if (!keyword) return [...items]
    return items.filter((item) => (item.name ?? '').toLowerCase().includes(keyword))
  }

  const filteredSpeech = filterByName(catalogSpeechProviders)
  const filteredSpeechDrafts = filterByName(speechTemplateDrafts)
  const filteredTranscription = filterByName(catalogTranscriptionProviders)
  const filteredTranscriptionDrafts = filterByName(transcriptionTemplateDrafts)

  const speechListLoading =
    (speechListQuery.data === undefined && speechListQuery.isLoading)
    || (speechTemplatesQuery.data === undefined && speechTemplatesQuery.isLoading)
  const transcriptionListLoading =
    (transcriptionListQuery.data === undefined && transcriptionListQuery.isLoading)
    || (transcriptionTemplatesQuery.data === undefined && transcriptionTemplatesQuery.isLoading)

  const addProviderNames = [
    ...catalogSpeechProviders.map((item) => ({ name: item.name })),
    ...catalogTranscriptionProviders.map((item) => ({ name: item.name })),
  ]

  function renderAudioCard(
    kind: AudioDomain,
    provider: TemplateAudioProvider,
    isDraft: boolean,
  ) {
    const key = isDraft
      ? `${kind}:template:${provider.provider_template_id ?? provider.name}`
      : `${kind}:${provider.id ?? provider.name}`
    return (
      <BackendCard
        key={key}
        name={provider.name ?? ''}
        enabled={!isDraft && provider.enable !== false}
        leading={
          <span className="flex size-10 items-center justify-center rounded-full bg-avatar-bg">
            {provider.icon ? (
              <ProviderIcon icon={provider.icon} size={22} className="size-5.5">
                <span className="text-[12px] font-medium text-ink-3">
                  {avatarInitials(provider.name, '?')}
                </span>
              </ProviderIcon>
            ) : (
              <span className="text-[12px] font-medium text-ink-3">
                {avatarInitials(provider.name, '?')}
              </span>
            )}
          </span>
        }
        onClick={() => onOpenDetail(buildVoiceDetailKey(kind, provider))}
      />
    )
  }

  function toMobileAudioItem(
    kind: AudioDomain,
    provider: TemplateAudioProvider,
    isDraft: boolean,
  ): MobileProviderListItem {
    const key = isDraft
      ? `${kind}:template:${provider.provider_template_id ?? provider.name}`
      : `${kind}:${provider.id ?? provider.name}`
    return {
      key,
      name: provider.name ?? '',
      enabled: !isDraft && provider.enable !== false,
      leading: !native && (
        <span className="flex size-9 items-center justify-center rounded-full bg-avatar-bg">
          {provider.icon ? (
            <ProviderIcon icon={provider.icon} size={20} className="size-5">
              <span className="text-[12px] font-medium text-ink-3">
                {avatarInitials(provider.name, '?')}
              </span>
            </ProviderIcon>
          ) : (
            <span className="text-[12px] font-medium text-ink-3">
              {avatarInitials(provider.name, '?')}
            </span>
          )}
        </span>
      ),
      onClick: () => onOpenDetail(buildVoiceDetailKey(kind, provider)),
    }
  }

  const addDialogs = (
    <>
      <MediaProviderDialog
        open={addSpeechOpen}
        onOpenChange={onAddSpeechOpenChange}
        presetDomain="speech"
        providers={addProviderNames}
        query={speechTemplatesQuery}
        importModels={async (providerId) => {
          const raw = await importSpeechMutation.mutateAsync({ id: providerId, body: undefined })
          return raw as { created?: number; skipped?: number } | undefined
        }}
      />

      <MediaProviderDialog
        open={addTranscriptionOpen}
        onOpenChange={setAddTranscriptionOpen}
        presetDomain="transcription"
        providers={addProviderNames}
        query={transcriptionTemplatesQuery}
        importModels={async (providerId) => {
          const raw = await importTranscriptionMutation.mutateAsync({ id: providerId, body: undefined })
          return raw as { created?: number; skipped?: number } | undefined
        }}
      />
    </>
  )

  if (native) {
    if (addSpeechOpen || addTranscriptionOpen) return addDialogs
    return (
      <NativePanel
        {...native}
        loading={speechListLoading || transcriptionListLoading}
        groups={[
          ...native.groups,
          !speechListLoading && providerGroup('speech', m.voice_speakTitle(), [
            ...filteredSpeech.map(item => toMobileAudioItem('speech', item, false)),
            ...filteredSpeechDrafts.map(item => toMobileAudioItem('speech', item, true)),
          ], m.voice_speakHint()),
          settings.group(undefined, settings.action('addSpeech', m.common_add(), () => onAddSpeechOpenChange(true)),
            (speechListQuery.isError || speechTemplatesQuery.isError) && settings.action('retrySpeech', m.common_retry(),
              () => void Promise.all([speechListQuery.refetch(), speechTemplatesQuery.refetch()]), { description: m.common_loadFailed() })),
          !transcriptionListLoading && providerGroup('transcription', m.voice_listenTitle(), [
            ...filteredTranscription.map(item => toMobileAudioItem('transcription', item, false)),
            ...filteredTranscriptionDrafts.map(item => toMobileAudioItem('transcription', item, true)),
          ], m.voice_listenHint()),
          settings.group(undefined, settings.action('addTranscription', m.common_add(), () => setAddTranscriptionOpen(true)),
            (transcriptionListQuery.isError || transcriptionTemplatesQuery.isError) && settings.action('retryTranscription',
              m.common_retry(), () => void Promise.all([transcriptionListQuery.refetch(), transcriptionTemplatesQuery.refetch()]),
              { description: m.common_loadFailed() })),
        ]}
      />
    )
  }

  return (
    <TargetScope prefix="settings.providers.capabilities">
      <div className="space-y-8 max-md:space-y-6">
        <ProviderSectionGroup
          target="speech"
          title={m.voice_speakTitle()}
          description={m.voice_speakHint()}
          className="max-md:space-y-1.5"
          actions={
            <Button
              variant="secondary"
              size="xs"
              leadingIcon={<Plus size={13} strokeWidth={1.75} aria-hidden="true" />}
              onClick={() => onAddSpeechOpenChange(true)}
            >
              {m.common_add()}
            </Button>
          }
        >
          {speechListLoading ? (
            isMobile ? <MobileProviderListSkeleton count={2} /> : <BackendCardGridSkeleton count={2} />
          ) : filteredSpeech.length + filteredSpeechDrafts.length > 0 ? (
            isMobile ? (
              <MobileProviderList
                items={[
                  ...filteredSpeech.map((item) => toMobileAudioItem('speech', item, false)),
                  ...filteredSpeechDrafts.map((item) => toMobileAudioItem('speech', item, true)),
                ]}
              />
            ) : (
              <BackendCardGrid>
                {filteredSpeech.map((item) => renderAudioCard('speech', item, false))}
                {filteredSpeechDrafts.map((item) => renderAudioCard('speech', item, true))}
              </BackendCardGrid>
            )
          ) : (
            <p className="px-3.5 text-[12.5px] text-ink-3">{m.voice_empty()}</p>
          )}
        </ProviderSectionGroup>

        <ProviderSectionGroup
          target="transcription"
          title={m.voice_listenTitle()}
          description={m.voice_listenHint()}
          className="max-md:space-y-1.5"
          actions={
            <Button
              variant="secondary"
              size="xs"
              leadingIcon={<Plus size={13} strokeWidth={1.75} aria-hidden="true" />}
              onClick={() => setAddTranscriptionOpen(true)}
            >
              {m.common_add()}
            </Button>
          }
        >
          {transcriptionListLoading ? (
            isMobile ? <MobileProviderListSkeleton count={2} /> : <BackendCardGridSkeleton count={2} />
          ) : filteredTranscription.length + filteredTranscriptionDrafts.length > 0 ? (
            isMobile ? (
              <MobileProviderList
                items={[
                  ...filteredTranscription.map((item) =>
                    toMobileAudioItem('transcription', item, false),
                  ),
                  ...filteredTranscriptionDrafts.map((item) =>
                    toMobileAudioItem('transcription', item, true),
                  ),
                ]}
              />
            ) : (
              <BackendCardGrid>
                {filteredTranscription.map((item) => renderAudioCard('transcription', item, false))}
                {filteredTranscriptionDrafts.map((item) =>
                  renderAudioCard('transcription', item, true),
                )}
              </BackendCardGrid>
            )
          ) : (
            <p className="px-3.5 text-[12.5px] text-ink-3">{m.voice_empty()}</p>
          )}
        </ProviderSectionGroup>

        {addDialogs}
      </div>
    </TargetScope>
  )
}
