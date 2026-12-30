import { NativePanel, settings } from '@/shared/settings/native-panel'
import { providerGroup, useNativeProvider } from './native-providers'
import {
  BackendCard,
  BackendCardGrid,
  BackendCardGridSkeleton,
  Button,
  CalloutBanner,
  EmptyState,
  TargetScope,
  useUiTarget,
} from '@memohai/ui'
import { useState } from 'react'
import {
  fetchCapabilityQueries,
  providerConfigDefaults,
  searchCapabilityQueries,
} from '@/data'
import { webEnv } from '@/infra/env'
import { type Messages, useMessages } from '@/infra/i18n'
import { useSettingsPages } from '@/shared/routing'
import { ErrorCorrelation } from '@/shared/errors'
import { formatLocalizedApiError } from '@/shared/feedback/toast-error'
import { SearchProviderLogo } from '@/shared/icons'
import type {
  FetchProviderMetaRecord,
  FetchProviderRecord,
  SearchProviderMetaRecord,
  SearchProviderRecord,
} from './gallery-sections'
import { ProviderDetailPane } from './ProviderDetailPane'
import { MobileProviderList, MobileProviderListSkeleton } from './MobileProviderList'
import { ProviderSectionGroup } from './ProviderSectionGroup'
import {
  WebSearchDetailView,
  getFetchProviderDisplayName,
  getSearchProviderDisplayName,
  type WebProviderKind,
  type WebProviderRecord,
} from './WebSearchDetailView'

const BUILT_IN_PROVIDER = webEnv.builtInWebProvider

const BASE_SEARCH_PROVIDER_TYPES = [
  'brave',
  'bing',
  'google',
  'tavily',
  'sogou',
  'serper',
  'searxng',
  'jina',
  'exa',
  'bocha',
  'duckduckgo',
  'yandex',
  'deepseek',
] as const

function isSearchConfigured(provider: SearchProviderRecord): boolean {
  return Boolean(BUILT_IN_PROVIDER && provider.provider === BUILT_IN_PROVIDER) || Boolean(provider.id)
}

function isFetchConfigured(provider: FetchProviderRecord): boolean {
  return (
    provider.provider === 'native'
    || Boolean(BUILT_IN_PROVIDER && provider.provider === BUILT_IN_PROVIDER)
    || Boolean(provider.id)
  )
}

function isSearchEnabled(provider: SearchProviderRecord): boolean {
  return provider.enable !== false && isSearchConfigured(provider)
}

function isFetchEnabled(provider: FetchProviderRecord): boolean {
  return provider.enable !== false && isFetchConfigured(provider)
}

function catalogCardRank(enabled: boolean, configured: boolean): number {
  return enabled ? 0 : configured ? 1 : 2
}

function builtInFirstRank(provider: { readonly provider?: string }): number {
  return Boolean(BUILT_IN_PROVIDER && provider.provider === BUILT_IN_PROVIDER) ? 0 : 1
}

function parseWebDetailKey(
  detailKey: string | undefined,
): { readonly kind: WebProviderKind; readonly providerKey: string } | null {
  if (!detailKey) return null
  if (detailKey.startsWith('search:')) {
    return { kind: 'search', providerKey: detailKey.slice('search:'.length) }
  }
  if (detailKey.startsWith('fetch:')) {
    return { kind: 'fetch', providerKey: detailKey.slice('fetch:'.length) }
  }
  return null
}

function loadErrorDescription(error: unknown, m: Messages): string {
  const fallback = m.common_loadFailed()
  const message = formatLocalizedApiError(error, fallback, { m }).message
  return message !== fallback ? message : ''
}

export interface WebSearchTabPanelProps {
  readonly searchQuery: string
  readonly detailKey?: string
  readonly onOpenDetail: (key: string) => void
  readonly onCloseDetail: () => void
}

