import type { ApiError } from '@memoh/api-sdk'
import { editionRuntime } from '@/infra/edition-runtime'
import { getMessages, type Messages } from '@/infra/i18n'

type Formatter = (m: Messages, error?: ApiError) => string

function rateLimited(m: Messages, error?: ApiError): string {
  const seconds = Math.ceil((error?.retryAfterMs ?? 0) / 1000)
  if (seconds <= 0) return m.errors_http_too_many_requests()
  return seconds <= 90
    ? m.errors_kind_rate_limited_seconds({ seconds })
    : m.errors_kind_rate_limited_minutes({ minutes: Math.ceil(seconds / 60) })
}

function weakPassword(m: Messages, error?: ApiError): string {
  const params = error?.fieldViolations[0]?.params
  return params?.min && params.max ? m.errors_iam_weak_password({ min: params.min, max: params.max }) : m.auth_registerFailed()
}

const CODE_MESSAGES: Readonly<Record<string, Formatter>> = {
  'auth.invalid_token': m => m.errors_auth_session_expired(),
  'auth.tenant_suspended': m => m.errors_auth_tenant_suspended(),
  'auth.unauthenticated': m => m.errors_auth_session_expired(),
  'iam.admission_denied': m => m.errors_iam_admission_denied(),
  'iam.auth_method_disabled': m => m.errors_iam_auth_method_disabled(),
  'iam.device_expired_token': m => m.errors_iam_device_expired_token(),
  'iam.email_delivery_unavailable': m => m.errors_iam_email_delivery_unavailable(),
  'iam.email_taken': m => m.errors_iam_email_taken(),
  'iam.invalid_credentials': m => m.errors_INVALID_CREDENTIALS(),
  'iam.legal_acceptance_required': m => m.errors_iam_legal_acceptance_required(),
  'iam.member_already_exists': m => m.errors_iam_member_already_exists(),
  'iam.mfa_expired': m => m.auth_unified_mfaExpired(),
  'iam.native_login_not_pending': m => m.errors_iam_device_expired_token(),
  'iam.oauth_already_linked': m => m.errors_iam_oauth_already_linked(),
  'iam.oauth_canceled': m => m.auth_oauthCallback_reasons_denied(),
  'iam.oauth_email_unverified': m => m.errors_iam_oauth_email_unverified(),
  'iam.oauth_invalid_identity': m => m.auth_oauthCallback_reasons_exchange_failed(),
  'iam.oauth_invalid_state': m => m.auth_oauthCallback_reasons_state_invalid(),
  'iam.oauth_link_required': m => m.errors_iam_oauth_link_required(),
  'iam.oauth_unavailable': m => m.auth_oauthCallback_reasons_provider_unavailable(),
  'iam.passkey_cloned': m => m.errors_iam_passkey_invalid(),
  'iam.passkey_invalid': m => m.errors_iam_passkey_invalid(),
  'iam.passkey_not_found': m => m.errors_iam_passkey_not_found(),
  'iam.rate_limited': rateLimited,
  'iam.registration_disabled': m => m.errors_REGISTRATION_DISABLED(),
  'iam.session_not_found': m => m.errors_auth_session_expired(),
  'iam.signup_invitation_invalid': m => m.errors_iam_signup_invitation_invalid(),
  'iam.signup_ticket_invalid': m => m.errors_iam_signup_ticket_invalid(),
  'iam.single_tenant_mode': m => m.errors_iam_single_tenant_mode(),
  'iam.tenant_invitation_not_found': m => m.errors_INVITATION_NOT_FOUND(),
  'iam.tenant_invite_signup_disabled': m => m.errors_iam_tenant_invite_signup_disabled(),
  'iam.user_inactive': m => m.auth_oauthCallback_reasons_account_inactive(),
  'iam.weak_password': weakPassword,
  'llmrequests.encryption_unavailable': m => m.errors_llmrequests_encryption_unavailable(),
  'llmrequests.missing_secret': m => m.provider_apiKeyRequired(),
  'llmrequests.provider_disabled': m => m.errors_llmrequests_provider_disabled(),
  'llmrequests.provider_in_use': m => m.errors_llmrequests_provider_in_use(),
  'llmrequests.provider_name_conflict': m => m.errors_provider_name_taken(),
  'llmrequests.provider_not_found': m => m.errors_provider_not_found(),
  'llmrequests.upstream_failed': (m, error) => error?.kind === 'rate_limited'
    ? m.errors_llmrequests_upstream_rate_limited()
    : error?.kind === 'timeout' ? m.errors_llmrequests_upstream_timeout() : m.errors_llmrequests_upstream_failed(),
  'agent.chat_model_not_configured': m => m.errors_agent_chat_model_not_configured(),
  'agent.empty_response': m => m.errors_agent_empty_response(),
  'agent.provider_auth_failed': m => m.errors_agent_provider_auth_failed(),
  'agent.provider_overloaded': m => m.errors_agent_provider_overloaded(),
  'agent.provider_permission_denied': m => m.errors_agent_provider_permission_denied(),
  'agent.provider_quota_exhausted': m => m.errors_agent_provider_quota_exhausted(),
  'agent.provider_rate_limited': m => m.errors_agent_provider_rate_limited(),
  'agent.provider_request_rejected': m => m.errors_agent_provider_request_rejected(),
  'agent.provider_unreachable': m => m.errors_agent_provider_unreachable(),
  'agent.response_interrupted': m => m.errors_agent_response_interrupted(),
  'agent.response_timeout': m => m.errors_agent_response_timeout(),
  'agent.tool_timeout': m => m.errors_agent_tool_timeout(),
  'bot.name_taken': m => m.errors_bot_name_taken(),
  canceled: m => m.errors_canceled(),
  'http.conflict': m => m.errors_http_conflict(),
  'http.method_not_allowed': m => m.errors_http_method_not_allowed(),
  'http.payload_too_large': m => m.errors_http_payload_too_large(),
  'http.unsupported_media_type': m => m.errors_http_unsupported_media_type(),
  internal: m => m.errors_internal(),
  'model.not_found': m => m.errors_model_not_found(),
  'workspace.access_revoked': m => m.errors_workspace_access_revoked(),
  'workspace.client_upgrade_required': m => m.errors_workspace_client_upgrade_required(),
  'workspace.conflict': m => m.errors_workspace_conflict(),
  'workspace.credential_required': m => m.errors_workspace_credential_required(),
  'workspace.credential_revoked': m => m.errors_workspace_credential_revoked(),
  'workspace.daemon_failed': m => m.errors_workspace_daemon_failed(),
  'workspace.disabled': m => m.errors_workspace_disabled(),
  'workspace.invalid_input': m => m.errors_workspace_invalid_input(),
  'workspace.mismatch': m => m.errors_workspace_mismatch(),
  'workspace.offline': m => m.errors_workspace_offline(),
  'workspace.protocol_unsupported': m => m.errors_workspace_protocol_unsupported(),
  'workspace.store_failed': m => m.errors_workspace_store_failed(),
  'workspace.superseded': m => m.errors_workspace_superseded(),
  'workspace.file_revision_conflict': m => m.errors_workspace_file_revision_conflict(),
  'workspace.not_found': m => m.errors_workspace_not_found(),
  'workspace.start_failed': m => m.errors_workspace_start_failed(),
}

