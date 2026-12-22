import { legacyUpgrade } from '@/data/edition-extensions'
import '@fontsource-variable/inter'
import './styles/misans-vf.css'
import './styles.css'
import {
  appKeyboardCommands,
  detectPlatform,
  handleKeyboardShortcut,
  type AppKeyboardCommand,
} from '@memohai/core/commands'
import type { HostBridge, HostTrayBotItem } from '@memohai/core/host'
import { createMemoryHistory } from '@tanstack/react-router'
import { StrictMode, useEffect, type ReactNode } from 'react'
import {
  applyInitialFontPreferences,
  AppRootProviders,
  getOrCreateRoot,
  preloadInitialLocale,
  unmountRoot,
} from '@/application/app-root-providers'
import {
  buildLayoutSessionKey,
  LAUNCHER_TAB_ID,
  OVERVIEW_TAB_ID,
  useLayoutStore,
} from '@/application/layout'
import { createAppRouter, refreshAccessSession, type CreateAppRouterOptions } from '@/application/router'
import { resolveLegacyRedirect } from '@/application/routing/legacy-redirects'
import { getAppShortcutsController } from '@/application/shortcuts'
import {
  appQueryClient,
  botKeys,
  createUnauthorizedRedirectHandler,
  getCurrentTeamId,
  invalidateAccessSessionCache,
  DEFAULT_SESSIONS_PAGE_LIMIT,
  notifyAuthSessionCleared,
  onAuthSessionCleared,
  sessionKeys,
  setupApiClient,
  subscribeCurrentTeamId,
  toBotSummaries,
  type BotsListResult,
  type SessionsListResult,
} from '@/data'
import { activeEdition, type Edition } from '@/editions'
import type { LegacyRedirectRule } from '@/editions/types'
import { createBackHistoryTracker, setActiveBackHistoryTracker } from '@/infra/back-history'
import { dismissBootSplash } from '@/infra/boot-splash'
import { getBrowserHost, setBrowserHost } from '@/infra/browser-host'
import {
  consumePendingReloadPath,
  installChunkPreloadListener,
  setBeforeReloadPathProvider,
} from '@/infra/chunk-recovery'
import { installFileDropGuard } from '@/infra/file-drop-guard'
import { getMessages, initLocale, useMessages, type Messages } from '@/infra/i18n'
import { canDispatchKeyboardCommand, selectActiveKeyboardBindings } from '@/infra/keyboard-context'
import { hasPendingPageChanges } from '@/infra/page-leave'
import { initSentry } from '@/infra/sentry'
import { hasDesktopDraftText } from '@/modules/chat/composer/useComposerDrafts'
import { DotMatrixBg } from '@/pages/auth/DotMatrixBg'
import { initTheme } from '@/shared/theme'
import {
  buildLoginRedirectPath,
  isUnauthorizedRedirectExempt,
  isWorkbenchPathname,
  markAppEntryAnimation,
  normalizeLocationHash,
  normalizeLocationSearch,
  normalizeRouteHandle,
  normalizeRoutePath,
  openSettingsOverlay,
  parseSettingsHash,
  resolveActiveBot,
  sanitizeReturnTo,
  savePendingReturnTo,
} from '@/shared/routing'

export function hasPendingDesktopChanges() {
  return hasPendingPageChanges() || hasDesktopDraftText()
}

export {
  buildLoginRedirectPath,
  DotMatrixBg,
  getBrowserHost,
  getMessages,
  invalidateAccessSessionCache,
  isUnauthorizedRedirectExempt,
  markAppEntryAnimation,
  normalizeRoutePath,
  notifyAuthSessionCleared,
  sanitizeReturnTo,
  setBrowserHost,
  useMessages,
  type Messages,
}

// A new connection changes the origin used to scope the local session.
export async function restoreConnectedSession(serverChanged: boolean): Promise<boolean> {
  setupApiClient()
  if (serverChanged) return false
  return (await refreshAccessSession()).isAuthenticated
}

export type DesktopAppRouter = ReturnType<typeof createAppRouter>

export type DesktopRouteComponent = () => ReactNode

export interface CreateDesktopAppRouterOptions extends Omit<CreateAppRouterOptions, 'edition' | 'history'> {
  readonly edition?: Edition
  readonly initialEntries?: string[]
  readonly connectComponent?: DesktopRouteComponent
  readonly notFoundComponent?: DesktopRouteComponent
}

export interface DesktopWebRootProps {
  readonly host: HostBridge
  readonly router: DesktopAppRouter
  readonly isNavigationTargetAllowed?: (target: string) => boolean
}

