import { getMessages } from '@/infra/i18n'
import { apiErrorCorrelation, apiErrorStatus, isApiErrorCode, UserFacingError } from '../transport/errors'
import type { AppItem } from './helpers'

export function appAuthorizationTarget(app: AppItem, scope: string) {
  return { scope, registryId: app.registry_id, appId: app.app_id, revision: app.revision }
}

export type AppAuthorizationTarget = ReturnType<typeof appAuthorizationTarget>

export interface AppAuthorizationRequest {
  readonly target: AppAuthorizationTarget
  readonly botId: string
  readonly installationId: string
  readonly connectorType: string
  readonly required?: boolean
  readonly teamId?: string
  readonly signal: AbortSignal
}

export class UnconfirmedAppConnection extends UserFacingError {
  constructor(cause?: unknown) {
    super(getMessages().connectors_linkUnconfirmed())
    Object.assign(this, apiErrorCorrelation(cause))
  }
}

export function authorizationSignal(signal: AbortSignal, ms = 12_000) {
  const timeout = AbortSignal.timeout(ms)
  return typeof AbortSignal.any === 'function' ? AbortSignal.any([signal, timeout]) : signal
}

export function appConnectionFailure(error: unknown, method: 'api_key' | 'oauth2'): unknown {
  const status = apiErrorStatus(error)
  if (method === 'oauth2' && status === 503 && isApiErrorCode(error, 'connector.oauth_client_not_configured')) {
    return error
  }
  return status && status >= 400 && status < 500 && status !== 408 && status !== 409
    ? error
    : new UnconfirmedAppConnection(error)
}
