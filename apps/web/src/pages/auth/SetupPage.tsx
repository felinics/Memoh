import { useRouter } from '@tanstack/react-router'
import {
  Button,
  CalloutBanner,
  Input,
  Spinner,
  TargetScope,
  useIsMobileViewport,
} from '@memohai/ui'
import { useEffect, useRef, useState, type FormEvent } from 'react'
import {
  apiErrorStatus,
  deriveTeamSlug,
  fetchCurrentUser,
  fetchTeams,
  invalidateAccessSessionCache,
  isApiErrorCode,
  isPlatformApiErrorReason,
  normalizeTeamRole,
  useCreateTeamMutation,
  useCurrentTeamId,
  useCurrentUserQuery,
  useTeamsQuery,
} from '@/data'
import { activeEdition } from '@/editions'
import { getActiveBackHistoryTracker } from '@/infra/back-history'
import { useMessages } from '@/infra/i18n'
import { useConfirmedLogout } from '@/shared/routing/use-confirmed-logout'
import { useMobileBackHandler } from '@/infra/mobile-back-stack'
import { ErrorCorrelation } from '@/shared/errors'
import { formatLocalizedApiError, toastApiError } from '@/shared/feedback/toast-error'
import {
  buildLoginRedirectPath,
  clearPendingReturnTo,
  consumeReturnTo,
  normalizeRoutePath,
  sanitizeReturnTo,
  markAppEntryAnimation,
  usePageSearch,
} from '@/shared/routing'
import { OnboardingLayout } from './OnboardingLayout'
import { AuthFullscreenLayout } from './AuthFullscreenLayout'
import { OtherTeamActions, useSetupRequest, useTeamReadiness } from './TeamReadiness'

type SetupMode = 'create' | 'no-team' | 'provisioning' | 'unavailable'

function readSetupParams(searchStr: string): {
  mode: SetupMode
  returnTo: string
  intent: string
} {
  const params = new URLSearchParams(searchStr.startsWith('?') ? searchStr.slice(1) : searchStr)
  const rawMode = params.get('mode')?.trim()
  const mode: SetupMode =
    rawMode === 'no-team' || rawMode === 'provisioning' || rawMode === 'unavailable' ? rawMode : 'create'
  return {
    mode,
    returnTo: params.get('return_to')?.trim() ?? '',
    intent: params.get('intent')?.trim() ?? '',
  }
}

export function SetupPage() {
  const searchStr = usePageSearch('/setup')
  return searchStr === null ? null : <SetupSession key={searchStr} searchStr={searchStr} />
}

