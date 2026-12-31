import { useEffect, type ReactNode } from 'react'
import { Button } from '@memohai/ui'
import { toast } from 'sonner'
import { StepUpProvider } from '@/pages/auth/StepUpProvider'
import {
  Outlet,
  createRootRouteWithContext,
  createRoute,
  createRouter,
  LazyRoute,
  redirect,
  useRouter,
  type AnyRoute,
  type RouteComponent,
  type RouterHistory,
} from '@tanstack/react-router'
import {
  apiErrorStatus,
  appQueryClient,
  authKeys,
  clearPersistedUserScopedState,
  currentWorkspaceSessionKey,
  fetchCurrentUser,
  fetchTeams,
  getCurrentTeamId,
  isUnauthorizedNotified,
  OAUTH_SIGNIN_PENDING_KEY,
  publishBrowserSessionChange,
  reconcileSignInLocale,
  registerAccessSessionInvalidationHook,
  registerBeforeUnauthorizedHook,
  registerSessionResetHook,
  registerTeamSwitchHook,
  rememberWorkspace,
  resetUnauthorizedNotice,
  setActivePreferencesUserId,
  setCurrentTeamId,
  teamKeys,
} from '@/data'
import { activeEdition } from '@/editions'
import type {
  AccessTeamSummary,
  Edition,
  RouteAccessMeta,
} from '@/editions/types'
import { createBackHistoryTracker, setActiveBackHistoryTracker } from '@/infra/back-history'
import { registerPageLeaveGuard } from '@/infra/page-leave'
import {
  handlePotentialChunkError,
  isChunkLoadError,
  reloadCurrentPage,
  setDeferredChunkReloadHandler,
  withStylesheetRecovery,
} from '@/infra/chunk-recovery'
import {
  safeSessionGet,
  safeSessionRemove,
} from '@/infra/tab-storage'
import { hasUnsavedDrafts } from '@/modules/chat/composer/useComposerDrafts'
import { LoginPage } from '@/pages/auth/LoginPage'
import { getMessages, useMessages } from '@/infra/i18n'
import { toastApiError } from '@/shared/feedback/toast-error'
import { matchesRoutePattern } from '@/shared/routing/route-pattern'
import { normalizeLocationHash, normalizeRoutePath } from '@/shared/routing/return-to'
import { evaluateAccessGate } from './routing/access-gate'
import { resolveLegacyRedirect } from './routing/legacy-redirects'
import { TargetOrchestrator } from './targets'
import { WorkspaceAccess } from './WorkspaceAccess'

function RouteNotFound() {
  const m = useMessages()
  const router = useRouter()
  return (
    <div className="grid min-h-dvh place-items-center bg-page p-6 text-center text-ink">
      <div className="flex max-w-[360px] flex-col items-center gap-3">
        <p className="text-[15px] font-medium text-ink">{m.common_pageNotFound()}</p>
        <Button
          variant="secondary"
          size="md"
          onClick={() => {
            router.history.replace('/')
          }}
        >
          {m.common_returnHome()}
        </Button>
      </div>
    </div>
  )
}

// Load route options so the router can preload them without its component
// wrapper starting a second page reload outside our chunk recovery policy.
function lazyPage<T extends AnyRoute>(route: T, load: () => Promise<RouteComponent>) {
  route.lazy(withStylesheetRecovery(async () =>
    new LazyRoute<T>({ id: route.id, component: await load() }),
  ))
}

