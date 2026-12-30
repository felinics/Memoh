import { workspaceExtensions } from '@/data/edition-extensions'
import { NativePanel, settings } from '@/shared/settings/native-panel'
import { providerGroup, useNativeProvider } from './native-providers'
import {
  BackendCard,
  BackendCardGrid,
  BackendCardGridSkeleton,
  Button,
  CalloutBanner,
  EmptyState,
  TablePaginationBar,
  TargetScope,
} from '@memohai/ui'
import { Box, Boxes, ChevronRight, Plus, Search } from 'lucide-react'
import { useState } from 'react'
import {
  MODEL_SOURCES,
  findModelSource,
  groupModelSources,
  isMonochromeLogo,
  modelSourceLogo,
  providerCatalogEntry,
  providerDraftFromSource,
  providerGalleryEntry,
  providerLogo,
  useModelsQuery,
  useProvidersQuery,
  type ModelSource,
} from '@/data'
import { useMessages } from '@/infra/i18n'
import { useSettingsPages } from '@/shared/routing'
import { ErrorCorrelation } from '@/shared/errors'
import { formatLocalizedApiError } from '@/shared/feedback/toast-error'
import { ProviderIcon } from '@/shared/icons'
import { ProviderDetailPane } from './ProviderDetailPane'
import { AddProviderDialog } from './AddProviderDialog'
import {
  avatarInitials,
  pageSections,
  type GallerySection,
  type ProviderRecord,
} from './gallery-sections'
import { MobileProviderList, MobileProviderListSkeleton } from './MobileProviderList'
import { ModelsDetailView } from './ModelsDetailView'
import { ProviderSectionGroup } from './ProviderSectionGroup'

const PAGE_SIZE = 20

type GalleryCard =
  | { readonly kind: 'provider'; readonly key: string; readonly provider: ProviderRecord }
  | { readonly kind: 'source'; readonly key: string; readonly source: ModelSource }

interface CardSection extends GallerySection<GalleryCard> {
  readonly title: string
}

