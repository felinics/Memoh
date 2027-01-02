import './login.css'
import { parseApiError, SignupTenantMode } from '@memoh/api-sdk'
import { GoogleColor, MicrosoftColor } from '@memohai/icon'
import {
  Button,
  CalloutBanner,
  Input,
  InputOTP,
  SecretInput,
  Spinner,
  TargetScope,
  useUiPageTarget,
  cn,
  prefersReducedMotion,
  useIsMobileViewport,
} from '@memohai/ui'
import { ArrowLeft, KeyRound, Lock, Mail } from 'lucide-react'
import { onlineManager, useQuery, useQueryClient } from '@tanstack/react-query'
import { useRouter, useRouterState } from '@tanstack/react-router'
import { useEffect, useRef, useState, type FormEvent } from 'react'
import { toast } from 'sonner'
import {
  INVITE_TOKEN_STORAGE_KEY,
  OAUTH_SIGNIN_PENDING_KEY,
  authKeys,
  type CredentialLoginResult,
  type PlatformUserProfile,
  getAuthRequestVersion,
  invalidateAccessSessionCache,
  onBrowserSessionChange,
  prepareOAuthRedirect,
  reconcileSignInLocale,
  setActivePreferencesUserId,
  syncSignInTimezone,
  useAuthConfigQuery,
  useGoogleOneTapConfigQuery,
  useGoogleOneTapLoginMutation,
  useOAuthProvidersQuery,
  usePasswordLoginMutation,
  useResolveInvitationQuery,
  useSendEmailCodeMutation,
  useVerifyEmailCodeMutation,
  useVerifyMfaMutation,
} from '@/data'
import { activeEdition } from '@/editions'
import {
  getBrowserHost,
  getLocationOrigin,
  redirectWindowLocation,
} from '@/infra/browser-host'
import { showGoogleOneTap } from '@/infra/google-one-tap'
import { getMessages, toApiLocale, useLocale, useMessages } from '@/infra/i18n'
import { useMobileBackHandler } from '@/infra/mobile-back-stack'
import { safeSessionGet, safeSessionRemove, safeSessionSet } from '@/infra/tab-storage'
import { ErrorCorrelation } from '@/shared/errors'
import {
  buildApiErrorToastOptions,
  formatErrorCorrelationText,
  formatLocalizedApiError,
  toastApiError,
} from '@/shared/feedback/toast-error'
import { lookupErrorMessage } from '@/shared/i18n/error-messages'
import { LanguageSelect } from '@/shared/i18n/LanguageSelect'
import { clearPendingReturnTo, consumeSignInReturnTo, markAppEntryAnimation, resolveReturnTo } from '@/shared/routing'
import { useTheme } from '@/shared/theme'
import { authClient, supportsWebAuthn } from '@/data/v2'
import { finishSignup, useMagicLinkMutation } from '@/data/account/auth.queries'
import { AuthBots } from './AuthBots'
import { useFragmentCredential } from './useFragmentCredential'
import { StepTransition } from './StepTransition'
import { SignupConsentDialog } from './SignupConsentDialog'

type LoginStep = 'identifier' | 'password' | 'mfa' | 'notice'
type NoticeKind = 'pending' | 'closed'

const TOPBAR_SHOW_DELAY_MS = 1000
const EXIT_DURATION_MS = 175
const EMAIL_PATTERN = /^[^\s@]+@[^\s@]+\.[^\s@]+$/

function isValidEmail(value: string): boolean {
  return EMAIL_PATTERN.test(value)
}

const PROVIDER_LABELS: Readonly<Record<string, string>> = {
  GOOGLE: 'Google',
  GITHUB: 'GitHub',
  MICROSOFT: 'Microsoft',
  OIDC: 'SSO',
}

function GithubGlyph({ className }: { readonly className?: string }) {
  return (
    <svg
      viewBox="0 0 24 24"
      fill="currentColor"
      aria-hidden="true"
      className={className}
    >
      <path d="M12 1.5C6.2 1.5 1.5 6.2 1.5 12c0 4.64 3.01 8.58 7.18 9.97.53.1.72-.23.72-.5 0-.25-.01-1.08-.01-1.96-2.92.63-3.54-1.24-3.54-1.24-.48-1.21-1.17-1.54-1.17-1.54-.95-.65.07-.64.07-.64 1.06.07 1.61 1.08 1.61 1.08.94 1.61 2.46 1.14 3.06.87.09-.68.37-1.14.67-1.4-2.33-.26-4.78-1.17-4.78-5.19 0-1.15.41-2.09 1.08-2.82-.11-.27-.47-1.34.1-2.79 0 0 .88-.28 2.89 1.08a10.02 10.02 0 0 1 5.26 0c2-1.36 2.88-1.08 2.88-1.08.58 1.45.21 2.52.11 2.79.67.73 1.08 1.67 1.08 2.82 0 4.03-2.46 4.92-4.8 5.18.38.33.72.97.72 1.96 0 1.41-.01 2.55-.01 2.9 0 .28.19.61.73.5A10.5 10.5 0 0 0 22.5 12c0-5.8-4.7-10.5-10.5-10.5Z" />
    </svg>
  )
}

function readQueryParam(searchStr: string, key: string): string {
  return new URLSearchParams(searchStr.startsWith('?') ? searchStr.slice(1) : searchStr)
    .get(key)
    ?.trim() ?? ''
}

function extractMfaChallenge(payload: Record<string, unknown>): string | null {
  const mfaRequired =
    payload.mfa_required === true
    || payload.requires_mfa === true
    || payload.next === 'mfa'
  const token =
    typeof payload.mfa_token === 'string'
      ? payload.mfa_token
      : typeof payload.challenge_token === 'string'
        ? payload.challenge_token
        : typeof payload.mfa_challenge_token === 'string'
          ? payload.mfa_challenge_token
          : ''
  if (mfaRequired || token) {
    return token
  }
  return null
}

function isPendingApprovalPayload(payload: Record<string, unknown>): boolean {
  const user = payload.user
  if (!user || typeof user !== 'object') return false
  const status = (user as Record<string, unknown>).status
  return status === 'USER_STATUS_PENDING_APPROVAL' || status === 'pending_approval'
}

function isMacDesktopHost(): boolean {
  if (typeof navigator === 'undefined') return false
  return getBrowserHost().kind === 'desktop' && /Mac/i.test(navigator.userAgent)
}

function noticeFromReason(reason: string): NoticeKind | null {
  return reason === 'iam.registration_disabled' ? 'closed' : null
}