export const ROUTE_ACCESS_REGISTRY: Readonly<Record<string, RouteAccessMeta>> = {
  '/': { accessLevel: 'team', layout: 'workbench' },
  '/@{$handle}': { accessLevel: 'team', layout: 'workbench' },
  '/@{$handle}/$sessionId': { accessLevel: 'team', layout: 'workbench' },
  '/login': { accessLevel: 'auth', layout: 'fullscreen', exemptUnauthorizedRedirect: true },
  '/login/magic': { accessLevel: 'public', layout: 'fullscreen', exemptUnauthorizedRedirect: true },
  '/settings/email-change': { accessLevel: 'public', layout: 'fullscreen', exemptUnauthorizedRedirect: true },
  '/device': { accessLevel: 'auth', layout: 'fullscreen' },
  '/login/mfa': { accessLevel: 'public', layout: 'fullscreen', exemptUnauthorizedRedirect: true },
  '/signup/complete': { accessLevel: 'public', layout: 'fullscreen', exemptUnauthorizedRedirect: true },
  '/connect/provider': { accessLevel: 'team', layout: 'fullscreen' },
}

export interface AccessGateSessionSnapshot {
  isAuthenticated: boolean
  teams: readonly AccessTeamSummary[]
  teamCreationAllowed: boolean
  currentTeamId: string
  setCurrentTeamId: (teamId: string) => void | Promise<void>
}

const ACCESS_SESSION_FRESH_MS = 30_000

interface CachedAccessSession {
  teams: readonly AccessTeamSummary[]
  teamCreationAllowed: boolean
  fetchedAt: number
}

let cachedAccessSession: CachedAccessSession | null = null
let inflightAccessSession: Promise<AccessGateSessionSnapshot> | null = null
let accessSessionGeneration = 0
let accessCacheVersion = 0

export function invalidateAccessSession(): void {
  accessSessionGeneration += 1
  accessCacheVersion += 1
  cachedAccessSession = null
  inflightAccessSession = null
}

registerBeforeUnauthorizedHook('router-access-session', () => {
  invalidateAccessSession()
})

registerSessionResetHook('router-access-session', () => {
  invalidateAccessSession()
})

registerTeamSwitchHook('router-access-session', () => {
  accessCacheVersion += 1
})

registerAccessSessionInvalidationHook('router-access-session', async (options) => {
  invalidateAccessSession()
  if (options?.refresh) {
    await defaultResolveAccessSession()
  }
})

setDeferredChunkReloadHandler(() => {
  const m = getMessages()
  toast.error(m.common_somethingWentWrong(), {
    id: 'memoh:chunk-reload-deferred',
    duration: Infinity,
    action: {
      label: m.common_reloadPage(),
      onClick: reloadCurrentPage,
    },
  })
})