function sourceSubtitle(item: ModelSource): string {
  return item.base_url.replace(/^https?:\/\//, '') || item.client_type
}

function providerSubtitle(provider: ProviderRecord): string {
  if (workspaceExtensions().providerManaged?.(provider)) return ''
  const baseUrl = (provider.config as Record<string, unknown> | undefined)?.base_url
  if (typeof baseUrl === 'string' && baseUrl) {
    return baseUrl.replace(/^https?:\/\//, '')
  }
  return provider.client_type ?? ''
}

export interface ModelsTabPanelProps {
  readonly searchQuery: string
  readonly detailKey?: string
  readonly onOpenDetail: (key: string) => void
  readonly onCloseDetail: () => void
  readonly addOpen: boolean
  readonly onAddOpenChange: (open: boolean) => void
}

export function ModelsTabPanel({
  searchQuery,
  detailKey,
  onOpenDetail,
  onCloseDetail,
  addOpen,
  onAddOpenChange,
}: ModelsTabPanelProps) {
  const m = useMessages()
  const native = useNativeProvider()
  const isMobile = useSettingsPages()
  const providersQuery = useProvidersQuery()
  const modelsQuery = useModelsQuery()

  const [currentPage, setCurrentPage] = useState(1)
  const [prevSearch, setPrevSearch] = useState(searchQuery)
  const [optimisticProvider, setOptimisticProvider] = useState<ProviderRecord | null>(null)
  const [localDetailProvider, setLocalDetailProvider] = useState<ProviderRecord | null>(null)
  const [localDetailOwnerKey, setLocalDetailOwnerKey] = useState<string | undefined>(detailKey)
  const [materializedAlias, setMaterializedAlias] = useState<{
    readonly fromKey: string
    readonly toKey: string
  } | null>(null)
  const [detailDirty, setDetailDirty] = useState(false)

  if (searchQuery !== prevSearch) {
    setPrevSearch(searchQuery)
    setCurrentPage(1)
  }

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
      setLocalDetailProvider(null)
      setDetailDirty(false)
    }
  }

  const rawProviders = providersQuery.data ?? []
  const sortedProviders = [...rawProviders].sort(
    (a, b) => Number(b.enable !== false) - Number(a.enable !== false),
  )

  const activeOptimistic =
    optimisticProvider?.id && !sortedProviders.some((item) => item.id === optimisticProvider.id)
      ? optimisticProvider
      : null

  const catalogProviders = activeOptimistic
    ? [activeOptimistic, ...sortedProviders]
    : sortedProviders

  const configuredEntryIds = new Set<string>()
  for (const provider of catalogProviders) {
    const entry = providerGalleryEntry(provider)
    if (entry) configuredEntryIds.add(entry.id)
  }

  const availableSources = MODEL_SOURCES.filter((item) => !configuredEntryIds.has(item.id))

  const modelCountByProvider = new Map<string, number>()
  for (const model of modelsQuery.data ?? []) {
    if (!model.provider_id) continue
    modelCountByProvider.set(
      model.provider_id,
      (modelCountByProvider.get(model.provider_id) ?? 0) + 1,
    )
  }

  const providersLoadFailed = Boolean(providersQuery.error) && providersQuery.data === undefined
  const providersLoadFailedDetail = providersLoadFailed
    ? formatLocalizedApiError(providersQuery.error, m.provider_loadFailed(), { m }).message
    : ''
  const listLoading =
    !providersLoadFailed && providersQuery.data === undefined && providersQuery.isLoading

  // Resolve detail provider for `detailKey` (provider id OR `source:<id>`).
  function resolveDetailProvider(key: string | undefined): ProviderRecord | null {
    if (!key) return null
    if (key.startsWith('source:')) {
      const sourceId = key.slice('source:'.length)
      // If just materialized from this draft, keep showing the materialized provider until route catches up.
      if (activeOptimistic) {
        const entry = providerCatalogEntry(activeOptimistic)
        if (entry?.id === sourceId) return activeOptimistic
      }
      const sourceEntry = findModelSource(sourceId)
      if (!sourceEntry) return null
      return providerDraftFromSource(sourceEntry) as ProviderRecord
    }
    return catalogProviders.find((item) => item.id === key) ?? null
  }

  const resolvedDetail = resolveDetailProvider(detailKey)
  const effectiveDetailProvider =
    localDetailProvider
    && (localDetailOwnerKey === detailKey
      || (isMaterializedMatch && localDetailOwnerKey === materializedAlias?.toKey))
      ? localDetailProvider
      : resolvedDetail

  if (detailKey) {
    const stableDetailKey = isMaterializedMatch ? materializedAlias!.fromKey : detailKey
    const isDetailLoading =
      !providersLoadFailed && !effectiveDetailProvider && providersQuery.isLoading

    return (
      <ProviderDetailPane
        nativeKey={stableDetailKey}
        nativeEmpty={!effectiveDetailProvider && settings.group(undefined,
          settings.info(providersLoadFailed ? m.provider_loadFailed() : m.provider_emptyTitle(), providersLoadFailedDetail),
          providersLoadFailed && settings.action('retry', m.common_retry(), () => void providersQuery.refetch()))}
        backLabel={m.models_title()}
        title={isMobile ? (effectiveDetailProvider?.name || undefined) : undefined}
        dirty={detailDirty}
        loading={isDetailLoading}
        onBack={() => {
          setDetailDirty(false)
          setMaterializedAlias(null)
          onCloseDetail()
        }}
      >
        {effectiveDetailProvider ? (
          <ModelsDetailView
            key={stableDetailKey}
            provider={effectiveDetailProvider}
            onProviderChange={(next) => {
              setLocalDetailOwnerKey(next.id ?? detailKey)
              setLocalDetailProvider(next)
            }}
            onMaterialized={(created) => {
              setOptimisticProvider(created)
              if (created.id) {
                setMaterializedAlias({ fromKey: stableDetailKey, toKey: created.id })
                setLocalDetailOwnerKey(created.id)
                setLocalDetailProvider(created)
                onOpenDetail(created.id)
              }
            }}
            onDeleted={() => {
              setOptimisticProvider(null)
              setDetailDirty(false)
              setMaterializedAlias(null)
              setLocalDetailProvider(null)
              onCloseDetail()
            }}
            onDirtyChange={setDetailDirty}
          />
        ) : providersLoadFailed ? (
          <CalloutBanner
            tone="danger"
            title={m.provider_loadFailed()}
            description={providersLoadFailedDetail || undefined}
            details={<ErrorCorrelation error={providersQuery.error} compact />}
            action={
              <Button
                variant="secondary"
                size="sm"
                loading={providersQuery.isFetching}
                onClick={() => void providersQuery.refetch()}
              >
                {m.common_retry()}
              </Button>
            }
          />
        ) : (
          <EmptyState
            bordered
            icon={<Box size={20} strokeWidth={1.65} aria-hidden="true" />}
            title={m.provider_emptyTitle()}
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
  const filteredProviders = keyword
    ? catalogProviders.filter((provider) => {
        const name = (provider.name ?? '').toLowerCase()
        const subtitle = providerSubtitle(provider).toLowerCase()
        return name.includes(keyword) || subtitle.includes(keyword)
      })
    : catalogProviders

  const filteredSources = keyword
    ? availableSources.filter(
        (item) =>
          item.name.toLowerCase().includes(keyword)
          || item.id.toLowerCase().includes(keyword)
          || item.base_url.toLowerCase().includes(keyword),
      )
    : availableSources

  const { subscriptions, others } = groupModelSources(filteredSources)

  const gallerySections: CardSection[] = [
    {
      key: 'configured',
      title: m.provider_gallery_configured(),
      items: filteredProviders.map((provider) => ({
        kind: 'provider' as const,
        key: provider.id ?? provider.name ?? '',
        provider,
      })),
    },
    {
      key: 'subscriptions',
      title: m.provider_gallery_subscriptions(),
      items: subscriptions.map((source) => ({
        kind: 'source' as const,
        key: `source:${source.id}`,
        source,
      })),
    },
    {
      key: 'others',
      title: m.provider_gallery_others(),
      items: others.map((source) => ({
        kind: 'source' as const,
        key: `source:${source.id}`,
        source,
      })),
    },
  ]

  const cardCount = filteredProviders.length + filteredSources.length
  const pageCount = Math.max(1, Math.ceil(cardCount / PAGE_SIZE))
  const safePage = Math.min(currentPage, pageCount)
  const pagedSections = pageSections(gallerySections, safePage, PAGE_SIZE)

  function mobileItem(card: GalleryCard) {
    if (card.kind === 'provider') {
      const logo = providerLogo(card.provider)
      const count = card.provider.id
        ? (modelCountByProvider.get(card.provider.id) ?? 0)
        : 0
      return {
        key: card.key,
        name: card.provider.name ?? '',
        subtitle: providerSubtitle(card.provider),
        enabled: card.provider.enable !== false,
        modelCount: count,
        leading: (
          <span className="flex size-9 items-center justify-center rounded-full bg-avatar-bg">
            {logo ? (
              <ProviderIcon
                icon={logo}
                monochrome={isMonochromeLogo(logo)}
                size={20}
                className="size-5"
              >
                <span className="text-[12px] font-medium text-ink-3">
                  {avatarInitials(card.provider.name, '?')}
                </span>
              </ProviderIcon>
            ) : (
              <span className="text-[12px] font-medium text-ink-3">
                {avatarInitials(card.provider.name, '?')}
              </span>
            )}
          </span>
        ),
        onClick: () => {
          if (card.provider.id) {
            onOpenDetail(card.provider.id)
          }
        },
      }
    }

    const sourceLogo = modelSourceLogo(card.source)
    return {
      key: card.key,
      name: card.source.name,
      subtitle: sourceSubtitle(card.source),
      leading: (
        <span className="flex size-9 items-center justify-center rounded-full bg-avatar-bg">
          <ProviderIcon
            icon={sourceLogo}
            monochrome={isMonochromeLogo(sourceLogo)}
            size={20}
            className="size-5"
          >
            <span className="text-[12px] font-medium text-ink-3">
              {avatarInitials(card.source.name, '?')}
            </span>
          </ProviderIcon>
        </span>
      ),
      onClick: () => onOpenDetail(`source:${card.source.id}`),
    }
  }

  const addDialogs = (
    <>
      <AddProviderDialog
        open={addOpen}
        onOpenChange={onAddOpenChange}
        providers={catalogProviders}
        sources={MODEL_SOURCES}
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
          providersLoadFailed && settings.group(undefined,
            settings.info(m.provider_loadFailed(), providersLoadFailedDetail),
            settings.action('retry', m.common_retry(), () => void providersQuery.refetch())),
          !listLoading && !cardCount && settings.group(undefined, settings.info(m.provider_searchNoResults())),
          ...gallerySections.filter(section => section.items.length)
            .map(section => providerGroup(section.key, section.title, section.items.map(mobileItem))),
        ]}
      />
    )
  }

  return (
    <TargetScope prefix="settings.providers">
      <div className="space-y-6">
        {listLoading ? (
          isMobile ? <MobileProviderListSkeleton count={6} /> : <BackendCardGridSkeleton count={6} />
        ) : catalogProviders.length + availableSources.length > 0 ? (
          <div className="flex flex-col gap-5">
            {providersLoadFailed && (
              <CalloutBanner
                tone="danger"
                title={m.provider_loadFailed()}
                description={providersLoadFailedDetail || undefined}
                details={<ErrorCorrelation error={providersQuery.error} compact />}
                action={
                  <Button
                    variant="secondary"
                    size="sm"
                    loading={providersQuery.isFetching}
                    onClick={() => void providersQuery.refetch()}
                  >
                    {m.common_retry()}
                  </Button>
                }
              />
            )}

            {cardCount === 0 ? (
              <EmptyState
                icon={<Search size={20} strokeWidth={1.65} aria-hidden="true" />}
                title={m.provider_searchNoResults()}
              />
            ) : isMobile ? (
              <div className="space-y-6">
                {pagedSections.map((section) => (
                  <ProviderSectionGroup
                    key={section.key}
                    title={section.title}
                    className="space-y-1.5"
                  >
                    <MobileProviderList
                      items={section.items.map(mobileItem)}
                    />
                  </ProviderSectionGroup>
                ))}
              </div>
            ) : (
              <div className="space-y-7">
                {pagedSections.map((section) => (
                  <ProviderSectionGroup key={section.key} title={section.title}>
                    <BackendCardGrid>
                      {section.items.map((card) => {
                        if (card.kind === 'provider') {
                          const logo = providerLogo(card.provider)
                          const count = card.provider.id
                            ? (modelCountByProvider.get(card.provider.id) ?? 0)
                            : 0
                          return (
                            <BackendCard
                              key={card.key}
                              name={card.provider.name ?? ''}
                              subtitle={providerSubtitle(card.provider)}
                              enabled={card.provider.enable !== false}
                              leading={
                                <span className="flex size-10 items-center justify-center rounded-full bg-avatar-bg">
                                  {logo ? (
                                    <ProviderIcon
                                      icon={logo}
                                      monochrome={isMonochromeLogo(logo)}
                                      size={22}
                                      className="size-5.5"
                                    >
                                      <span className="text-[12px] font-medium text-ink-3">
                                        {avatarInitials(card.provider.name, '?')}
                                      </span>
                                    </ProviderIcon>
                                  ) : (
                                    <span className="text-[12px] font-medium text-ink-3">
                                      {avatarInitials(card.provider.name, '?')}
                                    </span>
                                  )}
                                </span>
                              }
                              trailing={
                                count > 0 ? (
                                  <span className="inline-flex shrink-0 items-center gap-1 text-[12px] text-ink-3 tabular-nums">
                                    <Boxes size={14} strokeWidth={1.65} aria-hidden="true" />
                                    {count}
                                  </span>
                                ) : (
                                  <ChevronRight
                                    size={16}
                                    strokeWidth={1.65}
                                    className="shrink-0 text-ink-3"
                                    aria-hidden="true"
                                  />
                                )
                              }
                              onClick={() => {
                                if (card.provider.id) {
                                  onOpenDetail(card.provider.id)
                                }
                              }}
                            />
                          )
                        }

                        const sourceLogo = modelSourceLogo(card.source)
                        return (
                          <BackendCard
                            key={card.key}
                            name={card.source.name}
                            subtitle={sourceSubtitle(card.source)}
                            leading={
                              <span className="flex size-10 items-center justify-center rounded-full bg-avatar-bg">
                                <ProviderIcon
                                  icon={sourceLogo}
                                  monochrome={isMonochromeLogo(sourceLogo)}
                                  size={22}
                                  className="size-5.5"
                                >
                                  <span className="text-[12px] font-medium text-ink-3">
                                    {avatarInitials(card.source.name, '?')}
                                  </span>
                                </ProviderIcon>
                              </span>
                            }
                            onClick={() => onOpenDetail(`source:${card.source.id}`)}
                          />
                        )
                      })}
                    </BackendCardGrid>
                  </ProviderSectionGroup>
                ))}
              </div>
            )}

            {pageCount > 1 && (
              <TablePaginationBar
                mode="offset"
                page={safePage}
                pageSize={PAGE_SIZE}
                total={cardCount}
                onPageChange={setCurrentPage}
                className="px-0"
              />
            )}
          </div>
        ) : (
          <EmptyState
            bordered
            icon={<Box size={22} strokeWidth={1.65} aria-hidden="true" />}
            title={m.provider_emptyTitle()}
            description={m.provider_emptyDescription()}
            action={
              <Button
                variant="secondary"
                size="sm"
                leadingIcon={<Plus size={14} strokeWidth={1.75} aria-hidden="true" />}
                onClick={() => onAddOpenChange(true)}
              >
                {m.provider_addBtn()}
              </Button>
            }
          />
        )}

        {addDialogs}
      </div>
    </TargetScope>
  )
}
