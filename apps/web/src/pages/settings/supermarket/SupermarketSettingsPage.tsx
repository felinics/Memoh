import { useRouter, useRouterState } from '@tanstack/react-router'
import {
  Button,
  CalloutBanner,
  DetailPane,
  SearchInput,
  MobileTopBarButton,
  ModalShellTitleAction,
  SettingsSection,
  Skeleton,
  TablePaginationBar,
  TargetScope,
} from '@memohai/ui'
import { ChevronRight, ExternalLink, Plus, X } from 'lucide-react'
import { useEffect, useLayoutEffect, useRef, useState } from 'react'
import {
  categoryDisplayName,
  useSupermarketAppsQuery,
  useSupermarketCategoriesQuery,
  useSupermarketPreviews,
  type AppCategory,
} from '@/data'
import { getBrowserHost } from '@/infra/browser-host'
import { useLocale, useMessages } from '@/infra/i18n'
import { NativePanel, settings, useNativePanel } from '@/shared/settings/native-panel'
import { nativeApps, nativePagination } from './native-catalog'
import { ErrorCorrelation } from '@/shared/errors'
import {
  backOrSettingsOverlay,
  useSettingsPages,
  buildSettingsHash,
  navigateToSettings,
  normalizeLocationSearch,
  parseSettingsHash,
  switchSettingsSection,
} from '@/shared/routing'
import { CatalogApps, CatalogAppsSkeleton } from './AppCard'
import { SECTION_PREVIEW_LIMIT, browsableCategories } from './category-sections'
import { SupermarketAppDetailView } from './SupermarketAppDetailView'
import { SupermarketCategoryView } from './SupermarketCategoryView'

const SUBMIT_URL = 'https://github.com/felinics/supermarket'
const SEARCH_PAGE_SIZE = 50
const SEARCH_DEBOUNCE_MS = 300

interface CategoryView {
  readonly kind: 'category'
  readonly categoryId: string
  readonly page?: number
}

type SupermarketView =
  | { readonly kind: 'home' }
  | CategoryView
  | {
      readonly kind: 'app'
      readonly registryId: string
      readonly appId: string
      readonly revision?: string
      readonly category?: CategoryView
    }

function parseSupermarketSubpath(
  subpath: readonly string[],
  embeddedParams: Record<string, string>,
): SupermarketView {
  if (subpath[0] === 'category' && subpath[1]) {
    return { kind: 'category', categoryId: subpath[1] }
  }
  if (subpath[0] === 'app' && subpath[1] && subpath[2]) {
    return {
      kind: 'app',
      registryId: subpath[1],
      appId: subpath[2],
      revision: embeddedParams.revision || undefined,
    }
  }
  if (subpath[0] && subpath[1] && subpath[0] !== 'category' && subpath[0] !== 'app') {
    return {
      kind: 'app',
      registryId: subpath[0],
      appId: subpath[1],
      revision: embeddedParams.revision || undefined,
    }
  }
  return { kind: 'home' }
}

function CategorySectionBlock({
  appsQuery,
  category,
  embedded,
  onOpenCategory,
  onOpenApp,
}: {
  readonly appsQuery: ReturnType<typeof useSupermarketPreviews>[number]
  readonly category: AppCategory
  readonly embedded: boolean
  readonly onOpenCategory: (categoryId: string) => void
  readonly onOpenApp: (registryId: string, appId: string) => void
}) {
  const m = useMessages()
  const { locale } = useLocale()
  const apps = appsQuery.data?.data ?? []
  const total = appsQuery.data?.total ?? category.app_count ?? 0

  if (!appsQuery.isPending && apps.length === 0) return null

  const skeletonCount = Math.min(4, Math.max(2, category.app_count ?? 4))
  return (
    <SettingsSection
      unframed
      title={categoryDisplayName(category, category.name, locale)}
      action={!appsQuery.isPending && total > SECTION_PREVIEW_LIMIT && (
        <Button
          type="button"
          variant="ghost"
          size="xs"
          trailingIcon={<ChevronRight size={14} strokeWidth={1.75} aria-hidden />}
          onClick={() => onOpenCategory(category.id)}
        >
          {m.supermarket_viewAll()}
        </Button>
      )}
    >
      {appsQuery.isPending ? (
        <CatalogAppsSkeleton count={skeletonCount} embedded={embedded} />
      ) : (
        <CatalogApps apps={apps} embedded={embedded} onOpen={onOpenApp} />
      )}
    </SettingsSection>
  )
}

