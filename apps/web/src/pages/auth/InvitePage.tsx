import { isApiErrorCode } from '@memoh/api-sdk'
import { useRouter, useRouterState } from '@tanstack/react-router'
import {
  Badge,
  Button,
  CalloutBanner,
  Spinner,
  TargetScope,
} from '@memohai/ui'
import { CalendarClock, CheckCircle2, Mail, Users } from 'lucide-react'
import { useEffect, useState, useSyncExternalStore } from 'react'
import {
  INVITE_TARGET_STORAGE_KEY,
  INVITE_TOKEN_STORAGE_KEY,
  apiErrorStatus,
  getAuthRequestVersion,
  hasApiErrorCorrelation,
  invalidateAccessSessionCache,
  isPlatformApiErrorReason,
  onAuthSessionCleared,
  onBrowserSessionChange,
  rememberInterruptedWorkspace,
  useInviteAccessQuery,
  useAcceptInvitationMutation,
  useInvitationViewerQuery,
  useLogoutMutation,
  useResolveInvitationQuery,
  WorkspaceAccountChangedError,
} from '@/data'
import { useLocale, useMessages, type Messages } from '@/infra/i18n'
import { readTabScopedJson, safeSessionGet, safeSessionRemove, safeSessionSet } from '@/infra/tab-storage'
import { ErrorCorrelation } from '@/shared/errors'
import { formatLocalizedApiError } from '@/shared/feedback/toast-error'
import { formatDateTime } from '@/shared/format'
import { buildLoginRedirectPath, clearPendingReturnTo, normalizeLocationHash, peekPendingReturnTo, usePageSearch } from '@/shared/routing'
import { AuthFullscreenLayout } from './AuthFullscreenLayout'

const RESUME_INVITE = '/invite?resume=1'

function readStoredInviteToken(): string {
  return (safeSessionGet(INVITE_TOKEN_STORAGE_KEY) ?? '').trim()
}

function clearStoredInviteToken(): void {
  safeSessionRemove(INVITE_TOKEN_STORAGE_KEY)
  safeSessionRemove(INVITE_TARGET_STORAGE_KEY)
}

// An explicit blank or ambiguous link must never resume a different invitation
// left in this tab. Only a login return or refresh omits the parameter.
function readInviteToken(search: string): string | undefined {
  const tokens = new URLSearchParams(search).getAll('token')
  if (tokens.length === 0) return
  // The router can encode repeated values as one JSON array. Accept only
  // the URL-safe characters used by both generations of invitation links.
  const token = tokens.length === 1 ? tokens[0]!.trim() : ''
  return /^[A-Za-z0-9_-]{1,128}$/.test(token) ? token : ''
}

function captureAndScrubInviteToken(options: {
  readonly pathname: string
  readonly search: string
  readonly hash?: string
  readonly replaceUrl: (nextUrl: string) => void
}): void {
  const params = new URLSearchParams(
    options.search.startsWith('?') ? options.search.slice(1) : options.search,
  )
  const queryToken = readInviteToken(options.search)
  if (queryToken === undefined) return
  // A fresh link supersedes a previous acceptance interrupted by sign-in.
  safeSessionRemove(INVITE_TARGET_STORAGE_KEY)
  if (peekPendingReturnTo() === RESUME_INVITE) clearPendingReturnTo()
  if (queryToken) safeSessionSet(INVITE_TOKEN_STORAGE_KEY, queryToken)
  else clearStoredInviteToken()
  params.delete('token')
  params.delete('resume')
  const remaining = params.toString()
  options.replaceUrl(
    `${options.pathname}${remaining ? `?${remaining}` : ''}${normalizeLocationHash(options.hash)}`,
  )
}

function installNoReferrerMeta(): () => void {
  if (typeof document === 'undefined' || !document.head) return () => {}
  const meta = document.createElement('meta')
  meta.name = 'referrer'
  meta.content = 'no-referrer'
  document.head.appendChild(meta)
  return () => {
    meta.remove()
  }
}

function firstNonEmpty(...values: unknown[]): string {
  for (const value of values) {
    if (typeof value === 'string' && value.trim()) {
      return value.trim()
    }
  }
  return ''
}

