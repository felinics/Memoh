import {
  COMMON_ERROR_CODES,
  ConnectError,
  isApiError,
  isApiErrorCode,
  isInvalidPageTokenError,
  MemohApiError,
  parseApiError,
  partitionFieldViolations,
  type ApiErrorKind,
  type FieldViolation,
} from '@memoh/api-sdk';
import { CaptchaCanceledError, isCaptchaCanceledError } from '#shared/captcha';
import { getActiveLocale, getMessages, type Locale, type PortalMessages } from '#shared/i18n';
import {
  WebAuthnCanceledError,
  isWebAuthnCanceledError,
  isWebAuthnCeremonyError,
  type WebAuthnFailureReason,
} from '#shared/lib/webauthnErrors';

export { CaptchaCanceledError, WebAuthnCanceledError, isCaptchaCanceledError, isWebAuthnCanceledError };

export const STEP_UP_REQUIRED_CODE = 'iam.step_up_required';
export const OAUTH_LINK_REQUIRED_CODE = 'iam.oauth_link_required';
export const MFA_EXPIRED_CODE = 'iam.mfa_expired';
export const SIGNUP_TICKET_INVALID_CODE = 'iam.signup_ticket_invalid';
export const LEGAL_ACCEPTANCE_REQUIRED_CODE = 'iam.legal_acceptance_required';
export const EMAIL_TAKEN_CODE = 'iam.email_taken';
export const HANDLE_TAKEN_CODE = 'iam.handle_taken';
export const HANDLE_RESERVED_CODE = 'iam.handle_reserved';
export const ADMISSION_DENIED_CODE = 'iam.admission_denied';
export const REGISTRATION_DISABLED_CODE = 'iam.registration_disabled';
export const INITIAL_SETUP_ALREADY_DONE_CODE = 'iam.initial_setup_already_done';
export const SIGNUP_INVITATION_INVALID_CODE = 'iam.signup_invitation_invalid';
export const TENANT_INVITATION_NOT_FOUND_CODE = 'iam.tenant_invitation_not_found';
export const TENANT_INVITE_SIGNUP_DISABLED_CODE = 'iam.tenant_invite_signup_disabled';
export const TENANT_SLUG_TAKEN_CODE = 'iam.tenant_slug_taken';
export const PASSKEY_NOT_FOUND_CODE = 'iam.passkey_not_found';
export const CAPTCHA_CHALLENGE_REQUIRED_CODE = 'captcha.challenge_required';
export const CAPTCHA_CHALLENGE_INVALID_CODE = 'captcha.challenge_invalid';
export const CAPTCHA_PROVIDER_UNAVAILABLE_CODE = 'captcha.provider_unavailable';

const SIGNUP_ADMISSION_CODES = new Set([
  ADMISSION_DENIED_CODE,
  REGISTRATION_DISABLED_CODE,
  SIGNUP_INVITATION_INVALID_CODE,
  TENANT_INVITATION_NOT_FOUND_CODE,
  TENANT_INVITE_SIGNUP_DISABLED_CODE,
]);

const GENERIC_INPUT_CODES = new Set(['invalid_input', 'iam.invalid_input', 'notifications.invalid_input']);

const RATE_LIMITED_CODES = new Set(['rate_limited', 'iam.rate_limited', 'notifications.rate_limited']);

/**
 * Thrown by StepUpProvider.runWithStepUp when the user closes or cancels the Step-Up verification modal.
 * Callers should silently ignore this error via isStepUpCanceledError(error) rather than displaying an error toast.
 */
export class StepUpCanceledError extends Error {
  override readonly name = 'StepUpCanceledError';

  constructor(message = 'Step-up verification canceled') {
    super(message);
    Object.setPrototypeOf(this, StepUpCanceledError.prototype);
  }
}

export function isStepUpCanceledError(error: unknown): error is StepUpCanceledError {
  if (error instanceof StepUpCanceledError) {
    return true;
  }
  return (
    typeof error === 'object' && error !== null && (error as { readonly name?: unknown }).name === 'StepUpCanceledError'
  );
}

/**
 * True for user-initiated cancellations (closing the Step-Up or captcha verification dialog,
 * or dismissing the browser passkey prompt) that should never surface an error toast or inline error.
 */
export function isUserCanceledError(error: unknown): boolean {
  return isStepUpCanceledError(error) || isWebAuthnCanceledError(error) || isCaptchaCanceledError(error);
}

/**
 * Host extension seam allowing host applications to map domain-specific error codes
 * to localized messages in the active locale while keeping @memoh/portal free of host domain knowledge.
 */
export type PortalErrorCodeResolver = (code: string, apiErr: MemohApiError, locale: Locale) => string | undefined;

export interface PortalErrorFormatOptions {
  readonly locale?: Locale;
  readonly resolveErrorCode?: PortalErrorCodeResolver;
  readonly fieldLabels?: Readonly<Record<string, string>>;
  readonly alwaysShowReferenceId?: boolean;
  readonly fallback?: string;
}

export interface DescribedFieldViolation {
  readonly field: string;
  readonly code: string;
  readonly label: string | null;
  readonly reason: string;
  readonly formatted: string;
  readonly raw: FieldViolation;
}

export interface DescribedPortalError {
  readonly title: string;
  readonly violations: readonly DescribedFieldViolation[];
  readonly requestId: string | null;
  readonly showReferenceId: boolean;
  readonly isInvalidPageToken: boolean;
  /** True for any user-initiated cancellation (Step-Up or captcha dialog closed, or browser passkey prompt dismissed). */
  readonly isUserCanceled: boolean;
  readonly isRateLimited: boolean;
  readonly retryAfterSeconds: number | null;
  readonly apiError: MemohApiError | null;
}

