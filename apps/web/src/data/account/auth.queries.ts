import { AuthOutcome, parseApiError, type User } from '@memoh/api-sdk'
import { readAvatar } from './avatar'
import { accountClient, authClient, buildOAuthStartUrl, performPasskeyAssertion, setCurrentTeamId, siteClient, useStepUp } from '../v2'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  getUsersMeChannelIdentities,
  putUsersMe,
  putUsersMePassword,
  type GetUsersMeChannelIdentitiesResponse,
  type GetUsersMeResponse,
  type PutUsersMeData,
  type PutUsersMePasswordData,
  type PutUsersMeResponse,
} from '@memohai/sdk'
import {
  clearPersistedQueryCache,
  getAuthRequestVersion,
  notifyAuthSessionCleared,
  resetUnauthorizedNotice,
} from '../sync/auth-session'
import {
  dataPlaneTeamHeaders,
  hasWorkspaceScope,
  useCurrentTeamId,
} from '../transport/client'
import { apiErrorStatus, PlatformApiError } from '../transport/errors'
import { getActiveLocale, toApiLocale } from '@/infra/i18n'
import { CURRENT_USER_QUERY_KEY, QUERY_KEY_HEADS } from '../sync/query-keys'
import { createScopedMutation } from '../sync/scoped-mutation'
import { publishBrowserSessionChange } from './browser-session'

export type LoginMethod = 'email' | 'password'

export interface AuthConfig {
  loginMethod: LoginMethod
  raw: Record<string, unknown>
}

export interface PlatformUserProfile {
  id: string
  username: string
  email: string
  role: string
  display_name: string
  avatar_url: string
  timezone: string
  locale: string
  team_creation_allowed: boolean
}

export interface UpdateCurrentUserInput {
  display_name?: string
  avatar_url?: string
  timezone?: string
  locale?: string
}

export interface SendEmailCodeInput {
  inviteToken?: string
  email: string
  purpose?: string
  locale?: string
}

export interface VerifyEmailCodeInput {
  challengeId?: string
  inviteToken?: string
  email: string
  code: string
  signal?: AbortSignal
}

export interface VerifyMfaInput {
  signal?: AbortSignal
  code?: string
  totp_code?: string
  recovery_code?: string
  mfa_token?: string
  challenge_token?: string
  method?: string
}

export interface GoogleOneTapConfig {
  enabled: boolean
  client_id?: string
  nonce?: string
}

export interface GoogleOneTapLoginInput {
  inviteToken?: string
  credential: string
  nonce?: string
  signal?: AbortSignal
}

export const authKeys = {
  all: [QUERY_KEY_HEADS.auth] as const,
  config: () => [...authKeys.all, 'config'] as const,
  oauthProviders: () => [...authKeys.all, 'oauth-providers'] as const,
  googleOneTap: () => [...authKeys.all, 'google-one-tap'] as const,
  me: () => CURRENT_USER_QUERY_KEY,
  dataPlaneMe: (teamId = '') => [...authKeys.all, 'data-plane-me', teamId] as const,
  channelIdentities: (teamId = '') => [...authKeys.all, 'channel-identities', teamId] as const,
  deviceSessions: () => [...authKeys.all, 'device-sessions'] as const,
  mfaStatus: () => [...authKeys.all, 'mfa-status'] as const,
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}

function firstNonEmptyString(...values: unknown[]): string {
  for (const value of values) {
    if (typeof value === 'string' && value.trim()) return value.trim()
  }
  return ''
}

