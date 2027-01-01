import {
  AccountService, AgentChatService, AgentObservationService, AgentStreamService, AuthService,
  LlmProviderService, NativeSessionService, ProcessControlService, SiteService, TenantService,
  WorkspacePairingService, WorkspaceService, apiErrorInterceptor,
  createClient, createConnectTransport, createErrorTrackingInterceptor, parseApiError,
} from '@memoh/api-sdk'
import { getActiveLocale, toApiLocale } from '@/infra/i18n'
import { webErrorTracker } from '@/infra/sentry'
import { getAuthRequestVersion, handleUnauthorized } from '../sync/auth-session'
import { browserSessionEnded, getCurrentTeamId } from '../transport/client'

export { buildOAuthStartUrl } from './oauth'
export { performPasskeyAssertion, supportsWebAuthn } from './webauthn'
export { StepUpContext, useStepUp, type StepUpContextValue } from './stepUpContext'
export { getCurrentTeamId, setCurrentTeamId, useCurrentTeamId } from '../transport/client'
export { notifyAuthSessionCleared, resetUnauthorizedNotice } from '../sync/auth-session'

export type V2Transport = ReturnType<typeof createConnectTransport>
export type V2Interceptor = typeof apiErrorInterceptor

export const CREATE_CONNECT_TOKEN_PROCEDURE = `/${WorkspacePairingService.typeName}/CreateConnectToken`

const CAPTCHA_REPLAY_CODES = new Set([
  'captcha.challenge_required',
  'captcha.provider_unavailable',
])

export function isNonReplayableProcedure(procedure: string): boolean {
  return (
    procedure === CREATE_CONNECT_TOKEN_PROCEDURE
    || procedure === `/${WorkspacePairingService.typeName}/CreatePortalEnrollment`
    || procedure === `/${WorkspacePairingService.typeName}/DecidePortalEnrollment`
    || procedure === `/${WorkspacePairingService.typeName}/CancelPortalEnrollment`
    || procedure.startsWith(`/${ProcessControlService.typeName}/`)
  )
}

// Other unauthenticated errors reject a submitted code, password, or passkey
// and say nothing about the current session.
const SESSION_ENDED_CODES = new Set(['auth.unauthenticated', 'auth.invalid_token'])

// Guests call these before signing in, and their callers decide where to go.
function handlesOwnSession(request: Parameters<ReturnType<V2Interceptor>>[0]): boolean {
  return request.service.typeName === AuthService.typeName
    || request.method === AccountService.method.getMe
}

let confirming: Promise<void> | undefined

// Ask the server about the cookie before signing out. One rejected procedure
// must not bounce a live session between the sign-in page and the workspace.
function confirmSessionEnded(version: number): Promise<void> {
  confirming ??= browserSessionEnded()
    .then(ended => { if (ended) handleUnauthorized(version) })
    .finally(() => { confirming = undefined })
  return confirming
}

const sessionEndedInterceptor: V2Interceptor = next => async request => {
  if (handlesOwnSession(request)) return next(request)
  const version = getAuthRequestVersion()
  const report = (error: unknown) => {
    if (SESSION_ENDED_CODES.has(parseApiError(error).code)) void confirmSessionEnded(version)
  }
  try {
    const response = await next(request)
    return response.stream ? { ...response, message: reportStreamError(response.message, report) } : response
  } catch (error) {
    report(error)
    throw error
  }
}

// A stream delivers its error while it is being read, after the call resolves.
async function* reportStreamError<T>(messages: AsyncIterable<T>, report: (error: unknown) => void) {
  try {
    yield* messages
  } catch (error) {
    report(error)
    throw error
  }
}

export interface V2CaptchaReplayHandler {
  readonly replay: <T>(
    procedure: string,
    code: string,
    retry: () => Promise<T>,
  ) => Promise<T>
}

export function createCaptchaReplayGuardInterceptor(
  handler?: V2CaptchaReplayHandler,
): V2Interceptor {
  return next => async request => {
    const procedure = `/${request.service.typeName}/${request.method.name}`
    try {
      return await next(request)
    } catch (error) {
      // Never auto-replay one-time enrollment token issuance or process control after dispatch.
      if (isNonReplayableProcedure(procedure) || !handler || request.stream || request.signal?.aborted) {
        throw error
      }
      const api = parseApiError(error)
      if (!CAPTCHA_REPLAY_CODES.has(api.code)) {
        throw error
      }
      return handler.replay(procedure, api.code, () => next(request))
    }
  }
}

export function createV2Transport(options: {
  readonly baseUrl?: string
  readonly captchaReplay?: V2CaptchaReplayHandler
  readonly extraInterceptors?: readonly V2Interceptor[]
} = {}): V2Transport {
  return createConnectTransport({
    baseUrl: options.baseUrl ?? (typeof window === 'undefined' ? 'http://localhost' : window.location.origin),
    interceptors: [
      next => request => {
        const tenantId = getCurrentTeamId()
        if (tenantId && !request.header.has('X-Memoh-Tenant-ID')) {
          request.header.set('X-Memoh-Tenant-ID', tenantId)
        }
        request.header.set('Accept-Language', toApiLocale(getActiveLocale()))
        return next(request)
      },
      sessionEndedInterceptor,
      createErrorTrackingInterceptor(webErrorTracker),
      createCaptchaReplayGuardInterceptor(options.captchaReplay),
      ...(options.extraInterceptors ?? []),
      apiErrorInterceptor,
    ],
  })
}

const transport = createV2Transport()

export const siteClient = createClient(SiteService, transport)
export const authClient = createClient(AuthService, transport)
export const nativeSessionClient = createClient(NativeSessionService, transport)
export const accountClient = createClient(AccountService, transport)
export const tenantClient = createClient(TenantService, transport)
export const chatClient = createClient(AgentChatService, transport)
export const chatStreamClient = createClient(AgentStreamService, transport)
export const observationClient = createClient(AgentObservationService, transport)
export const providerClient = createClient(LlmProviderService, transport)
export const workspaceClient = createClient(WorkspaceService, transport)
export const workspacePairingClient = createClient(WorkspacePairingService, transport)