function extractTeamInfo(team: unknown): { id: string; name: string } {
  if (!team || typeof team !== 'object' || Array.isArray(team)) return { id: '', name: '' }
  const record = team as Record<string, unknown>
  const id = firstNonEmpty(record.team_id, record.teamId, record.workspaceId, record.id)
  const name = firstNonEmpty(record.name, record.slug, id)
  return { id, name }
}

function invitationErrorMessage(error: unknown, fallback: string, m: Messages): string {
  if (error instanceof WorkspaceAccountChangedError) return m.auth_accountChangedSubtitle()
  if (isPlatformApiErrorReason(error, 'ACCOUNT_CHANGED')) return m.auth_accountChangedTitle()
  if (isPlatformApiErrorReason(error, 'TEAM_SEAT_LIMIT_REACHED')) {
    return m.inviteAccept_teamMemberLimitReached()
  }
  return formatLocalizedApiError(error, fallback, { prefixFallback: true, m }).message
}

function invitationUnavailable(error: unknown): boolean {
  return isApiErrorCode(error, 'iam.tenant_invitation_not_found')
    || isApiErrorCode(error, 'iam.tenant_invitation_not_pending')
}

function invitationStatus(status: string, m: Messages): string | null {
  switch (status) {
    case 'PENDING': return null
    case 'ACCEPTED': return m.errors_INVITATION_ALREADY_ACCEPTED()
    case 'EXPIRED': return m.errors_INVITATION_EXPIRED()
    case 'REVOKED': return m.errors_INVITATION_CANCELLED()
    default: return m.errors_INVITATION_NOT_FOUND()
  }
}

function isUnauthorizedError(error: unknown): boolean {
  return apiErrorStatus(error) === 401
}

export function InvitePage() {
  const router = useRouter()
  const pathname = useRouterState({ select: (state) => state.location.pathname })
  const searchStr = usePageSearch('/invite')
  const hash = useRouterState({ select: (state) => state.location.hash })
  const entry = useRouterState({ select: (state) => state.location.state })
  const session = useInvitationSession()

  const queryToken = searchStr === null ? undefined : readInviteToken(searchStr)
  const [token, setToken] = useState<string>(() => queryToken ?? readStoredInviteToken())
  if (queryToken !== undefined && queryToken !== token) setToken(queryToken)

  useEffect(() => {
    return installNoReferrerMeta()
  }, [])

  useEffect(() => {
    if (searchStr === null || queryToken === undefined) return
    captureAndScrubInviteToken({
      pathname,
      search: searchStr,
      hash,
      replaceUrl: (nextUrl) => {
        router.history.replace(nextUrl)
      },
    })
  }, [hash, pathname, queryToken, router, searchStr])

  if (searchStr === null) return null
  // A login can interrupt the membership check after a lost acceptance
  // receipt. Restore the original actor before previewing a possibly spent link.
  if (token && pathname + searchStr === RESUME_INVITE) {
    const target = readTabScopedJson<InviteTarget | null>(INVITE_TARGET_STORAGE_KEY, null)
    if (typeof target?.teamId === 'string' && target.teamId && typeof target.userId === 'string' && target.userId) {
      return <InvitationAccess {...target} session={session} pendingToken={token} />
    }
  }
  if (queryToken === undefined
    && 'joinedTeamId' in entry && typeof entry.joinedTeamId === 'string' && entry.joinedTeamId
    && 'joinedBy' in entry && typeof entry.joinedBy === 'string' && entry.joinedBy) {
    const target = { teamId: entry.joinedTeamId, userId: entry.joinedBy }
    return <InvitationAccess {...target} session={session} />
  }
  return <Invitation key={`${session}:${token}`} token={token} session={session} />
}

// A refetch during the initial load joins the in-flight request. Give each
// browser login a new query key so the old cookie's response cannot win.
function useInvitationSession() {
  return useSyncExternalStore(onBrowserSessionChange, getAuthRequestVersion)
}

type InviteTarget = { teamId: string; userId: string }