export type FormSetError<K extends string = string> = (
  name: K,
  error: { type?: string; message?: string },
  options?: { shouldFocus: boolean },
) => void;

export interface ApplyFormApiErrorOptions<K extends string = string> extends PortalErrorFormatOptions {
  readonly fields: readonly K[];
  readonly aliases?: Readonly<Record<string, K>>;
  readonly setError: FormSetError<K>;
}

export interface ApplyFormApiErrorResult {
  readonly applied: boolean;
  readonly summary: string | null;
  readonly unmatchedViolations: readonly DescribedFieldViolation[];
  readonly requestId: string | null;
  readonly showReferenceId: boolean;
  readonly described: DescribedPortalError;
}

type MessageGetter = (m: PortalMessages) => string;

const WEBAUTHN_FAILURE_MESSAGE_GETTERS: Readonly<Record<WebAuthnFailureReason, MessageGetter>> = {
  already_registered: (m) => m.error_code_iam_passkey_already_registered(),
  security: (m) => m.error_webauthn_security(),
  unsupported: (m) => m.error_webauthn_unsupported(),
};

const GENERIC_FIELD_LABEL_GETTERS: Readonly<Record<string, MessageGetter>> = {
  email: (m) => m.error_field_email(),
  new_email: (m) => m.error_field_new_email(),
  password: (m) => m.error_field_password(),
  current_password: (m) => m.error_field_current_password(),
  new_password: (m) => m.error_field_new_password(),
  display_name: (m) => m.error_field_display_name(),
  handle: (m) => m.error_field_handle(),
  tenant_display_name: (m) => m.error_field_tenant_display_name(),
  slug: (m) => m.error_field_slug(),
  code: (m) => m.error_field_code(),
  otp_code: (m) => m.error_field_code(),
  totp_code: (m) => m.error_field_code(),
  recovery_code: (m) => m.error_field_code(),
  new_email_code: (m) => m.error_field_code(),
  user_code: (m) => m.error_field_code(),
  name: (m) => m.error_field_name(),
  role: (m) => m.error_field_role(),
  locale: (m) => m.error_field_locale(),
  nickname: (m) => m.error_field_nickname(),
  page_token: (m) => m.error_field_page_token(),
  page_size: (m) => m.error_field_page_size(),
  from: (m) => m.error_field_from(),
  to: (m) => m.error_field_to(),
  starts_at: (m) => m.error_field_starts_at(),
  ends_at: (m) => m.error_field_ends_at(),
};