export function normalizePlatformUser(payload: unknown): PlatformUserProfile {
  const root = isRecord(payload) ? payload : {}
  const user = isRecord(root.user) ? root.user : {}
  const profile = isRecord(root.user_profile) ? root.user_profile : {}
  const settings = isRecord(root.user_settings) ? root.user_settings : {}
  const membership = isRecord(root.membership) ? root.membership : {}

  return {
    id: firstNonEmptyString(root.id, root.user_id, user.id, user.user_id),
    username: firstNonEmptyString(root.username, user.username),
    email: firstNonEmptyString(root.email, user.email),
    role: firstNonEmptyString(root.role, membership.role, user.role, user.platform_role),
    display_name: firstNonEmptyString(root.display_name, profile.display_name, user.display_name),
    avatar_url: firstNonEmptyString(root.avatar_url, profile.avatar_url, user.avatar_url),
    // An empty IAM field can be initialized on sign-in. Explicit UTC is a preference.
    timezone: firstNonEmptyString(root.timezone, settings.timezone, profile.timezone, user.timezone),
    locale: firstNonEmptyString(root.locale, settings.locale, profile.locale, user.locale),
    team_creation_allowed: root.team_creation_allowed !== false,
  }
}

function loginSignal(signal?: AbortSignal, timeoutMs = 15_000): AbortSignal {
  if (!signal) return AbortSignal.timeout(timeoutMs)
  return typeof AbortSignal.any === 'function'
    ? AbortSignal.any([signal, AbortSignal.timeout(timeoutMs)])
    : signal
}

export async function fetchAuthConfig(signal?: AbortSignal) {
  const { capabilities, edition, errorTracking } = await siteClient.getSiteMeta({}, { signal: loginSignal(signal) })
  if (!capabilities) throw new Error('Missing site capabilities')
  const methods = capabilities.authMethods
  const loginMethod: LoginMethod = methods.includes('password') && capabilities.primaryAuthMethod !== 'email_otp' ? 'password' : 'email'
  return {
    loginMethod, raw: { ...capabilities }, capabilities, methods, documents: capabilities.requiredLegalDocuments,
    openSignup: capabilities.openSignup, edition, release: errorTracking?.release,
  }
}

export async function fetchEnabledOAuthProviders(signal?: AbortSignal): Promise<string[]> {
  const { methods } = await fetchAuthConfig(signal)
  return methods.filter(method => method.startsWith('oauth_')).map(method => method.slice(6).toUpperCase())
}

function profileFromUser(user: User | undefined): PlatformUserProfile {
  if (!user) throw new PlatformApiError(401, 'Missing user')
  return normalizePlatformUser({
    id: user.id, username: user.handle, email: user.email, display_name: user.displayName,
    avatar_url: user.avatarUrl, locale: user.locale, timezone: readBrowserTimezone(),
  })
}

export async function fetchCurrentUser(signal?: AbortSignal): Promise<PlatformUserProfile> {
  try {
    return profileFromUser((await accountClient.getMe({}, { signal })).user)
  } catch (error) {
    if (parseApiError(error).kind === 'unauthenticated') throw new PlatformApiError(401, 'Unauthenticated')
    throw error
  }
}

export async function fetchBrowserSessionUser(signal: AbortSignal): Promise<PlatformUserProfile | null> {
  try {
    return await fetchCurrentUser(signal)
  } catch (error) {
    if (apiErrorStatus(error) === 401) return null
    throw error
  }
}

// A consent screen is bound to the cookie and account that opened it. A
// broadcast can invalidate the check even when the new user shares a team.
export async function assertBrowserSessionActor(userId: string, version: number, signal?: AbortSignal) {
  const changed = () => new PlatformApiError(403, 'Account changed', { reason: 'ACCOUNT_CHANGED' })
  if (!userId || version !== getAuthRequestVersion()) throw changed()
  const timeout = AbortSignal.timeout(8_000)
  const request = signal && typeof AbortSignal.any === 'function' ? AbortSignal.any([signal, timeout]) : timeout
  const user = await fetchCurrentUser(request)
  signal?.throwIfAborted()
  if (user.id !== userId || version !== getAuthRequestVersion()) throw changed()
}

// Compatibility no-op until remaining callers are cleaned up.
export async function verifyPlatformActor(_userId?: string): Promise<void> {}

export const OAUTH_SIGNIN_PENDING_KEY = 'memoh:oauth-signin-pending'
export const ONBOARDING_DRAFT_STORAGE_KEY = 'memoh:v15:onboarding-draft'

export function readBrowserTimezone(): string | null {
  try {
    return Intl.DateTimeFormat().resolvedOptions().timeZone || null
  } catch {
    return null
  }
}

