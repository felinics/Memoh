import {
  Button,
  CalloutBanner,
  DetailPane,
  SettingsSection,
  TablePaginationBar,
  useIsMobileViewport,
} from '@memohai/ui'
import { useState } from 'react'
import {
  categoryDisplayName,
  useSupermarketAppsQuery,
  useSupermarketCategoriesQuery,
} from '@/data'
import { useLocale, useMessages } from '@/infra/i18n'
import { NativePanel, settings, useNativePanel } from '@/shared/settings/native-panel'
import { nativeApps, nativePagination } from './native-catalog'
import { ErrorCorrelation } from '@/shared/errors'
import { CatalogApps, CatalogAppsSkeleton } from './AppCard'

const PAGE_SIZE = 50

export interface SupermarketCategoryViewProps {
  readonly categoryId: string
  readonly embedded: boolean
  readonly initialPage?: number
  readonly onBack: () => void
  readonly onOpenApp: (registryId: string, appId: string, page: number) => void
}

export function SupermarketCategoryView({
  categoryId,
  embedded,
  initialPage = 1,
  onBack,
  onOpenApp,
}: SupermarketCategoryViewProps) {
  const m = useMessages()
  const native = useNativePanel()
  const { locale } = useLocale()
  const isMobile = useIsMobileViewport()
  const titleInSection = embedded && !isMobile
  const [page, setPage] = useState(initialPage)
  const [prevCategoryId, setPrevCategoryId] = useState(categoryId)
  if (categoryId !== prevCategoryId) {
    setPrevCategoryId(categoryId)
    setPage(1)
  }

  const categoriesQuery = useSupermarketCategoriesQuery()
  const category = (categoriesQuery.data?.data ?? []).find((item) => item.id === categoryId)
  const title = categoryDisplayName(category, category?.name || categoryId, locale)

  const appsQuery = useSupermarketAppsQuery({
    category: categoryId,
    page,
    limit: PAGE_SIZE,
    sort: 'relevance',
  })

  const apps = appsQuery.data?.data ?? []
  const total = appsQuery.data?.total ?? 0
  const showPagination = page > 1 || page * PAGE_SIZE < total

  function openApp(registryId: string, appId: string) {
    onOpenApp(registryId, appId, page)
  }

  if (native) {
    return (
      <NativePanel
        name={`supermarket/category/${categoryId}`}
        title={title}
        onBack={onBack}
        loading={appsQuery.isPending}
        groups={[
          appsQuery.isError && settings.group(undefined, settings.action('retry', m.common_retry(),
            () => void appsQuery.refetch(), { description: m.supermarket_loadError() })),
          appsQuery.isSuccess && settings.group(undefined,
            !apps.length && settings.info(m.supermarket_noAppResults()),
            ...nativeApps(apps, locale, openApp)),
          showPagination && nativePagination(m, page, PAGE_SIZE, total, appsQuery.isFetching, setPage),
        ]}
      />
    )
  }

  const results = appsQuery.isPending ? (
    <CatalogAppsSkeleton count={6} embedded={embedded} />
  ) : appsQuery.isError ? (
    <CalloutBanner
      tone="danger"
      title={m.supermarket_loadError()}
      action={
        <Button
          type="button"
          variant="secondary"
          size="xs"
          onClick={() => void appsQuery.refetch()}
        >
          {m.common_retry()}
        </Button>
      }
      details={<ErrorCorrelation error={appsQuery.error} compact />}
    />
  ) : apps.length === 0 ? (
    <div className="py-10 text-center text-[13px] text-ink-3">
      {m.supermarket_noAppResults()}
    </div>
  ) : (
    <div className="space-y-4">
      <CatalogApps apps={apps} embedded={embedded} onOpen={openApp} />

      {showPagination && (
        <TablePaginationBar
          mode="offset"
          page={page}
          pageSize={PAGE_SIZE}
          total={total}
          disabled={appsQuery.isFetching}
          previousLabel={m.supermarket_previousPage()}
          nextLabel={m.supermarket_nextPage()}
          onPageChange={setPage}
        />
      )}
    </div>
  )

  return (
    <DetailPane
      backLabel={embedded ? m.common_back() : m.sidebar_supermarket()}
      title={titleInSection ? undefined : title}
      onBack={onBack}
    >
      {titleInSection ? (
        <SettingsSection unframed title={title}>
          {results}
        </SettingsSection>
      ) : results}
    </DetailPane>
  )
}