const OSS_ERROR_CODE_GETTERS: Readonly<Record<string, MessageGetter>> = {
  [COMMON_ERROR_CODES.invalidPageToken]: (m) => m.error_code_pagination_invalid_page_token(),
  [COMMON_ERROR_CODES.invalidPageSize]: (m) => m.error_code_pagination_invalid_page_size(),
  [COMMON_ERROR_CODES.invalidTimeRange]: (m) => m.error_code_pagination_invalid_time_range(),
  [COMMON_ERROR_CODES.invalidSortField]: (m) => m.error_code_pagination_invalid_sort_field(),
  [COMMON_ERROR_CODES.invalidSortDirection]: (m) => m.error_code_pagination_invalid_sort_direction(),
  [COMMON_ERROR_CODES.cursorSealerUnavailable]: (m) => m.error_kind_internal(),
  [COMMON_ERROR_CODES.internalError]: (m) => m.error_kind_internal(),
  [COMMON_ERROR_CODES.payloadTooLarge]: (m) => m.error_code_http_payload_too_large(),
  [COMMON_ERROR_CODES.rpcCanceled]: (m) => m.error_kind_canceled(),
  [COMMON_ERROR_CODES.clientCanceled]: (m) => m.error_kind_canceled(),
  [COMMON_ERROR_CODES.rpcDeadlineExceeded]: (m) => m.error_kind_timeout(),
  [COMMON_ERROR_CODES.clientNetworkError]: (m) => m.error_kind_network(),
  'http.csrf_rejected': (m) => m.error_code_http_csrf_rejected(),
  'http.route_not_found': (m) => m.error_code_http_route_not_found(),
  'http.method_not_allowed': (m) => m.error_code_http_method_not_allowed(),
  'http.unsafe_redirect': (m) => m.error_code_http_unsafe_redirect(),
  'http.invalid_redirect_status': (m) => m.error_kind_internal(),
  'auth.unauthenticated': (m) => m.error_code_auth_unauthenticated(),
  'auth.invalid_token': (m) => m.error_code_auth_invalid_token(),
  'auth.forbidden': (m) => m.error_code_auth_forbidden(),
  'auth.wrong_plane': (m) => m.error_code_auth_wrong_plane(),
  'auth.customer_only': (m) => m.error_code_auth_customer_only(),
  'auth.tenant_required': (m) => m.error_code_auth_tenant_required(),
  'auth.tenant_suspended': (m) => m.error_code_auth_tenant_suspended(),
  'auth.invalid_tenant_header': (m) => m.error_code_auth_invalid_tenant_header(),
  'auth.missing_route_permission': (m) => m.error_kind_internal(),
  'i18n.unsupported_locale': (m) => m.error_code_i18n_unsupported_locale(),
  'rpc.invalid_string': (m) => m.error_code_rpc_invalid_string(),
  'timewindow.invalid_input': (m) => m.error_code_timewindow_invalid_input(),
  'storage.upload_too_large': (m) => m.error_code_storage_upload_too_large(),
  'storage.unsupported_content_type': (m) => m.error_code_storage_unsupported_content_type(),
  'storage.object_not_found': (m) => m.error_code_storage_object_not_found(),
  'storage.access_denied': (m) => m.error_code_storage_access_denied(),
  'storage.upstream_failed': (m) => m.error_kind_dependency(),
  'iam.email_taken': (m) => m.error_code_iam_email_taken(),
  [HANDLE_TAKEN_CODE]: (m) => m.error_code_iam_handle_taken(),
  [HANDLE_RESERVED_CODE]: (m) => m.error_code_iam_handle_reserved(),
  'iam.tenant_slug_taken': (m) => m.error_code_iam_tenant_slug_taken(),
  'iam.tenant_not_found': (m) => m.error_code_iam_tenant_not_found(),
  'iam.user_not_found': (m) => m.error_code_iam_user_not_found(),
  'iam.member_already_exists': (m) => m.error_code_iam_member_already_exists(),
  'iam.tenant_limit_exceeded': (m) => m.error_code_iam_tenant_limit_exceeded(),
  'iam.registration_disabled': (m) => m.error_code_iam_registration_disabled(),
  'iam.member_not_found': (m) => m.error_code_iam_member_not_found(),
  'iam.otp_challenge_not_found': (m) => m.error_code_iam_otp_challenge_not_found(),
  'iam.session_not_found': (m) => m.error_code_iam_session_not_found(),
  'iam.tenant_invitation_not_found': (m) => m.error_code_iam_tenant_invitation_not_found(),
  'iam.tenant_invitation_already_pending': (m) => m.error_code_iam_tenant_invitation_already_pending(),
  'iam.tenant_invitation_not_pending': (m) => m.error_code_iam_tenant_invitation_not_pending(),
  'iam.key_not_found': (m) => m.error_code_iam_key_not_found(),
  'iam.key_not_rotatable': (m) => m.error_code_iam_key_not_rotatable(),
  'iam.otp_invalid': (m) => m.error_code_iam_otp_invalid(),
  'iam.admission_denied': (m) => m.error_code_iam_admission_denied(),
  'iam.rate_limiter_unavailable': (m) => m.error_code_iam_rate_limiter_unavailable(),
  'iam.tenant_forbidden': (m) => m.error_code_iam_tenant_forbidden(),
  'iam.last_owner': (m) => m.error_code_iam_last_owner(),
  'iam.user_inactive': (m) => m.error_code_iam_user_inactive(),
  'iam.single_tenant_mode': (m) => m.error_code_iam_single_tenant_mode(),
  'iam.auth_method_disabled': (m) => m.error_code_iam_auth_method_disabled(),
  'iam.signup_invitation_invalid': (m) => m.error_code_iam_signup_invitation_invalid(),
  'iam.tenant_invite_signup_disabled': (m) => m.error_code_iam_tenant_invite_signup_disabled(),
  'iam.weak_password': (m) => m.error_code_iam_weak_password(),
  'iam.invalid_credentials': (m) => m.error_code_iam_invalid_credentials(),
  'iam.initial_setup_already_done': (m) => m.error_code_iam_initial_setup_already_done(),
  'iam.step_up_required': (m) => m.error_code_iam_step_up_required(),
  'iam.email_change_invalid': (m) => m.error_code_iam_email_change_invalid(),
  'iam.email_unavailable': (m) => m.error_code_iam_email_unavailable(),
  'iam.email_delivery_unavailable': (m) => m.error_code_iam_email_delivery_unavailable(),
  'iam.tenant_restore_unavailable': (m) => m.error_code_iam_tenant_restore_unavailable(),
  'iam.tenant_invalid_state': (m) => m.error_code_iam_tenant_invalid_state(),
  'iam.tenant_no_active_owner': (m) => m.error_code_iam_tenant_no_active_owner(),
  'iam.user_invalid_state': (m) => m.error_code_iam_user_invalid_state(),
  'iam.sole_owner_must_transfer_or_delete_tenant': (m) => m.error_code_iam_sole_owner_must_transfer_or_delete_tenant(),
  'iam.passkey_cloned': (m) => m.error_code_iam_passkey_cloned(),
  'iam.passkey_invalid': (m) => m.error_code_iam_passkey_invalid(),
  [PASSKEY_NOT_FOUND_CODE]: (m) => m.error_code_iam_passkey_not_found(),
  'iam.passkey_already_registered': (m) => m.error_code_iam_passkey_already_registered(),
  'iam.passkey_limit_exceeded': (m) => m.error_code_iam_passkey_limit_exceeded(),
  'iam.totp_already_enabled': (m) => m.error_code_iam_totp_already_enabled(),
  'iam.totp_not_enabled': (m) => m.error_code_iam_totp_not_enabled(),
  'iam.mfa_invalid': (m) => m.error_code_iam_mfa_invalid(),
  'iam.signup_ticket_invalid': (m) => m.error_code_iam_signup_ticket_invalid(),
  'iam.legal_acceptance_required': (m) => m.error_code_iam_legal_acceptance_required(),
  'iam.anti_lockout': (m) => m.error_code_iam_anti_lockout(),
  'iam.avatar_upload_disabled': (m) => m.error_code_iam_avatar_upload_disabled(),
  'iam.avatar_invalid_image': (m) => m.error_code_iam_avatar_invalid_image(),
  'iam.avatar_too_large': (m) => m.error_code_iam_avatar_too_large(),
  'iam.avatar_not_found': (m) => m.error_code_iam_avatar_not_found(),
  'iam.oauth_unavailable': (m) => m.error_code_iam_oauth_unavailable(),
  'iam.oauth_invalid_state': (m) => m.error_code_iam_oauth_invalid_state(),
  'iam.oauth_invalid_identity': (m) => m.error_code_iam_oauth_invalid_identity(),
  'iam.oauth_email_unverified': (m) => m.error_code_iam_oauth_email_unverified(),
  'iam.oauth_already_linked': (m) => m.error_code_iam_oauth_already_linked(),
  'iam.oauth_link_required': (m) => m.error_code_iam_oauth_link_required(),
  'iam.oauth_identity_not_found': (m) => m.error_code_iam_oauth_identity_not_found(),
  'iam.oauth_canceled': (m) => m.error_code_iam_oauth_canceled(),
  [MFA_EXPIRED_CODE]: (m) => m.auth_mfaExpiredNotice(),
  'iam.device_code_conflict': (m) => m.error_code_iam_device_code_conflict(),
  'iam.device_expired_token': (m) => m.error_code_iam_device_expired_token(),
  'iam.device_slow_down': (m) => m.error_code_iam_device_slow_down(),
  'iam.device_authorization_pending': (m) => m.error_code_iam_device_authorization_pending(),
  'iam.device_access_denied': (m) => m.error_code_iam_device_access_denied(),
  'iam.device_already_consumed': (m) => m.error_code_iam_device_already_consumed(),
  'iam.device_not_pending': (m) => m.error_code_iam_device_not_pending(),
  'notifications.inbox_item_not_found': (m) => m.error_code_notifications_inbox_item_not_found(),
  'notifications.mandatory_category': (m) => m.error_code_notifications_mandatory_category(),
  'notifications.precondition_failed': (m) => m.error_code_notifications_precondition_failed(),
  [CAPTCHA_CHALLENGE_REQUIRED_CODE]: (m) => m.error_code_captcha_challenge_required(),
  [CAPTCHA_CHALLENGE_INVALID_CODE]: (m) => m.error_code_captcha_challenge_invalid(),
  [CAPTCHA_PROVIDER_UNAVAILABLE_CODE]: (m) => m.error_code_captcha_provider_unavailable(),
};