export function isLoginPendingChallenge(payload: Record<string, unknown> | undefined): boolean {
  if (!payload) return false
  if (
    payload.signup_required === true
    || payload.mfa_required === true
    || payload.requires_mfa === true
    || payload.next === 'mfa'
    || (typeof payload.mfa_token === 'string' && payload.mfa_token.trim().length > 0)
    || (typeof payload.challenge_token === 'string' && payload.challenge_token.trim().length > 0)
    || (typeof payload.mfa_challenge_token === 'string' && payload.mfa_challenge_token.trim().length > 0)
  ) {
    return true
  }
  const user = payload.user
  if (isRecord(user)) {
    const status = user.status
    if (status === 'USER_STATUS_PENDING_APPROVAL' || status === 'pending_approval') {
      return true
    }
  }
  return false
}

export async function updateCurrentUser(
  input: UpdateCurrentUserInput,
  signal?: AbortSignal,
): Promise<PlatformUserProfile> {
  const url = input.avatar_url?.trim()
  const avatar = url ? await readAvatar(url, signal) : undefined
  let user: User | undefined
  if (input.display_name !== undefined || input.locale !== undefined) {
    const result = await accountClient.updateMyProfile({ displayName: input.display_name, locale: input.locale }, { signal })
    user = result.user
  }
  if (url !== undefined) {
    const result = avatar
      ? await accountClient.uploadMyAvatar(avatar, { signal })
      : await accountClient.deleteMyAvatar({}, { signal })
    user = result.user
  }
  return user ? profileFromUser(user) : fetchCurrentUser(signal)
}

type Agreement = { type: string; version: string }

export interface PasswordLoginInput {
  agreements?: Agreement[]
  inviteToken?: string
  identifier: string
  password: string
  signal?: AbortSignal
}

async function finalizeLoginSession(): Promise<void> {
  resetUnauthorizedNotice()
  await notifyAuthSessionCleared('login')
  publishBrowserSessionChange('login')
}

type Outcome = { outcome: AuthOutcome; user?: User; activeTenantId: string; mfaTicket?: string; mfaMethods?: string[] }

function loginPayload(result: Outcome): Record<string, unknown> {
  switch (result.outcome) {
    case AuthOutcome.MFA_REQUIRED:
      return { mfa_required: true, mfa_token: result.mfaTicket ?? '', methods: result.mfaMethods }
    case AuthOutcome.SIGNUP_REQUIRED:
      return { signup_required: true }
    case AuthOutcome.WAITLIST_REQUIRED:
      return { user: { status: 'pending_approval' } }
    case AuthOutcome.AUTHENTICATED:
      return { ...profileFromUser(result.user), activeTenantId: result.activeTenantId }
    default:
      throw new PlatformApiError(403, 'Sign-in unavailable')
  }
}

export async function loginWithPassword(input: PasswordLoginInput) {
  const options = { signal: loginSignal(input.signal) }
  const credentials = { email: input.identifier.trim(), password: input.password }
  const result = input.agreements
    ? await authClient.registerWithPassword({ ...credentials, acceptedAgreements: input.agreements,
      locale: toApiLocale(getActiveLocale()), tenantInvitationToken: input.inviteToken }, options)
    : await authClient.loginWithPassword(credentials, options)
  return loginPayload(result)
}

export async function sendEmailLoginCode(input: SendEmailCodeInput) {
  const { challengeId } = await authClient.sendEmailOTP({ email: input.email, locale: input.locale, tenantInvitationToken: input.inviteToken })
  return { challengeId, retryAfterSeconds: 60 }
}

export async function verifyEmailLoginCode(input: VerifyEmailCodeInput) {
  return loginPayload(await authClient.verifyEmailOTP({ email: input.email, challengeId: input.challengeId,
    code: input.code, tenantInvitationToken: input.inviteToken }, { signal: loginSignal(input.signal) }))
}