function SetupSession({ searchStr }: { searchStr: string }) {
  const m = useMessages()
  const router = useRouter()
  const { supportsMultiTeam } = activeEdition.authProvider
  const { mode, returnTo, intent } = readSetupParams(searchStr)
  const explicitCreate = mode === 'create' && intent === 'new'
  const { teamId } = useCurrentTeamId()
  const captureRequest = useSetupRequest(teamId)
  const isMobile = useIsMobileViewport()

  const createTeam = useCreateTeamMutation()
  const logout = useConfirmedLogout()

  const [teamName, setTeamName] = useState('')
  const [teamSlug, setTeamSlug] = useState('')
  const [slugTouched, setSlugTouched] = useState(false)
  const [slugTaken, setSlugTaken] = useState(false)
  const [freeLimitError, setFreeLimitError] = useState<unknown>(null)
  const knownTeams = useTeamsQuery({ enabled: false })
  const account = useCurrentUserQuery({ enabled: false })
  const [uncertain, setUncertain] = useState<{ owner: string; previousIds: Set<string> } | null>(null)
  const [checking, setChecking] = useState(false)
  const locked = createTeam.isPending || Boolean(uncertain)
  const creatingRef = useRef(false)

  const [errorMessage, setErrorMessage] = useState('')

  const runtimePollingEnabled = supportsMultiTeam && mode === 'provisioning' && Boolean(teamId)
  const readiness = useTeamReadiness(teamId, runtimePollingEnabled)
  const { query: runtimeQuery, failed: runtimeFailed } = readiness
  const runtimeUnauthorized = readiness.state === 'unauthorized'
  const runtimeReady = readiness.state === 'active'
  const runtimeCorrelationError = runtimeQuery.error ?? runtimeQuery.data

  useEffect(() => {
    if (!runtimeUnauthorized || normalizeRoutePath(router.history.location.pathname) !== '/setup') return
    router.history.replace(buildLoginRedirectPath(returnTo || '/'))
  }, [returnTo, router, runtimeUnauthorized])

  useEffect(() => {
    if (!runtimeReady || normalizeRoutePath(router.history.location.pathname) !== '/setup') return
    markAppEntryAnimation()
    router.history.replace(consumeReturnTo(returnTo, '/'))
  }, [runtimeReady, returnTo, router])

  function handleBackFromCreate() {
    const tracker = getActiveBackHistoryTracker()
    if (tracker) {
      tracker.backOr('/')
      return
    }
    router.history.replace('/')
  }

  useMobileBackHandler(
    () => {
      if (!explicitCreate || createTeam.isPending) return false
      handleBackFromCreate()
      return true
    },
    isMobile && explicitCreate,
  )

  function handleTeamNameChange(nextName: string) {
    setTeamName(nextName)
    if (!slugTouched) {
      const derived = deriveTeamSlug(nextName)
      if (derived) {
        setTeamSlug(derived)
      } else if (nextName.trim()) {
        setTeamSlug((prev) => (prev.startsWith('team-') ? prev : `team-${Math.random().toString(36).slice(2, 8)}`))
      } else {
        setTeamSlug('')
      }
      setSlugTaken(false)
    }
  }

  function handleTeamSlugChange(nextSlug: string) {
    setTeamSlug(nextSlug)
    setSlugTouched(nextSlug.trim().length > 0)
    setSlugTaken(false)
  }

  async function enterNewTeam(id: string, isCurrent: () => boolean) {
    // Verify membership before switching to the newly created team.
    await invalidateAccessSessionCache()
    if (!isCurrent()) return
    clearPendingReturnTo()
    const target = consumeReturnTo(returnTo, '/')
    const separator = target.includes('?') ? '&' : '?'
    router.history.replace(`${target}${separator}team_id=${encodeURIComponent(id)}`)
  }

  async function checkTeamCreation() {
    if (!uncertain || checking) return
    const { isCurrent } = captureRequest()
    setChecking(true)
    try {
      const signal = AbortSignal.timeout(10_000)
      const [user, teams] = await Promise.all([fetchCurrentUser(signal), fetchTeams(signal)])
      if (!isCurrent()) return
      if (!uncertain.owner || user.id !== uncertain.owner) {
        clearPendingReturnTo()
        await invalidateAccessSessionCache()
        if (isCurrent()) router.history.replace('/')
        return
      }
      // A lost POST response is not permission to create a second team.
      // Recover only a new, uniquely matching workspace owned by this account.
      const matches = teams.filter((team) => team.slug === teamSlug.trim())
      const team = matches.length === 1 ? matches[0] : undefined
      if (team && !uncertain.previousIds.has(team.team_id) && team.name === teamName.trim()
        && normalizeTeamRole(team.role) === 'TEAM_ROLE_OWNER') {
        await enterNewTeam(team.team_id, isCurrent)
        return
      }
      setUncertain(null)
      setSlugTaken(matches.length > 0)
      setErrorMessage(matches.length ? '' : m.auth_instance_createNotFound())
    } catch (error) {
      if (isCurrent()) toastApiError(error, m.teamSettings_loadFailed(), { prefixFallback: true })
    } finally {
      setChecking(false)
    }
  }

  async function handleCreateTeam(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (createTeam.isPending) return
    if (uncertain) {
      await checkTeamCreation()
      return
    }
    const name = teamName.trim()
    const slug = teamSlug.trim()
    if (!name || !slug || creatingRef.current) return
    const { isCurrent } = captureRequest()
    function requireConfirmation() {
      setUncertain({
        owner: account.data?.id ?? '',
        previousIds: new Set([teamId, ...(knownTeams.data ?? []).map((team) => team.team_id)]),
      })
      setErrorMessage(m.auth_instance_createUncertain())
    }
    creatingRef.current = true
    setFreeLimitError(null)
    setErrorMessage('')
    setSlugTaken(false)
    try {
      const created = await createTeam.mutateAsync({
        actorId: account.data?.id ?? '',
        name,
        slug,
      })
      if (!isCurrent()) {
        // A same-account renewal can restore this form after hiding it.
        // Recheck the team list on demand instead of repeating the POST.
        creatingRef.current = false
        requireConfirmation()
        return
      }
      if (created.team_id === teamId || knownTeams.data?.some((team) => team.team_id === created.team_id)) {
        throw new Error(m.auth_instance_createFailed())
      }

      await enterNewTeam(created.team_id, isCurrent)
    } catch (error) {
      creatingRef.current = false
      if (!isCurrent()) {
        requireConfirmation()
        return
      }
      const status = apiErrorStatus(error)
      if (status === 401) {
        router.history.replace(
          buildLoginRedirectPath(
            returnTo || '/setup?mode=create&intent=new',
          ),
        )
        return
      }
      if (isApiErrorCode(error, 'iam.tenant_slug_taken') || isPlatformApiErrorReason(error, 'TEAM_SLUG_TAKEN')) {
        setSlugTaken(true)
        return
      }
      if (activeEdition.authProvider.isTeamLimitError?.(error) || isApiErrorCode(error, 'iam.tenant_limit_exceeded')
        || isPlatformApiErrorReason(error, 'FREE_TEAM_LIMIT_REACHED')) {
        setFreeLimitError(error)
        return
      }
      if (status == null || status === 408 || status >= 500) {
        requireConfirmation()
        return
      }
      const view = formatLocalizedApiError(error, m.sidebar_userMenu_createWorkspaceFailed())
      setErrorMessage(view.message)
    }
  }

  async function handleLogout() {
    if (!await logout.confirm()) return
    router.history.replace(mode === 'unavailable' ? buildLoginRedirectPath(returnTo) : '/login')
  }

  async function retryAccess(target: string) {
    const entry = router.history.location
    await invalidateAccessSessionCache()
    if (entry === router.history.location) router.history.replace(target)
  }

  if (mode === 'unavailable') {
    const original = sanitizeReturnTo(returnTo, '')
    return (
      <TargetScope prefix="setup">
        <AuthFullscreenLayout title={m.auth_teamUnavailableTitle()} subtitle={m.auth_teamUnavailableSubtitle()}>
          <div className="flex flex-1 flex-col gap-4 md:flex-none">
            {original && (
              <Button
                variant="primary"
                onClick={() => void retryAccess(original)}
              >
                {m.auth_instance_retry()}
              </Button>
            )}
            <Button
              variant="secondary"
              onClick={() => {
                clearPendingReturnTo()
                router.history.replace('/')
              }}
            >
              {m.common_returnHome()}
            </Button>
            <Button variant="secondary" onClick={handleLogout} disabled={logout.isPending}>
              {m.auth_useAnotherAccount()}
            </Button>
          </div>
        </AuthFullscreenLayout>
      </TargetScope>
    )
  }

  // Registration already created the initial team. An empty membership
  // list can also mean the user just left their last team.
  if (mode === 'no-team' || (mode === 'create' && !explicitCreate)) {
    const mayCreate = mode === 'create'
    function openTeamForm() {
      const params = new URLSearchParams(searchStr)
      params.set('intent', 'new')
      router.history.push(`/setup?${params.toString()}`)
    }
    return (
      <TargetScope prefix="setup">
        <AuthFullscreenLayout
          title={mayCreate ? m.auth_noWorkspace_emptyTitle() : m.auth_noWorkspace_title()}
          subtitle={mayCreate ? m.auth_noWorkspace_emptySubtitle() : m.auth_noWorkspace_subtitle()}
        >
          <div className="flex flex-1 flex-col gap-4 md:flex-none">
            {mayCreate ? (
              <Button variant="primary" onClick={openTeamForm} disabled={logout.isPending}>
                {m.sidebar_userMenu_createWorkspaceTitle()}
              </Button>
            ) : (
              <p className="rounded-xl border border-card-border bg-rail px-3.5 py-3 text-[13px] leading-relaxed text-ink-2 max-md:rounded-2xl max-md:px-4 max-md:py-3.5 max-md:text-[14.5px]">
                {m.auth_noWorkspace_inviteHint()}
              </p>
            )}
            <Button
              variant={mayCreate ? 'secondary' : 'primary'}
              onClick={() => void retryAccess(sanitizeReturnTo(returnTo, '/'))}
              disabled={logout.isPending}
            >
              {m.auth_instance_retry()}
            </Button>
            <Button
              variant="secondary"
              className="auth-native-cta max-md:mt-auto max-md:w-full"
              onClick={handleLogout}
              disabled={logout.isPending}
            >
              {m.auth_useAnotherAccount()}
            </Button>
          </div>
        </AuthFullscreenLayout>
      </TargetScope>
    )
  }

  if (mode === 'provisioning') {
    return (
      <TargetScope prefix="setup">
        <AuthFullscreenLayout
          title={readiness.title}
          subtitle={readiness.subtitle}
        >
          <div className="flex flex-col items-center gap-4 py-4 text-center">
            {!runtimeFailed && (
              <Spinner size="page" />
            )}
            {runtimeFailed && <ErrorCorrelation error={runtimeCorrelationError} compact />}
            <OtherTeamActions teamId={teamId} />
            <div className="flex flex-wrap items-center justify-center gap-2 max-md:w-full max-md:flex-col">
              <Button
                type="button"
                variant="secondary"
                size="sm"
                className="auth-native-cta max-md:w-full"
                onClick={() => void runtimeQuery.refetch()}
                disabled={runtimeQuery.isFetching}
              >
                {m.auth_instance_retry()}
              </Button>
              <Button
                type="button"
                variant="ghost"
                size="sm"
                className="max-md:h-11 max-md:w-full"
                onClick={handleLogout}
                disabled={logout.isPending}
              >
                {m.auth_useAnotherAccount()}
              </Button>
            </div>
          </div>
        </AuthFullscreenLayout>
      </TargetScope>
    )
  }

  return (
    <TargetScope prefix="setup">
      <OnboardingLayout
        title={m.auth_instance_createTitle()}
        hero={<img src="/logo.svg" alt="" className="size-14" />}
        onBack={handleBackFromCreate}
        backLabel={m.auth_instance_back()}
      >
        {errorMessage && (
          <CalloutBanner tone="danger" className="mb-4" description={errorMessage} />
        )}

        {freeLimitError != null && (
          <div className="mb-4" role="alert">
            <CalloutBanner
              tone="warning"
              description={m.auth_instance_freeTeamLimitReached()}
              details={<ErrorCorrelation error={freeLimitError} compact />}
            />
          </div>
        )}

        <form onSubmit={handleCreateTeam} className="flex flex-1 flex-col gap-3.5 md:flex-none">
          <div className="flex flex-col gap-1.5">
            <label htmlFor="setup-team-name" className="text-[13px] font-medium text-ink-2">
              {m.auth_instance_workspaceNameLabel()}
            </label>
            <Input
              id="setup-team-name"
              autoFocus={!isMobile}
              autoComplete="organization"
              enterKeyHint="next"
              placeholder={m.auth_instance_workspaceNamePlaceholder()}
              value={teamName}
              onChange={(event) => handleTeamNameChange(event.target.value)}
              disabled={locked}
            />
          </div>

          <div className="flex flex-col gap-1.5">
            <label htmlFor="setup-team-slug" className="text-[13px] font-medium text-ink-2">
              {m.auth_instance_workspaceIdLabel()}
            </label>
            <Input
              id="setup-team-slug"
              autoComplete="off"
              autoCapitalize="none"
              autoCorrect="off"
              spellCheck={false}
              invalid={slugTaken}
              placeholder={m.auth_instance_workspaceIdPlaceholder()}
              value={teamSlug}
              onChange={(event) => handleTeamSlugChange(event.target.value)}
              disabled={locked}
            />
            {slugTaken && (
              <p role="alert" className="text-[12.5px] text-danger">
                {m.auth_instance_workspaceIdTaken()}
              </p>
            )}
          </div>

          <Button
            type="submit"
            variant="primary"
            size="lg"
            className="auth-native-cta mt-2 w-full"
            loading={createTeam.isPending || checking}
            disabled={createTeam.isPending || checking || !teamName.trim() || !teamSlug.trim()}
          >
            {uncertain
              ? m.auth_instance_retry()
              : createTeam.isPending ? m.auth_instance_creating() : m.auth_instance_createCta()}
          </Button>
        </form>
      </OnboardingLayout>
    </TargetScope>
  )
}