// Only RPC errors and chat receipts use these messages, not OAuth callback query parameters.
const CHAT_ERROR_CODE_GETTERS: Readonly<Record<string, MessageGetter>> = {
  'agentcore.session_not_found': (m) => m.error_code_agentcore_session_not_found(),
  'agentcore.session_already_exists': (m) => m.error_code_agentcore_session_already_exists(),
  'agentcore.clock_conflict': (m) => m.error_code_agentcore_clock_conflict(),
  'agentcore.request_limit': (m) => m.chat_turn_requestLimit(),
  'agentcore.tool_limit': (m) => m.chat_turn_toolLimit(),
  'agentcore.invalid_commit_index': (m) => m.error_code_agentcore_invalid_commit_index(),
  'agentcore.invalid_payload': (m) => m.error_code_agentcore_invalid_payload(),
  'agentcore.wakeup_enqueue_failed': (m) => m.error_code_agentcore_wakeup_enqueue_failed(),
  'llmrequests.provider_not_found': (m) => m.error_code_llmrequests_provider_not_found(),
  'llmrequests.provider_disabled': (m) => m.error_code_llmrequests_provider_disabled(),
  'llmrequests.provider_name_conflict': (m) => m.error_code_llmrequests_provider_name_conflict(),
  'llmrequests.missing_secret': (m) => m.error_code_llmrequests_missing_secret(),
  'llmrequests.encryption_unavailable': (m) => m.error_code_llmrequests_encryption_unavailable(),
  'llmrequests.upstream_failed': (m) => m.error_code_llmrequests_upstream_failed(),
  'llmrequests.continuation_expired': (m) => m.error_code_llmrequests_continuation_expired(),
  'llmrequests.context_window_exceeded': (m) => m.error_code_llmrequests_context_window_exceeded(),
  'llmrequests.auth_unsupported': (m) => m.error_code_llmrequests_auth_unsupported(),
  'llmrequests.transport_unsupported': (m) => m.error_code_llmrequests_transport_unsupported(),
  'llmrequests.continuation_unsupported': (m) => m.error_code_llmrequests_continuation_unsupported(),
  'llmrequests.store_unsupported': (m) => m.error_code_llmrequests_store_unsupported(),
  'llmrequests.consumer_aborted': (m) => m.error_code_llmrequests_consumer_aborted(),
};

export const resolveChatErrorCode: PortalErrorCodeResolver = (code, _err, locale) =>
  Object.hasOwn(CHAT_ERROR_CODE_GETTERS, code) ? CHAT_ERROR_CODE_GETTERS[code]?.(getMessages(locale)) : undefined;

function nonEmpty(value: string | null | undefined): string | undefined {
  if (!value) {
    return undefined;
  }
  const trimmed = value.trim();
  return trimmed.length > 0 ? trimmed : undefined;
}

function readParam(params: Readonly<Record<string, string>>, key: string): string | undefined {
  return nonEmpty(params[key]);
}

function camelToSnake(input: string): string {
  return input
    .replace(/([a-z0-9])([A-Z])/g, '$1_$2')
    .replace(/([A-Z]+)([A-Z][a-z])/g, '$1_$2')
    .toLowerCase();
}

function extractLeafField(rawField: string): string {
  const withoutIndex = rawField.replace(/\[\d+\]/g, '');
  const lastDot = withoutIndex.lastIndexOf('.');
  return lastDot >= 0 ? withoutIndex.slice(lastDot + 1) : withoutIndex;
}

function isAbortLikeError(error: unknown): boolean {
  if (typeof DOMException !== 'undefined' && error instanceof DOMException && error.name === 'AbortError') {
    return true;
  }
  return error instanceof Error && error.name === 'AbortError';
}

function isStructuredErrorInput(error: unknown): boolean {
  if (isApiError(error)) {
    return true;
  }
  if (error instanceof Error && isApiError(error.cause)) {
    return true;
  }
  if (error instanceof ConnectError) {
    return true;
  }
  if (error instanceof TypeError || isAbortLikeError(error)) {
    return true;
  }
  if (typeof error === 'object' && error !== null) {
    if (typeof Reflect.get(error, 'code') === 'string' || typeof Reflect.get(error, 'status') === 'number') {
      return true;
    }
  }
  return false;
}

