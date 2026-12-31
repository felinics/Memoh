import {
  AccountService, AgentChatService, AgentObservationService, AgentStreamService, AuthService,
  LlmProviderService, SiteService, TenantService, apiErrorInterceptor,
  createClient, createConnectTransport,
} from '@memoh/api-sdk'
import { getActiveLocale, toApiLocale } from '@/infra/i18n'
import { getCurrentTeamId } from '../transport/client'

export { buildOAuthStartUrl } from './oauth'
export { performPasskeyAssertion, supportsWebAuthn } from './webauthn'
export { StepUpContext, useStepUp, type StepUpContextValue } from './stepUpContext'
export { getCurrentTeamId, setCurrentTeamId, useCurrentTeamId } from '../transport/client'
export { notifyAuthSessionCleared, resetUnauthorizedNotice } from '../sync/auth-session'

const transport = createConnectTransport({
  baseUrl: typeof window === 'undefined' ? 'http://localhost' : window.location.origin,
  interceptors: [
    next => request => {
      const tenantId = getCurrentTeamId()
      if (tenantId && !request.header.has('X-Memoh-Tenant-ID')) {
        request.header.set('X-Memoh-Tenant-ID', tenantId)
      }
      request.header.set('Accept-Language', toApiLocale(getActiveLocale()))
      return next(request)
    },
    apiErrorInterceptor,
  ],
})

export const siteClient = createClient(SiteService, transport)
export const authClient = createClient(AuthService, transport)
export const accountClient = createClient(AccountService, transport)
export const tenantClient = createClient(TenantService, transport)
export const chatClient = createClient(AgentChatService, transport)
export const chatStreamClient = createClient(AgentStreamService, transport)
export const observationClient = createClient(AgentObservationService, transport)
export const providerClient = createClient(LlmProviderService, transport)