async function defaultResolveAccessSession(edition = activeEdition): Promise<AccessGateSessionSnapshot> {
  const now = Date.now()
  if (cachedAccessSession && now - cachedAccessSession.fetchedAt < ACCESS_SESSION_FRESH_MS) {
    return {
      isAuthenticated: true,
      teams: cachedAccessSession.teams,
      teamCreationAllowed: cachedAccessSession.teamCreationAllowed,
      currentTeamId: getCurrentTeamId(),
      setCurrentTeamId,
    }
  }
  if (inflightAccessSession) {
    return inflightAccessSession
  }

  const generation = accessSessionGeneration
  const pending = (async () => {
    const signedOut: AccessGateSessionSnapshot = {
      isAuthenticated: false,
      teams: [],
      teamCreationAllowed: false,
      currentTeamId: '',
      setCurrentTeamId,
    }
    try {
      const signal = AbortSignal.timeout(15_000)
      const user = await fetchCurrentUser(signal)
      if (generation !== accessSessionGeneration) return defaultResolveAccessSession(edition)
      if (!user) return signedOut
      if (edition.authProvider.supportsMultiTeam && !user.id) {
        throw new Error('Missing account ID')
      }
      if (!user.id && !user.username && !user.email) return signedOut
      const teams = edition.authProvider.supportsMultiTeam ? await fetchTeams(signal) : []
      if (generation !== accessSessionGeneration) return defaultResolveAccessSession(edition)
      // A suspended login page can miss the other tab's broadcast entirely.
      if (isUnauthorizedNotified()) resetUnauthorizedNotice()
      const isOAuthSignIn = safeSessionGet(OAUTH_SIGNIN_PENDING_KEY) === '1'
      if (isOAuthSignIn) {
        safeSessionRemove(OAUTH_SIGNIN_PENDING_KEY)
        clearPersistedUserScopedState('login')
      }
      let currentProfile = user
      appQueryClient.setQueryData(authKeys.me(), currentProfile)
      appQueryClient.setQueryData(teamKeys.list(), teams)
      if (currentProfile.id) {
        setActivePreferencesUserId(currentProfile.id)
      }
      try {
        const updatedLocale = await reconcileSignInLocale(currentProfile, {
          isSignIn: isOAuthSignIn,
          supportsPlatformAccount: edition.authProvider.supportsPlatformAccount,
        })
        if (updatedLocale && generation === accessSessionGeneration) {
          currentProfile = updatedLocale
          appQueryClient.setQueryData(authKeys.me(), updatedLocale)
        }
      } catch (error) {
        toastApiError(error, getMessages().settings_profileUpdateFailed(), { prefixFallback: true })
      }
      if (generation !== accessSessionGeneration) return defaultResolveAccessSession(edition)
      if (isOAuthSignIn) {
        publishBrowserSessionChange('login')
      }
      const mappedTeams = teams.map((team) => ({ team_id: team.team_id, role: team.role }))
      cachedAccessSession = {
        teams: mappedTeams,
        teamCreationAllowed: user.team_creation_allowed,
        fetchedAt: Date.now(),
      }
      return {
        isAuthenticated: true,
        teams: mappedTeams,
        teamCreationAllowed: user.team_creation_allowed,
        currentTeamId: getCurrentTeamId(),
        setCurrentTeamId,
      }
    } catch (error) {
      if (generation !== accessSessionGeneration && !isUnauthorizedNotified()) {
        return defaultResolveAccessSession(edition)
      }
      if (generation === accessSessionGeneration) cachedAccessSession = null
      if (apiErrorStatus(error) === 401) return signedOut
      // A failed session check is neither a sign-out nor proof that the user has no teams.
      throw new Error(getMessages().auth_sessionCheckFailed(), { cause: error })
    } finally {
      if (generation === accessSessionGeneration) {
        inflightAccessSession = null
      }
    }
  })()

  inflightAccessSession = pending
  return pending
}

export async function refreshAccessSession(): Promise<AccessGateSessionSnapshot> {
  invalidateAccessSession()
  return defaultResolveAccessSession()
}

const ALWAYS_RECHECK_PREFIXES = [
  '/login',
  '/invite',
  '/setup',
  '/connect/provider',
  '/connect-provider',
] as const

function isAlwaysRecheckPath(pathname: string): boolean {
  const normalized = normalizeRoutePath(pathname)
  return ALWAYS_RECHECK_PREFIXES.some(
    (prefix) => normalized === prefix || normalized.startsWith(`${prefix}/`),
  )
}

function hasGateAffectingSearch(searchStr: string): boolean {
  if (!searchStr) return false
  const params = new URLSearchParams(searchStr)
  return params.has('team_id')
}

function isWarmWorkbenchFastPathEligible(
  pathname: string,
  searchStr: string,
  meta: RouteAccessMeta,
): boolean {
  if (meta.layout !== 'workbench') return false
  if (isAlwaysRecheckPath(pathname)) return false
  if (hasGateAffectingSearch(searchStr)) return false
  return true
}