export interface MountDesktopWebAppOptions {
  readonly host: HostBridge
  readonly edition?: Edition
  readonly initialPath?: string
  readonly connectComponent?: DesktopRouteComponent
  readonly notFoundComponent?: DesktopRouteComponent
  readonly isNavigationTargetAllowed?: (target: string) => boolean
}

export interface MountedDesktopWebApp {
  readonly router: DesktopAppRouter
  readonly unmount: () => void
}

const NOT_FOUND_QUERY_PARAM = 'notFound'

function consumeMissingDocumentPath(): string | null {
  if (typeof window === 'undefined') return null
  const params = new URLSearchParams(window.location.search)
  const missingPath = params.get(NOT_FOUND_QUERY_PARAM)
  if (missingPath === null) return null
  try {
    params.delete(NOT_FOUND_QUERY_PARAM)
    const remainingSearch = params.toString()
    const preservedPath = window.location.pathname || '/'
    const nextUrl = `${preservedPath}${remainingSearch ? `?${remainingSearch}` : ''}${window.location.hash}`
    window.history.replaceState(null, '', nextUrl)
  } catch {
    // Ignore history cleanup errors on restricted schemes.
  }
  return missingPath
}

function buildDesktopEdition(
  baseEdition: Edition,
  connectComponent?: DesktopRouteComponent,
  notFoundComponent?: DesktopRouteComponent,
): Edition {
  const extraRoutes = []
  if (connectComponent) {
    extraRoutes.push({
      id: 'desktop-connect',
      path: '/connect',
      label: 'Connect Server',
      access: {
        accessLevel: 'public' as const,
        layout: 'fullscreen' as const,
        exemptUnauthorizedRedirect: true,
      },
      component: connectComponent,
    })
  }
  if (notFoundComponent) {
    extraRoutes.push({
      id: 'desktop-not-found',
      path: '/not-found',
      label: 'Not Found',
      access: {
        accessLevel: 'public' as const,
        layout: 'fullscreen' as const,
        exemptUnauthorizedRedirect: true,
      },
      component: notFoundComponent,
    })
  }
  if (extraRoutes.length === 0) return baseEdition
  return {
    ...baseEdition,
    routes: [...baseEdition.routes, ...extraRoutes],
  }
}

export function createDesktopAppRouter(
  options: CreateDesktopAppRouterOptions = {},
): DesktopAppRouter {
  const missingPath = consumeMissingDocumentPath()
  const restoredPath = missingPath === null ? consumePendingReloadPath() : null
  const initialEntries =
    options.initialEntries
    ?? (missingPath !== null
      ? [`/not-found?path=${encodeURIComponent(missingPath)}`]
      : restoredPath
        ? [restoredPath]
        : ['/'])
  const history = createMemoryHistory({ initialEntries })
  const edition = buildDesktopEdition(
    options.edition ?? activeEdition,
    options.connectComponent,
    options.notFoundComponent,
  )
  const router = createAppRouter({
    edition,
    history,
    enableAccessGate: options.enableAccessGate ?? true,
    resolveAccessSession: options.resolveAccessSession,
  })
  setActiveBackHistoryTracker(createBackHistoryTracker(router.history))
  return router
}

function isDesktopUnauthorizedExempt(pathname: string): boolean {
  if (isUnauthorizedRedirectExempt(pathname)) return true
  const normalized = normalizeRoutePath(pathname)
  return (
    normalized === '/connect'
    || normalized.startsWith('/connect/')
    || normalized === '/not-found'
    || normalized === '/oauth'
    || normalized.startsWith('/oauth/')
  )
}

export function normalizeDesktopNavigationTarget(
  target: string,
  currentLocation: { readonly pathname: string; readonly searchStr: string; readonly hash: string },
  editionRules: readonly LegacyRedirectRule[] = activeEdition.legacyRedirects,
): string {
  let parsed: URL
  try {
    parsed = new URL(target, 'https://memoh.invalid')
  } catch {
    return target
  }

  const legacy = resolveLegacyRedirect(
    {
      pathname: parsed.pathname,
      search: parsed.search,
      hash: parsed.hash,
    },
    editionRules,
  )
  if (!legacy) return target

  let resolved: URL
  try {
    resolved = new URL(legacy.to, 'https://memoh.invalid')
  } catch {
    return legacy.to
  }

  // Keep the active workbench route mounted beneath the #settings overlay.
  if (
    resolved.pathname === '/'
    && parseSettingsHash(resolved.hash)
    && isWorkbenchPathname(currentLocation.pathname)
  ) {
    const mergedSearch = new URLSearchParams(normalizeLocationSearch(currentLocation.searchStr))
    mergedSearch.delete('target')
    for (const [key, value] of resolved.searchParams.entries()) {
      mergedSearch.set(key, value)
    }
    const qs = mergedSearch.toString()
    return `${currentLocation.pathname}${qs ? `?${qs}` : ''}${resolved.hash}`
  }

  return legacy.to
}