function InvitationAccess({ teamId, userId, session, pendingToken }: InviteTarget & { session: number; pendingToken?: string }) {
  const m = useMessages()
  const router = useRouter()
  const uncertain = pendingToken !== undefined
  const access = useInviteAccessQuery(teamId, userId, session, pendingToken)
  const path = '/?' + new URLSearchParams({ team_id: teamId }).toString()
  const confirmed = !uncertain || access.data === 'ready' || access.data === 'projecting'

  useEffect(() => {
    // An IAM 401 can cancel the access query before it exposes its error.
    return onAuthSessionCleared(({ reason }) => {
      if (reason !== 'unauthorized') return
      clearPendingReturnTo()
      if (uncertain) {
        // Only confirmed memberships may be resumed as ordinary workspaces.
        safeSessionSet(INVITE_TARGET_STORAGE_KEY, JSON.stringify({ teamId, userId }))
        router.history.replace(buildLoginRedirectPath(RESUME_INVITE))
      } else {
        rememberInterruptedWorkspace(teamId, userId)
        router.history.replace('/login')
      }
    })
  }, [router, teamId, uncertain, userId])

  useEffect(() => {
    if (!access.isSuccess || !access.isFetchedAfterMount || access.fetchStatus !== 'idle') return
    if (uncertain && access.data === 'missing') {
      // The write has no receipt and IAM does not report membership. Show a
      // new preview and require another explicit click before resubmitting.
      safeSessionRemove(INVITE_TARGET_STORAGE_KEY)
      router.history.replace('/invite')
      return
    }
    if (access.data !== 'ready') return
    const entry = router.history.location
    let active = true
    void invalidateAccessSessionCache().then(() => {
      if (!active || entry !== router.history.location) return
      clearStoredInviteToken()
      clearPendingReturnTo()
      router.history.replace(path)
    })
    return () => { active = false }
  }, [access.data, access.fetchStatus, access.isFetchedAfterMount, access.isSuccess, path, router, uncertain])

  return (
    <TargetScope prefix="invite">
      <AuthFullscreenLayout
        title={confirmed ? m.inviteAccept_accepted() : m.inviteAccept_title()}
        badge={confirmed && <CheckCircle2 size={28} className="text-status-ok" aria-hidden="true" />}
      >
        <div className="flex flex-col gap-3">
          {access.isError ? (
            <CalloutBanner
              tone="danger"
              description={invitationErrorMessage(access.error, m.inviteAccept_resolveFailed(), m)}
              details={hasApiErrorCorrelation(access.error) ? <ErrorCorrelation error={access.error} compact /> : undefined}
            />
          ) : (
            <CalloutBanner tone="neutral" description={confirmed ? m.inviteAccept_pendingAccess() : m.inviteAccept_loading()} />
          )}
          <Button variant="primary" loading={access.isFetching} onClick={() => void access.refetch()}>
            {!access.isError ? m.inviteAccept_checkAccess() : m.common_retry()}
          </Button>
          <Button
            variant="ghost"
            onClick={() => {
              clearStoredInviteToken()
              clearPendingReturnTo()
              void router.navigate({
                href: '/',
                replace: true,
                reloadDocument: access.error instanceof WorkspaceAccountChangedError,
              })
            }}
          >
            {m.common_returnHome()}
          </Button>
        </div>
      </AuthFullscreenLayout>
    </TargetScope>
  )
}

