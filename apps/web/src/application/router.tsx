import { legacyUpgrade } from '@/data/edition-extensions'
import { useEffect, type ReactNode } from 'react'
import { Button } from '@memohai/ui'
import { toast } from 'sonner'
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
  botKeys,
  clearPersistedUserScopedState,
  dataPlaneTeamHeaders,
  currentWorkspaceSessionKey,
  fetchBots,
  fetchBrowserSessionUser,
  fetchCurrentUser,
  fetchDataPlaneUser,
  finishSignInTimezone,
  getCurrentTeamId,
  hasEstablishedBot,
  isUnauthorizedNotified,
  publishBrowserSessionChange,
  readBotCreation,
  readOnboardingSession,
  reconcileSignInLocale,
  registerAccessSessionInvalidationHook,
  registerBeforeUnauthorizedHook,
  registerSessionResetHook,
  registerTeamSwitchHook,
  rememberWorkspace,
  replayOnboardingSession,
  resetUnauthorizedNotice,
  restartOnboardingSession,
  sdkClient,
  setActivePreferencesUserId,
  setCurrentTeamId,
  shouldSkipFirstBot,
  syncSignInTimezone,
  updateOnboardingSession,
  workspaceSessionKey,
  type DataPlaneUserResult,
} from '@/data'
import { activeEdition } from '@/editions'
import type {
  AccessTeamSummary,
  Edition,
  RouteAccessMeta,
  RuntimeStateReader,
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
import { getMessages, useMessages } from '@/infra/i18n'
import { toastApiError } from '@/shared/feedback/toast-error'
import { matchesRoutePattern } from '@/shared/routing/route-pattern'
import { ONBOARDING_GUEST_PATH, ONBOARDING_REPLAY_PATH, normalizeLocationHash, normalizeRoutePath } from '@/shared/routing/return-to'
import { evaluateAccessGate } from './routing/access-gate'
import { resolveLegacyRedirect } from './routing/legacy-redirects'
import { bindRuntimeSwrToSessionReset, createRuntimeSwrReader } from './routing/runtime-swr'
import { TargetOrchestrator } from './targets'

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
  '/': { accessLevel: 'runtime', layout: 'workbench' },
  '/@{$handle}': { accessLevel: 'runtime', layout: 'workbench' },
  '/@{$handle}/$sessionId': { accessLevel: 'runtime', layout: 'workbench' },
  '/login': { accessLevel: 'auth', layout: 'fullscreen', exemptUnauthorizedRedirect: true },
  '/connect/provider': { accessLevel: 'runtime', layout: 'fullscreen' },
  '/oauth/mcp/callback': { accessLevel: 'public', layout: 'fullscreen', exemptUnauthorizedRedirect: true },
}

export interface AccessGateSessionSnapshot {
  isAuthenticated: boolean
  teams: readonly AccessTeamSummary[]
  teamCreationAllowed: boolean
  currentTeamId: string
  setCurrentTeamId: (teamId: string) => void | Promise<void>
  readRuntimeState: RuntimeStateReader
  hasOnboardingInProgress?: () => boolean
  ensureOnboarding?: () => Promise<boolean>
  resetOnboarding?: () => Promise<boolean>
}

const onboardingByTeam = new Map<string, 'completed' | 'existing-work'>()

function isOnboardingCompletedFromUser(user: DataPlaneUserResult | undefined): boolean {
  const metadata = user?.metadata
  return Boolean(metadata && typeof metadata === 'object' && metadata.onboarding_completed === true)
}

function defaultHasOnboardingInProgress(): boolean {
  const scope = currentWorkspaceSessionKey()
  return readOnboardingSession(scope).step !== undefined || Boolean(readBotCreation(scope, 'onboarding'))
}

async function readVerifiedBots(scope: string, teamId: string) {
  const { items } = await appQueryClient.fetchQuery({
    queryKey: botKeys.list(teamId),
    queryFn: ({ signal }) => {
      const timeout = AbortSignal.timeout(15_000)
      return fetchBots(typeof AbortSignal.any === 'function' ? AbortSignal.any([signal, timeout]) : timeout, teamId)
    },
    staleTime: 0,
    retry: false,
  })
  if (!Array.isArray(items) || currentWorkspaceSessionKey() !== scope) throw new Error('Cannot verify existing bots')
  return items
}