export function WebSearchTabPanel({
  searchQuery,
  detailKey,
  onOpenDetail,
  onCloseDetail,
}: WebSearchTabPanelProps) {
  const m = useMessages()
  const native = useNativeProvider()
  const { ref, targetProps } = useUiTarget<HTMLDivElement>('settings.providers.capabilities', { absolute: true })
  const isMobile = useSettingsPages()
  const searchListQuery = searchCapabilityQueries.useListQuery()
  const searchMetaQuery = searchCapabilityQueries.useMetaQuery()
  const fetchListQuery = fetchCapabilityQueries.useListQuery()
  const fetchMetaQuery = fetchCapabilityQueries.useMetaQuery()

  const [optimisticSearch, setOptimisticSearch] = useState<
    Record<string, SearchProviderRecord>
  >({})
  const [optimisticFetch, setOptimisticFetch] = useState<
    Record<string, FetchProviderRecord>
  >({})
  const [localDetail, setLocalDetail] = useState<WebProviderRecord | null>(null)
  const [localDetailOwnerKey, setLocalDetailOwnerKey] = useState<string | undefined>(detailKey)
  const [detailDirty, setDetailDirty] = useState(false)

  if (detailKey !== localDetailOwnerKey) {
    setLocalDetailOwnerKey(detailKey)
    setLocalDetail(null)
    setDetailDirty(false)
  }

  const searchProviders = (searchListQuery.data ?? []) as SearchProviderRecord[]
  const fetchProviders = (fetchListQuery.data ?? []) as FetchProviderRecord[]
  const searchMetas = (searchMetaQuery.data ?? []) as SearchProviderMetaRecord[]
  const fetchMetas = (fetchMetaQuery.data ?? []) as FetchProviderMetaRecord[]

  const searchReady =
    searchListQuery.data !== undefined && searchMetaQuery.data !== undefined
  const fetchReady =
    fetchListQuery.data !== undefined && fetchMetaQuery.data !== undefined

  const searchProviderTypes: readonly string[] = [
    ...(BUILT_IN_PROVIDER && searchMetas.some((item) => item.provider === BUILT_IN_PROVIDER) ? [BUILT_IN_PROVIDER] : []),
    ...BASE_SEARCH_PROVIDER_TYPES,
  ]

  const fetchProviderTypes: readonly string[] = (() => {
    const available = fetchMetas
      .map((item) => item.provider)
      .filter((item): item is string => Boolean(item))
    return [
      ...available.filter((item) => item === BUILT_IN_PROVIDER),
      ...available.filter((item) => item !== BUILT_IN_PROVIDER),
    ]
  })()

  const searchItems: SearchProviderRecord[] = searchReady
    ? searchProviderTypes
        .map((providerType) => {
          const meta = searchMetas.find((item) => item.provider === providerType)
          return (
            searchProviders.find((item) => item.provider === providerType)
            ?? optimisticSearch[providerType]
            ?? ({
              name: meta?.display_name ?? getSearchProviderDisplayName(providerType, m),
              provider: providerType as SearchProviderRecord['provider'],
              enable: providerType === BUILT_IN_PROVIDER,
              config: providerConfigDefaults(meta?.config_schema),
            } as SearchProviderRecord)
          )
        })
        .sort(
          (a, b) =>
            builtInFirstRank(a) - builtInFirstRank(b)
            || catalogCardRank(isSearchEnabled(a), isSearchConfigured(a))
              - catalogCardRank(isSearchEnabled(b), isSearchConfigured(b)),
        )
    : []

  const fetchItems: FetchProviderRecord[] = fetchReady
    ? fetchProviderTypes
        .map((providerType) => {
          const meta = fetchMetas.find((item) => item.provider === providerType)
          return (
            fetchProviders.find((item) => item.provider === providerType)
            ?? optimisticFetch[providerType]
            ?? ({
              name: meta?.display_name ?? getFetchProviderDisplayName(providerType, m),
              provider: providerType as FetchProviderRecord['provider'],
              enable: providerType === 'native' || providerType === BUILT_IN_PROVIDER,
              config: providerConfigDefaults(meta?.config_schema),
            } as FetchProviderRecord)
          )
        })
        .sort(
          (a, b) =>
            builtInFirstRank(a) - builtInFirstRank(b)
            || catalogCardRank(isFetchEnabled(a), isFetchConfigured(a))
              - catalogCardRank(isFetchEnabled(b), isFetchConfigured(b)),
        )
    : []

  const searchError =
    (searchListQuery.data === undefined ? searchListQuery.error : null)
    ?? (searchMetaQuery.data === undefined ? searchMetaQuery.error : null)
  const fetchError =
    (fetchListQuery.data === undefined ? fetchListQuery.error : null)
    ?? (fetchMetaQuery.data === undefined ? fetchMetaQuery.error : null)

  const searchBusy = searchListQuery.isFetching || searchMetaQuery.isFetching
  const fetchBusy = fetchListQuery.isFetching || fetchMetaQuery.isFetching
  const searchLoadFailed = Boolean(searchError)
  const fetchLoadFailed = Boolean(fetchError)
  const searchInitialLoading = !searchReady && searchBusy && !searchLoadFailed
  const fetchInitialLoading = !fetchReady && fetchBusy && !fetchLoadFailed

  function retrySearchLoad() {
    if (searchListQuery.data === undefined) void searchListQuery.refetch()
    if (searchMetaQuery.data === undefined) void searchMetaQuery.refetch()
  }

  function retryFetchLoad() {
    if (fetchListQuery.data === undefined) void fetchListQuery.refetch()
    if (fetchMetaQuery.data === undefined) void fetchMetaQuery.refetch()
  }

  function handleMaterialized(kind: WebProviderKind, nextProvider: WebProviderRecord) {
    const key = nextProvider.provider
    if (!key) return
    if (kind === 'search') {
      setOptimisticSearch((prev) => {
        const copy = { ...prev }
        if (!nextProvider.id) delete copy[key]
        else copy[key] = nextProvider as SearchProviderRecord
        return copy
      })
    } else {
      setOptimisticFetch((prev) => {
        const copy = { ...prev }
        if (!nextProvider.id) delete copy[key]
        else copy[key] = nextProvider as FetchProviderRecord
        return copy
      })
    }
  }

  const parsedDetail = parseWebDetailKey(detailKey)
  if (detailKey) {
    const activeKind: WebProviderKind = parsedDetail?.kind ?? 'search'
    const resolvedItem =
      parsedDetail?.kind === 'fetch'
        ? (fetchItems.find((item) => item.provider === parsedDetail.providerKey) ?? null)
        : parsedDetail?.kind === 'search'
          ? (searchItems.find((item) => item.provider === parsedDetail.providerKey) ?? null)
          : null

    const effectiveDetail =
      localDetailOwnerKey === detailKey && localDetail ? localDetail : resolvedItem
    const detailLoadError = activeKind === 'fetch' ? fetchError : searchError
    const detailLoadFailed = Boolean(detailLoadError)
    const detailRetrying = activeKind === 'fetch' ? fetchBusy : searchBusy
    const detailLoading =
      !detailLoadFailed
      && !effectiveDetail
      && (activeKind === 'fetch' ? !fetchReady && fetchBusy : !searchReady && searchBusy)

    return (
      <ProviderDetailPane
        nativeKey={detailKey}
        nativeEmpty={(detailLoadFailed || !parsedDetail || !effectiveDetail) && settings.group(undefined,
          settings.info(detailLoadFailed ? m.common_loadFailed() : activeKind === 'fetch' ? m.webSearch_emptyFetch() : m.webSearch_empty(),
            loadErrorDescription(detailLoadError, m) || undefined),
          detailLoadFailed && settings.action('retry', m.common_retry(), activeKind === 'fetch' ? retryFetchLoad : retrySearchLoad))}
        backLabel={m.webSearch_title()}
        title={isMobile ? (effectiveDetail?.name || undefined) : undefined}
        dirty={detailDirty}
        loading={detailLoading}
        onBack={() => {
          setDetailDirty(false)
          onCloseDetail()
        }}
      >
        {detailLoadFailed ? (
          <CalloutBanner
            tone="danger"
            title={m.common_loadFailed()}
            description={loadErrorDescription(detailLoadError, m) || undefined}
            details={<ErrorCorrelation error={detailLoadError} compact />}
            action={
              <Button
                variant="secondary"
                size="sm"
                loading={detailRetrying}
                onClick={() => (activeKind === 'fetch' ? retryFetchLoad() : retrySearchLoad())}
              >
                {m.common_retry()}
              </Button>
            }
          />
        ) : parsedDetail && effectiveDetail ? (
          <WebSearchDetailView
            key={detailKey}
            kind={parsedDetail.kind}
            provider={effectiveDetail}
            onProviderChange={(next) => {
              setLocalDetailOwnerKey(detailKey)
              setLocalDetail(next)
            }}
            onMaterialized={(next) => {
              handleMaterialized(parsedDetail.kind, next)
              setLocalDetailOwnerKey(detailKey)
              setLocalDetail(next)
            }}
            onDirtyChange={setDetailDirty}
          />
        ) : (
          <EmptyState
            bordered
            title={activeKind === 'fetch' ? m.webSearch_emptyFetch() : m.webSearch_empty()}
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
  const filteredSearchItems = keyword
    ? searchItems.filter((item) => (item.name ?? '').toLowerCase().includes(keyword))
    : searchItems
  const filteredFetchItems = keyword
    ? fetchItems.filter((item) => (item.name ?? '').toLowerCase().includes(keyword))
    : fetchItems

  if (native) {
    return (
      <NativePanel
        {...native}
        loading={searchInitialLoading || fetchInitialLoading}
        groups={[
          ...native.groups,
          searchLoadFailed && settings.group(undefined, settings.action('retrySearch', m.common_retry(), retrySearchLoad,
            { description: loadErrorDescription(searchError, m) || m.common_loadFailed() })),
          !searchInitialLoading && !searchLoadFailed && providerGroup('search', m.webSearch_searchProviders(),
            filteredSearchItems.map(provider => ({
              key: provider.provider ?? provider.name ?? '', name: provider.name ?? '', enabled: isSearchEnabled(provider),
              onClick: () => { if (provider.provider) onOpenDetail(`search:${provider.provider}`) },
            })), m.webSearch_searchHint()),
          fetchLoadFailed && settings.group(undefined, settings.action('retryFetch', m.common_retry(), retryFetchLoad,
            { description: loadErrorDescription(fetchError, m) || m.common_loadFailed() })),
          !fetchInitialLoading && !fetchLoadFailed && providerGroup('fetch', m.webSearch_fetchProviders(),
            filteredFetchItems.map(provider => ({
              key: provider.provider ?? provider.name ?? '', name: provider.name ?? '', enabled: isFetchEnabled(provider),
              onClick: () => { if (provider.provider) onOpenDetail(`fetch:${provider.provider}`) },
            })), m.webSearch_fetchHint()),
        ]}
      />
    )
  }

  return (
    <TargetScope prefix="settings.providers.capabilities">
      <div ref={ref} {...targetProps} className="space-y-8 max-md:space-y-6">
        <ProviderSectionGroup
          target="search"
          title={m.webSearch_searchProviders()}
          description={m.webSearch_searchHint()}
          className="max-md:space-y-1.5"
        >
          {searchInitialLoading ? (
            isMobile ? <MobileProviderListSkeleton count={4} /> : <BackendCardGridSkeleton count={4} />
          ) : searchLoadFailed ? (
            <CalloutBanner
              tone="danger"
              title={m.common_loadFailed()}
              description={loadErrorDescription(searchError, m) || undefined}
              details={<ErrorCorrelation error={searchError} compact />}
              action={
                <Button
                  variant="secondary"
                  size="sm"
                  loading={searchBusy}
                  onClick={retrySearchLoad}
                >
                  {m.common_retry()}
                </Button>
              }
            />
          ) : filteredSearchItems.length > 0 ? (
            isMobile ? (
              <MobileProviderList
                items={filteredSearchItems.map((provider) => ({
                  key: provider.provider ?? provider.name ?? '',
                  name: provider.name ?? '',
                  enabled: isSearchEnabled(provider),
                  leading: (
                    <SearchProviderLogo
                      provider={provider.provider ?? ''}
                      size="md"
                      className="size-9"
                    />
                  ),
                  onClick: () => {
                    if (provider.provider) {
                      onOpenDetail(`search:${provider.provider}`)
                    }
                  },
                }))}
              />
            ) : (
              <BackendCardGrid>
                {filteredSearchItems.map((provider) => (
                  <BackendCard
                    key={provider.provider}
                    name={provider.name ?? ''}
                    enabled={isSearchEnabled(provider)}
                    leading={<SearchProviderLogo provider={provider.provider ?? ''} size="md" />}
                    onClick={() => {
                      if (provider.provider) {
                        onOpenDetail(`search:${provider.provider}`)
                      }
                    }}
                  />
                ))}
              </BackendCardGrid>
            )
          ) : (
            <p className="px-3.5 text-[12.5px] text-ink-3">{m.webSearch_empty()}</p>
          )}
        </ProviderSectionGroup>

        <ProviderSectionGroup
          target="fetch"
          title={m.webSearch_fetchProviders()}
          description={m.webSearch_fetchHint()}
          className="max-md:space-y-1.5"
        >
          {fetchInitialLoading ? (
            isMobile ? <MobileProviderListSkeleton count={3} /> : <BackendCardGridSkeleton count={3} />
          ) : fetchLoadFailed ? (
            <CalloutBanner
              tone="danger"
              title={m.common_loadFailed()}
              description={loadErrorDescription(fetchError, m) || undefined}
              details={<ErrorCorrelation error={fetchError} compact />}
              action={
                <Button
                  variant="secondary"
                  size="sm"
                  loading={fetchBusy}
                  onClick={retryFetchLoad}
                >
                  {m.common_retry()}
                </Button>
              }
            />
          ) : filteredFetchItems.length > 0 ? (
            isMobile ? (
              <MobileProviderList
                items={filteredFetchItems.map((provider) => ({
                  key: provider.provider ?? provider.name ?? '',
                  name: provider.name ?? '',
                  enabled: isFetchEnabled(provider),
                  leading: (
                    <SearchProviderLogo
                      provider={provider.provider ?? ''}
                      size="md"
                      className="size-9"
                    />
                  ),
                  onClick: () => {
                    if (provider.provider) {
                      onOpenDetail(`fetch:${provider.provider}`)
                    }
                  },
                }))}
              />
            ) : (
              <BackendCardGrid>
                {filteredFetchItems.map((provider) => (
                  <BackendCard
                    key={provider.provider}
                    name={provider.name ?? ''}
                    enabled={isFetchEnabled(provider)}
                    leading={<SearchProviderLogo provider={provider.provider ?? ''} size="md" />}
                    onClick={() => {
                      if (provider.provider) {
                        onOpenDetail(`fetch:${provider.provider}`)
                      }
                    }}
                  />
                ))}
              </BackendCardGrid>
            )
          ) : (
            <p className="px-3.5 text-[12.5px] text-ink-3">{m.webSearch_emptyFetch()}</p>
          )}
        </ProviderSectionGroup>
      </div>
    </TargetScope>
  )
}
