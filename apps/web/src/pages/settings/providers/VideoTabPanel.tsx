import { NativePanel, settings } from '@/shared/settings/native-panel'
import { providerGroup, useNativeProvider } from './native-providers'
import {
  BackendCard,
  BackendCardGrid,
  BackendCardGridSkeleton,
  Button,
  EmptyState,
  TargetScope,
  useUiTarget,
} from '@memohai/ui'
import { useState } from 'react'
import {
  isTemplateConfigured,
  providerDraftFromTemplate,
  useProviderTemplatesQuery,
  videoCapabilityQueries,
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
import { VideoDetailView, type TemplateVideoProvider } from './VideoDetailView'

function buildVideoDetailKey(provider: TemplateVideoProvider): string {
  return provider.id ? provider.id : `template:${provider.provider_template_id ?? ''}`
}

export interface VideoTabPanelProps {
  readonly searchQuery: string
  readonly detailKey?: string
  readonly onOpenDetail: (key: string) => void
  readonly onCloseDetail: () => void
  readonly addOpen: boolean
  readonly onAddOpenChange: (open: boolean) => void
}

export function VideoTabPanel({
  searchQuery,
  detailKey,
  onOpenDetail,
  onCloseDetail,
  addOpen,
  onAddOpenChange,
}: VideoTabPanelProps) {
  const m = useMessages()
  const native = useNativeProvider()
  const { ref, targetProps } = useUiTarget<HTMLDivElement>('settings.providers.capabilities.video', { absolute: true })
  const isMobile = useSettingsPages()
  const providersQuery = videoCapabilityQueries.useListQuery()
  const templatesQuery = useProviderTemplatesQuery({ domain: 'video' })
  const importVideoMutation = videoCapabilityQueries.useImportModelsMutation()

  const [optimisticProvider, setOptimisticProvider] = useState<TemplateVideoProvider | null>(null)
  const [localDetail, setLocalDetail] = useState<TemplateVideoProvider | null>(null)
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

  const providers = [...(providersQuery.data ?? [])].sort(
    (a, b) => Number(b.enable !== false) - Number(a.enable !== false),
  )
  const templates = templatesQuery.data ?? []

  const activeOptimistic =
    optimisticProvider?.id && !providers.some((item) => item.id === optimisticProvider.id)
      ? optimisticProvider
      : null

  const catalogProviders: TemplateVideoProvider[] = activeOptimistic
    ? [activeOptimistic, ...providers]
    : providers

  const templateDrafts: TemplateVideoProvider[] = templates
    .filter(
      (template) =>
        !isTemplateConfigured(template)
        && template.id !== activeOptimistic?.provider_template_id,
    )
    .map((template) => providerDraftFromTemplate(template) as TemplateVideoProvider)

  function resolveVideoDetail(): TemplateVideoProvider | null {
    if (!detailKey) return null
    if (detailKey.startsWith('template:')) {
      const tplId = detailKey.slice('template:'.length)
      if (activeOptimistic && activeOptimistic.provider_template_id === tplId) {
        return activeOptimistic
      }
      return templateDrafts.find((item) => item.provider_template_id === tplId) ?? null
    }
    return catalogProviders.find((item) => item.id === detailKey) ?? null
  }

  const resolvedDetail = resolveVideoDetail()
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
      && (detailKey.startsWith('template:')
        ? templatesQuery.isLoading || providersQuery.isLoading
        : providersQuery.isLoading)

    return (
      <ProviderDetailPane
        nativeKey={stableDetailKey}
        nativeEmpty={!effectiveDetail && settings.group(undefined, settings.info(m.video_empty()))}
        backLabel={m.video_title()}
        title={isMobile ? (effectiveDetail?.name || undefined) : undefined}
        dirty={detailDirty}
        loading={detailLoading}
        onBack={() => {
          setDetailDirty(false)
          setMaterializedAlias(null)
          onCloseDetail()
        }}
      >
        {effectiveDetail ? (
          <VideoDetailView
            key={stableDetailKey}
            provider={effectiveDetail}
            onProviderChange={(next) => {
              setLocalDetailOwnerKey(next.id ? buildVideoDetailKey(next) : detailKey)
              setLocalDetail(next)
            }}
            onMaterialized={(created: ProviderRecord) => {
              const typed = created as TemplateVideoProvider
              setOptimisticProvider(typed)
              const nextKey = buildVideoDetailKey(typed)
              setMaterializedAlias({ fromKey: stableDetailKey, toKey: nextKey })
              setLocalDetailOwnerKey(nextKey)
              setLocalDetail(typed)
              onOpenDetail(nextKey)
            }}
            onDeleted={() => {
              setOptimisticProvider(null)
              setMaterializedAlias(null)
              setLocalDetail(null)
              onCloseDetail()
            }}
            onDirtyChange={setDetailDirty}
          />
        ) : (
          <EmptyState
            bordered
            title={m.video_empty()}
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
  const filteredConfigured = keyword
    ? catalogProviders.filter((item) => (item.name ?? '').toLowerCase().includes(keyword))
    : catalogProviders
  const filteredDrafts = keyword
    ? templateDrafts.filter((item) => (item.name ?? '').toLowerCase().includes(keyword))
    : templateDrafts

  const listLoading =
    (providersQuery.data === undefined && providersQuery.isLoading)
    || (templatesQuery.data === undefined && templatesQuery.isLoading)

  function renderVideoCard(provider: TemplateVideoProvider, isDraft: boolean) {
    return (
      <BackendCard
        key={isDraft ? `template:${provider.provider_template_id ?? provider.name}` : provider.id}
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
        onClick={() => onOpenDetail(buildVideoDetailKey(provider))}
      />
    )
  }

  function toMobileVideoItem(
    provider: TemplateVideoProvider,
    isDraft: boolean,
  ): MobileProviderListItem {
    return {
      key: isDraft
        ? `template:${provider.provider_template_id ?? provider.name}`
        : (provider.id ?? provider.name ?? ''),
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
      onClick: () => onOpenDetail(buildVideoDetailKey(provider)),
    }
  }

  const addDialogs = (
    <>
      <MediaProviderDialog
        open={addOpen}
        onOpenChange={onAddOpenChange}
        presetDomain="video"
        providers={catalogProviders.map((item) => ({ name: item.name }))}
        query={templatesQuery}
        importModels={async (providerId) => {
          const raw = await importVideoMutation.mutateAsync({ id: providerId, body: undefined })
          return raw as { created?: number; skipped?: number } | undefined
        }}
      />
    </>
  )

  if (native) {
    if (addOpen) return addDialogs
    return (
      <NativePanel
        {...native}
        loading={listLoading}
        groups={[
          ...native.groups,
          (providersQuery.isError || templatesQuery.isError) && settings.group(undefined,
            settings.action('retry', m.common_retry(), () => void Promise.all([providersQuery.refetch(), templatesQuery.refetch()]),
              { description: m.common_loadFailed() })),
          !listLoading && providerGroup('video', m.video_title(), [
            ...filteredConfigured.map(item => toMobileVideoItem(item, false)),
            ...filteredDrafts.map(item => toMobileVideoItem(item, true)),
          ]),
        ]}
      />
    )
  }

  return (
    <TargetScope prefix="settings.providers.capabilities">
      <div ref={ref} {...targetProps}>
        {listLoading ? (
          isMobile ? <MobileProviderListSkeleton count={4} /> : <BackendCardGridSkeleton count={4} />
        ) : filteredConfigured.length + filteredDrafts.length > 0 ? (
          isMobile ? (
            <MobileProviderList
              items={[
                ...filteredConfigured.map((item) => toMobileVideoItem(item, false)),
                ...filteredDrafts.map((item) => toMobileVideoItem(item, true)),
              ]}
            />
          ) : (
            <BackendCardGrid>
              {filteredConfigured.map((item) => renderVideoCard(item, false))}
              {filteredDrafts.map((item) => renderVideoCard(item, true))}
            </BackendCardGrid>
          )
        ) : (
          <p className="px-3.5 text-[12.5px] text-ink-3">{m.video_empty()}</p>
        )}

        {addDialogs}
      </div>
    </TargetScope>
  )
}
