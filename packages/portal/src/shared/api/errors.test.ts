import { Code } from '@connectrpc/connect';
import {
  COMMON_ERROR_CODES,
  ConnectError,
  MemohApiError,
  VIOLATION_CODES,
  type ApiErrorKind,
  type FieldViolation,
} from '@memoh/api-sdk';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { getMessages, setActiveLocale, type Locale } from '#shared/i18n';
import {
  CAPTCHA_CHALLENGE_INVALID_CODE,
  CAPTCHA_CHALLENGE_REQUIRED_CODE,
  CAPTCHA_PROVIDER_UNAVAILABLE_CODE,
  CaptchaCanceledError,
  HANDLE_RESERVED_CODE,
  HANDLE_TAKEN_CODE,
  REGISTRATION_DISABLED_CODE,
  SIGNUP_TICKET_INVALID_CODE,
  STEP_UP_REQUIRED_CODE,
  StepUpCanceledError,
  TENANT_INVITATION_NOT_FOUND_CODE,
  applyFormApiError,
  describePortalError,
  formatErrorCodeMessage,
  formatErrorMessage,
  formatViolationReason,
  isCaptchaCanceledError,
  isCaptchaProviderUnavailableError,
  isHandleReservedError,
  isHandleTakenError,
  isSignupAdmissionError,
  isSignupTicketInvalidError,
  isStepUpCanceledError,
  isStepUpRequiredError,
  isTenantAccessRevokedError,
  isUnauthenticatedError,
  isUserCanceledError,
  isWebAuthnCanceledError,
  resolveChatErrorCode,
  resolveFieldLabel,
} from './errors';
import { CaptchaExecutionError, CaptchaLoadError } from '#shared/captcha';
import { WebAuthnCanceledError, WebAuthnCeremonyError } from '#shared/lib/webauthnErrors';

const ALL_KINDS: readonly ApiErrorKind[] = [
  'internal',
  'invalid_input',
  'unauthenticated',
  'permission_denied',
  'not_found',
  'conflict',
  'failed_precondition',
  'rate_limited',
  'resource_exhausted',
  'soft_locked',
  'dependency',
  'canceled',
  'timeout',
  'network',
];

const ALL_LOCALES: readonly Locale[] = ['en-US', 'zh-CN', 'ja-JP'];

function hostQuotaResolver(code: string, _err: MemohApiError, locale: Locale): string | undefined {
  if (code !== 'tenant.quota_paused') return undefined;
  if (locale === 'zh-CN') return '[zh-CN] custom quota paused';
  if (locale === 'ja-JP') return '[ja-JP] custom quota paused';
  return 'Tenant quota is paused.';
}

function makeApiError(overrides: Partial<ConstructorParameters<typeof MemohApiError>[0]> = {}): MemohApiError {
  return new MemohApiError({
    code: 'internal_error',
    kind: 'internal',
    status: 500,
    message: 'RAW_BACKEND_ENGLISH_MESSAGE_MUST_NEVER_LEAK',
    retryable: false,
    retryAfterMs: null,
    requestId: null,
    traceId: null,
    fieldViolations: [],
    metadata: {},
    cause: undefined,
    ...overrides,
  });
}