export interface SupermarketSettingsPageProps {
  readonly botId?: string
  readonly skillsOnly?: boolean
  readonly initialApp?: { readonly registryId: string; readonly appId: string }
  readonly onBack?: () => void
}

export function SupermarketSettingsPage({
  botId,
  skillsOnly: initialSkillsOnly = false,
  initialApp,
  onBack,
}: SupermarketSettingsPageProps = {}) {
  const m = useMessages()
  const router = useRouter()
  const native = useNativePanel()
  const { locale } = useLocale()
  const isMobile = useSettingsPages()
  const location = useRouterState({
    select: (state) => ({
      hash: state.location.hash,
      searchStr: state.location.searchStr,
    }),
  })

  const top = useRef<HTMLDivElement>(null)
  const embedded = Boolean(onBack)
  const parsedHash = embedded ? null : parseSettingsHash(location.hash, location.searchStr)
  const isHashControlled = parsedHash?.section === 'supermarket'
  const [localView, setLocalView] = useState<SupermarketView>(
    initialApp ? { kind: 'app', ...initialApp } : { kind: 'home' },
  )
  const [localSkillsOnly, setLocalSkillsOnly] = useState(initialSkillsOnly)

  useLayoutEffect(() => {
    if (embedded) top.current?.scrollIntoView({ block: 'nearest' })
  }, [embedded, localView])

  const activeView: SupermarketView = isHashControlled
    ? parseSupermarketSubpath(parsedHash.subpath, parsedHash.embeddedParams)
    : localView

  const defaultBotId = botId ?? parsedHash?.embeddedParams.botId ?? ''
  const skillsOnly = onBack ? localSkillsOnly : parsedHash?.embeddedParams.component === 'skills'
  const browseParams = new URLSearchParams()
  if (defaultBotId) browseParams.set('botId', defaultBotId)
  if (skillsOnly) browseParams.set('component', 'skills')

  const [searchInput, setSearchInput] = useState('')
  const [searchQuery, setSearchQuery] = useState('')
  const [searchPage, setSearchPage] = useState(1)

  useEffect(() => {
    const timer = setTimeout(() => {
      const trimmed = searchInput.trim()
      setSearchQuery((prev) => {
        if (prev !== trimmed) {
          setSearchPage(1)
        }
        return trimmed
      })
    }, SEARCH_DEBOUNCE_MS)
    return () => clearTimeout(timer)
  }, [searchInput])

  const showResults = skillsOnly || Boolean(searchQuery)
  const categoriesQuery = useSupermarketCategoriesQuery({
    enabled: activeView.kind === 'home' && !showResults,
  })
  const searchAppsQuery = useSupermarketAppsQuery(
    {
      q: searchQuery || undefined,
      component: skillsOnly ? 'skills' : undefined,
      page: searchPage,
      limit: SEARCH_PAGE_SIZE,
      sort: 'relevance',
    },
    { enabled: activeView.kind === 'home' && showResults },
  )

  const visibleCategories = activeView.kind === 'home' && !showResults
    ? browsableCategories(categoriesQuery.data?.data ?? [])
    : []
  const previews = useSupermarketPreviews(visibleCategories, SECTION_PREVIEW_LIMIT)

  function navigateToView(next: SupermarketView) {
    if (isHashControlled) {
      const subpath =
        next.kind === 'category'
          ? ['category', next.categoryId]
          : next.kind === 'app'
            ? ['app', next.registryId, next.appId]
            : undefined
      if (browseParams.size) {
        const { pathname, searchStr } = router.state.location
        const hash = buildSettingsHash('supermarket', subpath)
        navigateToSettings(
          router,
          `${pathname}${normalizeLocationSearch(searchStr)}${hash}?${browseParams}`,
          false,
        )
      } else {
        switchSettingsSection(router, 'supermarket', subpath, {
          replace: next.kind === 'home' ? true : !isMobile,
        })
      }
      return
    }
    setLocalView(next)
  }

  function goBack() {
    if (onBack && activeView.kind === 'app') {
      if (initialApp) return onBack()
      if (activeView.category) return navigateToView(activeView.category)
    }
    if (isHashControlled && isMobile) {
      backOrSettingsOverlay(
        router,
        'supermarket',
        undefined,
        browseParams.toString(),
      )
      return
    }
    navigateToView({ kind: 'home' })
  }

  function clearSkillsFilter() {
    setSearchPage(1)
    if (onBack) {
      setLocalSkillsOnly(false)
      return
    }
    const { pathname, searchStr } = router.state.location
    const query = defaultBotId ? `?botId=${encodeURIComponent(defaultBotId)}` : ''
    navigateToSettings(router, `${pathname}${normalizeLocationSearch(searchStr)}${buildSettingsHash('supermarket')}${query}`, true)
  }

  function openCategory(categoryId: string) {
    navigateToView({ kind: 'category', categoryId })
  }

  function openApp(registryId: string, appId: string, page?: number) {
    const category = activeView.kind === 'category' ? { ...activeView, page } : undefined
    navigateToView({ kind: 'app', registryId, appId, category })
  }

  function applySearchNow() {
    const trimmed = searchInput.trim()
    setSearchQuery(trimmed)
    setSearchPage(1)
  }

  if (activeView.kind === 'category') {
    return (
      <TargetScope prefix="settings.supermarket">
        {embedded && <div ref={top} className="scroll-mt-20" />}
        <SupermarketCategoryView
          categoryId={activeView.categoryId}
          embedded={embedded}
          initialPage={activeView.page}
          onBack={goBack}
          onOpenApp={openApp}
        />
      </TargetScope>
    )
  }

  if (activeView.kind === 'app') {
    return (
      <TargetScope prefix="settings.supermarket">
        {embedded && <div ref={top} className="scroll-mt-20" />}
        <SupermarketAppDetailView
          registryId={activeView.registryId}
          appId={activeView.appId}
          revision={activeView.revision}
          defaultBotId={defaultBotId}
          onBack={goBack}
          onInstalled={onBack}
        />
      </TargetScope>
    )
  }

  const searchResults = searchAppsQuery.data?.data ?? []
  const searchTotal = searchAppsQuery.data?.total ?? 0
  const showSearchPagination = searchPage > 1 || searchPage * SEARCH_PAGE_SIZE < searchTotal

  const submitApp = () => void getBrowserHost().openExternal(SUBMIT_URL).catch(() => {})
  const searchLabel = skillsOnly ? m.supermarket_searchSkills() : m.supermarket_searchPlaceholder()
  if (native) {
    const query = showResults ? searchAppsQuery : categoriesQuery
    const empty = showResults ? searchResults.length === 0 : visibleCategories.length === 0
    return (
      <NativePanel
        name="supermarket"
        action={settings.action('submitApp', m.supermarket_submit(), submitApp)}
        loading={query.isPending || previews.some(preview => preview.isPending)}
        groups={[
          settings.group(undefined,
            settings.field('search', searchLabel, searchInput, setSearchInput, { format: 'search', onSubmit: applySearchNow }),
            skillsOnly && settings.action('clear', m.supermarket_clearFilter(), clearSkillsFilter, { value: m.supermarket_skillsSection() })),
          query.isError && settings.group(undefined,
            settings.action('retry', m.common_retry(), () => void query.refetch(), { description: m.supermarket_loadError() })),
          query.isSuccess && empty && settings.group(undefined, settings.info(m.supermarket_noAppResults())),
          showResults && settings.group(undefined, ...nativeApps(searchResults, locale, openApp)),
          showResults && showSearchPagination && nativePagination(
            m, searchPage, SEARCH_PAGE_SIZE, searchTotal, searchAppsQuery.isFetching, setSearchPage),
          ...visibleCategories.map((category, index) => {
            const preview = previews[index]
            if (!preview) return null
            const apps = preview.data?.data ?? []
            const total = preview.data?.total ?? category.app_count ?? 0
            return settings.group(categoryDisplayName(category, category.name, locale),
              ...nativeApps(apps, locale, openApp, category.id),
              preview.isError && settings.action(`retry:${category.id}`, m.common_retry(), () => void preview.refetch(),
                { description: m.supermarket_loadError() }),
              total > SECTION_PREVIEW_LIMIT &&
                settings.action(`all:${category.id}`, m.supermarket_viewAll(), () => openCategory(category.id), { tone: 'link' }))
          }),
        ]}
      />
    )
  }

  const submit = embedded ? null : isMobile ? (
    <MobileTopBarButton
      label={m.supermarket_submit()}
      onClick={submitApp}
    >
      <Plus size={20} strokeWidth={1.85} aria-hidden="true" />
    </MobileTopBarButton>
  ) : (
    <Button
      type="button"
      variant="secondary"
      size="md"
      trailingIcon={<ExternalLink size={13} strokeWidth={1.65} aria-hidden="true" />}
      onClick={submitApp}
    >
      {m.supermarket_submit()}
    </Button>
  )

  const catalog = (
    <div className="flex flex-col gap-6 max-md:gap-5">
      <div className="flex flex-wrap items-center gap-2.5">
        <div className="min-w-[200px] flex-1">
          <SearchInput
            value={searchInput}
            placeholder={searchLabel}
            aria-label={searchLabel}
            onClear={() => {
              setSearchInput('')
              setSearchQuery('')
              setSearchPage(1)
            }}
            onValueChange={setSearchInput}
            onKeyDown={(event) => {
              if (event.nativeEvent.isComposing || event.keyCode === 229) return
              if (event.key === 'Enter') {
                applySearchNow()
              }
            }}
          />
        </div>
        {skillsOnly && (
          <Button
            type="button"
            variant="secondary"
            size="sm"
            aria-label={`${m.supermarket_clearFilter()}: ${m.supermarket_skillsSection()}`}
            trailingIcon={<X size={13} strokeWidth={1.65} aria-hidden />}
            onClick={clearSkillsFilter}
          >
            {m.supermarket_skillsSection()}
          </Button>
        )}
        {!isMobile && submit}
      </div>

      {showResults ? (
        searchAppsQuery.isPending ? (
          <CatalogAppsSkeleton count={6} embedded={embedded} />
        ) : searchAppsQuery.isError ? (
          <CalloutBanner
            tone="danger"
            title={m.supermarket_loadError()}
            action={
              <Button
                type="button"
                variant="secondary"
                size="xs"
                onClick={() => void searchAppsQuery.refetch()}
              >
                {m.common_retry()}
              </Button>
            }
            details={<ErrorCorrelation error={searchAppsQuery.error} compact />}
          />
        ) : searchResults.length === 0 ? (
          <div className="py-8 text-center text-[13px] text-ink-3">
            {m.supermarket_noAppResults()}
          </div>
        ) : (
          <div className="space-y-4">
            <CatalogApps apps={searchResults} embedded={embedded} onOpen={openApp} />

            {showSearchPagination && (
              <TablePaginationBar
                mode="offset"
                page={searchPage}
                pageSize={SEARCH_PAGE_SIZE}
                total={searchTotal}
                disabled={searchAppsQuery.isFetching}
                previousLabel={m.supermarket_previousPage()}
                nextLabel={m.supermarket_nextPage()}
                onPageChange={setSearchPage}
              />
            )}
          </div>
        )
      ) : categoriesQuery.isPending ? (
        <div className="space-y-7 max-md:space-y-6" aria-busy="true">
          {[0, 1, 2].map((section) => (
            <section key={section} className="space-y-2.5 max-md:space-y-1.5">
              <div className="flex items-center justify-between gap-3 px-3.5">
                <Skeleton className="h-5 w-28 rounded-md" />
                <Skeleton className="h-4 w-16 rounded-md" />
              </div>
              <CatalogAppsSkeleton count={4} embedded={embedded} />
            </section>
          ))}
        </div>
      ) : categoriesQuery.isError ? (
        <CalloutBanner
          tone="danger"
          title={m.supermarket_loadError()}
          action={
            <Button
              type="button"
              variant="secondary"
              size="xs"
              onClick={() => void categoriesQuery.refetch()}
            >
              {m.common_retry()}
            </Button>
          }
          details={<ErrorCorrelation error={categoriesQuery.error} compact />}
        />
      ) : visibleCategories.length === 0 ? (
        <div className="py-8 text-center text-[13px] text-ink-3">
          {m.supermarket_noAppResults()}
        </div>
      ) : (
        <div className="space-y-7 max-md:space-y-6">
          {visibleCategories.map((category, index) => (
            <CategorySectionBlock
              key={category.id}
              appsQuery={previews[index]!}
              category={category}
              embedded={embedded}
              onOpenCategory={openCategory}
              onOpenApp={openApp}
            />
          ))}
        </div>
      )}
    </div>
  )

  return (
    <TargetScope prefix="settings.supermarket">
      {embedded && <div ref={top} className="scroll-mt-20" />}
      {onBack ? (
        <DetailPane backLabel={m.common_back()} title={isMobile ? m.sidebar_supermarket() : undefined} onBack={onBack}>
          {catalog}
        </DetailPane>
      ) : (
        <>
          {isMobile && <ModalShellTitleAction>{submit}</ModalShellTitleAction>}
          {catalog}
        </>
      )}
    </TargetScope>
  )
}