export function resolveFieldLabel(
  rawField: string,
  fieldLabels?: Readonly<Record<string, string>>,
  locale: Locale = getActiveLocale(),
): string | null {
  const trimmed = rawField.trim();
  if (!trimmed) {
    return null;
  }

  const snake = camelToSnake(trimmed);
  const leaf = extractLeafField(trimmed);
  const snakeLeaf = camelToSnake(leaf);

  if (fieldLabels) {
    for (const candidate of [trimmed, snake, leaf, snakeLeaf]) {
      const explicit = nonEmpty(fieldLabels[candidate]);
      if (explicit) {
        return explicit;
      }
    }
  }

  const m = getMessages(locale);
  for (const candidate of [trimmed, snake, leaf, snakeLeaf]) {
    const getter = GENERIC_FIELD_LABEL_GETTERS[candidate];
    if (getter) {
      return getter(m);
    }
  }

  return null;
}

function resolveTargetLabel(
  rawTarget: string,
  fieldLabels: Readonly<Record<string, string>> | undefined,
  locale: Locale,
): string {
  return resolveFieldLabel(rawTarget, fieldLabels, locale) ?? rawTarget;
}

/**
 * Translates a structured FieldViolation into a localized reason using only machine-readable
 * violation code and safe constraint params. Raw backend English violation.description is never exposed.
 */
export function formatViolationReason(
  violation: FieldViolation,
  options?: { readonly locale?: Locale; readonly fieldLabels?: Readonly<Record<string, string>> },
): string {
  const locale = options?.locale ?? getActiveLocale();
  const m = getMessages(locale);
  const params = violation.params;
  const fieldLabels = options?.fieldLabels;

  switch (violation.code) {
    case 'required':
      return m.error_violation_required();
    case 'invalid_format': {
      const expected = readParam(params, 'expected');
      return expected ? m.error_violation_invalid_format_expected({ expected }) : m.error_violation_invalid_format();
    }
    case 'invalid_type': {
      const expected = readParam(params, 'expected');
      return expected ? m.error_violation_invalid_type_expected({ expected }) : m.error_violation_invalid_type();
    }
    case 'invalid_syntax':
      return m.error_violation_invalid_syntax();
    case 'invalid_enum': {
      const allowed = readParam(params, 'allowed');
      return allowed ? m.error_violation_invalid_enum_allowed({ allowed }) : m.error_violation_invalid_enum();
    }
    case 'invalid_characters':
      return m.error_violation_invalid_characters();
    case 'min_length': {
      const min = readParam(params, 'min');
      return min ? m.error_violation_min_length_min({ min }) : m.error_violation_min_length();
    }
    case 'max_length': {
      const maxBytes = readParam(params, 'max_bytes');
      if (maxBytes) {
        return m.error_violation_max_length_bytes({ max_bytes: maxBytes });
      }
      const max = readParam(params, 'max');
      return max ? m.error_violation_max_length_max({ max }) : m.error_violation_max_length();
    }
    case 'out_of_range': {
      const minSeconds = readParam(params, 'min_seconds');
      const maxSeconds = readParam(params, 'max_seconds');
      if (minSeconds && maxSeconds) {
        return m.error_violation_out_of_range_seconds({ min_seconds: minSeconds, max_seconds: maxSeconds });
      }
      if (maxSeconds) {
        return m.error_violation_out_of_range_max_seconds({ max_seconds: maxSeconds });
      }
      if (minSeconds) {
        return m.error_violation_out_of_range_min_seconds({ min_seconds: minSeconds });
      }
      const min = readParam(params, 'min');
      const max = readParam(params, 'max');
      if (min && max) {
        return m.error_violation_out_of_range_bounds({ min, max });
      }
      if (min) {
        return m.error_violation_min_value_min({ min });
      }
      if (max) {
        return m.error_violation_max_value_max({ max });
      }
      return m.error_violation_out_of_range();
    }
    case 'min_value': {
      const minSeconds = readParam(params, 'min_seconds');
      if (minSeconds) {
        return m.error_violation_min_value_min_seconds({ min_seconds: minSeconds });
      }
      const min = readParam(params, 'min');
      return min ? m.error_violation_min_value_min({ min }) : m.error_violation_min_value();
    }
    case 'max_value': {
      const maxBytes = readParam(params, 'max_bytes');
      if (maxBytes) {
        return m.error_violation_max_value_max_bytes({ max_bytes: maxBytes });
      }
      const maxSeconds = readParam(params, 'max_seconds');
      if (maxSeconds) {
        return m.error_violation_max_value_max_seconds({ max_seconds: maxSeconds });
      }
      const max = readParam(params, 'max');
      return max ? m.error_violation_max_value_max({ max }) : m.error_violation_max_value();
    }
    case 'min_items': {
      const min = readParam(params, 'min');
      return min ? m.error_violation_min_items_min({ min }) : m.error_violation_min_items();
    }
    case 'max_items': {
      const max = readParam(params, 'max');
      return max ? m.error_violation_max_items_max({ max }) : m.error_violation_max_items();
    }
    case 'max_depth': {
      const max = readParam(params, 'max');
      return max ? m.error_violation_max_depth_max({ max }) : m.error_violation_max_depth();
    }
    case 'duplicate':
      return m.error_violation_duplicate();
    case 'conflict': {
      const target = readParam(params, 'target');
      return target
        ? m.error_violation_conflict_target({ target: resolveTargetLabel(target, fieldLabels, locale) })
        : m.error_violation_conflict();
    }
    case 'must_be_after': {
      const target = readParam(params, 'target');
      return target
        ? m.error_violation_must_be_after_target({ target: resolveTargetLabel(target, fieldLabels, locale) })
        : m.error_violation_must_be_after();
    }
    case 'must_be_before': {
      const target = readParam(params, 'target');
      return target
        ? m.error_violation_must_be_before_target({ target: resolveTargetLabel(target, fieldLabels, locale) })
        : m.error_violation_must_be_before();
    }
    case 'invalid_reference':
      return m.error_violation_invalid_reference();
    case 'not_allowed': {
      const allowed = readParam(params, 'allowed');
      if (allowed) {
        return m.error_violation_not_allowed_allowed({ allowed });
      }
      const supported = readParam(params, 'supported');
      if (supported) {
        return m.error_violation_not_allowed_supported({ supported });
      }
      return m.error_violation_not_allowed();
    }
    case 'unknown_field':
      return m.error_violation_unknown_field();
    case 'mismatch': {
      const target = readParam(params, 'target');
      return target
        ? m.error_violation_mismatch_target({ target: resolveTargetLabel(target, fieldLabels, locale) })
        : m.error_violation_mismatch();
    }
    case 'immutable':
      return m.error_violation_immutable();
    case 'throttled': {
      const windowSeconds = readParam(params, 'window_seconds');
      return windowSeconds
        ? m.error_violation_throttled_window({ window_seconds: windowSeconds })
        : m.error_violation_throttled();
    }
    default:
      return m.error_violation_fallback();
  }
}