describe('Portal multi-locale error catalog and formatter', () => {
  afterEach(() => {
    setActiveLocale('en-US');
  });

  it('localizes all 14 ApiErrorKind values across en-US, zh-CN, and ja-JP without leaking raw backend English', () => {
    for (const kind of ALL_KINDS) {
      const err = makeApiError({
        code: `unknown.unmapped_${kind}`,
        kind,
        status: kind === 'internal' ? 500 : 400,
        message: 'RAW_ENGLISH_SENTINEL_NEVER_SHOW',
      });

      const en = describePortalError(err, { locale: 'en-US' });
      const zh = describePortalError(err, { locale: 'zh-CN' });
      const ja = describePortalError(err, { locale: 'ja-JP' });

      for (const described of [en, zh, ja]) {
        expect(described.title.trim().length, `kind=${kind}`).toBeGreaterThan(0);
        expect(described.title, `kind=${kind}`).not.toContain('RAW_ENGLISH_SENTINEL_NEVER_SHOW');
      }

      expect(/[\u4e00-\u9fff]/.test(zh.title), `zh-CN kind=${kind}`).toBe(true);
      expect(/[\u3040-\u30ff\u4e00-\u9fff]/.test(ja.title), `ja-JP kind=${kind}`).toBe(true);
      expect(zh.title, `zh-CN differs from en-US for kind=${kind}`).not.toBe(en.title);
      expect(ja.title, `ja-JP differs from en-US for kind=${kind}`).not.toBe(en.title);
    }
  });

  it.each(['agentcore.invalid_input', 'llmrequests.invalid_input'])('uses the actual error kind for %s', (code) => {
    const m = getMessages();
    const precondition = makeApiError({ code, kind: 'failed_precondition', status: 409 });
    const invalid = makeApiError({ code, kind: 'invalid_input', status: 400 });
    expect(formatErrorMessage(precondition)).toBe(m.error_kind_failed_precondition());
    expect(formatErrorMessage(invalid)).toBe(m.error_kind_invalid_input());
  });

  it('interpolates retryAfterMs seconds for rate_limited errors across all 3 locales', () => {
    const err = makeApiError({
      code: 'iam.rate_limited',
      kind: 'rate_limited',
      status: 429,
      retryable: true,
      retryAfterMs: 12_200,
    });

    for (const locale of ALL_LOCALES) {
      const described = describePortalError(err, { locale });
      expect(described.isRateLimited).toBe(true);
      expect(described.retryAfterSeconds).toBe(13);
      expect(described.title).toContain('13');
      expect(described.title).not.toContain('RAW_BACKEND_ENGLISH_MESSAGE');
    }
  });

  it('localizes all 24 standard ViolationCode values with safe param interpolation and zero English description leakage', () => {
    const paramSamples: Readonly<Partial<Record<(typeof VIOLATION_CODES)[number], Readonly<Record<string, string>>>>> =
      {
        invalid_format: { expected: 'RFC 3339' },
        invalid_type: { expected: 'integer' },
        invalid_enum: { allowed: 'ADMIN, MEMBER' },
        min_length: { min: '8' },
        max_length: { max: '120' },
        out_of_range: { min: '10', max: '500' },
        min_value: { min: '1' },
        max_value: { max: '200' },
        min_items: { min: '2' },
        max_items: { max: '10' },
        max_depth: { max: '6' },
        conflict: { target: 'slug' },
        must_be_after: { target: 'from' },
        must_be_before: { target: 'to' },
        not_allowed: { allowed: 'live, test' },
        mismatch: { target: 'password' },
        throttled: { window_seconds: '45' },
      };

    for (const code of VIOLATION_CODES) {
      const plainViolation: FieldViolation = {
        field: 'amount',
        code,
        description: 'RAW_VIOLATION_DESCRIPTION_SENTINEL',
        params: {},
      };
      const paramViolation: FieldViolation = {
        field: 'amount',
        code,
        description: 'RAW_VIOLATION_DESCRIPTION_SENTINEL',
        params: paramSamples[code] ?? {},
      };

      for (const locale of ALL_LOCALES) {
        const plainText = formatViolationReason(plainViolation, { locale });
        const paramText = formatViolationReason(paramViolation, { locale });

        expect(plainText.trim().length, `plain ${locale} ${code}`).toBeGreaterThan(0);
        expect(paramText.trim().length, `param ${locale} ${code}`).toBeGreaterThan(0);
        expect(plainText).not.toContain('RAW_VIOLATION_DESCRIPTION_SENTINEL');
        expect(paramText).not.toContain('RAW_VIOLATION_DESCRIPTION_SENTINEL');
        // Never assume USD or any hardcoded currency on numeric bounds.
        expect(paramText).not.toMatch(/\bUSD\b|\$/);
      }

      expect(
        /[\u4e00-\u9fff]/.test(formatViolationReason(plainViolation, { locale: 'zh-CN' })),
        `zh-CN plain ${code}`,
      ).toBe(true);
      expect(
        /[\u4e00-\u9fff]/.test(formatViolationReason(paramViolation, { locale: 'zh-CN' })),
        `zh-CN param ${code}`,
      ).toBe(true);
      expect(
        /[\u3040-\u30ff\u4e00-\u9fff]/.test(formatViolationReason(plainViolation, { locale: 'ja-JP' })),
        `ja-JP plain ${code}`,
      ).toBe(true);
      expect(
        /[\u3040-\u30ff\u4e00-\u9fff]/.test(formatViolationReason(paramViolation, { locale: 'ja-JP' })),
        `ja-JP param ${code}`,
      ).toBe(true);
    }

    // Verify byte/second/supported parameter variants explicitly.
    expect(
      formatViolationReason(
        { field: 'name', code: 'max_length', description: 'raw', params: { max_bytes: '128' } },
        { locale: 'en-US' },
      ),
    ).toContain('128');
    expect(
      formatViolationReason(
        { field: 'ttl', code: 'out_of_range', description: 'raw', params: { min_seconds: '60', max_seconds: '3600' } },
        { locale: 'en-US' },
      ),
    ).toContain('3600');
    expect(
      formatViolationReason(
        { field: 'locale', code: 'not_allowed', description: 'raw', params: { supported: 'en-US, zh-CN' } },
        { locale: 'en-US' },
      ),
    ).toContain('en-US, zh-CN');
  });

  it('localizes OSS domain codes and maps internal *.store_failed codes to the generic 5xx message', () => {
    const ossCodes = [
      COMMON_ERROR_CODES.invalidPageToken,
      'http.csrf_rejected',
      'http.payload_too_large',
      'auth.tenant_suspended',
      'iam.email_taken',
      'iam.tenant_slug_taken',
      'iam.invalid_credentials',
      'iam.weak_password',
      'iam.last_owner',
      'iam.anti_lockout',
      'iam.avatar_upload_disabled',
      'iam.avatar_invalid_image',
      'iam.avatar_too_large',
      'iam.avatar_not_found',
      'iam.oauth_link_required',
      'iam.device_expired_token',
      'notifications.inbox_item_not_found',
      'notifications.mandatory_category',
    ];

    for (const code of ossCodes) {
      const err = makeApiError({ code, kind: 'conflict', status: 409 });
      for (const locale of ALL_LOCALES) {
        const msg = formatErrorMessage(err, undefined, { locale });
        expect(msg.trim().length, `${locale} ${code}`).toBeGreaterThan(0);
        expect(msg).not.toContain('RAW_BACKEND_ENGLISH_MESSAGE');
      }
    }

    for (const storeCode of ['iam.store_failed', 'notifications.store_failed', 'other.store_failed']) {
      const err = makeApiError({ code: storeCode, kind: 'internal', status: 500, requestId: 'req_db_1' });
      for (const locale of ALL_LOCALES) {
        const m = getMessages(locale);
        const described = describePortalError(err, { locale });
        expect(described.title).toBe(m.error_kind_internal());
        expect(described.showReferenceId).toBe(true);
      }
    }
  });

  it('never leaks raw thrown JavaScript Error messages', () => {
    const rawErr = new Error('INTERNAL_SQL_CONNECTION_REFUSED');
    for (const locale of ALL_LOCALES) {
      const formatted = formatErrorMessage(rawErr, undefined, { locale });
      expect(formatted).not.toContain('INTERNAL_SQL_CONNECTION_REFUSED');
      expect(formatted).toBe(getMessages(locale).error_kind_internal());
    }

    const withFallback = formatErrorMessage(rawErr, 'Custom contextual fallback', { locale: 'en-US' });
    expect(withFallback).toBe('Custom contextual fallback');
  });

  it('enforces the requestId disclosure threshold (5xx/internal/dependency/timeout/alwaysShowReferenceId only)', () => {
    const fourXx = makeApiError({
      code: 'iam.invalid_credentials',
      kind: 'unauthenticated',
      status: 401,
      requestId: 'req_401_hidden',
    });
    expect(describePortalError(fourXx, { locale: 'en-US' }).showReferenceId).toBe(false);
    expect(formatErrorMessage(fourXx, undefined, { locale: 'en-US' })).not.toContain('req_401_hidden');

    const forcedFourXx = describePortalError(fourXx, { locale: 'en-US', alwaysShowReferenceId: true });
    expect(forcedFourXx.showReferenceId).toBe(true);
    expect(formatErrorMessage(fourXx, undefined, { locale: 'en-US', alwaysShowReferenceId: true })).toContain(
      '(Ref: req_401_hidden)',
    );

    for (const kind of ['internal', 'dependency', 'timeout'] as const) {
      const serverErr = makeApiError({
        code: `srv.${kind}`,
        kind,
        status: kind === 'internal' ? 500 : kind === 'dependency' ? 503 : 504,
        requestId: 'req_5xx_visible',
      });
      expect(describePortalError(serverErr, { locale: 'en-US' }).showReferenceId).toBe(true);
      expect(formatErrorMessage(serverErr, undefined, { locale: 'en-US' })).toContain(
        getMessages('en-US').error_referenceIdSuffix({ id: 'req_5xx_visible' }),
      );
      expect(formatErrorMessage(serverErr, undefined, { locale: 'zh-CN' })).toContain(
        getMessages('zh-CN').error_referenceIdSuffix({ id: 'req_5xx_visible' }),
      );
      expect(formatErrorMessage(serverErr, undefined, { locale: 'ja-JP' })).toContain(
        getMessages('ja-JP').error_referenceIdSuffix({ id: 'req_5xx_visible' }),
      );
    }

    const fiveXxNoReqId = makeApiError({ kind: 'internal', status: 500, requestId: null });
    expect(describePortalError(fiveXxNoReqId).showReferenceId).toBe(false);
  });

  it('supports composable host resolveErrorCode overrides per locale', () => {
    const customErr = makeApiError({
      code: 'tenant.quota_paused',
      kind: 'failed_precondition',
      status: 409,
      message: 'raw host message',
    });

    expect(formatErrorMessage(customErr, undefined, { locale: 'en-US', resolveErrorCode: hostQuotaResolver })).toBe(
      'Tenant quota is paused.',
    );
    expect(formatErrorMessage(customErr, undefined, { locale: 'zh-CN', resolveErrorCode: hostQuotaResolver })).toBe(
      '[zh-CN] custom quota paused',
    );
    expect(formatErrorMessage(customErr, undefined, { locale: 'ja-JP', resolveErrorCode: hostQuotaResolver })).toBe(
      '[ja-JP] custom quota paused',
    );
  });

  it('binds exact, aliased, and parent-path field violations via applyFormApiError with single-focus and single error surface', () => {
    const setError =
      vi.fn<
        (
          name: 'displayName' | 'email' | 'items',
          err: { type?: string; message?: string },
          opts?: { shouldFocus: boolean },
        ) => void
      >();

    const allMatchedErr = makeApiError({
      code: 'iam.invalid_input',
      kind: 'invalid_input',
      status: 400,
      fieldViolations: [
        { field: 'display_name', code: 'max_length', description: 'raw max', params: { max: '120' } },
        { field: 'items[0].email', code: 'invalid_format', description: 'raw email', params: {} },
      ],
    });

    const result = applyFormApiError(allMatchedErr, {
      locale: 'en-US',
      fields: ['displayName', 'email', 'items'] as const,
      aliases: { display_name: 'displayName' },
      setError,
      fieldLabels: { email: 'Recipient email' },
    });

    expect(result.applied).toBe(true);
    expect(result.summary).toBeNull();
    expect(result.unmatchedViolations).toHaveLength(0);
    expect(setError).toHaveBeenNthCalledWith(
      1,
      'displayName',
      { type: 'server', message: 'Must be at most 120 characters.' },
      { shouldFocus: true },
    );
    expect(setError).toHaveBeenNthCalledWith(
      2,
      'items',
      { type: 'server', message: 'Recipient email: Invalid format.' },
      { shouldFocus: false },
    );

    // Partial match returns unmatched summary without duplicating matched controls.
    setError.mockClear();
    const partialErr = makeApiError({
      code: 'iam.invalid_input',
      kind: 'invalid_input',
      status: 400,
      fieldViolations: [
        { field: 'email', code: 'required', description: 'raw req', params: {} },
        { field: 'hidden_token', code: 'invalid_format', description: 'raw tok', params: {} },
      ],
    });

    const partial = applyFormApiError(partialErr, {
      locale: 'en-US',
      fields: ['displayName', 'email', 'items'] as const,
      setError,
    });
    expect(partial.applied).toBe(true);
    expect(partial.unmatchedViolations).toHaveLength(1);
    expect(partial.summary).toBe('Invalid format.');
    expect(partial.summary).not.toContain('hidden_token');
    expect(partial.summary).not.toContain('raw tok');

    // StepUpCanceledError returns cleanly without applying errors or summary.
    setError.mockClear();
    const canceled = applyFormApiError(new StepUpCanceledError(), {
      fields: ['email'] as const,
      setError,
    });
    expect(isStepUpCanceledError(new StepUpCanceledError())).toBe(true);
    expect(canceled.applied).toBe(false);
    expect(canceled.summary).toBeNull();
    expect(canceled.described.isUserCanceled).toBe(true);
    expect(setError).not.toHaveBeenCalled();
  });

  it('treats WebAuthn prompt dismissal as a silent cancel and localizes ceremony failures', () => {
    const canceled = new WebAuthnCanceledError();
    expect(isWebAuthnCanceledError(canceled)).toBe(true);
    expect(isUserCanceledError(canceled)).toBe(true);
    expect(isUserCanceledError(new StepUpCanceledError())).toBe(true);
    expect(isUserCanceledError(new Error('boom'))).toBe(false);

    const setError = vi.fn<(name: 'code', err: { type?: string; message?: string }) => void>();
    const applied = applyFormApiError(canceled, { fields: ['code'] as const, setError });
    expect(applied.summary).toBeNull();
    expect(setError).not.toHaveBeenCalled();

    for (const locale of ALL_LOCALES) {
      const m = getMessages(locale);
      expect(formatErrorMessage(new WebAuthnCeremonyError('already_registered'), 'fallback', { locale })).toBe(
        m.error_code_iam_passkey_already_registered(),
      );
      expect(formatErrorMessage(new WebAuthnCeremonyError('security'), 'fallback', { locale })).toBe(
        m.error_webauthn_security(),
      );
      expect(formatErrorMessage(new WebAuthnCeremonyError('unsupported'), 'fallback', { locale })).toBe(
        m.error_webauthn_unsupported(),
      );
    }
  });

  it('localizes chat codes for RPC errors and receipts but not OAuth callbacks', () => {
    for (const locale of ALL_LOCALES) {
      const m = getMessages(locale);
      const chat = { locale, resolveErrorCode: resolveChatErrorCode };
      for (const [code, message] of [
        ['agentcore.request_limit', m.chat_turn_requestLimit()],
        ['llmrequests.provider_disabled', m.error_code_llmrequests_provider_disabled()],
      ] as const) {
        expect(formatErrorCodeMessage(code, 'fallback', { locale })).toBe('fallback');
        expect(formatErrorCodeMessage(code, 'fallback', chat)).toBe(message);
        expect(formatErrorMessage(makeApiError({ code }), undefined, { locale })).toBe(message);
      }
    }
  });

  it('treats inherited keys as absent without reserving them in explicit maps', () => {
    for (const key of Object.getOwnPropertyNames(Object.prototype)) {
      expect(formatErrorCodeMessage(key)).toBe(formatErrorCodeMessage(''));
      expect(resolveFieldLabel(key, {})).toBeNull();
      expect(resolveFieldLabel(key, { [key]: key })).toBe(key);
    }
  });

  it('localizes bare query-string error codes with host resolvers and a safe fallback', () => {
    for (const locale of ALL_LOCALES) {
      const m = getMessages(locale);
      expect(formatErrorCodeMessage('iam.oauth_canceled', 'fallback', { locale })).toBe(
        m.error_code_iam_oauth_canceled(),
      );
      expect(formatErrorCodeMessage('iam.mfa_expired', 'fallback', { locale })).toBe(m.auth_mfaExpiredNotice());
      expect(formatErrorCodeMessage('vendor.unknown_code', 'fallback', { locale })).toBe('fallback');
      expect(formatErrorCodeMessage('  ', undefined, { locale })).toBe(m.common_unknownError());
      expect(
        formatErrorCodeMessage('tenant.quota_paused', 'fallback', { locale, resolveErrorCode: hostQuotaResolver }),
      ).toBe(hostQuotaResolver('tenant.quota_paused', makeApiError(), locale));
    }
  });

  it('treats only session-level unauthenticated errors as session expiry, not rejected credential proofs', () => {
    expect(
      isUnauthenticatedError(makeApiError({ code: 'auth.unauthenticated', kind: 'unauthenticated', status: 401 })),
    ).toBe(true);
    for (const code of [
      'iam.invalid_credentials',
      'iam.otp_invalid',
      'iam.email_change_invalid',
      'iam.mfa_invalid',
      'iam.passkey_invalid',
    ]) {
      expect(isUnauthenticatedError(makeApiError({ code, kind: 'unauthenticated', status: 401 }))).toBe(false);
    }
  });

  it('detects iam.step_up_required through ConnectError cause wrapping', () => {
    const inner = makeApiError({
      code: STEP_UP_REQUIRED_CODE,
      kind: 'permission_denied',
      status: 403,
    });
    const wrapped = new ConnectError('wrapped', Code.Unknown, undefined, undefined, inner);

    expect(isStepUpRequiredError(inner)).toBe(true);
    expect(isStepUpRequiredError(wrapped)).toBe(true);
    expect(isStepUpRequiredError(new Error('unrelated'))).toBe(false);
  });

  it('treats auth.tenant_required and tenant forbidden/not-found errors as revoked tenant access (excluding generic auth.forbidden)', () => {
    for (const code of ['auth.tenant_required', 'iam.tenant_not_found', 'iam.tenant_forbidden']) {
      expect(isTenantAccessRevokedError(makeApiError({ code, kind: 'permission_denied', status: 403 }))).toBe(true);
    }
    expect(
      isTenantAccessRevokedError(makeApiError({ code: 'auth.forbidden', kind: 'permission_denied', status: 403 })),
    ).toBe(false);
    expect(isTenantAccessRevokedError(makeApiError({ code: 'internal_error', kind: 'internal', status: 500 }))).toBe(
      false,
    );
  });

  it('localizes captcha error codes and client captcha errors across all 3 locales without raw leakage', () => {
    const captchaCodes = [
      CAPTCHA_CHALLENGE_REQUIRED_CODE,
      CAPTCHA_CHALLENGE_INVALID_CODE,
      CAPTCHA_PROVIDER_UNAVAILABLE_CODE,
    ];

    for (const code of captchaCodes) {
      const err = makeApiError({
        code,
        kind: code === CAPTCHA_PROVIDER_UNAVAILABLE_CODE ? 'dependency' : 'failed_precondition',
        status: code === CAPTCHA_PROVIDER_UNAVAILABLE_CODE ? 503 : 400,
        message: 'RAW_CAPTCHA_BACKEND_MESSAGE',
      });
      const en = describePortalError(err, { locale: 'en-US' });
      const zh = describePortalError(err, { locale: 'zh-CN' });
      const ja = describePortalError(err, { locale: 'ja-JP' });

      for (const described of [en, zh, ja]) {
        expect(described.title.trim().length).toBeGreaterThan(0);
        expect(described.title).not.toContain('RAW_CAPTCHA_BACKEND_MESSAGE');
      }
      expect(/[\u4e00-\u9fff]/.test(zh.title)).toBe(true);
      expect(/[\u3040-\u30ff\u4e00-\u9fff]/.test(ja.title)).toBe(true);
      expect(zh.title).not.toBe(en.title);
      expect(ja.title).not.toBe(en.title);
    }

    const unavailableErr = makeApiError({
      code: CAPTCHA_PROVIDER_UNAVAILABLE_CODE,
      kind: 'dependency',
      status: 503,
    });
    const wrappedUnavailable = new ConnectError('wrapped', Code.Unavailable, undefined, undefined, unavailableErr);
    expect(isCaptchaProviderUnavailableError(unavailableErr)).toBe(true);
    expect(isCaptchaProviderUnavailableError(wrappedUnavailable)).toBe(true);
    expect(
      isCaptchaProviderUnavailableError(makeApiError({ code: CAPTCHA_CHALLENGE_INVALID_CODE, kind: 'invalid_input' })),
    ).toBe(false);

    const loadErr = new CaptchaLoadError('synthetic_provider', 'RAW_CLIENT_LOAD_SECRET_DETAIL');
    const execErr = new CaptchaExecutionError('synthetic_provider', 'RAW_CLIENT_EXEC_SECRET_DETAIL');
    for (const locale of ALL_LOCALES) {
      const m = getMessages(locale);
      const formattedLoad = formatErrorMessage(loadErr, 'fallback', { locale });
      const formattedExec = formatErrorMessage(execErr, 'fallback', { locale });
      expect(formattedLoad).toBe(m.error_code_captcha_provider_unavailable());
      expect(formattedLoad).not.toContain('RAW_CLIENT_LOAD_SECRET_DETAIL');
      expect(formattedExec).toBe(m.error_code_captcha_challenge_invalid());
      expect(formattedExec).not.toContain('RAW_CLIENT_EXEC_SECRET_DETAIL');
    }

    const canceledErr = new CaptchaCanceledError();
    expect(isCaptchaCanceledError(canceledErr)).toBe(true);
    expect(isUserCanceledError(canceledErr)).toBe(true);
    const setError = vi.fn<(name: 'email', err: { type?: string; message?: string }) => void>();
    const appliedCancel = applyFormApiError(canceledErr, { fields: ['email'] as const, setError });
    expect(appliedCancel.applied).toBe(false);
    expect(appliedCancel.summary).toBeNull();
    expect(appliedCancel.described.isUserCanceled).toBe(true);
    expect(setError).not.toHaveBeenCalled();
  });

  it('classifies tenant invitation and registration admission errors separately from expired signup tickets', () => {
    const inviteNotFound = makeApiError({
      code: TENANT_INVITATION_NOT_FOUND_CODE,
      kind: 'not_found',
      status: 404,
    });
    expect(isSignupAdmissionError(inviteNotFound)).toBe(true);
    expect(isSignupTicketInvalidError(inviteNotFound)).toBe(false);

    const registrationDisabled = makeApiError({
      code: REGISTRATION_DISABLED_CODE,
      kind: 'permission_denied',
      status: 403,
    });
    expect(isSignupAdmissionError(registrationDisabled)).toBe(true);
    expect(isSignupTicketInvalidError(registrationDisabled)).toBe(false);

    const expiredTicket = makeApiError({
      code: SIGNUP_TICKET_INVALID_CODE,
      kind: 'permission_denied',
      status: 403,
    });
    expect(isSignupTicketInvalidError(expiredTicket)).toBe(true);
    expect(isSignupAdmissionError(expiredTicket)).toBe(false);

    // Unrelated not_found / unauthenticated errors (such as proxy 404 or missing entity) must never masquerade as expired tickets.
    const unrelatedNotFound = makeApiError({
      code: 'iam.tenant_not_found',
      kind: 'not_found',
      status: 404,
    });
    const unrelatedUnauth = makeApiError({
      code: 'auth.unauthenticated',
      kind: 'unauthenticated',
      status: 401,
    });
    expect(isSignupTicketInvalidError(unrelatedNotFound)).toBe(false);
    expect(isSignupTicketInvalidError(unrelatedUnauth)).toBe(false);
  });

  it('localizes handle error codes and handle field label across all 3 locales', () => {
    const takenErr = makeApiError({ code: HANDLE_TAKEN_CODE, kind: 'conflict', status: 409 });
    const reservedErr = makeApiError({ code: HANDLE_RESERVED_CODE, kind: 'invalid_input', status: 400 });

    expect(isHandleTakenError(takenErr)).toBe(true);
    expect(isHandleTakenError(reservedErr)).toBe(false);
    expect(isHandleReservedError(reservedErr)).toBe(true);
    expect(isHandleReservedError(takenErr)).toBe(false);

    for (const locale of ALL_LOCALES) {
      const m = getMessages(locale);
      expect(formatErrorMessage(takenErr, 'fallback', { locale })).toBe(m.error_code_iam_handle_taken());
      expect(formatErrorMessage(reservedErr, 'fallback', { locale })).toBe(m.error_code_iam_handle_reserved());
      expect(resolveFieldLabel('handle', undefined, locale)).toBe(m.error_field_handle());
    }
  });
});