function resolveRouteAccessMeta(pathname: string, edition: Edition): RouteAccessMeta {
  const normalized = normalizeRoutePath(pathname)
  const exactRegistry = ROUTE_ACCESS_REGISTRY[normalized]
  if (exactRegistry) return exactRegistry

  for (const [pattern, meta] of Object.entries(ROUTE_ACCESS_REGISTRY)) {
    if (pattern.includes('$') && matchesRoutePattern(pattern, normalized)) {
      return meta
    }
  }
  if (normalized.startsWith('/@')) {
    return { accessLevel: 'team', layout: 'workbench' }
  }

  const exactEdition = edition.routes.find((route) => normalizeRoutePath(route.path) === normalized)
  if (exactEdition?.access) {
    return exactEdition.access
  }

  const paramEdition = edition.routes.find(
    (route) => route.path.includes('$') && matchesRoutePattern(route.path, normalized),
  )
  if (paramEdition?.access) {
    return paramEdition.access
  }

  return { accessLevel: 'public', layout: 'fullscreen' }
}

function RootLayout({ edition }: { edition: Edition }) {
  // Keep the guard mounted during reauthentication, even without the composer.
  useEffect(() => registerPageLeaveGuard(hasUnsavedDrafts), [])
  return (
    <TargetOrchestrator manifest={edition.targetManifest}>
      <StepUpProvider>
        <Outlet />
      </StepUpProvider>
    </TargetOrchestrator>
  )
}

function RouterErrorFallback({ error }: { error: unknown }) {
  const m = useMessages()
  const isChunk = isChunkLoadError(error)
  const message = isChunk ? m.common_loadFailed() : m.common_unexpectedNavigationError()
  return (
    <div role="alert" className="grid min-h-dvh place-items-center bg-page p-6 text-center text-[13.5px] text-ink">
      <div className="flex max-w-[360px] flex-col items-center gap-3">
        <p className="text-danger">{message}</p>
        <Button variant="secondary" size="md" onClick={reloadCurrentPage}>
          {m.common_reloadPage()}
        </Button>
      </div>
    </div>
  )
}

export interface CreateAppRouterOptions {
  edition?: Edition
  history?: RouterHistory
  enableAccessGate?: boolean
  resolveAccessSession?: () => Promise<AccessGateSessionSnapshot>
}