export async function verifyMfaChallenge(input: VerifyMfaInput) {
  const mfaTicket = input.mfa_token ?? ''
  if (input.method === 'passkey') {
    const begin = await authClient.beginPasskeyMFAChallenge({ mfaTicket }, { signal: input.signal })
    const assertionJson = await performPasskeyAssertion(begin.optionsJson)
    return loginPayload(await authClient.finishPasskeyMFAChallenge({ mfaTicket, challengeId: begin.challengeId, assertionJson }, { signal: input.signal }))
  }
  return loginPayload(await authClient.verifyMFAChallenge({ mfaTicket, totpCode: input.totp_code,
    recoveryCode: input.recovery_code }, { signal: loginSignal(input.signal) }))
}

export async function fetchGoogleOneTapConfig(signal?: AbortSignal): Promise<GoogleOneTapConfig> {
  const result = await authClient.beginGoogleOneTap({}, { signal: loginSignal(signal) })
  return { enabled: result.enabled, client_id: result.clientId, nonce: result.nonce }
}

export async function loginWithGoogleOneTap(input: GoogleOneTapLoginInput) {
  return loginPayload(await authClient.completeGoogleOneTap({ credential: input.credential,
    tenantInvitationToken: input.inviteToken, locale: toApiLocale(getActiveLocale()) }, { signal: loginSignal(input.signal) }))
}

export function buildOAuthLoginUrl(provider: string, options: { returnTo?: string; origin?: string; inviteToken?: string } = {}) {
  return buildOAuthStartUrl(provider, { ...options, locale: toApiLocale(getActiveLocale()) })
}

export async function finishSignup(agreements: Agreement[], signal: AbortSignal): Promise<CredentialLoginResult> {
  const result = await authClient.completeSignup({ acceptedAgreements: agreements, locale: toApiLocale(getActiveLocale()) }, { signal })
  const payload = loginPayload(result)
  if (isLoginPendingChallenge(payload)) return { payload }
  await finalizeLoginSession()
  setCurrentTeamId(result.activeTenantId)
  return { payload: { ...payload, returnTo: result.returnTo }, profile: profileFromUser(result.user) }
}

export function prepareOAuthRedirect(
  provider: string,
  options: { returnTo?: string; origin?: string; inviteToken?: string; navigate?: (url: string) => void } = {},
): string {
  clearPersistedQueryCache()
  const url = buildOAuthLoginUrl(provider, options)
  options.navigate?.(url)
  return url
}

async function signOutCookieSession(): Promise<void> {
  try {
    await authClient.logout({}, { signal: AbortSignal.timeout(15_000) })
  } catch (error) {
    if (parseApiError(error).kind !== 'unauthenticated') throw error
  }
}

async function logoutSession(): Promise<void> {
  await signOutCookieSession()
  await notifyAuthSessionCleared('logout')
  publishBrowserSessionChange('logout')
}

export function useAuthConfigQuery() {
  return useQuery({
    queryKey: authKeys.config(),
    queryFn: ({ signal }) => fetchAuthConfig(signal),
    networkMode: 'always',
    retry: false,
    staleTime: 5 * 60_000,
  })
}

export function useOAuthProvidersQuery() {
  return useQuery({
    queryKey: authKeys.oauthProviders(),
    queryFn: ({ signal }) => fetchEnabledOAuthProviders(signal),
    networkMode: 'always',
    retry: false,
    staleTime: 5 * 60_000,
  })
}

export function useGoogleOneTapConfigQuery(options: { enabled?: boolean } = {}) {
  return useQuery({
    queryKey: authKeys.googleOneTap(),
    queryFn: ({ signal }) => fetchGoogleOneTapConfig(signal),
    enabled: options.enabled ?? true,
    retry: false,
    staleTime: 5 * 60_000,
  })
}

export function useCurrentUserQuery(options: { enabled?: boolean } = {}) {
  return useQuery({
    queryKey: authKeys.me(),
    queryFn: ({ signal }) => fetchCurrentUser(signal),
    enabled: options.enabled ?? true,
    retry: false,
  })
}

const interactiveAuth = { networkMode: 'always', gcTime: 0 } as const