async function defaultEnsureOnboarding(teamId: string, allowExistingWork: boolean): Promise<boolean> {
  const scope = currentWorkspaceSessionKey(teamId)
  const progress = readOnboardingSession(scope)
  if (progress.restarted && !allowExistingWork) return false
  const canResume = allowExistingWork && !!scope && !readBotCreation(scope, 'onboarding')
  const cacheKey = scope || teamId || '__default__'
  const cachedUser = appQueryClient.getQueryData<DataPlaneUserResult>(authKeys.dataPlaneMe(teamId))
  if (isOnboardingCompletedFromUser(cachedUser) && (!teamId || workspaceSessionKey(cachedUser?.id, teamId) === scope)) {
    onboardingByTeam.set(cacheKey, 'completed')
    return true
  }
  const previous = onboardingByTeam.get(cacheKey)
  if (previous === 'completed' || (canResume && previous === 'existing-work')) return true
  try {
    const dpUser = await fetchDataPlaneUser(AbortSignal.timeout(15_000), teamId || undefined)
    if (teamId && (!scope || workspaceSessionKey(dpUser?.id, teamId) !== scope || currentWorkspaceSessionKey() !== scope)) {
      throw new Error('Workspace identity changed')
    }
    appQueryClient.setQueryData(authKeys.dataPlaneMe(teamId), dpUser)
    if (dpUser?.id) setActivePreferencesUserId(dpUser.id)
    if (isOnboardingCompletedFromUser(dpUser)) {
      onboardingByTeam.set(cacheKey, 'completed')
      return true
    }
  } catch (error) {
    throw new Error(getMessages().auth_profileCheckFailed(), { cause: error })
  }
  if (!canResume) return false

  // 1.0 replays could leave a false flag behind. A verified Bot roster
  // is enough to resume the workspace without changing that profile.
  try {
    if (!shouldSkipFirstBot(scope, await readVerifiedBots(scope, teamId), progress)) return false
    onboardingByTeam.set(cacheKey, 'existing-work')
    return true
  } catch (error) {
    if (currentWorkspaceSessionKey() !== scope || apiErrorStatus(error) === 401) throw error
    // The setup page can retry the roster read. It never shows a creation
    // form until a successful response confirms there is no existing Bot.
    return false
  }
}

async function defaultResetOnboarding(teamId: string): Promise<boolean> {
  const scope = currentWorkspaceSessionKey(teamId)
  if (activeEdition.authProvider.supportsMultiTeam) {
    if (!readBotCreation(scope, 'onboarding') && hasEstablishedBot(await readVerifiedBots(scope, teamId))) {
      return false
    }
    return replayOnboardingSession(scope)
  }
  await sdkClient.put({
    url: '/users/me',
    body: { metadata: { onboarding_completed: false } },
    headers: {
      'Content-Type': 'application/json',
      ...dataPlaneTeamHeaders(teamId || undefined),
    },
    throwOnError: true,
  })
  onboardingByTeam.delete(scope || teamId || '__default__')
  appQueryClient.removeQueries({ queryKey: authKeys.dataPlaneMe(teamId) })
  restartOnboardingSession(scope)
  return true
}

const defaultRuntimeReader = createRuntimeSwrReader(async (teamId) => activeEdition.readRuntimeState?.(teamId) ?? 'active')
bindRuntimeSwrToSessionReset(defaultRuntimeReader, 'router-runtime-swr')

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
  onboardingByTeam.clear()
}

registerBeforeUnauthorizedHook('router-access-session', () => {
  invalidateAccessSession()
})

registerSessionResetHook('router-access-session', () => {
  invalidateAccessSession()
})

registerTeamSwitchHook('router-access-session', () => {
  accessCacheVersion += 1
  onboardingByTeam.clear()
})