export function createAppRouter(options: CreateAppRouterOptions = {}) {
  const edition = options.edition ?? activeEdition
  const enableAccessGate = options.enableAccessGate === true
  const usingDefaultResolver = !options.resolveAccessSession

  function RootRouteComponent() {
    return <RootLayout edition={edition} />
  }

  // Fullscreen pages bypass AppShell. Give them the same cookie checks
  // without blocking recovery pages that can legitimately lack a team.
  function standalonePage(path: string, Page: () => ReactNode) {
    const meta = resolveRouteAccessMeta(path, edition)
    if (!enableAccessGate || !usingDefaultResolver || !edition.authProvider.supportsMultiTeam
      || meta.accessLevel === 'public' || meta.layout !== 'fullscreen') return Page
    const requireTeam = meta.accessLevel !== 'auth'
    return function AuthenticatedPage() {
      return <WorkspaceAccess requireTeam={requireTeam}><Page /></WorkspaceAccess>
    }
  }

  let lastAllowedRouteKey = ''
  let lastAllowedAt = 0
  let lastAllowedEditionId = ''
  let lastAllowedTeamId = ''
  let lastAllowedCacheVersion = -1
  const HASH_ONLY_CACHE_MS = 30_000

  function clearAllowedRouteCache() {
    lastAllowedRouteKey = ''
    lastAllowedAt = 0
    lastAllowedEditionId = ''
    lastAllowedTeamId = ''
    lastAllowedCacheVersion = -1
  }

  async function runAccessGateCheck(
    location: { pathname: string; searchStr: string; hash: string },
    meta: RouteAccessMeta,
    routeKey: string,
    alwaysRecheck: boolean,
    signal: AbortSignal,
    visitScope?: string,
  ): Promise<void> {
    const session = options.resolveAccessSession
      ? await options.resolveAccessSession()
      : await defaultResolveAccessSession(edition)
    if (signal.aborted) return
    let resolvedTeamId = session.currentTeamId
    const trackedSetCurrentTeamId = async (nextTeamId: string) => {
      signal.throwIfAborted()
      resolvedTeamId = nextTeamId
      await session.setCurrentTeamId(nextTeamId)
    }
    const readActiveTeamId = () => {
      signal.throwIfAborted()
      return resolvedTeamId
    }

    // A handle is unique only within its team. Resolve a stored visit against
    // the authenticated memberships and let the usual gate perform the switch.
    let search = location.searchStr
    if (visitScope && session.isAuthenticated && visitScope !== currentWorkspaceSessionKey(session.currentTeamId)) {
      const owner = session.teams.find(team => currentWorkspaceSessionKey(team.team_id) === visitScope)
      if (!owner) {
        clearAllowedRouteCache()
        throw redirect({ href: '/setup?mode=unavailable', replace: true })
      }
      const params = new URLSearchParams(search)
      params.set('team_id', owner.team_id)
      search = '?' + params.toString()
    }

    const decision = await evaluateAccessGate({
      pathname: location.pathname,
      search,
      hash: normalizeLocationHash(location.hash),
      meta,
      isAuthenticated: session.isAuthenticated,
      teams: session.teams,
      currentTeamId: session.currentTeamId,
      setCurrentTeamId: trackedSetCurrentTeamId,
      teamCreationAllowed: session.teamCreationAllowed,
      accessPolicy: edition.accessPolicy,
    })

    if (signal.aborted) return
    if (decision.kind === 'redirect') {
      clearAllowedRouteCache()
      throw redirect({
        href: decision.to,
        replace: decision.replace,
      })
    }

    if (usingDefaultResolver && session.isAuthenticated) {
      const teamId = readActiveTeamId()
      const member = session.teams.some((item) => item.team_id === teamId)
      if (member && meta.accessLevel !== 'auth') rememberWorkspace(teamId)
    }

    if (alwaysRecheck || !session.isAuthenticated || meta.layout !== 'workbench') {
      clearAllowedRouteCache()
      return
    }

    lastAllowedRouteKey = routeKey
    lastAllowedAt = Date.now()
    lastAllowedEditionId = edition.id
    lastAllowedTeamId = usingDefaultResolver ? getCurrentTeamId() : session.currentTeamId
    lastAllowedCacheVersion = accessCacheVersion
  }

  const rootRoute = createRootRouteWithContext<{ readonly edition: Edition }>()({
    beforeLoad: ({ location, abortController }) => {
      const legacy = resolveLegacyRedirect(
        {
          pathname: location.pathname,
          search: location.searchStr,
          hash: normalizeLocationHash(location.hash),
        },
        edition.legacyRedirects,
      )
      if (legacy) {
        clearAllowedRouteCache()
        throw redirect({
          href: legacy.to,
          replace: true,
        })
      }

      if (!enableAccessGate) return

      const meta = resolveRouteAccessMeta(location.pathname, edition)
      if (meta.accessLevel === 'public') {
        clearAllowedRouteCache()
        return
      }

      const alwaysRecheck = isAlwaysRecheckPath(location.pathname)
      const routeKey = `${location.pathname}${location.searchStr}`

      if (alwaysRecheck) {
        clearAllowedRouteCache()
        return runAccessGateCheck(location, meta, routeKey, true, abortController.signal)
      }

      const plainWorkbench = isWarmWorkbenchFastPathEligible(location.pathname, location.searchStr, meta)
      const visitScope = usingDefaultResolver && edition.authProvider.supportsMultiTeam && plainWorkbench
        ? location.state.chatSelection?.scope
        : undefined
      const now = Date.now()
      const defaultResolverFresh =
        !usingDefaultResolver
        || (cachedAccessSession !== null
          && now - cachedAccessSession.fetchedAt < ACCESS_SESSION_FRESH_MS
          && getCurrentTeamId() === lastAllowedTeamId)

      const cacheFresh =
        lastAllowedAt > 0
        && now - lastAllowedAt < HASH_ONLY_CACHE_MS
        && lastAllowedEditionId === edition.id
        && lastAllowedCacheVersion === accessCacheVersion
        && defaultResolverFresh

      // Fast path: warm authenticated session switches and hash-only changes
      // return synchronously without awaiting async auth/runtime access checks on every click.
      if (
        cacheFresh
        && (!visitScope || visitScope === currentWorkspaceSessionKey())
        && (routeKey === lastAllowedRouteKey || plainWorkbench)
      ) {
        return
      }

      return runAccessGateCheck(location, meta, routeKey, false, abortController.signal, visitScope)
    },
    component: RootRouteComponent,
    errorComponent: RouterErrorFallback,
    notFoundComponent: RouteNotFound,
  })

  const sessionLayoutRoute = createRoute({
    getParentRoute: () => rootRoute,
    id: '_session',
  })
  lazyPage(sessionLayoutRoute, async () => (await import('./WorkbenchRoute')).WorkbenchRoute)

  function SessionRouteLeaf() {
    return null
  }

  const sessionIndexRoute = createRoute({
    getParentRoute: () => sessionLayoutRoute,
    path: '/',
    component: SessionRouteLeaf,
  })

  const sessionHandleRoute = createRoute({
    getParentRoute: () => sessionLayoutRoute,
    path: '/@{$handle}',
    component: SessionRouteLeaf,
  })

  const sessionDetailRoute = createRoute({
    getParentRoute: () => sessionLayoutRoute,
    path: '/@{$handle}/$sessionId',
    component: SessionRouteLeaf,
  })

  const loginRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/login',
    component: LoginPage,
  })

  const callbackRoutes = (['/login/magic', '/login/mfa', '/signup/complete'] as const).map(path => createRoute({
    getParentRoute: () => rootRoute,
    path,
    component: LoginPage,
  }))

  const deviceRoute = createRoute({ getParentRoute: () => rootRoute, path: '/device' })
  lazyPage(deviceRoute, async () => standalonePage('/device', (await import('@/pages/auth/DevicePage')).DevicePage))
  const emailChangeRoute = createRoute({ getParentRoute: () => rootRoute, path: '/settings/email-change' })
  lazyPage(emailChangeRoute, async () => (await import('@/pages/auth/EmailChangeCancelPage')).EmailChangeCancelPage)

  const connectProviderRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/connect/provider',
  })
  lazyPage(connectProviderRoute, async () => standalonePage(
    '/connect/provider', (await import('@/pages/auth/ConnectProviderPage')).ConnectProviderPage,
  ))

  const editionRoutes = edition.routes.map((routeDef) =>
    createRoute({
      getParentRoute: () => rootRoute,
      path: routeDef.path,
      component: standalonePage(routeDef.path, routeDef.component),
    }),
  )

  const legacySplatRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '$',
    component: RouteNotFound,
  })

  const routeTree = rootRoute.addChildren([
    sessionLayoutRoute.addChildren([
      sessionIndexRoute,
      sessionHandleRoute,
      sessionDetailRoute,
    ]),
    loginRoute,
    ...callbackRoutes,
    deviceRoute,
    emailChangeRoute,
    connectProviderRoute,
    ...editionRoutes,
    legacySplatRoute,
  ])

  return createRouter({
    routeTree,
    context: { edition },
    history: options.history,
    defaultPreload: 'intent',
    defaultStructuralSharing: true,
    defaultOnCatch: (error) => {
      handlePotentialChunkError(error, { showBootFailureOnRepeat: true })
    },
  })
}

export const appRouter = createAppRouter({ enableAccessGate: true })
setActiveBackHistoryTracker(createBackHistoryTracker(appRouter.history))

declare module '@tanstack/react-router' {
  interface Register {
    router: typeof appRouter
  }
}