export function useUpdateCurrentUserMutation() {
  const queryClient = useQueryClient()
  const mutationFn = useProtectedAction<UpdateCurrentUserInput, PlatformUserProfile>(updateCurrentUser)
  return useMutation({
    ...interactiveAuth,
    mutationFn,
    onSuccess: (profile) => {
      if (profile.id) queryClient.setQueryData(authKeys.me(), profile)
    },
    onSettled: () => {
      void queryClient.invalidateQueries({ queryKey: authKeys.me() })
    },
  })
}

export type CredentialLoginResult =
  | { payload: Record<string, unknown>; profile?: PlatformUserProfile }
  | { pendingUserId: string }

// Compatibility stub: login 200 finalizes immediately without a redundant /users/me check.
export async function confirmCredentialLogin(_expected?: string, _signal?: AbortSignal): Promise<CredentialLoginResult> {
  await finalizeLoginSession()
  return { payload: {} }
}

function useCredentialLoginMutation<T extends { signal?: AbortSignal }>(
  request: (input: T) => Promise<Record<string, unknown>>,
  method: 'account' | 'one-tap',
) {
  const queryClient = useQueryClient()
  return useMutation({
    ...interactiveAuth,
    mutationFn: async (input: T): Promise<CredentialLoginResult> => {
      const payload = await request(input)
      input.signal?.throwIfAborted()
      if (isLoginPendingChallenge(payload)) return { payload }
      await finalizeLoginSession()
      if (typeof payload.activeTenantId === 'string') setCurrentTeamId(payload.activeTenantId)
      const profile = normalizePlatformUser(payload)
      return { payload, ...(profile.id ? { profile } : {}) }
    },
    onSettled: () => {
      // Backend consumes and clears the One Tap nonce cookie on every POST attempt.
      if (method === 'one-tap') void queryClient.invalidateQueries({ queryKey: authKeys.googleOneTap() })
    },
  })
}

export function usePasswordLoginMutation() {
  return useCredentialLoginMutation(loginWithPassword, 'account')
}

export function useSendEmailCodeMutation() {
  return useMutation({
    ...interactiveAuth,
    mutationFn: async (input: SendEmailCodeInput) => {
      const payload = await sendEmailLoginCode(input)
      const seconds = Number(payload.retryAfterSeconds)
      return {
        ...payload,
        retryAfterSeconds: Number.isSafeInteger(seconds) && seconds > 0 ? seconds : undefined,
      }
    },
  })
}

export function useMagicLinkMutation() {
  return useCredentialLoginMutation(async (input: {
    magicToken: string
    tenantInvitationToken: string
    signupInviteCode: string
    signal: AbortSignal
  }) => {
    const { signal, ...request } = input
    return loginPayload(await authClient.verifyEmailMagicLink(request, { signal: loginSignal(signal) }))
  }, 'account')
}

export function useVerifyEmailCodeMutation() {
  return useCredentialLoginMutation(verifyEmailLoginCode, 'account')
}

export function useVerifyMfaMutation() {
  return useCredentialLoginMutation(verifyMfaChallenge, 'account')
}

export function useGoogleOneTapLoginMutation() {
  return useCredentialLoginMutation(loginWithGoogleOneTap, 'one-tap')
}

export function useLogoutMutation(expectedUserId?: string, invitationSession?: number) {
  const queryClient = useQueryClient()
  return useMutation({
    ...interactiveAuth,
    mutationFn: async () => {
      if (invitationSession !== undefined) await assertBrowserSessionActor(expectedUserId ?? '', invitationSession)
      await logoutSession()
    },
    retry: false,
    onSuccess: () => {
      queryClient.clear()
    },
  })
}

// ---------------------------------------------------------------------------
// Cloud Account Security: Device Sessions, Change Password, TOTP MFA
// ---------------------------------------------------------------------------

export interface PlatformDeviceSession {
  id: string
  user_id?: string
  ip_address?: string
  user_agent?: string
  device_name?: string
  created_at?: string
  last_active_at?: string
  expires_at?: string
  revoked_at?: string
  [key: string]: unknown
}

export interface PlatformDeviceSessionsResult {
  sessions: PlatformDeviceSession[]
  current_session_id: string
}

export interface ChangePasswordInput {
  current_password: string
  new_password: string
}