function describeViolation(
  violation: FieldViolation,
  locale: Locale,
  m: PortalMessages,
  fieldLabels?: Readonly<Record<string, string>>,
): DescribedFieldViolation {
  const label = resolveFieldLabel(violation.field, fieldLabels, locale);
  const reason = formatViolationReason(violation, { locale, fieldLabels });
  const formatted = label ? m.error_fieldSummary({ field: label, reason }) : reason;
  return {
    field: violation.field,
    code: violation.code,
    label,
    reason,
    formatted,
    raw: violation,
  };
}

function resolveKindMessage(kind: ApiErrorKind, m: PortalMessages, retryAfterSeconds: number | null): string {
  switch (kind) {
    case 'internal':
      return m.error_kind_internal();
    case 'invalid_input':
      return m.error_kind_invalid_input();
    case 'unauthenticated':
      return m.error_kind_unauthenticated();
    case 'permission_denied':
      return m.error_kind_permission_denied();
    case 'not_found':
      return m.error_kind_not_found();
    case 'conflict':
      return m.error_kind_conflict();
    case 'failed_precondition':
      return m.error_kind_failed_precondition();
    case 'rate_limited':
      return retryAfterSeconds !== null && retryAfterSeconds > 0
        ? m.error_kind_rate_limited_retry({ seconds: String(retryAfterSeconds) })
        : m.error_kind_rate_limited();
    case 'resource_exhausted':
      return m.error_kind_resource_exhausted();
    case 'soft_locked':
      return m.error_kind_soft_locked();
    case 'dependency':
      return m.error_kind_dependency();
    case 'canceled':
      return m.error_kind_canceled();
    case 'timeout':
      return m.error_kind_timeout();
    case 'network':
      return m.error_kind_network();
    default:
      return m.error_kind_internal();
  }
}

interface ResolvedCodeResult {
  readonly message: string | undefined;
  readonly specific: boolean;
}

function resolveCodeMessage(
  apiErr: MemohApiError,
  locale: Locale,
  m: PortalMessages,
  retryAfterSeconds: number | null,
  resolveErrorCode?: PortalErrorCodeResolver,
  additionalGetter?: MessageGetter,
): ResolvedCodeResult {
  const custom = nonEmpty(resolveErrorCode?.(apiErr.code, apiErr, locale));
  if (custom) {
    return { message: custom, specific: true };
  }

  if (apiErr.code.endsWith('.store_failed')) {
    return { message: m.error_kind_internal(), specific: true };
  }

  if (RATE_LIMITED_CODES.has(apiErr.code)) {
    const rateMsg =
      retryAfterSeconds !== null && retryAfterSeconds > 0
        ? m.error_kind_rate_limited_retry({ seconds: String(retryAfterSeconds) })
        : m.error_kind_rate_limited();
    return { message: rateMsg, specific: true };
  }

  if (GENERIC_INPUT_CODES.has(apiErr.code)) {
    return { message: m.error_kind_invalid_input(), specific: false };
  }

  const getter = OSS_ERROR_CODE_GETTERS[apiErr.code] ?? additionalGetter;
  if (getter) {
    return { message: getter(m), specific: true };
  }

  return { message: undefined, specific: false };
}

function appendReferenceId(
  text: string,
  requestId: string | null,
  showReferenceId: boolean,
  m: PortalMessages,
): string {
  if (!showReferenceId || !requestId) {
    return text;
  }
  return `${text}${m.error_referenceIdSuffix({ id: requestId })}`;
}