registerAccessSessionInvalidationHook('router-access-session', async (options) => {
  invalidateAccessSession()
  defaultRuntimeReader.clear()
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

async function defaultResolveAccessSession(edition = activeEdition, allowGuest = false): Promise<AccessGateSessionSnapshot> {
  const now = Date.now()
  if (cachedAccessSession && now - cachedAccessSession.fetchedAt < ACCESS_SESSION_FRESH_MS) {
    return {
      isAuthenticated: true,
      teams: cachedAccessSession.teams,
      teamCreationAllowed: cachedAccessSession.teamCreationAllowed,
      currentTeamId: getCurrentTeamId(),
      setCurrentTeamId,
      readRuntimeState: defaultRuntimeReader,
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
      readRuntimeState: defaultRuntimeReader,
    }
    try {
      const signal = AbortSignal.timeout(15_000)
      // A guest can open the development identity editor. Don't initiate a
      // global login redirect on the expected 401 or read the cookie twice.
      const user = import.meta.env.DEV && allowGuest ? await fetchBrowserSessionUser(signal) : await fetchCurrentUser(signal)
      if (generation !== accessSessionGeneration) return defaultResolveAccessSession(edition, allowGuest)
      if (!user) return signedOut
      if (edition.authProvider.supportsMultiTeam && !user.id) {
        throw new Error('Missing account ID')
      }
      if (!user.id && !user.username && !user.email) return signedOut
      const teams = await edition.loadMemberships?.(signal) ?? []
      if (generation !== accessSessionGeneration) return defaultResolveAccessSession(edition, allowGuest)
      // A suspended login page can miss the other tab's broadcast entirely.
      if (isUnauthorizedNotified()) resetUnauthorizedNotice()
      const pendingKey = edition.authProvider.pendingSignInKey
      const isOAuthSignIn = pendingKey !== undefined && safeSessionGet(pendingKey) === '1'
      if (isOAuthSignIn) {
        safeSessionRemove(pendingKey)
        clearPersistedUserScopedState('login')
      }
      let currentProfile = user
      appQueryClient.setQueryData(authKeys.me(), currentProfile)
      edition.cacheMemberships?.(appQueryClient, teams)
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
      if (generation !== accessSessionGeneration) return defaultResolveAccessSession(edition, allowGuest)
      if (isOAuthSignIn) {
        publishBrowserSessionChange('login')
        try {
          const updated = await syncSignInTimezone(currentProfile)
          if (updated && generation === accessSessionGeneration) {
            appQueryClient.setQueryData(authKeys.me(), updated)
          }
        } catch (error) {
          toastApiError(error, getMessages().settings_profileUpdateFailed(), { prefixFallback: true })
        }
        if (generation !== accessSessionGeneration) return defaultResolveAccessSession(edition, allowGuest)
      }
      const mappedTeams = teams.map((team) => ({ team_id: team.team_id, role: team.role }))
      cachedAccessSession = {
        teams: mappedTeams,
        teamCreationAllowed: user.canCreateWorkspace ?? false,
        fetchedAt: Date.now(),
      }
      return {
        isAuthenticated: true,
        teams: mappedTeams,
        teamCreationAllowed: user.canCreateWorkspace ?? false,
        currentTeamId: getCurrentTeamId(),
        setCurrentTeamId,
        readRuntimeState: defaultRuntimeReader,
      }
    } catch (error) {
      if (generation !== accessSessionGeneration && !isUnauthorizedNotified()) {
        return defaultResolveAccessSession(edition, allowGuest)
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
  defaultRuntimeReader.clear()
  return defaultResolveAccessSession()
}

const ALWAYS_RECHECK_PREFIXES = [
  '/login',
  ...(activeEdition.authProvider.recheckPrefixes ?? []),
  '/onboarding',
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
  return params.has('restart_onboarding') || params.has('team_id') || params.has('setup_mandate_id')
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
    return { accessLevel: 'runtime', layout: 'workbench' }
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
      <Outlet />
    </TargetOrchestrator>
  )
}

function RouterErrorFallback({ error }: { error: unknown }) {
  const m = useMessages()
  const isChunk = isChunkLoadError(error)
  const message = isChunk
    ? m.common_loadFailed()
    : error instanceof Error
      ? error.message
      : m.common_unexpectedNavigationError()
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
    const WorkspaceAccess = edition.slots.workspaceAccess
    if (!WorkspaceAccess) return Page
    const requireTeam = meta.accessLevel !== 'auth' && !meta.allowMissingWorkspace
    return function AuthenticatedPage() {
      return <WorkspaceAccess requireTeam={requireTeam}><Page /></WorkspaceAccess>
    }
  }

  let lastAllowedRouteKey = ''
  let lastAllowedAt = 0
  let lastAllowedEditionId = ''
  let lastAllowedTeamId = ''
  let lastAllowedCacheVersion = -1
  let guestPreviewGeneration: number | undefined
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
    const replay = import.meta.env.DEV && edition.authProvider.supportsMultiTeam
      && normalizeRoutePath(location.pathname) === ONBOARDING_REPLAY_PATH
    const session = options.resolveAccessSession
      ? await options.resolveAccessSession()
      : await defaultResolveAccessSession(edition, replay)
    if (signal.aborted) return
    if (replay && !session.isAuthenticated) {
      guestPreviewGeneration = accessSessionGeneration
      const requested = new URLSearchParams(location.searchStr).get('step')
      const step = requested === '2' || requested === '3' ? requested : '1'
      throw redirect({ href: `${ONBOARDING_GUEST_PATH}?step=${step}`, replace: true })
    }
    let resolvedTeamId = session.currentTeamId
    const trackedSetCurrentTeamId = async (nextTeamId: string) => {
      signal.throwIfAborted()
      resolvedTeamId = nextTeamId
      await session.setCurrentTeamId(nextTeamId)
    }
    const readActiveTeamId = () => {
      // A newer navigation can switch teams while the runtime check is pending.
      // Never resume the older route's onboarding or draft work on that team.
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
      readRuntimeState: async (teamId) => {
        const state = await session.readRuntimeState(teamId)
        signal.throwIfAborted()
        return state
      },
      hasOnboardingInProgress: session.hasOnboardingInProgress ?? defaultHasOnboardingInProgress,
      ensureOnboarding:
        session.ensureOnboarding ?? (async () => {
          const enteringSetup = normalizeRoutePath(location.pathname) === '/onboarding'
          const teamId = readActiveTeamId()
          const completed = await defaultEnsureOnboarding(
            teamId,
            !enteringSetup && (!edition.authProvider.supportsMultiTeam || !!teamId),
          )
          signal.throwIfAborted()
          if (!completed) return false
          const scope = currentWorkspaceSessionKey(teamId)
          if (!enteringSetup) {
            const progress = readOnboardingSession(scope)
            if (!progress.restarted && progress.step !== undefined) {
              // Release a stale setup step without discarding an imported 1.0 Bot draft.
              const keepDraft = progress.draft && legacyUpgrade().matchesWorkspace(scope)
              updateOnboardingSession(scope, keepDraft ? { step: undefined } : null)
            }
          } else if (edition.authProvider.supportsMultiTeam) {
            // A previous Skip could mark an empty workspace as complete. Only
            // reopen it on an explicit visit, without resetting the profile.
            const bots = await readVerifiedBots(scope, teamId).catch((error: unknown) => {
              signal.throwIfAborted()
              throw new Error(getMessages().onboarding_restart_failed(), { cause: error })
            })
            signal.throwIfAborted()
            if (bots.length) return true
            if (!replayOnboardingSession(scope)) throw new Error(getMessages().onboarding_restart_failed())
            return false
          }
          return true
        }),
      resetOnboarding:
        session.resetOnboarding ?? (() => defaultResetOnboarding(readActiveTeamId())),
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
      const ready = defaultRuntimeReader.isConfirmed(teamId)
      const waitingForTeam = normalizeRoutePath(location.pathname) === '/setup'
        && new URLSearchParams(location.searchStr).get('mode') === 'provisioning'
      await finishSignInTimezone(
        member && (meta.accessLevel !== 'auth' || waitingForTeam) ? teamId : '',
        ready ? 'active' : meta.accessLevel === 'team' ? 'unchecked' : 'provisioning',
        (error) => toastApiError(error, getMessages().settings_profileUpdateFailed(), { prefixFallback: true }),
      )
      if (signal.aborted) return
    }

    // A membership-only route verifies membership
    // but not provisioning or onboarding. It cannot warm a workbench route.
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
        // Opening a guest URL in another browser must use that browser's
        // cookie. Reuse the check for step changes in the same guest session.
        if (import.meta.env.DEV && normalizeRoutePath(location.pathname) === ONBOARDING_GUEST_PATH
          && guestPreviewGeneration !== accessSessionGeneration) {
          throw redirect({ href: `${ONBOARDING_REPLAY_PATH}${location.searchStr}`, replace: true })
        }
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

      // Fast path: warm authenticated workbench session/bot switches and hash-only changes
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
    component: edition.loginPage,
  })

  const connectProviderRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/connect/provider',
  })
  lazyPage(connectProviderRoute, async () => standalonePage(
    '/connect/provider', (await import('@/pages/auth/ConnectProviderPage')).ConnectProviderPage,
  ))

  const mcpOAuthCallbackRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/oauth/mcp/callback',
  })
  lazyPage(mcpOAuthCallbackRoute, async () => (await import('@/pages/auth/OAuthMcpCallbackPage')).OAuthMcpCallbackPage)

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
    connectProviderRoute,
    mcpOAuthCallbackRoute,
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

export async function restartOnboarding(routerInstance = appRouter): Promise<void> {
  invalidateAccessSession()
  if (!activeEdition.authProvider.supportsMultiTeam) {
    await defaultResetOnboarding(getCurrentTeamId())
    await routerInstance.navigate({ href: '/onboarding?step=0', replace: true })
    return
  }
  await routerInstance.navigate({ href: '/?restart_onboarding=1', replace: true })
}

declare global {
  interface Window {
    __memohRestartOnboarding?: () => Promise<void>
  }
}

if (typeof window !== 'undefined') {
  window.__memohRestartOnboarding = () => restartOnboarding(appRouter)
  if (import.meta.env.DEV) {
    console.info('[memoh] re-run onboarding: __memohRestartOnboarding()  or  ?restart_onboarding=1')
  }
}

declare module '@tanstack/react-router' {
  interface Register {
    router: typeof appRouter
  }
}