export interface MfaStatusResult {
  totp_enabled: boolean
  recovery_codes_remaining: number
}

export interface SetupTotpResult {
  totp_secret: string
  totp_url: string
  recovery_codes: string[]
}

export async function fetchUserDeviceSessions(signal?: AbortSignal): Promise<PlatformDeviceSessionsResult> {
  const sessions: PlatformDeviceSession[] = []
  let current = ''
  let pageToken = ''
  do {
    const page = await accountClient.listSessions({ pageToken }, { signal })
    for (const session of page.items) {
      if (session.isCurrent) current = session.id
      sessions.push({
        id: session.id,
        user_agent: session.userAgentSummary,
        ip_address: session.ipMasked,
        created_at: isoTime(session.createdAt),
        last_active_at: isoTime(session.lastSeenAt),
        expires_at: isoTime(session.expiresAt),
      })
    }
    pageToken = page.nextPageToken
  } while (pageToken)
  return { sessions, current_session_id: current }
}

export function isoTime(time?: { seconds: bigint; nanos: number }) {
  return time && new Date(Number(time.seconds) * 1000 + time.nanos / 1e6).toISOString()
}

export async function revokeUserDeviceSession(sessionId: string) {
  await accountClient.revokeSession({ sessionId })
  return { revoked_count: 1 }
}

export async function revokeAllUserDeviceSessions(
  options: { excludeCurrentSession?: boolean } = {},
): Promise<{ revoked_count?: number }> {
  await accountClient.revokeOtherSessions({})
  if (options.excludeCurrentSession === false) await logoutSession()
  return {}
}

export async function changePassword(input: ChangePasswordInput) {
  await accountClient.changePassword({
    currentPassword: input.current_password || undefined,
    newPassword: input.new_password,
    revokeOtherSessions: true,
  })
  return { success: true }
}

export async function fetchMfaStatus(signal?: AbortSignal): Promise<MfaStatusResult> {
  const status = await accountClient.getMFAStatus({}, { signal })
  return { totp_enabled: status.totpEnabled, recovery_codes_remaining: status.recoveryCodesRemaining }
}

export async function setupTotp(): Promise<SetupTotpResult> {
  const setup = await accountClient.beginTOTPEnrollment({})
  return { totp_secret: setup.secretBase32, totp_url: setup.otpauthUri, recovery_codes: [] }
}

export async function verifyTotp(code: string) {
  const result = await accountClient.confirmTOTPEnrollment({ code: code.trim() })
  return { success: true, recovery_codes: result.recoveryCodes }
}

export async function disableTotp() {
  await accountClient.disableTOTP({})
  return { success: true }
}

function useProtectedAction<T = void, R = unknown>(action: (input: T) => Promise<R>) {
  const { runWithStepUp } = useStepUp()
  return (input: T) => runWithStepUp(() => action(input))
}

export function useUserDeviceSessionsQuery(options: { enabled?: boolean } = {}) {
  return useQuery({
    queryKey: authKeys.deviceSessions(),
    queryFn: ({ signal }) => fetchUserDeviceSessions(signal),
    enabled: options.enabled ?? true,
  })
}

export function useRevokeUserDeviceSessionMutation() {
  const mutationFn = useProtectedAction(revokeUserDeviceSession)
  const queryClient = useQueryClient()
  return useMutation({
    ...interactiveAuth,
    mutationFn,
    onSettled: () => {
      void queryClient.invalidateQueries({ queryKey: authKeys.deviceSessions() })
    },
  })
}

export function useRevokeAllUserDeviceSessionsMutation() {
  const mutationFn = useProtectedAction(revokeAllUserDeviceSessions)
  const queryClient = useQueryClient()
  return useMutation({
    ...interactiveAuth,
    mutationFn,
    onSettled: () => {
      void queryClient.invalidateQueries({ queryKey: authKeys.deviceSessions() })
    },
  })
}

export function useChangePasswordMutation() {
  const mutationFn = useProtectedAction(changePassword)
  return useMutation({
    ...interactiveAuth,
    mutationFn,
  })
}