function resolveActiveSessionIdForBot(teamId: string, botId: string): string | null {
  const page = appQueryClient.getQueryData<SessionsListResult>(
    sessionKeys.list(teamId, botId, { limit: DEFAULT_SESSIONS_PAGE_LIMIT }),
  )
  return page?.main_session_id?.trim() || null
}

function tryCloseActiveWorkspaceTab(router: DesktopAppRouter): boolean {
  const { pathname, state } = router.state.location
  const match = /^\/@([^/]+)(?:\/([^/]+))?\/?$/.exec(pathname)
  if (!match?.[1]) return false

  const routeHandle = normalizeRouteHandle(match[1])
  let routeSessionId = ''
  if (match[2]) {
    try {
      routeSessionId = decodeURIComponent(match[2]).trim()
    } catch {
      routeSessionId = match[2].trim()
    }
  }
  const currentTeamId = getCurrentTeamId()
  const cachedBots = appQueryClient.getQueryData<BotsListResult>(botKeys.list(currentTeamId))
  const activeBot = resolveActiveBot(toBotSummaries(cachedBots?.items), routeHandle)
  if (!activeBot?.id) return false

  const layout = useLayoutStore.getState()
  const isWide = typeof window === 'undefined' ? true : window.innerWidth >= 1024
  if (!isWide && state.mobileLayer?.kind !== 'workspace') {
    return false
  }

  const resolvedSessionId =
    routeSessionId || resolveActiveSessionIdForBot(currentTeamId, activeBot.id)
  if (!isWide && !resolvedSessionId) {
    return false
  }

  const activeSessionKey = buildLayoutSessionKey(activeBot.id, resolvedSessionId)
  if (isWide && !layout.panelOpenBySession[activeSessionKey]) {
    return false
  }

  const activeTabId = layout.activePanelTabBySession[activeSessionKey]
  if (!activeTabId || activeTabId === OVERVIEW_TAB_ID || activeTabId === LAUNCHER_TAB_ID) {
    return false
  }

  const closeEvent = new CustomEvent('memoh:close-workspace-tab', {
    cancelable: true,
    detail: { tabId: activeTabId },
  })
  window.dispatchEvent(closeEvent)
  if (!closeEvent.defaultPrevented) {
    layout.closePanelTab(activeSessionKey, activeTabId)
  }
  return true
}

function dispatchDesktopCommand(
  command: AppKeyboardCommand,
  host: HostBridge,
  router: DesktopAppRouter,
): boolean {
  const route = {
    path: router.state.location.pathname,
    hash: router.state.location.hash,
  }

  if (command === appKeyboardCommands.closeCurrentWorkspaceTab) {
    const closedTab = tryCloseActiveWorkspaceTab(router)
    if (closedTab) return true
    if (!canDispatchKeyboardCommand(command, route, document, false)) {
      return true
    }
    void host.window.closeSelf?.()
    return true
  }

  if (command === appKeyboardCommands.openSettings) {
    if (!canDispatchKeyboardCommand(command, route, document)) {
      return false
    }
    const existing = parseSettingsHash(route.hash)
    if (existing && existing.section !== 'feedback') {
      return true
    }
    openSettingsOverlay(router, 'providers')
    return true
  }

  return false
}

function readCachedTrayBots(): HostTrayBotItem[] {
  const cached = appQueryClient.getQueryData<BotsListResult>(botKeys.list(getCurrentTeamId()))
  return toBotSummaries(cached?.items)
    .map((bot) => ({
      id: bot.id.trim(),
      displayName: bot.name.trim() || bot.id.trim(),
    }))
    .filter((bot) => Boolean(bot.id))
}

