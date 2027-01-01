import { editionRuntime } from '@/infra/edition-runtime'
import { getMessages, type Messages } from '@/infra/i18n'

export type ErrorMessageArgs = Record<string, string | number>
export type ErrorMessageFormatter = (args?: ErrorMessageArgs, m?: Messages) => string

function strArg(args: ErrorMessageArgs | undefined, key: string): string {
  const val = args?.[key]
  return val === undefined || val === null ? '' : String(val)
}

export const ERROR_MESSAGES: Record<string, ErrorMessageFormatter> = {
  ACCOUNT_PENDING_APPROVAL: (_args, m = getMessages()) => m.errors_ACCOUNT_PENDING_APPROVAL(),
  FREE_TEAM_LIMIT_REACHED: (_args, m = getMessages()) => m.errors_FREE_TEAM_LIMIT_REACHED(),
  INVALID_ARGUMENT: (_args, m = getMessages()) => m.errors_INVALID_ARGUMENT(),
  INVALID_CREDENTIALS: (_args, m = getMessages()) => m.errors_INVALID_CREDENTIALS(),
  INVALID_PASSWORD: (_args, m = getMessages()) => m.errors_INVALID_PASSWORD(),
  LOGIN_CODE_INVALID: (_args, m = getMessages()) => m.errors_LOGIN_CODE_INVALID(),
  LOGIN_CODE_SEND_TOO_FREQUENT: (_args, m = getMessages()) => m.errors_LOGIN_CODE_SEND_TOO_FREQUENT(),
  MFA_NOT_ENABLED: (_args, m = getMessages()) => m.errors_MFA_NOT_ENABLED(),
  PROMOTION_CODE_MIN_SUBTOTAL_NOT_MET: (_args, m = getMessages()) => m.errors_PROMOTION_CODE_MIN_SUBTOTAL_NOT_MET(),
  PROMOTION_CODE_MIN_SUBTOTAL_NOT_MET__WITH_AMOUNT: (args, m = getMessages()) => m.errors_PROMOTION_CODE_MIN_SUBTOTAL_NOT_MET__WITH_AMOUNT({ min_amount: strArg(args, 'min_amount'), currency: strArg(args, 'currency') }),
  REGISTRATION_DISABLED: (_args, m = getMessages()) => m.errors_REGISTRATION_DISABLED(),
  TEAM_SEAT_LIMIT_REACHED: (_args, m = getMessages()) => m.errors_TEAM_SEAT_LIMIT_REACHED(),
  TEAM_SLUG_TAKEN: (_args, m = getMessages()) => m.errors_TEAM_SLUG_TAKEN(),
  agent_chat_model_not_configured: (_args, m = getMessages()) => m.errors_agent_chat_model_not_configured(),
  agent_empty_response: (_args, m = getMessages()) => m.errors_agent_empty_response(),
  agent_provider_auth_failed: (_args, m = getMessages()) => m.errors_agent_provider_auth_failed(),
  agent_provider_overloaded: (_args, m = getMessages()) => m.errors_agent_provider_overloaded(),
  agent_provider_permission_denied: (_args, m = getMessages()) => m.errors_agent_provider_permission_denied(),
  agent_provider_quota_exhausted: (_args, m = getMessages()) => m.errors_agent_provider_quota_exhausted(),
  agent_provider_rate_limited: (_args, m = getMessages()) => m.errors_agent_provider_rate_limited(),
  agent_provider_request_rejected: (_args, m = getMessages()) => m.errors_agent_provider_request_rejected(),
  agent_provider_unreachable: (_args, m = getMessages()) => m.errors_agent_provider_unreachable(),
  agent_response_interrupted: (_args, m = getMessages()) => m.errors_agent_response_interrupted(),
  agent_response_timeout: (_args, m = getMessages()) => m.errors_agent_response_timeout(),
  agent_tool_timeout: (_args, m = getMessages()) => m.errors_agent_tool_timeout(),
  bot_name_taken: (_args, m = getMessages()) => m.errors_bot_name_taken(),
  canceled: (_args, m = getMessages()) => m.errors_canceled(),
  http_conflict: (_args, m = getMessages()) => m.errors_http_conflict(),
  http_method_not_allowed: (_args, m = getMessages()) => m.errors_http_method_not_allowed(),
  http_payload_too_large: (_args, m = getMessages()) => m.errors_http_payload_too_large(),
  http_unsupported_media_type: (_args, m = getMessages()) => m.errors_http_unsupported_media_type(),
  internal: (_args, m = getMessages()) => m.errors_internal(),
  iam_tenant_invitation_not_found: (_args, m = getMessages()) => m.errors_INVITATION_NOT_FOUND(),
  llmrequests_provider_name_conflict: (_args, m = getMessages()) => m.errors_provider_name_taken(),
  llmrequests_provider_not_found: (_args, m = getMessages()) => m.errors_provider_not_found(),
  llmrequests_provider_disabled: (_args, m = getMessages()) => m.common_disabled(),
  llmrequests_missing_secret: (_args, m = getMessages()) => m.provider_apiKeyRequired(),
  llmrequests_upstream_failed: (_args, m = getMessages()) => m.errors_agent_provider_unreachable(),
  model_not_found: (_args, m = getMessages()) => m.errors_model_not_found(),
  workspace_access_revoked: (_args, m = getMessages()) => m.errors_workspace_access_revoked(),
  workspace_client_upgrade_required: (_args, m = getMessages()) => m.errors_workspace_client_upgrade_required(),
  workspace_conflict: (_args, m = getMessages()) => m.errors_workspace_conflict(),
  workspace_credential_required: (_args, m = getMessages()) => m.errors_workspace_credential_required(),
  workspace_credential_revoked: (_args, m = getMessages()) => m.errors_workspace_credential_revoked(),
  workspace_daemon_failed: (_args, m = getMessages()) => m.errors_workspace_daemon_failed(),
  workspace_disabled: (_args, m = getMessages()) => m.errors_workspace_disabled(),
  workspace_invalid_input: (_args, m = getMessages()) => m.errors_workspace_invalid_input(),
  workspace_mismatch: (_args, m = getMessages()) => m.errors_workspace_mismatch(),
  workspace_offline: (_args, m = getMessages()) => m.errors_workspace_offline(),
  workspace_protocol_unsupported: (_args, m = getMessages()) => m.errors_workspace_protocol_unsupported(),
  workspace_store_failed: (_args, m = getMessages()) => m.errors_workspace_store_failed(),
  workspace_superseded: (_args, m = getMessages()) => m.errors_workspace_superseded(),
  workspace_file_revision_conflict: (_args, m = getMessages()) => m.errors_workspace_file_revision_conflict(),
  workspace_not_found: (_args, m = getMessages()) => m.errors_workspace_not_found(),
  workspace_start_failed: (_args, m = getMessages()) => m.errors_workspace_start_failed(),
}

