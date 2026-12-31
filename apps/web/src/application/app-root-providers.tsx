import {
  Button,
  TooltipProvider,
  UiLabelsProvider,
  type UiLabels,
} from '@memohai/ui'
import { QueryClientProvider } from '@tanstack/react-query'
import { RouterProvider } from '@tanstack/react-router'
import { useEffect, type ReactNode } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import type { createAppRouter } from '@/application/router'
import {
  appQueryClient,
  applyFontFamilyVariables,
  getPreferencesRepository,
  resolveCurrentPreferencesScope,
  useUserPreferences,
} from '@/data'
import { handlePotentialChunkError, reloadCurrentPage } from '@/infra/chunk-recovery'
import {
  changeLocale,
  getMessages,
  LocaleProvider,
  preloadLocale,
  useLocale,
  useMessages,
  type Locale,
} from '@/infra/i18n'
import { SentryErrorBoundary } from '@/infra/sentry'
import { MemohToaster } from '@/shared/feedback/MemohToaster'

export type AppRouterInstance = ReturnType<typeof createAppRouter>

const ROOT_REGISTRY_KEY = Symbol.for('memoh.web.reactRoots')

type GlobalWithRoots = typeof globalThis & {
  [ROOT_REGISTRY_KEY]?: WeakMap<HTMLElement, Root>
}

function getRootRegistry(): WeakMap<HTMLElement, Root> {
  const globalScope = globalThis as GlobalWithRoots
  return (globalScope[ROOT_REGISTRY_KEY] ??= new WeakMap<HTMLElement, Root>())
}

export function getOrCreateRoot(container: HTMLElement): Root {
  const registry = getRootRegistry()
  const existing = registry.get(container)
  if (existing) return existing
  const root = createRoot(container)
  registry.set(container, root)
  return root
}

export function unmountRoot(container: HTMLElement): void {
  const registry = getRootRegistry()
  const existing = registry.get(container)
  if (!existing) return
  registry.delete(container)
  existing.unmount()
}

export function applyInitialFontPreferences(): void {
  const initialUserPrefs = getPreferencesRepository().getUserPreferences(
    resolveCurrentPreferencesScope(),
  )
  applyFontFamilyVariables({
    uiFontFamily: initialUserPrefs.uiFontFamily,
    codeFontFamily: initialUserPrefs.codeFontFamily,
  })
}

export async function preloadInitialLocale(
  initialLocale: Locale,
  options: {
    readonly isDisposed: () => boolean
    readonly onFatalError?: (message: string) => void
  },
): Promise<boolean> {
  try {
    await preloadLocale(initialLocale)
    return !options.isDisposed()
  } catch (error) {
    if (options.isDisposed()) return false
    if (handlePotentialChunkError(error, { showBootFailureOnRepeat: true })) return false
    if (initialLocale !== 'en') {
      try {
        await preloadLocale('en')
        if (options.isDisposed()) return false
        await changeLocale('en')
        return !options.isDisposed()
      } catch (fallbackError) {
        if (options.isDisposed()) return false
        if (options.onFatalError) {
          options.onFatalError(fallbackError instanceof Error ? fallbackError.message : String(fallbackError))
          return false
        }
        return true
      }
    }
    if (options.onFatalError) {
      options.onFatalError(error instanceof Error ? error.message : String(error))
      return false
    }
    return true
  }
}

export function FontPreferencesSync() {
  const { uiFontFamily, codeFontFamily } = useUserPreferences()
  useEffect(() => {
    applyFontFamilyVariables({ uiFontFamily, codeFontFamily })
  }, [uiFontFamily, codeFontFamily])
  return null
}

export function LocalizedUiLabelsProvider({ children }: { readonly children: ReactNode }) {
  const { locale } = useLocale()
  const m = getMessages(locale)
  const labels: Partial<UiLabels> = {
    locale,
    copyLink: m.common_copyLink(),
    linkCopied: m.common_linkCopied(),
    copied: m.common_copied(),
    copy: m.common_copy(),
    back: m.common_back(),
    cancel: m.common_cancel(),
    confirm: m.common_confirm(),
    loading: m.common_loading(),
    searchPlaceholder: m.common_search(),
    emptySearch: m.supermarket_noResults(),
    pagination: m.common_pagination_navLabel(),
    previousPage: m.common_pagination_prevPage(),
    nextPage: m.common_pagination_nextPage(),
    rowsPerPage: m.common_pagination_rowsPerPageLabel(),
    formatPaginationSummary: (start, end, total) =>
      m.common_paginationSummary({ start, end, total }),
    paginationEmpty: m.common_noData(),
    resizePanel: m.common_resizePanel(),
    resizeSidebar: m.common_resizeSidebar(),
    showSecret: m.common_showSecret(),
    hideSecret: m.common_hideSecret(),
    clear: m.common_clear(),
    close: m.common_close(),
    unsavedTitle: m.mcp_unsavedChangesTitle(),
    unsavedDescription: m.mcp_unsavedChangesDesc(),
    unsavedConfirm: m.mcp_discardAndSwitch(),
    unsavedCancel: m.mcp_keepEditing(),
    selectDateRange: m.usage_customRangePlaceholder(),
    previousMonth: m.onboarding_prev(),
    nextMonth: m.onboarding_next(),
  }
  return <UiLabelsProvider labels={labels}>{children}</UiLabelsProvider>
}

export function ErrorBoundaryFallback({ onMount }: { readonly onMount?: () => void }) {
  const m = useMessages()
  useEffect(() => {
    onMount?.()
  }, [onMount])
  return (
    <div className="grid min-h-dvh place-items-center bg-page p-6 text-center text-sm text-ink">
      <div className="flex flex-col items-center gap-3">
        <p>{m.common_somethingWentWrong()}</p>
        <Button
          variant="secondary"
          size="md"
          onClick={() => {
            reloadCurrentPage()
          }}
        >
          {m.common_reloadPage()}
        </Button>
      </div>
    </div>
  )
}

export interface AppRootProvidersProps {
  readonly router: AppRouterInstance
  readonly onErrorBoundaryMount?: () => void
  readonly effects?: ReactNode
}

export function AppRootProviders({
  router,
  onErrorBoundaryMount,
  effects,
}: AppRootProvidersProps) {
  return (
    <SentryErrorBoundary fallback={() => <ErrorBoundaryFallback onMount={onErrorBoundaryMount} />}>
      <QueryClientProvider client={appQueryClient}>
        <FontPreferencesSync />
        {effects}
        <LocaleProvider>
          <LocalizedUiLabelsProvider>
            <TooltipProvider>
              <RouterProvider router={router} />
              <MemohToaster />
            </TooltipProvider>
          </LocalizedUiLabelsProvider>
        </LocaleProvider>
      </QueryClientProvider>
    </SentryErrorBoundary>
  )
}