function describeInternal(
  error: unknown,
  options?: PortalErrorFormatOptions,
): { readonly described: DescribedPortalError; readonly hasSpecificCode: boolean } {
  const locale = options?.locale ?? getActiveLocale();
  const m = getMessages(locale);

  if (isUserCanceledError(error)) {
    return {
      hasSpecificCode: false,
      described: {
        title: m.error_kind_canceled(),
        violations: [],
        requestId: null,
        showReferenceId: false,
        isInvalidPageToken: false,
        isUserCanceled: true,
        isRateLimited: false,
        retryAfterSeconds: null,
        apiError: null,
      },
    };
  }

  if (isWebAuthnCeremonyError(error)) {
    return {
      hasSpecificCode: true,
      described: {
        title: WEBAUTHN_FAILURE_MESSAGE_GETTERS[error.reason](m),
        violations: [],
        requestId: null,
        showReferenceId: false,
        isInvalidPageToken: false,
        isUserCanceled: false,
        isRateLimited: false,
        retryAfterSeconds: null,
        apiError: null,
      },
    };
  }

  const clientErrorName =
    typeof error === 'object' && error !== null ? (Reflect.get(error, 'name') as unknown) : undefined;
  if (clientErrorName === 'CaptchaLoadError') {
    return {
      hasSpecificCode: true,
      described: {
        title: m.error_code_captcha_provider_unavailable(),
        violations: [],
        requestId: null,
        showReferenceId: false,
        isInvalidPageToken: false,
        isUserCanceled: false,
        isRateLimited: false,
        retryAfterSeconds: null,
        apiError: null,
      },
    };
  }
  if (clientErrorName === 'CaptchaExecutionError') {
    return {
      hasSpecificCode: true,
      described: {
        title: m.error_code_captcha_challenge_invalid(),
        violations: [],
        requestId: null,
        showReferenceId: false,
        isInvalidPageToken: false,
        isUserCanceled: false,
        isRateLimited: false,
        retryAfterSeconds: null,
        apiError: null,
      },
    };
  }

  if (error === null || error === undefined) {
    return {
      hasSpecificCode: false,
      described: {
        title: nonEmpty(options?.fallback) ?? m.common_unknownError(),
        violations: [],
        requestId: null,
        showReferenceId: false,
        isInvalidPageToken: false,
        isUserCanceled: false,
        isRateLimited: false,
        retryAfterSeconds: null,
        apiError: null,
      },
    };
  }

  const structured = isStructuredErrorInput(error);
  if (!structured) {
    return {
      hasSpecificCode: false,
      described: {
        title: nonEmpty(options?.fallback) ?? m.error_kind_internal(),
        violations: [],
        requestId: null,
        showReferenceId: false,
        isInvalidPageToken: false,
        isUserCanceled: false,
        isRateLimited: false,
        retryAfterSeconds: null,
        apiError: null,
      },
    };
  }

  const apiErr = parseApiError(error);
  const retryAfterSeconds =
    apiErr.retryAfterMs !== null && apiErr.retryAfterMs > 0 ? Math.max(1, Math.ceil(apiErr.retryAfterMs / 1000)) : null;

  const violations = apiErr.fieldViolations.map((violation) =>
    describeViolation(violation, locale, m, options?.fieldLabels),
  );

  const codeResult = resolveCodeMessage(
    apiErr,
    locale,
    m,
    retryAfterSeconds,
    options?.resolveErrorCode,
    CHAT_ERROR_CODE_GETTERS[apiErr.code],
  );
  const title = codeResult.message ?? resolveKindMessage(apiErr.kind, m, retryAfterSeconds);
  const requestId = nonEmpty(apiErr.requestId) ?? null;
  const showReferenceId = Boolean(
    requestId &&
    (apiErr.status >= 500 ||
      apiErr.kind === 'internal' ||
      apiErr.kind === 'dependency' ||
      apiErr.kind === 'timeout' ||
      options?.alwaysShowReferenceId === true),
  );

  return {
    hasSpecificCode: codeResult.specific,
    described: {
      title,
      violations,
      requestId,
      showReferenceId,
      isInvalidPageToken: isInvalidPageTokenError(apiErr),
      isUserCanceled: false,
      isRateLimited: apiErr.kind === 'rate_limited' || RATE_LIMITED_CODES.has(apiErr.code),
      retryAfterSeconds,
      apiError: apiErr,
    },
  };
}

/**
 * Produces a rich localized error description without ever leaking raw backend English
 * error.message, violation.description, or arbitrary thrown JS Error messages.
 */
export function describePortalError(error: unknown, options?: PortalErrorFormatOptions): DescribedPortalError {
  return describeInternal(error, options).described;
}

/**
 * Formats an error into a localized user-facing message, appending a localized Reference ID
 * suffix only when the error crosses the reference-ID disclosure threshold (5xx, internal,
 * dependency, timeout, or explicit alwaysShowReferenceId).
 */
export function formatErrorMessage(
  error: unknown,
  fallback?: string,
  options?: Omit<PortalErrorFormatOptions, 'fallback'>,
): string {
  const locale = options?.locale ?? getActiveLocale();
  const m = getMessages(locale);
  const { described, hasSpecificCode } = describeInternal(error, { ...options, fallback });

  const baseText =
    !hasSpecificCode && described.violations.length > 0
      ? (described.violations[0]?.formatted ?? described.title)
      : described.title;

  return appendReferenceId(baseText, described.requestId, described.showReferenceId, m);
}

/**
 * Structurally typed react-hook-form error binding helper.
 * Maps backend FieldViolations onto matching form controls (focusing the first invalid control)
 * and returns a non-null summary only when unmatched violations or non-field errors remain.
 */
