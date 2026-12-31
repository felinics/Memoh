import {
  AccountService, AgentChatService, AgentObservationService, AgentStreamService, AuthService,
  LlmProviderService, NativeSessionService, ProcessControlService, SiteService, TenantService,
  WorkspacePairingService, WorkspaceService, apiErrorInterceptor,
  createClient, createConnectTransport, createErrorTrackingInterceptor, parseApiError,
} from '@memoh/api-sdk'
import { getActiveLocale, toApiLocale } from '@/infra/i18n'
import { webErrorTracker } from '@/infra/sentry'
import { getCurrentTeamId } from '../transport/client'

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
    || procedure.startsWith(`/${ProcessControlService.typeName}/`)
  )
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