function OAuthButton({ provider, name, loading, disabled, onSelect }: {
  readonly provider: string
  readonly name?: string
  readonly loading: boolean
  readonly disabled: boolean
  readonly onSelect: (provider: string) => void
}) {
  const m = useMessages()
  return (
    <Button
      type="button"
      variant="secondary"
      disabled={disabled}
      onClick={() => onSelect(provider)}
      className="login-oauth-btn w-full gap-2.5"
    >
      {loading ? (
        <Spinner size="sm" className="size-[18px] max-md:size-5" />
      ) : provider === 'GOOGLE' ? (
        <GoogleColor size={18} className="size-[18px] shrink-0 max-md:size-5" />
      ) : provider === 'GITHUB' ? (
        <GithubGlyph className="size-[18px] shrink-0 max-md:size-5" />
      ) : provider === 'MICROSOFT' ? (
        <MicrosoftColor size={18} className="size-[18px] shrink-0 max-md:size-5" />
      ) : provider === 'OIDC' ? (
        <KeyRound size={18} />
      ) : null}
      <span>{m.auth_signInWith({ provider: name ?? PROVIDER_LABELS[provider] ?? provider })}</span>
    </Button>
  )
}

export function LoginPage() {
  const pageTarget = useUiPageTarget('auth.login')
  const m = useMessages()
  const router = useRouter()
  const queryClient = useQueryClient()
  const { locale } = useLocale()
  const authProvider = activeEdition.authProvider
  const isUnifiedFlow = authProvider.supportsEmailCode || authProvider.supportsOAuth
  const isBrowserHost = getBrowserHost().kind === 'browser'
  const isMobile = useIsMobileViewport()
  const { isDark } = useTheme()

  const authConfigQuery = useAuthConfigQuery()
  const oauthProvidersQuery = useOAuthProvidersQuery()
  const passwordLogin = usePasswordLoginMutation()
  const sendEmailCode = useSendEmailCodeMutation()
  const verifyEmailCode = useVerifyEmailCodeMutation()
  const verifyMfa = useVerifyMfaMutation()
  const googleOneTapLogin = useGoogleOneTapLoginMutation()

  const searchStr = useRouterState({ select: (state) => state.location.searchStr })
  const pathname = useRouterState({ select: state => state.location.pathname })
  const magicLink = useMagicLinkMutation()
  const magicToken = useFragmentCredential(pathname === '/login/magic' ? 'mc_mlk_' : null)
  const [passwordMode, setPasswordMode] = useState<boolean>()
  const [challengeId, setChallengeId] = useState('')
  const [methods, setMethods] = useState(() => readQueryParam(searchStr, 'methods').split(',').filter(Boolean))
  const [registering, setRegistering] = useState(false)
  const [pendingSignup, setPendingSignup] = useState(pathname === '/signup/complete')
  const signup = useQuery({
    // Leaving the flow detaches the observer and immediately collects the
    // active query. Never key this private IAM response by the callback URL.
    queryKey: [...authKeys.all, 'pending-signup', pendingSignup],
    queryFn: async ({ signal }) => {
      const { pendingSignup } = await authClient.getPendingSignup({}, { signal })
      if (!pendingSignup) throw new Error('Missing signup')
      return {
        tenantMode: pendingSignup.tenantMode,
        requiredLegalDocuments: pendingSignup.requiredLegalDocuments.map(({ type, version, url }) => ({ type, version, url })),
      }
    },
    enabled: pendingSignup, retry: false, staleTime: 0, gcTime: 0,
  })
  const documents = registering && !pendingSignup ? authConfigQuery.data?.documents : signup.data?.requiredLegalDocuments
  const queryReturnTo = readQueryParam(searchStr, 'return_to')
  const callbackError = readQueryParam(searchStr, 'error')
  const loginCallback = pathname === '/login/mfa' ? 'mfa'
    : callbackError ? 'error' : readQueryParam(searchStr, 'login').toLowerCase()
  const oauthReason = (callbackError || readQueryParam(searchStr, 'reason')).toLowerCase()
  const queryMfaToken = readQueryParam(searchStr, 'mfa_token')
  const oauthRequestId = readQueryParam(searchStr, 'request_id')
  const oauthTraceId = readQueryParam(searchStr, 'trace_id')
  const loginQueryKey = loginCallback
    ? `${loginCallback}:${oauthReason}:${queryMfaToken}:${oauthRequestId}:${oauthTraceId}`
    : ''
  const queryNoticeKind = loginCallback === 'error' ? noticeFromReason(oauthReason) : null

  const [storedInvite] = useState(() => (safeSessionGet(INVITE_TOKEN_STORAGE_KEY) ?? '').trim())
  const invited = /^\/invite(?:\/accept)?\/?$/.test(resolveReturnTo(queryReturnTo)) && !!storedInvite
  const inviteResolveQuery = useResolveInvitationQuery(storedInvite, { enabled: isUnifiedFlow && invited })
  const inviteToken = invited && inviteResolveQuery.data?.status === 'PENDING' ? storedInvite : ''

  const [authStep, setAuthStep] = useState<LoginStep>(() => {
    if (loginCallback === 'mfa') return 'mfa'
    if (queryNoticeKind) return 'notice'
    return 'identifier'
  })
  const [noticeKind, setNoticeKind] = useState<NoticeKind>(() => queryNoticeKind ?? 'pending')
  const [handledLoginQueryKey, setHandledLoginQueryKey] = useState<string>(loginQueryKey)
  const [identifier, setIdentifier] = useState('')
  const [password, setPassword] = useState('')
  const [sentTo, setSentTo] = useState('')
  const [invalidCode, setInvalidCode] = useState(false)
  const codeRef = useRef<HTMLDivElement>(null)
  const [code, setCode] = useState('')
  const [mfaCode, setMfaCode] = useState('')
  const [useRecoveryCode, setUseRecoveryCode] = useState(false)
  const [mfaToken, setMfaToken] = useState(() => (loginCallback === 'mfa' ? queryMfaToken : ''))
  const [cooldown, setCooldown] = useState<{ email: string; deadline: number; seconds: number } | null>(null)
  const codeCooldown = cooldown?.email === identifier.trim() ? cooldown.seconds : 0
  const [oauthLoadingProvider, setOauthLoadingProvider] = useState<string | null>(null)
  const [completingSignIn, setCompletingSignIn] = useState(false)
  const [topbarVisible, setTopbarVisible] = useState(false)
  const [topbarGrown, setTopbarGrown] = useState(false)
  const [exiting, setExiting] = useState(false)

  const identifierRef = useRef<HTMLInputElement>(null)
  const passwordInputRef = useRef<HTMLInputElement>(null)
  const exitTimerRef = useRef<number | null>(null)
  const mountedRef = useRef(true)
  const toastedInviteErrorRef = useRef<unknown>(null)
  const signInRequest = useRef<AbortController | null>(null)
  const cancelOneTap = useRef<(() => void) | null>(null)

  if (loginQueryKey !== handledLoginQueryKey) {
    setHandledLoginQueryKey(loginQueryKey)
    if (loginCallback) {
      setOauthLoadingProvider(null)
    }
    if (loginCallback === 'mfa') {
      setUseRecoveryCode(false)
      setMfaToken(queryMfaToken)
      setMfaCode('')
      setAuthStep('mfa')
    } else if (queryNoticeKind) {
      setCode('')
      setMfaCode('')
      setNoticeKind(queryNoticeKind)
      setAuthStep('notice')
    }
  }

  const authConfigLoadFailed =
    isUnifiedFlow && authConfigQuery.isError && !authConfigQuery.data
  const serverMethods = authConfigQuery.data?.methods
  const serverAllowsPassword = serverMethods?.includes('password')
  const serverAllowsEmail = authProvider.supportsEmailCode && serverMethods?.includes('email_otp')
  const hasIdentifier = serverAllowsPassword || serverAllowsEmail
  const isPasswordLogin = serverAllowsPassword && (
    !serverAllowsEmail || (passwordMode ?? authConfigQuery.data?.loginMethod === 'password')
  )
  const bootReady = !isUnifiedFlow || (!authConfigQuery.isPending && !(invited && inviteResolveQuery.isLoading))

  const oauthProviders = authProvider.supportsOAuth
    ? oauthProvidersQuery.data ?? []
    : []

  // Keep only the navigation step in history. A reload must never restore a challenge without its email.
  const loginStage = useRouterState({
    select: ({ location: { state } }) => {
      const stage = 'loginStage' in state ? state.loginStage : undefined
      return stage === 'code' ? stage : undefined
    },
  })
  const verifying = loginStage === 'code' && !!sentTo && sentTo === identifier.trim()
  const step = authStep !== 'identifier' ? authStep
    : verifying ? 'code'
    : pathname === '/login/magic' && !pendingSignup ? 'magic'
    : 'identifier'
  const showProviders = authProvider.supportsOAuth
    && (oauthProvidersQuery.isError || oauthProviders.length > 0)
  const canSwitchMethod = serverAllowsPassword && serverAllowsEmail
  const showMethods = step === 'identifier' && (showProviders || canSwitchMethod)

  const submitting =
    passwordLogin.isPending
    || sendEmailCode.isPending
    || magicLink.isPending
    || verifyEmailCode.isPending
    || verifyMfa.isPending
    || googleOneTapLogin.isPending
    || completingSignIn
  const pageLeaving = oauthLoadingProvider !== null || exiting
  const busy = submitting || pageLeaving
  const passwordOpen = step === 'password'
  const consentVisible = pendingSignup || registering
  const flowKey = passwordOpen ? 'identifier' : step
  const macTrafficReserve = isMacDesktopHost()
  const cornerTop = cn('top-[calc(var(--safe-top,0px)+12px)]', !macTrafficReserve && 'md:top-5')

  const googleOneTapEligible =
    isBrowserHost
    && isUnifiedFlow
    && pathname !== '/login/magic'
    && !pendingSignup && !registering
    && bootReady
    && !authConfigLoadFailed
    && step === 'identifier' && !invited
    && oauthProviders.includes('GOOGLE')
    && !pageLeaving

  const googleOneTapConfigQuery = useGoogleOneTapConfigQuery({
    enabled: googleOneTapEligible,
  })
  const oneTapClientId = googleOneTapConfigQuery.data?.enabled
    ? (googleOneTapConfigQuery.data.client_id ?? '')
    : ''
  const oneTapNonce = googleOneTapConfigQuery.data?.enabled
    ? (googleOneTapConfigQuery.data.nonce ?? '')
    : ''
  // A failed One Tap consumes its nonce. The previous query data remains visible
  // while the replacement nonce is fetched, but cannot authorize another prompt.
  const oneTapActive = googleOneTapEligible && !submitting && !googleOneTapConfigQuery.isFetching
    && Boolean(oneTapClientId && oneTapNonce)

  const resetEmailCode = sendEmailCode.reset
  useEffect(() => {
    // A challenge belongs to the history entry and session that started it.
    function cancelAttempt() {
      signInRequest.current?.abort()
      resetEmailCode()
      setCode('')
      setInvalidCode(false)
    }
    const stopHistory = router.history.subscribe(cancelAttempt)
    const stopSession = onBrowserSessionChange((change) => {
      cancelAttempt()
      setPendingSignup(false)
      setRegistering(false)
      cancelOneTap.current?.()
      if (exitTimerRef.current !== null) {
        window.clearTimeout(exitTimerRef.current)
        exitTimerRef.current = null
        setExiting(false)
      }
      setCompletingSignIn(false)
      // Re-enter the gate with this tab's own destination and the current cookie.
      if (change === 'login') void router.invalidate()
    })
    return () => {
      stopHistory()
      stopSession()
    }
  }, [router, resetEmailCode])

  // Surface invite resolution failure once without blocking manual sign-in.
  useEffect(() => {
    const error = inviteResolveQuery.error
    if (!error || toastedInviteErrorRef.current === error) return
    toastedInviteErrorRef.current = error
    toastApiError(error, getMessages().auth_unified_inviteResolveFailed())
  }, [inviteResolveQuery.error])

  // React can replay the effect before the router publishes the cleaned URL.
  const consumedCallback = useRef<string | null>(null)
  useEffect(() => {
    if (!loginCallback || pathname === '/login/mfa') {
      consumedCallback.current = null
      return
    }
    if (consumedCallback.current === searchStr) return
    consumedCallback.current = searchStr
    safeSessionRemove(OAUTH_SIGNIN_PENDING_KEY)

    if (loginCallback === 'error' && !queryNoticeKind) {
      const currentMessages = getMessages()
      const errorMessage = lookupErrorMessage(oauthReason, currentMessages) ?? currentMessages.auth_oauthCallback_failed()
      const correlationText = formatErrorCorrelationText(
        {
          requestId: oauthRequestId || undefined,
          traceId: oauthTraceId || undefined,
        },
        currentMessages,
      )
      toast.error(
        errorMessage,
        buildApiErrorToastOptions(
          {
            message: errorMessage,
            canceled: false,
            ...(oauthRequestId ? { requestId: oauthRequestId } : {}),
            ...(oauthTraceId ? { traceId: oauthTraceId } : {}),
            ...(correlationText ? { correlationText } : {}),
          },
          currentMessages,
        ),
      )
    }

    const params = new URLSearchParams(searchStr.startsWith('?') ? searchStr.slice(1) : searchStr)
    params.delete('login')
    params.delete('error')
    params.delete('reason')
    params.delete('mfa_token')
    params.delete('request_id')
    params.delete('trace_id')
    const cleanSearch = params.toString()
    router.history.replace(cleanSearch ? `/login?${cleanSearch}` : '/login')
  }, [pathname, loginCallback, oauthReason, oauthRequestId, oauthTraceId, queryNoticeKind, router, searchStr])

  // Background tabs can miss many timer ticks. Use the server's deadline.
  const codeDeadline = cooldown?.deadline
  useEffect(() => {
    if (!codeDeadline) return
    function refresh() {
      const now = Date.now()
      setCooldown((current) => {
        if (!current || current.deadline !== codeDeadline) return current
        const seconds = Math.ceil((current.deadline - now) / 1000)
        return seconds > 0 ? { ...current, seconds } : null
      })
    }
    const timer = window.setInterval(refresh, 1000)
    document.addEventListener('visibilitychange', refresh)
    window.addEventListener('pageshow', refresh)
    return () => {
      window.clearInterval(timer)
      document.removeEventListener('visibilitychange', refresh)
      window.removeEventListener('pageshow', refresh)
    }
  }, [codeDeadline])

  // Delayed 1000ms top blue OAuth progress bar (avoids flicker on fast SSO redirects)
  useEffect(() => {
    if (!oauthLoadingProvider) {
      queueMicrotask(() => {
        setTopbarVisible(false)
        setTopbarGrown(false)
      })
      return
    }
    let raf1 = 0
    let raf2 = 0
    const timer = window.setTimeout(() => {
      setTopbarVisible(true)
      raf1 = requestAnimationFrame(() => {
        raf2 = requestAnimationFrame(() => {
          setTopbarGrown(true)
        })
      })
    }, TOPBAR_SHOW_DELAY_MS)
    return () => {
      window.clearTimeout(timer)
      cancelAnimationFrame(raf1)
      cancelAnimationFrame(raf2)
    }
  }, [oauthLoadingProvider])

  useEffect(() => {
    if (passwordOpen) passwordInputRef.current?.focus({ preventScroll: !isMobile })
  }, [passwordOpen, isMobile])

  useEffect(() => {
    // On phones the keyboard would cover the other sign-in methods.
    if (bootReady && step === 'identifier' && !isMobile && !consentVisible) {
      identifierRef.current?.focus({ preventScroll: true })
    }
  }, [bootReady, step, isMobile, consentVisible])

  useEffect(() => {
    mountedRef.current = true
    return () => {
      mountedRef.current = false
      signInRequest.current?.abort()
      if (exitTimerRef.current !== null) {
        window.clearTimeout(exitTimerRef.current)
      }
    }
  }, [])

  async function completeSignIn(user?: PlatformUserProfile, returnTo = queryReturnTo) {
    const version = getAuthRequestVersion()
    const isCurrent = () => mountedRef.current && version === getAuthRequestVersion()
    safeSessionRemove(OAUTH_SIGNIN_PENDING_KEY)
    setCompletingSignIn(true)

    if (user) {
      let currentProfile = user
      queryClient.setQueryData(authKeys.me(), currentProfile)
      setActivePreferencesUserId(currentProfile.id)
      try {
        const updatedLocale = await reconcileSignInLocale(currentProfile, {
          isSignIn: true,
          supportsPlatformAccount: authProvider.supportsPlatformAccount,
        })
        if (updatedLocale && isCurrent()) {
          currentProfile = updatedLocale
          queryClient.setQueryData(authKeys.me(), updatedLocale)
        }
      } catch (error) {
        if (isCurrent()) toastApiError(error, getMessages().settings_profileUpdateFailed(), { prefixFallback: true })
      }
      if (!isCurrent()) return
      try {
        const updated = await syncSignInTimezone(currentProfile)
        if (updated && isCurrent()) {
          queryClient.setQueryData(authKeys.me(), updated)
        }
      } catch (error) {
        if (isCurrent()) toastApiError(error, getMessages().settings_profileUpdateFailed(), { prefixFallback: true })
      }
    }

    if (!mountedRef.current) return
    setCompletingSignIn(false)
    if (!isCurrent()) return
    await invalidateAccessSessionCache()
    if (!isCurrent()) return

    const nextPath = consumeSignInReturnTo(returnTo)
    if (prefersReducedMotion()) {
      router.history.replace(nextPath)
      return
    }
    setExiting(true)
    markAppEntryAnimation()
    if (exitTimerRef.current !== null) {
      window.clearTimeout(exitTimerRef.current)
    }
    exitTimerRef.current = window.setTimeout(() => {
      exitTimerRef.current = null
      if (isCurrent()) router.history.replace(nextPath)
      else setExiting(false)
    }, EXIT_DURATION_MS)
  }

  function clearCredentials() {
    setSentTo('')
    setPassword('')
    setCode('')
    setInvalidCode(false)
    setMfaCode('')
    setMfaToken('')
    setUseRecoveryCode(false)
    setAuthStep('identifier')
  }

  function showNotice(kind: NoticeKind) {
    setCode('')
    setMfaCode('')
    setNoticeKind(kind)
    setAuthStep('notice')
  }

  function handleAuthPayload({ payload, profile }: CredentialLoginResult) {
    setRegistering(false)
    if (payload.signup_required) {
      setCode('')
      setPassword('')
      setPendingSignup(true)
      return
    }
    setPendingSignup(false)
    if (Array.isArray(payload.methods)) setMethods(payload.methods)
    const challenge = extractMfaChallenge(payload)
    if (challenge !== null) {
      setUseRecoveryCode(false)
      setCode('')
      setPassword('')
      setMfaToken(challenge)
      setMfaCode('')
      setAuthStep('mfa')
      return
    }
    setMfaCode('')
    setMfaToken('')
    // Invited registration consumes the invitation. Existing accounts still need the accept page.
    if (signup.data?.tenantMode === SignupTenantMode.JOIN_INVITED_TENANT || (registering && inviteToken)) {
      safeSessionRemove(INVITE_TOKEN_STORAGE_KEY)
      clearPendingReturnTo()
      const team = typeof payload.activeTenantId === 'string' ? payload.activeTenantId : ''
      void completeSignIn(profile, team ? `/?team_id=${encodeURIComponent(team)}` : '/')
      return
    }
    void completeSignIn(profile, typeof payload.returnTo === 'string' && payload.returnTo ? payload.returnTo : queryReturnTo)
  }

  async function submitCredential(
    request: (signal: AbortSignal) => Promise<CredentialLoginResult>,
    onError: (error: unknown) => void,
  ) {
    if (busy || signInRequest.current) return
    const attempt = new AbortController()
    signInRequest.current = attempt
    cancelOneTap.current?.()
    try {
      const result = await request(attempt.signal)
      if (attempt.signal.aborted) return
      if (isPendingApprovalPayload(result.payload)) {
        setCooldown(null)
        showNotice('pending')
        return
      }
      setCooldown(null)
      handleAuthPayload(result)
    } catch (error) {
      if (attempt.signal.aborted) return
      const notice = noticeFromReason(parseApiError(error).code)
      if (notice) {
        setCooldown(null)
        showNotice(notice)
      } else onError(error)
    } finally {
      signInRequest.current = null
    }
  }

  function handleGoogleOneTapCredential(credential: string) {
    if (!oneTapActive) return
    void submitCredential(
      (signal) => googleOneTapLogin.mutateAsync({ credential, inviteToken, signal }),
      (error) => toastApiError(error, getMessages().auth_oauthCallback_failed()),
    )
  }

  const oneTapCredentialHandlerRef = useRef(handleGoogleOneTapCredential)
  useEffect(() => {
    oneTapCredentialHandlerRef.current = handleGoogleOneTapCredential
  })

  // Mount Google One Tap prompt on the Web entry step; cancel on step change, submit, or unmount.
  useEffect(() => {
    if (!oneTapActive || !oneTapClientId || !oneTapNonce) return
    const cancel = showGoogleOneTap({
      clientId: oneTapClientId,
      nonce: oneTapNonce,
      onCredential: (credential) => {
        oneTapCredentialHandlerRef.current(credential)
      },
    })
    cancelOneTap.current = () => {
      cancelOneTap.current = null
      cancel()
    }
    return () => cancelOneTap.current?.()
  }, [oneTapActive, oneTapClientId, oneTapNonce])

  useEffect(() => {
    if (isBrowserHost) {
      // Going Back on the provider site may restore this exact page, including
      // its disabled buttons. The cookie could also have changed while away.
      const restore = (event: PageTransitionEvent) => {
        if (!event.persisted) return
        safeSessionRemove(OAUTH_SIGNIN_PENDING_KEY)
        setOauthLoadingProvider(null)
        void invalidateAccessSessionCache().then(() => router.invalidate())
      }
      window.addEventListener('pageshow', restore)
      return () => window.removeEventListener('pageshow', restore)
    }
    const onReturn = () => setOauthLoadingProvider(null)
    window.addEventListener('focus', onReturn)
    return () => window.removeEventListener('focus', onReturn)
  }, [isBrowserHost, router])

  function goBack() {
    if (busy && !sendEmailCode.isPending) return
    if (sendEmailCode.isPending) sendEmailCode.reset()
    if (pathname === '/login/mfa' || pathname === '/login/magic') router.history.replace('/login')
    else if (loginStage === 'code') router.history.back()
    if (passwordOpen) identifierRef.current?.focus()
    clearCredentials()
  }

  const canGoBack = step === 'mfa' || (isUnifiedFlow && step !== 'identifier')
  useMobileBackHandler(() => {
    goBack()
    return true
  }, isMobile && canGoBack)

  useEffect(() => {
    if (step === 'code' && !busy && !consentVisible) codeRef.current?.querySelector('input')?.focus()
  }, [step, busy, consentVisible])

  async function submitPasswordLogin() {
    const trimmed = identifier.trim()
    if (!trimmed || !password || busy) return
    await submitCredential(
      (signal) => passwordLogin.mutateAsync({ identifier: trimmed, password, signal }),
      (error) => toastApiError(error, m.auth_loginFailed()),
    )
  }

  function submitSendEmailCode() {
    const trimmed = identifier.trim()
    const sendingAgain = step === 'code'
    if (busy || signInRequest.current || (sendingAgain && codeCooldown > 0)) return
    if (!isValidEmail(trimmed)) {
      toast.error(m.auth_unified_invalidEmail())
      return
    }
    setInvalidCode(false)
    setCode('')
    cancelOneTap.current?.()
    function showCode(seconds?: number) {
      if (seconds) setCooldown({ email: trimmed, deadline: Date.now() + seconds * 1000, seconds })
      if (sendingAgain) return
      setSentTo(trimmed)
      router.history.push(router.history.location.href, { loginStage: 'code' })
    }
    if (cooldown?.email === trimmed && cooldown.deadline > Date.now()) {
      showCode()
      return
    }
    sendEmailCode.mutate({ email: trimmed, inviteToken, locale: toApiLocale(locale) }, {
      onSuccess: (result) => {
        setChallengeId(result.challengeId)
        showCode(result.retryAfterSeconds)
      },
      onError: (error) => {
        const { code: reason, retryAfterMs } = parseApiError(error)
        const notice = noticeFromReason(reason)
        if (notice) return showNotice(notice)
        // The code step is unusable without a challenge from an earlier send.
        const codeSent = sendingAgain || (challengeId !== '' && sentTo === trimmed)
        if (reason === 'iam.rate_limited' && retryAfterMs && codeSent) {
          showCode(Math.ceil(retryAfterMs / 1000))
          return
        }
        toastApiError(error, reason === 'iam.invalid_input' ? m.auth_unified_invalidEmail() : m.auth_unified_sendFailed())
      },
    })
  }

  async function handleEntrySubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (busy) return
    if (!isUnifiedFlow) {
      await submitPasswordLogin()
      return
    }
    if (step === 'identifier') {
      if (!identifier.trim()) return
      if (isPasswordLogin) {
        cancelOneTap.current?.()
        setPassword('')
        setAuthStep('password')
        return
      }
      submitSendEmailCode()
      return
    }
    await submitPasswordLogin()
  }

  async function handleVerifyEmailCode(codeOverride?: string) {
    const candidate = (codeOverride ?? code).trim()
    if (candidate.length < 6 || busy) return
    await submitCredential(
      (signal) => verifyEmailCode.mutateAsync({ email: sentTo, code: candidate, challengeId, inviteToken, signal }),
      (error) => {
        setCode('')
        const reason = parseApiError(error).code
        if (reason === 'iam.otp_invalid' || reason === 'iam.otp_challenge_not_found') setInvalidCode(true)
        else toastApiError(error, m.auth_loginFailed())
      },
    )
  }

  function handleMfaError(error: unknown, fallback: string) {
    if (parseApiError(error).code === 'iam.mfa_expired') goBack()
    toastApiError(error, fallback)
  }

  async function handleVerifyMfa(codeOverride?: string) {
    const candidate = (codeOverride ?? mfaCode).trim()
    if (!candidate || (!useRecoveryCode && candidate.length !== 6) || busy) return
    if (!onlineManager.isOnline()) {
      toast.error(m.common_networkError())
      return
    }
    await submitCredential(
      (signal) => verifyMfa.mutateAsync({
        ...(useRecoveryCode ? { recovery_code: candidate } : { totp_code: candidate }),
        ...(mfaToken ? { mfa_token: mfaToken } : {}),
        signal,
      }),
      (error) => {
        setMfaCode('')
        handleMfaError(error, m.auth_unified_invalidMfa())
      },
    )
    verifyMfa.reset()
  }

  function handleOAuthLogin(provider: string) {
    if (busy || signInRequest.current) return
    cancelOneTap.current?.()
    setOauthLoadingProvider(provider)
    safeSessionSet(OAUTH_SIGNIN_PENDING_KEY, '1')

    const host = getBrowserHost()
    const origin = (host.getRuntimeConfig().publicOrigin || getLocationOrigin()).replace(/\/+$/, '')
    prepareOAuthRedirect(provider, {
      origin: origin || undefined,
      returnTo: queryReturnTo,
      inviteToken,
      navigate: (url) => {
        const resolvedUrl = /^https?:\/\//i.test(url)
          ? url
          : origin
            ? `${origin}${url.startsWith('/') ? url : `/${url}`}`
            : url
        try {
          // Both Web and Electron Desktop must perform a top-level document navigation
          // (`window.location.assign`) so Electron main's `will-navigate` handler intercepts
          // the OAuth URL, attaches the PKCE desktop challenge + deep-link callback, and opens
          // the system browser.
          redirectWindowLocation(resolvedUrl)
        } catch (error) {
          safeSessionRemove(OAUTH_SIGNIN_PENDING_KEY)
          setOauthLoadingProvider(null)
          toastApiError(error, m.auth_loginFailed())
        }
      },
    })
  }

  const headline = (() => {
    if (step === 'notice') {
      return noticeKind === 'pending'
        ? m.auth_notice_pendingTitle()
        : m.auth_notice_closedTitle()
    }
    if (step === 'magic') return m.auth_magicLinkTitle()
    if (step === 'password') return m.auth_passwordLogin_passwordTitle()
    if (step === 'code') return m.auth_unified_codeTitle()
    if (step === 'mfa') return m.auth_unified_mfaTitle()
    return m.auth_unified_title()
  })()

  const subhead = (() => {
    if (step === 'notice') {
      return noticeKind === 'pending'
        ? m.auth_notice_pendingBody()
        : m.auth_notice_closedBody()
    }
    if (step === 'magic') return magicToken ? m.auth_magicLinkDesc() : m.auth_magicLinkInvalid()
    if (step === 'mfa') return useRecoveryCode ? m.auth_unified_recoveryHint() : m.auth_unified_mfaSubtitle()
    return ''
  })()

  const authConfigErrorDetail = authConfigLoadFailed
    ? formatLocalizedApiError(authConfigQuery.error, m.auth_configLoadFailed(), { m }).message
    : ''

  const canContinue = isPasswordLogin
    ? identifier.trim().length > 0
    : isValidEmail(identifier.trim())
  const canSubmitPassword = identifier.trim().length > 0 && password.length > 0

  return (
    <TargetScope prefix="auth.login">
      {/* Stays mounted: a dialog that mounts already open skips its entrance animation. */}
      <SignupConsentDialog
        open={consentVisible}
        documents={documents ?? []}
        loading={Boolean(documents === undefined && !(pendingSignup && signup.isError))}
        loadError={Boolean(pendingSignup && signup.isError)}
        busy={busy}
        onRetry={() => { void signup.refetch() }}
        cancel={() => {
          if (pendingSignup) {
            return authClient.cancelPendingSignup({}).then(() => {
              setPendingSignup(false)
              router.history.replace('/login')
            }).catch(error => {
              toastApiError(error, m.auth_registerFailed())
              throw error
            })
          }
          setRegistering(false)
        }}
        accept={() => {
          const current = documents ?? []
          const agreements = current.map(({ type, version }) => ({ type, version }))
          void submitCredential(signal => pendingSignup ? finishSignup(agreements, signal)
            : passwordLogin.mutateAsync({ identifier, password, signal, agreements, inviteToken }),
          error => {
            const reason = parseApiError(error).code
            if (reason === 'iam.legal_acceptance_required') void (pendingSignup ? signup : authConfigQuery).refetch()
            if (reason === 'iam.signup_ticket_invalid') {
              setPendingSignup(false)
              router.history.replace('/login')
            }
            toastApiError(error, m.auth_registerFailed())
          })
        }}
      />
      <main
        {...pageTarget}
        className={cn(
          'login-palette relative flex min-h-full w-full flex-col items-center bg-surface px-6 max-md:bg-page dark:bg-page',
          // The identifier field stays put while the password opens below it. Other steps sit slightly above center.
          step === 'identifier' || passwordOpen
            ? 'pt-[max(calc(var(--safe-top,0px)+54px),calc(50svh-232px))] pb-[calc(var(--safe-bottom,0px)+16px)] md:pb-[calc(var(--safe-bottom,0px)+56px)]'
            : 'justify-center pt-[calc(var(--safe-top,0px)+16px)] md:pt-[calc(var(--safe-top,0px)+54px)] pb-[calc(var(--safe-bottom,0px)+16px+10svh)] md:pb-[calc(var(--safe-bottom,0px)+56px+10svh)]',
          pageLeaving && 'cursor-not-allowed',
        )}
        aria-busy={pageLeaving || !bootReady}
      >
        {macTrafficReserve && (
          <div className="absolute inset-x-0 top-0 z-10 h-[54px] [-webkit-app-region:drag]" />
        )}

        {passwordOpen && (
          <div
            className={cn(
              'absolute z-20 [-webkit-app-region:no-drag] motion-safe:transition-opacity motion-safe:duration-[175ms] motion-safe:ease-out',
              cornerTop,
              macTrafficReserve ? 'left-20' : 'left-3 md:left-5',
              exiting && 'pointer-events-none opacity-0',
            )}
          >
            <Button
              type="button"
              variant="ghost"
              size="sm"
              leadingIcon={<ArrowLeft size={15} aria-hidden />}
              disabled={busy}
              onClick={goBack}
            >
              {m.common_back()}
            </Button>
          </div>
        )}

        <div
          className={cn(
            'absolute right-3 z-20 md:right-5 [-webkit-app-region:no-drag] motion-safe:transition-opacity motion-safe:duration-[175ms] motion-safe:ease-out',
            cornerTop,
            exiting && 'pointer-events-none opacity-0',
          )}
        >
          <LanguageSelect syncWithAccount={false} />
        </div>

        {topbarVisible && (
          <div className="login-oauth-topbar" aria-hidden="true">
            <div
              className={cn(
                'login-oauth-topbar-fill',
                topbarGrown && 'login-oauth-topbar-fill--grown',
              )}
            />
          </div>
        )}

        <StepTransition
          step={[flowKey, headline, subhead, showMethods].join()}
          busy={busy}
          className={cn(
            'login-scope relative w-full max-w-[340px] motion-safe:transition-[opacity,scale] motion-safe:duration-[175ms] motion-safe:ease-out',
            exiting ? 'scale-[0.88] opacity-0' : 'scale-100 opacity-100',
          )}
        >
          <header>
            <div className="mb-[17px]"><AuthBots complete={exiting} /></div>
            <h1
              key={headline}
              data-step-part
              className="mb-[25px] dark:mb-[34px] text-center text-[26px] leading-[1.3] font-semibold tracking-[-0.6px] text-ink"
            >
              {headline}
            </h1>
            {subhead && (
              <p key={subhead} data-step-part className={cn('-mt-3 mb-5 text-center', step === 'notice' ? 'login-notice-body' : 'text-sm text-ink-2')}>
                {subhead}
              </p>
            )}
          </header>
          <div key={flowKey} data-step-part>
            {step === 'magic' && (
              <div className="flex w-full flex-col items-center gap-2.5">
                {magicToken && (
                  <Button variant="primary" className="login-primary-btn w-full" loading={busy} onClick={() => {
                    void submitCredential(signal => magicLink.mutateAsync({
                      magicToken, signal,
                      tenantInvitationToken: readQueryParam(searchStr, 'invite_token') || inviteToken,
                      signupInviteCode: readQueryParam(searchStr, 'signup_invite_code'),
                    }), error => toastApiError(error, m.auth_magicLinkInvalid()))
                  }}>
                    {m.auth_login()}
                  </Button>
                )}
                <button type="button" className="login-quiet-btn" disabled={busy} onClick={goBack}>
                  {m.common_back()}
                </button>
              </div>
            )}

            {bootReady && !isUnifiedFlow && step !== 'magic' && step !== 'mfa' && serverAllowsPassword !== false && (
              <form
                className="flex w-full flex-col gap-2.5 max-md:gap-3"
                onSubmit={(event) => void handleEntrySubmit(event)}
              >
                <Input
                  id="login-identifier"
                  type="text"
                  pattern={String.raw`.*\S.*`}
                  autoComplete="username"
                  autoCapitalize="none"
                  autoCorrect="off"
                  spellCheck={false}
                  enterKeyHint="next"
                  placeholder={m.auth_passwordLogin_identifierPlaceholder()}
                  value={identifier}
                  onChange={(event) => setIdentifier(event.target.value)}
                  disabled={busy}
                  required
                  size="xl"
                  shape="pill"
                />
                <SecretInput
                  inputRef={passwordInputRef}
                  id="login-password"
                  autoComplete="current-password"
                  enterKeyHint="go"
                  placeholder={m.auth_passwordLogin_passwordPlaceholder()}
                  value={password}
                  onChange={setPassword}
                  disabled={busy}
                  required
                  size="xl"
                  shape="pill"
                />
                <Button
                  type="submit"
                  variant="primary"
                  shape="rounded"
                  loading={passwordLogin.isPending}
                  disabled={busy || (isDark && !canSubmitPassword)}
                  className="login-primary-btn w-full max-md:mt-1"
                >
                  {m.auth_continue()}
                </Button>
              </form>
            )}

            {bootReady && authConfigLoadFailed && (step === 'identifier' || step === 'password') && (
              <CalloutBanner
                tone="danger"
                title={m.auth_configLoadFailed()}
                description={authConfigErrorDetail || undefined}
                details={<ErrorCorrelation error={authConfigQuery.error} />}
                action={
                  <Button
                    type="button"
                    variant="secondary"
                    size="sm"
                    loading={authConfigQuery.isFetching}
                    onClick={() => void authConfigQuery.refetch()}
                  >
                    {m.common_retry()}
                  </Button>
                }
                className="w-full"
              />
            )}

            {bootReady && isUnifiedFlow && !authConfigLoadFailed && (step === 'identifier' || step === 'password') && (
              <div className="flex w-full flex-col">
                {hasIdentifier && (
                  <form
                    className="flex w-full flex-col"
                    onSubmit={(event) => void handleEntrySubmit(event)}
                  >
                    <div className="relative w-full">
                      <Input
                        ref={identifierRef}
                        id="login-identifier"
                        aria-label={isPasswordLogin ? m.auth_passwordLogin_identifier() : m.auth_email()}
                        type={isPasswordLogin ? 'text' : 'email'}
                        pattern={isPasswordLogin ? String.raw`.*\S.*` : undefined}
                        inputMode={isPasswordLogin ? 'text' : 'email'}
                        autoComplete={isPasswordLogin ? 'username' : 'email'}
                        autoCapitalize="none"
                        autoCorrect="off"
                        spellCheck={false}
                        enterKeyHint={step === 'identifier' && isPasswordLogin ? 'next' : 'go'}
                        readOnly={step === 'password'}
                        disabled={busy}
                        required
                        placeholder={
                          isPasswordLogin
                            ? m.auth_passwordLogin_identifierPlaceholder()
                            : m.auth_unified_emailPlaceholder()
                        }
                        value={identifier}
                        onChange={(event) => setIdentifier(event.target.value)}
                        size="xl"
                        shape="pill"
                        className={step === 'password' ? 'pr-14 max-md:pr-16' : undefined}
                      />
                      {step === 'password' && (
                        <button
                          type="button"
                          disabled={submitting}
                          onClick={goBack}
                          className="login-quiet-btn login-field-edit"
                        >
                          {m.common_edit()}
                        </button>
                      )}
                    </div>

                    {isPasswordLogin && (
                      <div className="login-collapse" inert={!passwordOpen}>
                        <div>
                          <div className="pt-2.5">
                            <SecretInput
                              key={passwordOpen ? 'open' : 'closed'}
                              inputRef={passwordInputRef}
                              id="login-password"
                              aria-label={m.auth_password()}
                              autoComplete="current-password"
                              enterKeyHint="go"
                              placeholder={m.auth_passwordLogin_passwordPlaceholder()}
                              value={password}
                              onChange={setPassword}
                              disabled={!passwordOpen || busy}
                              required={passwordOpen}
                              size="xl"
                              shape="pill"
                            />
                          </div>
                        </div>
                      </div>
                    )}
                    <Button
                      type="submit"
                      variant="primary"
                      shape="rounded"
                      loading={step === 'identifier' ? sendEmailCode.isPending : passwordLogin.isPending}
                      disabled={
                        busy || (step === 'identifier' ? !canContinue : !canSubmitPassword)
                      }
                      className="login-primary-btn mt-2.5 w-full"
                    >
                      {m.auth_continue()}
                    </Button>
                    {passwordOpen && (authConfigQuery.data?.openSignup || inviteToken) && (
                      <button type="button" className="login-quiet-btn mt-3 w-full" disabled={busy || !canSubmitPassword}
                        onClick={() => setRegistering(true)}>{m.auth_register()}</button>
                    )}
                  </form>
                )}
                {showMethods && (
                  <div data-step-part className="flex flex-col gap-2.5">
                    {hasIdentifier && (
                      <div className="mt-5 mb-2.5 flex items-center gap-3 text-[13px] text-ink-3">
                        <div className="h-px flex-1 bg-line" />
                        {m.auth_or()}
                        <div className="h-px flex-1 bg-line" />
                      </div>
                    )}
                    {oauthProvidersQuery.isError && (
                      <CalloutBanner
                        tone="danger"
                        title={m.auth_providersLoadFailed()}
                        action={
                          <Button
                            type="button"
                            size="sm"
                            variant="secondary"
                            loading={oauthProvidersQuery.isFetching}
                            onClick={() => void oauthProvidersQuery.refetch()}
                          >
                            {m.common_retry()}
                          </Button>
                        }
                      />
                    )}
                    {oauthProviders.filter(provider => provider !== 'OIDC').map(provider => (
                      <OAuthButton
                        key={provider}
                        provider={provider}
                        loading={oauthLoadingProvider === provider}
                        disabled={busy}
                        onSelect={handleOAuthLogin}
                      />
                    ))}
                    {oauthProviders.includes('OIDC') && (
                      <OAuthButton
                        provider="OIDC"
                        name={authConfigQuery.data?.raw.oauthProviderDisplayNames.oidc}
                        loading={oauthLoadingProvider === 'OIDC'}
                        disabled={busy}
                        onSelect={handleOAuthLogin}
                      />
                    )}
                    {canSwitchMethod && (
                      <Button
                        type="button"
                        variant="secondary"
                        className="login-oauth-btn w-full gap-2.5"
                        disabled={busy}
                        onClick={() => {
                          setPasswordMode(!isPasswordLogin)
                          identifierRef.current?.focus({ preventScroll: !isMobile })
                        }}
                      >
                        {isPasswordLogin ? <Mail size={18} /> : <Lock size={18} />}
                        {isPasswordLogin ? m.auth_unified_useEmailCode() : m.auth_unified_usePassword()}
                      </Button>
                    )}
                    {!isBrowserHost && oauthLoadingProvider && (
                      <button type="button" className="login-quiet-btn" onClick={() => setOauthLoadingProvider(null)}>
                        {m.auth_notice_backToLogin()}
                      </button>
                    )}
                  </div>
                )}
              </div>
            )}

            {bootReady && isUnifiedFlow && step === 'code' && (
              <div className="text-center">
                <InputOTP
                  ref={codeRef}
                  aria-label={headline}
                  aria-describedby="login-code-error"
                  value={code}
                  invalid={invalidCode}
                  disabled={busy}
                  onValueChange={(value) => {
                    setInvalidCode(false)
                    setCode(value)
                  }}
                  onComplete={(value) => void handleVerifyEmailCode(value)}
                />
                <div className="mt-4 min-h-[18px] text-[13px] leading-[18px]">
                  <div id="login-code-error" role="alert" className="text-danger">
                    {invalidCode && m.auth_unified_invalidCode()}
                  </div>
                  {!invalidCode && <p className="break-all text-ink-3">{identifier.trim()}</p>}
                </div>
                <div className="flex items-center justify-between">
                  <button type="button" disabled={busy && !sendEmailCode.isPending} onClick={goBack} className="login-quiet-btn">
                    {m.common_back()}
                  </button>
                  {verifyEmailCode.isPending && <Spinner size="sm" />}
                  <button
                    type="button"
                    disabled={busy || codeCooldown > 0}
                    onClick={submitSendEmailCode}
                    className="login-quiet-btn tabular-nums"
                  >
                    {codeCooldown > 0
                      ? m.auth_unified_sendAgainIn({ seconds: codeCooldown })
                      : m.auth_unified_sendAgain()}
                  </button>
                </div>
              </div>
            )}

            {bootReady && step === 'mfa' && (
              <form
                className="flex w-full flex-col items-center gap-5"
                onSubmit={(event) => {
                  event.preventDefault()
                  void handleVerifyMfa()
                }}
              >
                {useRecoveryCode ? (
                  <Input
                    type="password"
                    aria-label={m.auth_unified_recoveryCode()}
                    placeholder={m.auth_unified_recoveryCode()}
                    size="xl"
                    shape="pill"
                    autoComplete="one-time-code"
                    autoCapitalize="none"
                    autoCorrect="off"
                    spellCheck={false}
                    value={mfaCode}
                    disabled={busy}
                    onChange={(event) => setMfaCode(event.target.value)}
                  />
                ) : (
                  <InputOTP
                    length={6}
                    separatorAfter={3}
                    aria-label={headline}
                    value={mfaCode}
                    disabled={busy}
                    onValueChange={setMfaCode}
                    onComplete={(completed) => void handleVerifyMfa(completed)}
                  />
                )}

                <Button
                  type="submit"
                  variant="primary"
                  shape="rounded"
                  loading={verifyMfa.isPending}
                  disabled={busy || (useRecoveryCode ? !mfaCode.trim() : mfaCode.length < 6)}
                  className="login-primary-btn w-full"
                >
                  {m.auth_unified_verify()}
                </Button>
                {methods.includes('passkey') && supportsWebAuthn() && (
                  <Button type="button" variant="secondary" className="login-oauth-btn w-full" disabled={busy} onClick={() => void submitCredential(
                    signal => verifyMfa.mutateAsync({ method: 'passkey', mfa_token: mfaToken, signal }),
                    error => handleMfaError(error, m.errors_iam_passkey_invalid()),
                  )}>{m.auth_passkey()}</Button>
                )}
                <div className="flex flex-wrap items-center justify-center gap-x-6 gap-y-2">
                  <button
                    type="button"
                    disabled={busy}
                    onClick={() => {
                      setMfaCode('')
                      setUseRecoveryCode(!useRecoveryCode)
                    }}
                    className="login-quiet-btn"
                  >
                    {useRecoveryCode ? m.auth_unified_useAuthenticator() : m.auth_unified_useRecoveryCode()}
                  </button>
                  <button type="button" disabled={busy} onClick={goBack} className="login-quiet-btn">
                    {m.common_back()}
                  </button>
                </div>
              </form>
            )}

            {bootReady && isUnifiedFlow && step === 'notice' && (
              <div className="flex w-full flex-col items-center">
                <p className="text-center text-[14px] text-ink-2">
                  {m.auth_notice_haveAccount()}{' '}
                  <a
                    href="/login"
                    className="login-notice-link"
                    onClick={(event) => {
                      event.preventDefault()
                      goBack()
                    }}
                  >
                    {m.auth_notice_backToLogin()}
                  </a>
                </p>
              </div>
            )}
          </div>
        </StepTransition>
      </main>
    </TargetScope>
  )
}