function DesktopChromeSync({
  host,
  router,
}: {
  readonly host: HostBridge
  readonly router: DesktopAppRouter
}) {
  useEffect(() => {
    if (typeof document === 'undefined') return
    const root = document.documentElement
    const runtimeConfig = host.getRuntimeConfig()
    const hasMacChrome = runtimeConfig.capabilities.nativeWindowChrome
    const globalWin = window as Window & { __memohPublicOrigin?: string }

    const syncPublicOriginAndRoute = () => {
      const origin = host.getRuntimeConfig().publicOrigin?.trim() ?? ''
      if (origin) {
        root.dataset.publicOrigin = origin
        globalWin.__memohPublicOrigin = origin
      } else {
        delete root.dataset.publicOrigin
        delete globalWin.__memohPublicOrigin
      }
      const loc = router.state.location
      root.dataset.routerHref = `${loc.pathname}${normalizeLocationSearch(loc.searchStr)}${normalizeLocationHash(loc.hash)}`
    }

    if (host.kind === 'desktop') {
      root.dataset.desktopHost = 'true'
    }
    if (hasMacChrome) {
      root.dataset.desktopChrome = 'mac'
    }
    syncPublicOriginAndRoute()
    const unsubscribeRouter = router.history.subscribe(syncPublicOriginAndRoute)

    let active = true
    const applyFullScreen = (fullScreen: boolean) => {
      if (!active) return
      root.dataset.desktopFullscreen = fullScreen ? 'true' : 'false'
    }

    void host.window
      .isFullScreen()
      .then(applyFullScreen)
      .catch(() => {
        applyFullScreen(false)
      })
    const unsubscribe = host.window.onFullScreenChanged(applyFullScreen)

    return () => {
      active = false
      unsubscribe()
      unsubscribeRouter()
      delete root.dataset.desktopHost
      delete root.dataset.desktopChrome
      delete root.dataset.desktopFullscreen
      delete root.dataset.publicOrigin
      delete root.dataset.routerHref
      delete globalWin.__memohPublicOrigin
    }
  }, [host, router])

  return null
}

function DesktopShortcutsSync({
  host,
  router,
}: {
  readonly host: HostBridge
  readonly router: DesktopAppRouter
}) {
  useEffect(() => {
    const controller = getAppShortcutsController()
    const pushAccelerators = () => {
      void controller.syncMenuAccelerators().catch((error) => {
        console.warn('failed to push menu accelerators to desktop host', error)
      })
    }

    pushAccelerators()
    const unsubscribeOverrides = controller.subscribe(pushAccelerators)

    const unsubscribeCommands = host.shortcuts.onKeyboardCommand?.((command) => {
      if (
        command === appKeyboardCommands.closeCurrentWorkspaceTab
        || command === appKeyboardCommands.openSettings
      ) {
        dispatchDesktopCommand(command, host, router)
      }
    })

    // Physical Cmd/Ctrl+W presses on the main frame are handed to DOM by
    // main/menu-shortcuts.ts so editors and dialogs can claim them first.
    const platform = controller.platform ?? detectPlatform()
    const onKeyDown = (event: KeyboardEvent) => {
      const desktopMenuBindings = selectActiveKeyboardBindings(
        controller.getEffectiveBindings().filter(
          (binding) => binding.desktop === 'menu' && binding.browser === 'passthrough',
        ),
        document,
      )
      if (desktopMenuBindings.length === 0) return

      handleKeyboardShortcut(
        event,
        {
          dispatch(command) {
            return dispatchDesktopCommand(command, host, router)
          },
        },
        desktopMenuBindings,
        platform,
      )
    }

    window.addEventListener('keydown', onKeyDown)
    return () => {
      unsubscribeOverrides()
      unsubscribeCommands?.()
      window.removeEventListener('keydown', onKeyDown)
    }
  }, [host, router])

  return null
}

function DesktopNavigationSync({
  host,
  router,
  isNavigationTargetAllowed,
}: {
  readonly host: HostBridge
  readonly router: DesktopAppRouter
  readonly isNavigationTargetAllowed?: (target: string) => boolean
}) {
  useEffect(() => {
    const unsubscribe = host.window.onNavigate?.((target) => {
      if (isNavigationTargetAllowed && !isNavigationTargetAllowed(target)) {
        return
      }
      const loc = router.state.location
      const currentFullPath = `${loc.pathname}${normalizeLocationSearch(loc.searchStr)}${normalizeLocationHash(loc.hash)}`
      const resolvedHref = normalizeDesktopNavigationTarget(
        target,
        loc,
        router.options.context.edition.legacyRedirects,
      )
      if (resolvedHref === currentFullPath) return
      void router.navigate({ href: resolvedHref }).catch((error) => {
        console.warn('failed to navigate renderer route', error)
      })
    })
    return () => {
      unsubscribe?.()
    }
  }, [host, isNavigationTargetAllowed, router])

  return null
}