function Invitation({ token, session, pending }: { token: string; session: number; pending?: InviteTarget }) {
  const m = useMessages()
  const router = useRouter()
  const { locale } = useLocale()
  const currentUserQuery = useInvitationViewerQuery(session, !pending)
  const logout = useLogoutMutation(currentUserQuery.data?.id, session)
  const acceptMutation = useAcceptInvitationMutation()
  const resolveQuery = useResolveInvitationQuery(token, { enabled: !pending && !acceptMutation.isSuccess })

  if (pending && !acceptMutation.isPending && !acceptMutation.isSuccess) {
    return <InvitationAccess {...pending} session={session} pendingToken={token} />
  }

  const isSignedIn = Boolean(currentUserQuery.data?.id)

  const resolveUnauthorized = resolveQuery.isError && !isSignedIn && isUnauthorizedError(resolveQuery.error)
  const resolveFailed = resolveQuery.isError && !resolveUnauthorized
  const loading = resolveQuery.isFetching || currentUserQuery.isFetching
  const profileFailed = currentUserQuery.isError && !isUnauthorizedError(currentUserQuery.error)
  const needsLogin = resolveUnauthorized || (!currentUserQuery.isLoading && !isSignedIn && !profileFailed)

  const preview = resolveQuery.data
  const resolvedTeam = extractTeamInfo(preview?.team)
  const invitedEmail = preview?.maskedEmail
  const role = preview?.role === 'TEAM_ROLE_ADMIN' ? m.teamSettings_roles_admin()
    : preview?.role === 'TEAM_ROLE_MEMBER' ? m.teamSettings_roles_member()
      : preview?.role === 'TEAM_ROLE_OWNER' ? m.teamSettings_roles_owner() : ''
  const accountChanged = isPlatformApiErrorReason(acceptMutation.error, 'ACCOUNT_CHANGED')
    || isPlatformApiErrorReason(logout.error, 'ACCOUNT_CHANGED')
  // IAM intentionally returns the same error for a spent token and an email
  // mismatch. Only a fresh, still-pending preview can suggest switching users.
  const unavailable = resolveFailed && (invitationUnavailable(resolveQuery.error)
    || [400, 404, 410].includes(apiErrorStatus(resolveQuery.error) ?? 0))
    ? m.errors_INVITATION_NOT_FOUND()
    : preview ? invitationStatus(preview.status, m) : null
  const switchRequired = invitationUnavailable(acceptMutation.error) && preview?.status === 'PENDING'
  const rawExpiresAt = preview?.expires_at
  const expiresText = rawExpiresAt
    ? m.inviteAccept_expiresAt({
        time: formatDateTime(rawExpiresAt, { locale, fallback: m.people_never() }),
      })
    : ''

  const missingTeam = resolveQuery.isSuccess && !resolvedTeam.name
  const readError = missingTeam
    ? new Error(m.inviteAccept_resolveFailed())
    : resolveFailed ? resolveQuery.error : profileFailed ? currentUserQuery.error : null
  const error = readError ?? logout.error ?? (switchRequired ? null : acceptMutation.error)
  const errorBanner = error ? (
    <CalloutBanner
      tone="danger"
      description={invitationErrorMessage(error, readError
        ? m.inviteAccept_resolveFailed()
        : m.inviteAccept_acceptFailed(), m)}
      details={hasApiErrorCorrelation(error) ? <ErrorCorrelation error={error} compact /> : undefined}
    />
  ) : null

  async function switchInviteAccount() {
    const entry = router.history.location
    try {
      await logout.mutateAsync()
      // Logout clears tab-local state. Restore only this explicit invitation
      // after a confirmed logout, and never after navigation to another one.
      if (entry === router.history.location) goToLogin()
    } catch (error) {
      if (entry === router.history.location && isUnauthorizedError(error)) goToLogin()
    }
  }

  function goToLogin() {
    if (token) {
      safeSessionSet(INVITE_TOKEN_STORAGE_KEY, token)
    }
    void invalidateAccessSessionCache()
    router.history.replace(buildLoginRedirectPath('/invite'))
  }

  function handleAccept() {
    const joinedBy = currentUserQuery.data?.id
    if (!joinedBy || !token || loading || logout.isPending || switchRequired || !resolveQuery.isSuccess
      || preview?.status !== 'PENDING' || !resolvedTeam.name || acceptMutation.isPending || acceptMutation.isSuccess) return
    const entry = router.history.location
    acceptMutation.mutate({ token, actorId: joinedBy, session }, {
      onSuccess: (result) => {
        if (entry !== router.history.location) return
        clearStoredInviteToken()
        const joinedTeamId = extractTeamInfo(result?.team).id
        if (!joinedTeamId) return
        // The invitation is consumed. Keep only its verified destination on
        // this history entry so a reload can retry the read, never the POST.
        router.history.replace('/invite', { joinedTeamId, joinedBy })
      },
      onError: (error) => {
        if (entry !== router.history.location) return
        if (isUnauthorizedError(error)) return goToLogin()
        if (invitationUnavailable(error)) void resolveQuery.refetch()
      },
    })
  }

  return (
    <TargetScope prefix="invite">
      <AuthFullscreenLayout
        title={m.inviteAccept_title()}
        subtitle={resolvedTeam.name || (token && loading ? m.inviteAccept_loadingWorkspace() : undefined)}
        badge={role && (
          <Badge variant="accent" size="sm">
            <Users size={12} aria-hidden="true" />
            {role}
          </Badge>
        )}
      >
        {!token ? (
          <div className="flex flex-col gap-4">
            <CalloutBanner tone="danger" description={m.inviteAccept_missingToken()} />
            <Button variant="secondary" onClick={() => router.history.replace('/')}>
              {m.common_back()}
            </Button>
          </div>
        ) : acceptMutation.isSuccess ? (
          <div className="flex flex-col gap-4">
            {extractTeamInfo(acceptMutation.data?.team).id ? (
              <Spinner size="sm" />
            ) : (
              <CalloutBanner tone="danger" description={m.auth_teamUnavailableTitle()} />
            )}
            <Button variant="secondary" onClick={() => router.history.replace('/')}>
              {m.common_returnHome()}
            </Button>
          </div>
        ) : (
          <div className="flex flex-1 flex-col gap-4 md:flex-none">
            {loading ? (
              <div className="flex items-center gap-2 py-2 text-[13.5px] text-ink-3">
                <Spinner size="sm" />
                <span>{m.inviteAccept_loading()}</span>
              </div>
            ) : unavailable ? (
              <CalloutBanner tone="neutral" description={unavailable} />
            ) : errorBanner ? (
              errorBanner
            ) : (
              <div className="flex flex-col gap-2.5 text-[13px] text-ink-2">
                {switchRequired && <CalloutBanner tone="neutral" description={m.inviteAccept_accountMismatch()} />}
                {currentUserQuery.data && (
                  <p className="break-words">{m.auth_signedInAs({ account: currentUserQuery.data.email || currentUserQuery.data.id })}</p>
                )}
                {invitedEmail && (
                  <div className="flex items-center gap-2 rounded-xl border border-card-border bg-rail px-3 py-2.5">
                    <Mail size={14} className="shrink-0 text-ink-3" aria-hidden="true" />
                    <span className="min-w-0 truncate">
                      {m.inviteAccept_emailBound({ email: invitedEmail })}
                    </span>
                  </div>
                )}
                {expiresText && (
                  <div className="flex items-center gap-2 rounded-xl border border-card-border bg-rail px-3 py-2.5">
                    <CalendarClock size={14} className="shrink-0 text-ink-3" aria-hidden="true" />
                    <span className="min-w-0">{expiresText}</span>
                  </div>
                )}
              </div>
            )}

            <div className="flex flex-col gap-2 max-md:mt-auto max-md:pt-6">
              {unavailable ? null : readError || accountChanged ? (
                <Button
                  variant="primary"
                  size="lg"
                  loading={resolveQuery.isFetching || currentUserQuery.isFetching}
                  onClick={() => {
                    if (accountChanged) {
                      // Preview again under the browser's new login. A retry
                      // must not join with it until the user confirms again.
                      void router.navigate({ href: '/invite', replace: true, reloadDocument: true })
                      return
                    }
                    if (resolveFailed || missingTeam) void resolveQuery.refetch()
                    if (profileFailed) void currentUserQuery.refetch()
                  }}
                >
                  {m.common_retry()}
                </Button>
              ) : needsLogin ? (
                <Button
                  variant="primary"
                  size="lg"
                  className="auth-mobile-cta w-full"
                  disabled={loading}
                  onClick={goToLogin}
                >
                  {m.auth_login()}
                </Button>
              ) : switchRequired ? null : (
                <Button
                  variant="primary"
                  size="lg"
                  className="auth-mobile-cta w-full"
                  loading={acceptMutation.isPending}
                  disabled={loading || !resolvedTeam.name || acceptMutation.isPending || logout.isPending}
                  onClick={handleAccept}
                >
                  {acceptMutation.isError ? m.common_retry() : m.inviteAccept_accept()}
                </Button>
              )}

              {isSignedIn && !unavailable && !accountChanged && !readError && preview?.status === 'PENDING' && (
                <Button
                  variant={switchRequired ? 'primary' : 'secondary'}
                  size="lg"
                  loading={logout.isPending}
                  disabled={loading || logout.isPending || acceptMutation.isPending}
                  onClick={() => void switchInviteAccount()}
                >
                  {m.auth_useAnotherAccount()}
                </Button>
              )}
              <Button
                variant="ghost"
                size="sm"
                className="w-full"
                disabled={acceptMutation.isPending || logout.isPending}
                onClick={() => {
                  clearStoredInviteToken()
                  router.history.replace('/')
                }}
              >
                {m.common_cancel()}
              </Button>
            </div>
          </div>
        )}
      </AuthFullscreenLayout>
    </TargetScope>
  )
}