// A kind absent here says too little on its own: "invalid input" or "signed out"
// misleads on a sign-in page, so the caller's own wording is better.
const KIND_MESSAGES: Readonly<Partial<Record<ApiError['kind'], Formatter>>> = {
  conflict: m => m.errors_kind_conflict(),
  dependency: m => m.errors_kind_dependency(),
  internal: m => m.errors_internal(),
  network: m => m.common_networkError(),
  not_found: m => m.errors_kind_not_found(),
  permission_denied: m => m.errors_http_forbidden(),
  rate_limited: rateLimited,
  timeout: m => m.errors_kind_timeout(),
}

export function lookupErrorMessage(
  code: string | undefined,
  m: Messages = getMessages(),
  error?: ApiError,
): string | undefined {
  if (!code) return undefined
  return editionRuntime.formatError?.(code, m) ?? CODE_MESSAGES[code]?.(m, error)
}

export function lookupErrorKindMessage(error: ApiError, m: Messages = getMessages()): string | undefined {
  // Gateways answer without a body, so these two share one kind and no code.
  if (error.code === 'resource_exhausted') {
    return error.status === 413 ? m.errors_http_payload_too_large() : m.errors_http_too_many_requests()
  }
  return KIND_MESSAGES[error.kind]?.(m, error)
}