function DesktopTrayBotsSync({ host }: { readonly host: HostBridge }) {
  useEffect(() => {
    const tray = host.tray
    if (!tray) return

    let lastSignature = ''
    const pushBots = (bots: HostTrayBotItem[]) => {
      const signature = JSON.stringify(bots)
      if (signature === lastSignature) return
      lastSignature = signature
      void tray.setTrayBots(bots).catch((error) => {
        console.warn('failed to push tray bots to desktop host', error)
      })
    }

    const syncFromCache = () => {
      pushBots(readCachedTrayBots())
    }

    syncFromCache()
    const unsubscribeCache = appQueryClient.getQueryCache().subscribe((event) => {
      const head = event.query.queryKey[0]
      if (head === botKeys.all[0]) {
        syncFromCache()
      }
    })
    const unsubscribeTeam = subscribeCurrentTeamId(syncFromCache)
    const unsubscribeAuth = onAuthSessionCleared(() => {
      pushBots([])
    })

    return () => {
      unsubscribeCache()
      unsubscribeTeam()
      unsubscribeAuth()
    }
  }, [host])

  return null
}

export function DesktopWebRoot({
  host,
  router,
  isNavigationTargetAllowed,
}: DesktopWebRootProps) {
  useEffect(() => {
    dismissBootSplash()
  }, [])

  return (
    <AppRootProviders
      router={router}
      onErrorBoundaryMount={dismissBootSplash}
      effects={
        <>
          <DesktopChromeSync host={host} router={router} />
          <DesktopShortcutsSync host={host} router={router} />
          <DesktopNavigationSync
            host={host}
            router={router}
            isNavigationTargetAllowed={isNavigationTargetAllowed}
          />
          <DesktopTrayBotsSync host={host} />
        </>
      }
    />
  )
}

export function mountDesktopWebApp(
  container: HTMLElement,
  options: MountDesktopWebAppOptions,
): MountedDesktopWebApp {
  // Install the Electron HostBridge BEFORE initializing runtime/API clients and routing.
  setBrowserHost(options.host)
  if (typeof document !== 'undefined') {
    const htmlRoot = document.documentElement
    if (options.host.kind === 'desktop') {
      htmlRoot.dataset.desktopHost = 'true'
    }
    if (options.host.getRuntimeConfig().capabilities.nativeWindowChrome) {
      htmlRoot.dataset.desktopChrome = 'mac'
    }
  }

  initSentry()
  const initialLocale = initLocale()
  legacyUpgrade().stage()
  applyInitialFontPreferences()

  const disposeFileDropGuard = installFileDropGuard()
  const disposeChunkPreloadListener = installChunkPreloadListener()

  const router = createDesktopAppRouter({
    edition: options.edition,
    initialEntries: options.initialPath ? [options.initialPath] : undefined,
    connectComponent: options.connectComponent,
    notFoundComponent: options.notFoundComponent,
  })

  initTheme()
  const disposeBeforeReloadPathProvider = setBeforeReloadPathProvider(() => {
    const loc = router.state.location
    return `${loc.pathname}${normalizeLocationSearch(loc.searchStr)}${normalizeLocationHash(loc.hash)}`
  })

  // Keep API URLs relative so packaged builds pass through Electron's protocol proxy.
  setupApiClient({
    onUnauthorized: createUnauthorizedRedirectHandler(router, {
      isExempt: isDesktopUnauthorizedExempt,
      sanitize: sanitizeReturnTo,
      onBeforeRedirect: (safeReturnTo) => {
        savePendingReturnTo(safeReturnTo)
      },
    }),
  })

  const root = getOrCreateRoot(container)
  let disposed = false
  let rendered = false

  async function renderDesktopApp() {
    const ready = await preloadInitialLocale(initialLocale, {
      isDisposed: () => disposed,
    })
    if (!ready) return
    rendered = true
    root.render(
      <StrictMode>
        <DesktopWebRoot
          host={options.host}
          router={router}
          isNavigationTargetAllowed={options.isNavigationTargetAllowed}
        />
      </StrictMode>,
    )
  }
  void renderDesktopApp()

  return {
    router,
    unmount: () => {
      disposed = true
      disposeBeforeReloadPathProvider()
      disposeFileDropGuard()
      disposeChunkPreloadListener()
      if (rendered) {
        unmountRoot(container)
      }
    },
  }
}