export function useMfaStatusQuery(options: { enabled?: boolean } = {}) {
  return useQuery({
    queryKey: authKeys.mfaStatus(),
    queryFn: ({ signal }) => fetchMfaStatus(signal),
    enabled: options.enabled ?? true,
  })
}

export function useSetupTotpMutation() {
  const mutationFn = useProtectedAction(setupTotp)
  return useMutation({
    ...interactiveAuth,
    mutationFn,
  })
}

export function useVerifyTotpMutation() {
  const mutationFn = useProtectedAction(verifyTotp)
  const queryClient = useQueryClient()
  return useMutation({
    ...interactiveAuth,
    mutationFn,
    onSettled: () => {
      void queryClient.invalidateQueries({ queryKey: authKeys.mfaStatus() })
    },
  })
}

export function useDisableTotpMutation() {
  const mutationFn = useProtectedAction(disableTotp)
  const queryClient = useQueryClient()
  return useMutation({
    ...interactiveAuth,
    mutationFn,
    onSettled: () => {
      void queryClient.invalidateQueries({ queryKey: authKeys.mfaStatus() })
    },
  })
}

// ---------------------------------------------------------------------------
// Data Plane User Profile (`GET/PUT /users/me`, `PUT /users/me/password`)
// ---------------------------------------------------------------------------

export type DataPlaneUserResult = GetUsersMeResponse
export type UpdateDataPlaneUserBody = PutUsersMeData['body']
export type UpdateDataPlaneUserResult = PutUsersMeResponse
export type UpdateDataPlanePasswordBody = PutUsersMePasswordData['body']

export async function fetchDataPlaneUser(
  signal?: AbortSignal,
  _teamId?: string,
): Promise<DataPlaneUserResult> {
  return fetchCurrentUser(signal)
}

export function useDataPlaneUserQuery(options: { enabled?: boolean; teamId?: string } = {}) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: authKeys.dataPlaneMe(teamId),
    queryFn: ({ signal }) => fetchDataPlaneUser(signal, teamId),
    enabled: (options.enabled ?? true) && hasWorkspaceScope(teamId),
  })
}

export const useUpdateDataPlaneUserMutation = createScopedMutation<
  UpdateDataPlaneUserResult,
  { body: UpdateDataPlaneUserBody; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ body }, ctx) =>
    (await putUsersMe({
      body,
      headers: ctx.dataPlaneHeaders,
      throwOnError: true,
    })).data,
  onCacheWrite: (queryClient, data, _vars, ctx) => {
    queryClient.setQueryData(authKeys.dataPlaneMe(ctx.capturedTeamId), data)
  },
  invalidateKeys: (teamId) => [authKeys.dataPlaneMe(teamId)],
})

export const useUpdateDataPlanePasswordMutation = createScopedMutation<
  unknown,
  { body: UpdateDataPlanePasswordBody; teamId?: string }
>({
  ...interactiveAuth,
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ body }, ctx) =>
    (await putUsersMePassword({
      body,
      headers: ctx.dataPlaneHeaders,
      throwOnError: true,
    })).data,
})

// ---------------------------------------------------------------------------
// Connected IM Channel Identities (`/users/me/channel-identities`, `/channel-links`)
// ---------------------------------------------------------------------------

export function useMyChannelIdentitiesQuery(
  options: {
    enabled?: boolean
    teamId?: string
    refetchInterval?: number | false
    refetchIntervalInBackground?: boolean
  } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  const { data: user } = useCurrentUserQuery({ enabled: false })
  return useQuery<GetUsersMeChannelIdentitiesResponse>({
    queryKey: [...authKeys.channelIdentities(teamId), user?.id],
    queryFn: async ({ signal }) =>
      (await getUsersMeChannelIdentities({
        headers: dataPlaneTeamHeaders(teamId),
        signal,
        throwOnError: true,
      })).data,
    staleTime: 0,
    enabled: (options.enabled ?? true) && Boolean(user?.id) && hasWorkspaceScope(teamId),
    refetchInterval: options.refetchInterval,
    refetchIntervalInBackground: options.refetchIntervalInBackground,
  })
}