export function applyFormApiError<K extends string = string>(
  error: unknown,
  options: ApplyFormApiErrorOptions<K>,
): ApplyFormApiErrorResult {
  const locale = options.locale ?? getActiveLocale();
  const m = getMessages(locale);
  const { described, hasSpecificCode } = describeInternal(error, options);

  if (described.isUserCanceled) {
    return {
      applied: false,
      summary: null,
      unmatchedViolations: [],
      requestId: null,
      showReferenceId: false,
      described,
    };
  }

  const partitioned = partitionFieldViolations<K>(error, {
    fields: options.fields,
    aliases: options.aliases,
  });

  const seenKeys = new Set<K>();
  let isFirst = true;

  for (const match of partitioned.matched) {
    if (seenKeys.has(match.key)) {
      continue;
    }
    seenKeys.add(match.key);

    const group = partitioned.byField[match.key] ?? [match];
    const parts: string[] = [];
    for (const entry of group) {
      const reason = formatViolationReason(entry.violation, {
        locale,
        fieldLabels: options.fieldLabels,
      });
      const text = entry.exact
        ? reason
        : (() => {
            const label = resolveFieldLabel(entry.violation.field, options.fieldLabels, locale);
            return label ? m.error_fieldSummary({ field: label, reason }) : reason;
          })();
      if (!parts.includes(text)) {
        parts.push(text);
      }
    }

    const message = parts.join(' ');
    options.setError(match.key, { type: 'server', message }, { shouldFocus: isFirst });
    isFirst = false;
  }

  const unmatchedViolations = partitioned.unmatched.map((violation) =>
    describeViolation(violation, locale, m, options.fieldLabels),
  );

  let summary: string | null = null;
  if (partitioned.allMatched) {
    summary = null;
  } else if (unmatchedViolations.length > 0) {
    const firstUnmatched = unmatchedViolations[0]?.formatted ?? described.title;
    summary = appendReferenceId(firstUnmatched, described.requestId, described.showReferenceId, m);
  } else {
    const baseText =
      !hasSpecificCode && described.violations.length > 0
        ? (described.violations[0]?.formatted ?? described.title)
        : described.title;
    summary = appendReferenceId(baseText, described.requestId, described.showReferenceId, m);
  }

  return {
    applied: partitioned.matched.length > 0,
    summary,
    unmatchedViolations,
    requestId: described.requestId,
    showReferenceId: described.showReferenceId,
    described,
  };
}

/**
 * Localizes a bare error code carried outside an RPC response (for example an OAuth callback `?error=` query
 * parameter). Unknown or host-only codes resolve through the host resolver, then fall back to `fallback`.
 */
export function formatErrorCodeMessage(
  code: string,
  fallback?: string,
  options?: Omit<PortalErrorFormatOptions, 'fallback'>,
): string {
  const trimmed = code.trim();
  const locale = options?.locale ?? getActiveLocale();
  const m = getMessages(locale);
  if (!trimmed) {
    return nonEmpty(fallback) ?? m.common_unknownError();
  }
  const synthetic = new MemohApiError({
    code: trimmed,
    kind: 'failed_precondition',
    status: 400,
    message: '',
    retryable: false,
    retryAfterMs: null,
    requestId: null,
    traceId: null,
    fieldViolations: [],
    metadata: {},
    cause: undefined,
  });
  const resolved = resolveCodeMessage(synthetic, locale, m, null, options?.resolveErrorCode);
  if (resolved.specific && resolved.message) {
    return resolved.message;
  }
  return nonEmpty(fallback) ?? m.common_unknownError();
}

/**
 * Codes the server returns with an unauthenticated kind when a submitted credential or proof is wrong
 * (password, email OTP, email change code, MFA code, passkey assertion). They describe the proof, not the session.
 */
const CREDENTIAL_PROOF_CODES: ReadonlySet<string> = new Set([
  'iam.invalid_credentials',
  'iam.otp_invalid',
  'iam.email_change_invalid',
  'iam.mfa_invalid',
  'iam.passkey_invalid',
]);

/**
 * True when the current session is missing, expired, or revoked. Rejected credential proofs submitted inside
 * an authenticated session (for example a wrong current password or Step-Up code) are not session expiry.
 */
export function isUnauthenticatedError(error: unknown): boolean {
  const parsed = parseApiError(error);
  return parsed.kind === 'unauthenticated' && !CREDENTIAL_PROOF_CODES.has(parsed.code);
}

export function isStepUpRequiredError(error: unknown): boolean {
  return isApiErrorCode(error, STEP_UP_REQUIRED_CODE);
}

export function isSignupTicketInvalidError(error: unknown): boolean {
  return isApiErrorCode(error, SIGNUP_TICKET_INVALID_CODE);
}

export function isLegalAcceptanceRequiredError(error: unknown): boolean {
  return isApiErrorCode(error, LEGAL_ACCEPTANCE_REQUIRED_CODE);
}

export function isEmailTakenError(error: unknown): boolean {
  const parsed = parseApiError(error);
  return parsed.code === EMAIL_TAKEN_CODE || parsed.kind === 'conflict';
}

export function isHandleTakenError(error: unknown): boolean {
  return isApiErrorCode(error, HANDLE_TAKEN_CODE);
}

export function isHandleReservedError(error: unknown): boolean {
  return isApiErrorCode(error, HANDLE_RESERVED_CODE);
}

export function isTenantSlugTakenError(error: unknown): boolean {
  return isApiErrorCode(error, TENANT_SLUG_TAKEN_CODE);
}

export function isTenantAccessRevokedError(error: unknown): boolean {
  const parsed = parseApiError(error);
  return (
    parsed.code === 'auth.tenant_required' ||
    parsed.code === 'iam.tenant_not_found' ||
    parsed.code === 'iam.tenant_forbidden'
  );
}

export function isSignupAdmissionError(error: unknown): boolean {
  const parsed = parseApiError(error);
  return SIGNUP_ADMISSION_CODES.has(parsed.code);
}

export function isTransientLoadError(error: unknown): boolean {
  const parsed = parseApiError(error);
  return (
    parsed.kind === 'network' || parsed.kind === 'timeout' || parsed.kind === 'dependency' || parsed.kind === 'internal'
  );
}

export function isCaptchaProviderUnavailableError(error: unknown): boolean {
  return isApiErrorCode(error, CAPTCHA_PROVIDER_UNAVAILABLE_CODE);
}