export const HTTP_STATUS_ERROR_MESSAGES: Readonly<Record<number, (m?: Messages) => string>> = {
  400: (m = getMessages()) => m.errors_http_bad_request(),
  401: (m = getMessages()) => m.errors_http_unauthorized(),
  403: (m = getMessages()) => m.errors_http_forbidden(),
  404: (m = getMessages()) => m.errors_http_not_found(),
  405: (m = getMessages()) => m.errors_http_method_not_allowed(),
  408: (m = getMessages()) => m.errors_http_gateway_timeout(),
  409: (m = getMessages()) => m.errors_http_conflict(),
  413: (m = getMessages()) => m.errors_http_payload_too_large(),
  415: (m = getMessages()) => m.errors_http_unsupported_media_type(),
  422: (m = getMessages()) => m.errors_http_unprocessable_entity(),
  426: (m = getMessages()) => m.errors_http_upgrade_required(),
  429: (m = getMessages()) => m.errors_http_too_many_requests(),
  500: (m = getMessages()) => m.errors_internal(),
  501: (m = getMessages()) => m.errors_http_not_implemented(),
  502: (m = getMessages()) => m.errors_http_bad_gateway(),
  503: (m = getMessages()) => m.errors_http_service_unavailable(),
  504: (m = getMessages()) => m.errors_http_gateway_timeout(),
}

function normalizeErrorArgs(args?: Record<string, unknown>): ErrorMessageArgs | undefined {
  if (!args) return undefined
  const out: ErrorMessageArgs = {}
  for (const [k, v] of Object.entries(args)) {
    if (typeof v === 'string' || typeof v === 'number') {
      out[k] = v
    }
  }
  return out
}

export function lookupErrorMessage(
  code: string | undefined,
  args?: Record<string, unknown>,
  subkey?: string,
  m: Messages = getMessages(),
): string | undefined {
  if (!code) return undefined
  const normalizedArgs = normalizeErrorArgs(args)
  const normalizedCode = code.includes('.') ? code.replace(/\./g, '_') : code

  if (subkey) {
    const subFormatter = ERROR_MESSAGES[`${normalizedCode}__${subkey}`]
    if (subFormatter) return subFormatter(normalizedArgs, m)
  }

  const extension = editionRuntime.formatError?.(normalizedCode, m)
  if (extension) return extension
  const formatter = ERROR_MESSAGES[normalizedCode] ?? ERROR_MESSAGES[code]
  return formatter ? formatter(normalizedArgs, m) : undefined
}

export function lookupHttpStatusMessage(
  status: number | undefined,
  m: Messages = getMessages(),
): string | undefined {
  if (status === undefined) return undefined
  const formatter = HTTP_STATUS_ERROR_MESSAGES[status]
  return formatter ? formatter(m) : undefined
}
