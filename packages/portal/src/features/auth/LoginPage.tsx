import { zodResolver } from '@hookform/resolvers/zod';
import { AuthOutcome, AuthOutcomeSchema, isApiErrorCode, parseApiError } from '@memoh/api-sdk';
import {
  Button,
  CalloutBanner,
  FieldStack,
  Input,
  InputOTP,
  SecretInput,
  SegmentedTabs,
  Select,
  Spinner,
  cn,
} from '@memoh/ui';
import { useQueryClient } from '@tanstack/react-query';
import { useLocation, useNavigate, useRouter, useRouterState } from '@tanstack/react-router';
import { Fingerprint, Mail } from 'lucide-react';
import {
  useCallback,
  useEffect,
  useEffectEvent,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type MouseEvent,
  type ReactNode,
} from 'react';
import { Controller, useForm, useWatch } from 'react-hook-form';
import { toast } from 'sonner';
import { z } from 'zod';
import { authClient } from '#shared/api/clients';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import {
  INITIAL_SETUP_ALREADY_DONE_CODE,
  MFA_EXPIRED_CODE,
  OAUTH_LINK_REQUIRED_CODE,
  PASSKEY_NOT_FOUND_CODE,
  SIGNUP_INVITATION_INVALID_CODE,
  TENANT_INVITATION_NOT_FOUND_CODE,
  TENANT_INVITE_SIGNUP_DISABLED_CODE,
  isLegalAcceptanceRequiredError,
  isSignupAdmissionError,
  isUserCanceledError,
  type FormSetError,
} from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import {
  AUTH_METHOD_EMAIL_OTP,
  AUTH_METHOD_OAUTH_PREFIX,
  AUTH_METHOD_PASSKEY,
  AUTH_METHOD_PASSWORD,
  parseAuthCapabilities,
  type CanonicalAuthMethod,
} from '#shared/auth/capabilities';
import { clearPendingOAuthMethod, readLastAuthMethod, recordLastAuthMethod } from '#shared/auth/lastAuthMethod';
import { usePortalLifecycle } from '#shared/auth/lifecycleContext';
import { reconcileSignInLocale } from '#shared/auth/loginLocale';
import { prepareAuthenticatedSession } from '#shared/auth/tenantLifecycle';
import { useSiteMetaQuery } from '#shared/auth/useAuth';
import { TENANT_INVITE_PATH_PREFIX, ossPortalHref } from '#shared/deeplink/catalog';
import { sanitizeReturnTo } from '#shared/deeplink/safeReturnTo';
import { SUPPORTED_LOCALES, markPreLoginLocaleOverride, normalizeLocale, useLocale, useMessages } from '#shared/i18n';
import { showGoogleOneTap } from '#shared/lib/googleOneTap';
import {
  extractPasskeyCredentialId,
  isConditionalMediationAvailable,
  isImmediatePasskeyAvailable,
  performConditionalPasskeyAssertion,
  performImmediatePasskeyAssertion,
  performPasskeyAssertion,
  signalUnknownPasskeyCredential,
  supportsWebAuthn,
} from '#shared/lib/webauthn';
import {
  clearPendingConditionalPasskeyUpgrade,
  markPendingConditionalPasskeyUpgrade,
} from '#shared/session/conditionalPasskeyUpgrade';
import { setPendingMfaChallenge } from '#shared/session/mfaSession';
import { InlineRefreshErrorBanner } from '#shared/ui/InlineRefreshErrorBanner';
import { QueryErrorState } from '#shared/ui/QueryErrorState';
import { AuthShell, prefersReducedMotion, type AuthFlowDirection } from './AuthShell';
import { OAuthProviderButtons } from './OAuthProviderButtons';
import { SignupConsentActions, SignupIdentitySubtitle, type SignupNotice } from './SignupConsentView';
import { toAcceptedAgreements } from './legalDocuments';
import { useCrossTabLoginSync } from './useCrossTabLoginSync';

type CoreViewMode = 'login' | 'register';
type LoginTab = 'password' | 'otp';
type LoginAction = 'password' | 'send_otp' | 'verify_otp' | 'register' | 'passkey' | 'google_one_tap';
type AlternateViewState =
  | { readonly mode: 'auto' }
  | { readonly mode: 'closed' }
  | { readonly mode: 'selected'; readonly viewId: string };

function createPasswordLoginSchema(messages: { readonly invalidEmail: string; readonly passwordRequired: string }) {
  return z.object({
    email: z
      .string()
      .trim()
      .pipe(z.email({ error: messages.invalidEmail })),
    password: z.string().min(1, messages.passwordRequired),
  });
}

type PasswordLoginValues = z.infer<ReturnType<typeof createPasswordLoginSchema>>;

function createOtpLoginSchema(messages: { readonly invalidEmail: string; readonly otpLength: string }) {
  return z.object({
    email: z
      .string()
      .trim()
      .pipe(z.email({ error: messages.invalidEmail })),
    inviteCode: z.string().trim(),
    otpCode: z.string().trim().min(6, messages.otpLength),
  });
}

type OtpLoginValues = z.infer<ReturnType<typeof createOtpLoginSchema>>;

function createRegisterSchema(messages: { readonly invalidEmail: string; readonly passwordRequired: string }) {
  return z.object({
    email: z
      .string()
      .trim()
      .pipe(z.email({ error: messages.invalidEmail })),
    password: z.string().min(1, messages.passwordRequired),
    inviteCode: z.string().trim(),
  });
}

type RegisterValues = z.infer<ReturnType<typeof createRegisterSchema>>;

/** Credentials and codes must reach the server exactly as typed, so suppress mobile text rewriting. */
const RAW_TEXT_INPUT_PROPS = {
  autoCapitalize: 'none',
  autoCorrect: 'off',
  spellCheck: false,
} as const;

const EMAIL_INPUT_PROPS = {
  ...RAW_TEXT_INPUT_PROPS,
  inputMode: 'email',
} as const;

/** Error codes describing the submitted email code itself; rendered under the code input and clear the slots. */
const OTP_CODE_ERROR_CODES: ReadonlySet<string> = new Set(['iam.otp_invalid', 'iam.otp_challenge_not_found']);

/** Error codes caused by tenant invitation token preconditions rather than the submitted credential or code. */
const TENANT_INVITE_ERROR_CODES: ReadonlySet<string> = new Set([
  TENANT_INVITATION_NOT_FOUND_CODE,
  TENANT_INVITE_SIGNUP_DISABLED_CODE,
]);

type OtpVerifyResult =
  | { readonly status: 'verified' }
  | { readonly status: 'ignored' }
  | { readonly status: 'clear_code' }
  | { readonly status: 'keep_code'; readonly errorMessage: string | null };

interface LoginNotice {
  readonly text: string;
  readonly tone: 'warning' | 'danger';
  readonly offerClearInvite?: boolean;
}

interface DismissedInviteContext {
  readonly token: string;
  readonly returnTo: string;
}

const DISMISSED_INVITE_STORAGE_KEY = 'memoh:dismissed-invite';

function readDismissedInviteFromSession(): DismissedInviteContext | null {
  if (typeof window === 'undefined') {
    return null;
  }
  try {
    const raw = window.sessionStorage.getItem(DISMISSED_INVITE_STORAGE_KEY);
    if (!raw) {
      return null;
    }
    const parsed: unknown = JSON.parse(raw);
    if (!parsed || typeof parsed !== 'object') {
      return null;
    }
    const tokenVal: unknown = Reflect.get(parsed, 'token');
    const returnToVal: unknown = Reflect.get(parsed, 'returnTo');
    if (typeof tokenVal !== 'string' || typeof returnToVal !== 'string') {
      return null;
    }
    if (!tokenVal && !returnToVal) {
      return null;
    }
    return { token: tokenVal, returnTo: returnToVal };
  } catch {
    return null;
  }
}

function writeDismissedInviteToSession(ctx: DismissedInviteContext): void {
  if (typeof window === 'undefined') {
    return;
  }
  try {
    window.sessionStorage.setItem(DISMISSED_INVITE_STORAGE_KEY, JSON.stringify(ctx));
  } catch {
    // Ignore storage restrictions in private browsing modes.
  }
}

type RegisterFieldName = 'email' | 'password' | 'inviteCode';
type RegisterFieldErrorMap = Partial<Record<RegisterFieldName, string>>;

const EXIT_DURATION_MS = 175;
/** Conservative client-side reuse window below the server's 5-minute FactorChallengeTTL. */
const PASSKEY_CHALLENGE_REUSE_MS = 4 * 60 * 1000;

interface CachedPasskeyChallenge {
  readonly challengeId: string;
  readonly optionsJson: string;
  readonly expiresAtMs: number;
}

interface AuthOutcomePayload {
  readonly outcome: AuthOutcome;
  readonly user?: { readonly id?: string; readonly locale?: string };
  readonly activeTenantId?: string;
  readonly mfaTicket?: string;
  readonly mfaMethods?: readonly string[];
}

interface PasswordLoginFormProps {
  readonly defaultEmail: string;
  readonly enablePasskeyAutofill: boolean;
  readonly busy: boolean;
  readonly loading: boolean;
  readonly onEmailChange: (email: string) => void;
  readonly onEmailFocus?: () => void;
  readonly onSubmitCredentials: (
    values: PasswordLoginValues,
    setError: FormSetError<'email' | 'password'>,
  ) => Promise<void>;
}

function PasswordLoginForm({
  defaultEmail,
  enablePasskeyAutofill,
  busy,
  loading,
  onEmailChange,
  onEmailFocus,
  onSubmitCredentials,
}: PasswordLoginFormProps) {
  const m = useMessages();
  const invalidEmailError = m.auth_validationInvalidEmail();
  const passwordRequiredError = m.auth_validationPasswordRequired();
  const passwordLoginSchema = useMemo(
    () =>
      createPasswordLoginSchema({
        invalidEmail: invalidEmailError,
        passwordRequired: passwordRequiredError,
      }),
    [invalidEmailError, passwordRequiredError],
  );

  const {
    control,
    register,
    handleSubmit,
    setError,
    formState: { errors },
  } = useForm<PasswordLoginValues>({
    resolver: zodResolver(passwordLoginSchema),
    defaultValues: { email: defaultEmail, password: '' },
  });

  const watchedEmail = useWatch({ control, name: 'email' }) ?? '';
  const watchedPassword = useWatch({ control, name: 'password' }) ?? '';
  const emailField = register('email', {
    onChange(event: { readonly target: { readonly value: string } }) {
      onEmailChange(event.target.value);
    },
  });

  return (
    <form
      className="flex w-full flex-col gap-2.5"
      noValidate
      onSubmit={(event) => void handleSubmit((values) => onSubmitCredentials(values, setError))(event)}
    >
      <FieldStack error={errors.email?.message}>
        <Input
          type="email"
          autoComplete={enablePasskeyAutofill ? 'email webauthn' : 'email'}
          autoFocus={!enablePasskeyAutofill}
          enterKeyHint="next"
          placeholder={m.auth_emailPlaceholder()}
          aria-label={m.auth_emailLabel()}
          aria-invalid={Boolean(errors.email)}
          disabled={busy}
          className="login-input"
          onFocus={onEmailFocus}
          {...EMAIL_INPUT_PROPS}
          {...emailField}
        />
      </FieldStack>
      <FieldStack error={errors.password?.message}>
        <div data-sentry-block="" className="w-full">
          <SecretInput
            autoComplete="current-password"
            enterKeyHint="go"
            {...RAW_TEXT_INPUT_PROPS}
            placeholder={m.auth_passwordPlaceholder()}
            aria-label={m.auth_passwordLabel()}
            aria-invalid={Boolean(errors.password)}
            disabled={busy}
            className="login-secret-input"
            {...register('password')}
          />
        </div>
      </FieldStack>
      <Button
        type="submit"
        variant="primary"
        size="md"
        data-sentry-unmask=""
        loading={loading}
        disabled={busy || !watchedEmail.trim() || !watchedPassword}
        className="login-primary-btn mt-1 w-full"
      >
        {m.auth_signIn()}
      </Button>
    </form>
  );
}

interface OtpLoginFormProps {
  readonly isInitialSetup?: boolean;
  readonly defaultEmail: string;
  readonly defaultInviteCode: string;
  readonly enablePasskeyAutofill: boolean;
  readonly openSignup: boolean;
  readonly inviteTokenFromQuery: string;
  readonly showInviteCodeInput: boolean;
  readonly onShowInviteCodeInput: () => void;
  readonly busy: boolean;
  readonly sendingOtp: boolean;
  readonly verifyingOtp: boolean;
  readonly isCodeStep: boolean;
  readonly otpCooldown: number;
  readonly onEmailChange: (email: string) => void;
  readonly onEmailFocus?: () => void;
  readonly onInviteCodeChange: (code: string) => void;
  readonly onResetOtpChallenge: () => void;
  readonly onSendOtp: (
    email: string,
    inviteCode: string,
    setError: FormSetError<'email' | 'inviteCode' | 'otpCode'>,
  ) => Promise<boolean>;
  readonly onVerifyOtp: (
    values: OtpLoginValues,
    setError: FormSetError<'email' | 'inviteCode' | 'otpCode'>,
  ) => Promise<OtpVerifyResult>;
}

function OtpLoginForm({
  isInitialSetup = false,
  defaultEmail,
  defaultInviteCode,
  enablePasskeyAutofill,
  openSignup,
  inviteTokenFromQuery,
  showInviteCodeInput,
  onShowInviteCodeInput,
  busy,
  sendingOtp,
  verifyingOtp,
  isCodeStep,
  otpCooldown,
  onEmailChange,
  onEmailFocus,
  onInviteCodeChange,
  onResetOtpChallenge,
  onSendOtp,
  onVerifyOtp,
}: OtpLoginFormProps) {
  const m = useMessages();
  const codeContainerRef = useRef<HTMLDivElement>(null);
  const retryButtonRef = useRef<HTMLButtonElement>(null);
  const focusSeqRef = useRef(isCodeStep ? 1 : 0);
  const handledFocusSeqRef = useRef(0);
  const [retryError, setRetryError] = useState<string | null>(null);
  const [hasPreservedSubmission, setHasPreservedSubmission] = useState(false);
  const [focusRequest, setFocusRequest] = useState<{ readonly target: 'code' | 'retry'; readonly seq: number } | null>(
    isCodeStep ? { target: 'code', seq: 1 } : null,
  );
  const invalidEmailError = m.auth_validationInvalidEmail();
  const otpLengthError = m.auth_validationOtpLength();
  const otpLoginSchema = useMemo(
    () =>
      createOtpLoginSchema({
        invalidEmail: invalidEmailError,
        otpLength: otpLengthError,
      }),
    [invalidEmailError, otpLengthError],
  );

  const {
    control,
    register,
    handleSubmit,
    setError,
    clearErrors,
    setValue,
    trigger,
    getValues,
    formState: { errors },
  } = useForm<OtpLoginValues>({
    resolver: zodResolver(otpLoginSchema),
    defaultValues: {
      email: defaultEmail,
      inviteCode: defaultInviteCode,
      otpCode: '',
    },
  });

  function requestFocus(target: 'code' | 'retry') {
    focusSeqRef.current += 1;
    setFocusRequest({ target, seq: focusSeqRef.current });
  }

  useEffect(() => {
    if (!isCodeStep || busy || !focusRequest) return;
    if (handledFocusSeqRef.current === focusRequest.seq) return;
    handledFocusSeqRef.current = focusRequest.seq;
    if (focusRequest.target === 'retry') {
      retryButtonRef.current?.focus();
      return;
    }
    codeContainerRef.current?.querySelector('input')?.focus();
  }, [busy, focusRequest, isCodeStep]);

  const watchedEmail = useWatch({ control, name: 'email' }) ?? '';
  const watchedOtpCode = useWatch({ control, name: 'otpCode' }) ?? '';

  const emailField = register('email', {
    onChange(event: { readonly target: { readonly value: string } }) {
      onEmailChange(event.target.value);
    },
  });
  const inviteCodeField = register('inviteCode', {
    onChange(event: { readonly target: { readonly value: string } }) {
      onInviteCodeChange(event.target.value);
    },
  });

  async function handleRequestCode() {
    const valid = await trigger('email');
    if (!valid) return;
    const values = getValues();
    const sent = await onSendOtp(values.email.trim(), values.inviteCode.trim(), setError);
    if (!sent) return;
    clearErrors('otpCode');
    setRetryError(null);
    setHasPreservedSubmission(false);
    setValue('otpCode', '');
    requestFocus('code');
  }

  async function submitVerify(values: OtpLoginValues) {
    const normalized: OtpLoginValues = {
      email: values.email.trim(),
      inviteCode: values.inviteCode.trim(),
      otpCode: values.otpCode.trim(),
    };
    const outcome = await onVerifyOtp(normalized, setError);
    if (outcome.status === 'ignored') {
      return;
    }
    if (outcome.status === 'verified') {
      setRetryError(null);
      setHasPreservedSubmission(false);
      return;
    }
    if (outcome.status === 'clear_code') {
      setRetryError(null);
      setHasPreservedSubmission(false);
      setValue('otpCode', '', { shouldValidate: false });
      requestFocus('code');
      return;
    }
    setHasPreservedSubmission(true);
    setRetryError(outcome.errorMessage);
    requestFocus('retry');
  }

  function handleBackFromCode() {
    // A pending resend must not trap the user on the code step; the parent drops its result.
    if (busy && !sendingOtp) return;
    setValue('otpCode', '');
    clearErrors('otpCode');
    setRetryError(null);
    setHasPreservedSubmission(false);
    onResetOtpChallenge();
  }

  const activeRetryError = retryError;
  const stepErrorMessage = errors.otpCode?.message ?? activeRetryError;
  const showPreservedSubmit =
    isCodeStep && hasPreservedSubmission && !errors.otpCode && watchedOtpCode.trim().length === 6;

  return (
    <form
      className="flex w-full flex-col gap-2.5"
      noValidate
      onSubmit={(event) => {
        if (busy) {
          event.preventDefault();
          return;
        }
        if (!isCodeStep) {
          event.preventDefault();
          void handleRequestCode();
          return;
        }
        void handleSubmit(submitVerify)(event);
      }}
    >
      {isCodeStep ? (
        <div className="w-full text-center">
          <p className="mb-5 text-[13px] leading-[18px] break-all text-ink-3 select-text">{watchedEmail.trim()}</p>

          <div ref={codeContainerRef} data-sentry-block="" className="w-full">
            <Controller
              control={control}
              name="otpCode"
              render={({ field }) => (
                <InputOTP
                  maxLength={6}
                  value={field.value}
                  onValueChange={(nextValue) => {
                    if (errors.otpCode) {
                      clearErrors('otpCode');
                    }
                    if (retryError) {
                      setRetryError(null);
                    }
                    if (hasPreservedSubmission) {
                      setHasPreservedSubmission(false);
                    }
                    field.onChange(nextValue);
                  }}
                  onComplete={(completed) => {
                    if (busy) return;
                    const current = getValues();
                    void submitVerify({
                      email: current.email.trim(),
                      inviteCode: current.inviteCode.trim(),
                      otpCode: completed,
                    });
                  }}
                  aria-label={m.auth_otpCodeLabel()}
                  aria-describedby="login-code-error"
                  invalid={Boolean(errors.otpCode)}
                  disabled={busy}
                />
              )}
            />
          </div>

          <div
            id="login-code-error"
            role={stepErrorMessage ? 'alert' : undefined}
            className="text-[13px] text-danger not-empty:mt-2"
          >
            {stepErrorMessage}
          </div>

          {showPreservedSubmit && (
            <Button
              ref={retryButtonRef}
              type="submit"
              variant="primary"
              size="md"
              data-sentry-unmask=""
              loading={verifyingOtp}
              disabled={busy}
              className="login-primary-btn mt-3 w-full"
            >
              {activeRetryError ? m.common_retry() : m.auth_mfaVerify()}
            </Button>
          )}

          <div className="mt-1 flex items-center justify-between">
            <button
              type="button"
              data-sentry-unmask=""
              disabled={busy && !sendingOtp}
              onClick={handleBackFromCode}
              className="login-quiet-btn inline-flex cursor-pointer items-center justify-start"
            >
              {m.common_back()}
            </button>
            {verifyingOtp && !showPreservedSubmit && <Spinner size="sm" />}
            <button
              type="button"
              data-sentry-unmask=""
              disabled={busy || otpCooldown > 0}
              onClick={() => void handleRequestCode()}
              className="login-quiet-btn inline-flex cursor-pointer items-center justify-end gap-1.5 tabular-nums"
            >
              {sendingOtp && <Spinner className="size-3" />}
              {otpCooldown > 0 ? m.auth_resendOtpIn({ seconds: String(otpCooldown) }) : m.auth_resendOtp()}
            </button>
          </div>
        </div>
      ) : (
        <>
          <FieldStack error={errors.email?.message}>
            <Input
              type="email"
              autoComplete={enablePasskeyAutofill ? 'email webauthn' : 'email'}
              autoFocus={!enablePasskeyAutofill}
              enterKeyHint={!isInitialSetup && showInviteCodeInput ? 'next' : 'send'}
              placeholder={m.auth_emailPlaceholder()}
              aria-label={m.auth_emailLabel()}
              aria-invalid={Boolean(errors.email)}
              disabled={busy}
              className="login-input"
              onFocus={onEmailFocus}
              {...EMAIL_INPUT_PROPS}
              {...emailField}
            />
          </FieldStack>

          {!isInitialSetup &&
            (showInviteCodeInput ? (
              <FieldStack error={errors.inviteCode?.message}>
                <Input
                  type="text"
                  enterKeyHint="send"
                  placeholder={m.auth_inviteCodePlaceholder()}
                  aria-label={m.auth_inviteCodeLabel()}
                  aria-invalid={Boolean(errors.inviteCode)}
                  disabled={busy}
                  className="login-input"
                  {...RAW_TEXT_INPUT_PROPS}
                  {...inviteCodeField}
                />
              </FieldStack>
            ) : (
              !openSignup &&
              !inviteTokenFromQuery && (
                <button
                  type="button"
                  data-sentry-unmask=""
                  disabled={busy}
                  className="login-quiet-btn self-start cursor-pointer text-[12px]"
                  onClick={onShowInviteCodeInput}
                >
                  {m.auth_haveInviteCode()}
                </button>
              )
            ))}

          <Button
            type="submit"
            variant="primary"
            size="md"
            data-sentry-unmask=""
            loading={sendingOtp}
            disabled={busy || !watchedEmail.trim() || otpCooldown > 0}
            className="login-primary-btn mt-1 w-full"
          >
            {otpCooldown > 0 ? m.auth_resendOtpIn({ seconds: String(otpCooldown) }) : m.auth_sendOtp()}
          </Button>
        </>
      )}
    </form>
  );
}

interface RegisterFormProps {
  readonly isInitialSetup: boolean;
  readonly openSignup: boolean;
  readonly inviteTokenFromQuery: string;
  readonly showInviteCodeInput: boolean;
  readonly onShowInviteCodeInput: () => void;
  readonly defaultEmail: string;
  readonly defaultPassword: string;
  readonly defaultInviteCode: string;
  readonly pendingFieldErrors: RegisterFieldErrorMap | null;
  readonly onClearPendingFieldErrors: () => void;
  readonly busy: boolean;
  readonly loading: boolean;
  readonly onEmailChange: (email: string) => void;
  readonly onInviteCodeChange: (code: string) => void;
  readonly onSubmitRegister: (values: RegisterValues, setError: FormSetError<RegisterFieldName>) => Promise<void>;
  readonly onSwitchToLogin?: () => void;
}

function RegisterForm({
  isInitialSetup,
  openSignup,
  inviteTokenFromQuery,
  showInviteCodeInput,
  onShowInviteCodeInput,
  defaultEmail,
  defaultPassword,
  defaultInviteCode,
  pendingFieldErrors,
  onClearPendingFieldErrors,
  busy,
  loading,
  onEmailChange,
  onInviteCodeChange,
  onSubmitRegister,
  onSwitchToLogin,
}: RegisterFormProps) {
  const m = useMessages();
  const invalidEmailError = m.auth_validationInvalidEmail();
  const passwordRequiredError = m.auth_validationPasswordRequired();
  const registerSchema = useMemo(
    () =>
      createRegisterSchema({
        invalidEmail: invalidEmailError,
        passwordRequired: passwordRequiredError,
      }),
    [invalidEmailError, passwordRequiredError],
  );

  const {
    control,
    register,
    handleSubmit,
    setError,
    formState: { errors },
  } = useForm<RegisterValues>({
    resolver: zodResolver(registerSchema),
    defaultValues: {
      email: defaultEmail,
      password: defaultPassword,
      inviteCode: defaultInviteCode,
    },
  });

  useEffect(() => {
    if (!pendingFieldErrors) return;
    let focused = false;
    const fields: readonly RegisterFieldName[] = ['email', 'password', 'inviteCode'];
    for (const field of fields) {
      const message = pendingFieldErrors[field];
      if (!message) continue;
      setError(field, { type: 'server', message }, { shouldFocus: !focused });
      focused = true;
    }
    onClearPendingFieldErrors();
  }, [onClearPendingFieldErrors, pendingFieldErrors, setError]);

  const watchedEmail = useWatch({ control, name: 'email' }) ?? '';
  const watchedPassword = useWatch({ control, name: 'password' }) ?? '';

  const emailField = register('email', {
    onChange(event: { readonly target: { readonly value: string } }) {
      onEmailChange(event.target.value);
    },
  });
  const inviteCodeField = register('inviteCode', {
    onChange(event: { readonly target: { readonly value: string } }) {
      onInviteCodeChange(event.target.value);
    },
  });

  return (
    <form
      className="flex w-full flex-col gap-2.5"
      noValidate
      onSubmit={(event) => void handleSubmit((values) => onSubmitRegister(values, setError))(event)}
    >
      <FieldStack error={errors.email?.message}>
        <Input
          type="email"
          autoComplete="email"
          autoFocus={isInitialSetup}
          enterKeyHint="next"
          placeholder={m.auth_emailPlaceholder()}
          aria-label={m.auth_emailLabel()}
          aria-invalid={Boolean(errors.email)}
          disabled={busy}
          className="login-input"
          {...EMAIL_INPUT_PROPS}
          {...emailField}
        />
      </FieldStack>
      <FieldStack error={errors.password?.message}>
        <div data-sentry-block="" className="w-full">
          <SecretInput
            autoComplete="new-password"
            enterKeyHint={!isInitialSetup && showInviteCodeInput ? 'next' : 'go'}
            {...RAW_TEXT_INPUT_PROPS}
            placeholder={m.auth_passwordPlaceholder()}
            aria-label={m.auth_passwordLabel()}
            aria-invalid={Boolean(errors.password)}
            disabled={busy}
            className="login-secret-input"
            {...register('password')}
          />
        </div>
      </FieldStack>
      {!isInitialSetup &&
        (showInviteCodeInput ? (
          <FieldStack error={errors.inviteCode?.message}>
            <Input
              type="text"
              enterKeyHint="go"
              placeholder={m.auth_inviteCodePlaceholder()}
              aria-label={m.auth_inviteCodeLabel()}
              aria-invalid={Boolean(errors.inviteCode)}
              disabled={busy}
              className="login-input"
              {...RAW_TEXT_INPUT_PROPS}
              {...inviteCodeField}
            />
          </FieldStack>
        ) : (
          !openSignup &&
          !inviteTokenFromQuery && (
            <button
              type="button"
              data-sentry-unmask=""
              disabled={busy}
              className="login-quiet-btn self-start cursor-pointer text-[12px]"
              onClick={onShowInviteCodeInput}
            >
              {m.auth_haveInviteCode()}
            </button>
          )
        ))}
      <Button
        type="submit"
        variant="primary"
        size="md"
        data-sentry-unmask=""
        loading={loading}
        disabled={busy || !watchedEmail.trim() || !watchedPassword}
        className="login-primary-btn mt-1 w-full"
      >
        {isInitialSetup ? m.auth_initialSetupSubmit() : m.auth_signUp()}
      </Button>
      {onSwitchToLogin && (
        <button
          type="button"
          data-sentry-unmask=""
          disabled={busy}
          className="login-quiet-btn mt-1 cursor-pointer text-[13px]"
          onClick={onSwitchToLogin}
        >
          {m.auth_switchToLogin()}
        </button>
      )}
    </form>
  );
}

export interface LoginAlternateViewRenderProps {
  readonly email: string;
  readonly onEmailChange: (email: string) => void;
  readonly noticeText: string | null;
  readonly onBackToLogin: () => void;
}

export interface LoginAlternateView {
  readonly id: string;
  readonly triggerLabel: string;
  readonly title: string;
  readonly subtitle?: string;
  readonly render: (props: LoginAlternateViewRenderProps) => ReactNode;
}

export interface LoginAlternateViewMatch {
  readonly viewId: string;
  readonly noticeText?: string;
}

export interface LoginContextNotice {
  readonly text: string;
  readonly tone?: 'info' | 'warning' | 'danger' | 'ok';
  /** Set to true only when text is purely static copy safe to expose in Session Replay; defaults to false (masked). */
  readonly unmaskText?: boolean;
  readonly action?: ReactNode;
}

export interface LoginPageProps {
  /** Optional navigation override used by unit tests to verify OAuth/OIDC redirects. */
  readonly onOAuthNavigate?: (url: string) => void;
  /** Optional host-composed alternate auth views rendered inside AuthShell. */
  readonly extraAuthViews?: readonly LoginAlternateView[];
  /**
   * Optional low-priority contextual notice rendered inside AuthShell when no runtime,
   * session, or error notice is active and no alternate view or signup consent step is open.
   */
  readonly contextNotice?: LoginContextNotice | null;
  /**
   * Optional neutral matcher for non-core auth outcomes (normalized to canonical AuthOutcome
   * from both RPC responses and ?outcome= query parameters) that should activate an alternate view or notice.
   */
  readonly matchAuthOutcome?: (outcome: AuthOutcome) => LoginAlternateViewMatch | null;
  /**
   * Optional neutral matcher for auth RPC errors that should activate an alternate view or notice
   * instead of displaying a generic toast error.
   */
  readonly matchAuthError?: (error: unknown) => LoginAlternateViewMatch | null;
}

function parseQueryAuthOutcome(raw: string | null): AuthOutcome | null {
  const normalized = raw?.trim().toUpperCase() ?? '';
  if (!normalized) {
    return null;
  }
  for (const entry of AuthOutcomeSchema.values) {
    if (entry.number === AuthOutcome.UNSPECIFIED) {
      continue;
    }
    if (entry.localName === normalized || entry.name === normalized) {
      return entry.number as AuthOutcome;
    }
  }
  return null;
}

function readLoginStage(state: unknown): 'form' | 'code' | 'register-consent' | undefined {
  if (!state || typeof state !== 'object' || !('loginStage' in state)) {
    return undefined;
  }
  const stage: unknown = state.loginStage;
  return stage === 'form' || stage === 'code' || stage === 'register-consent' ? stage : undefined;
}

const EMPTY_EXTRA_AUTH_VIEWS: readonly LoginAlternateView[] = [];

const LOGIN_FLOW_DEPTH: Readonly<Record<string, number>> = {
  loading: 0,
  error: 0,
  setup: 0,
  methods: 0,
  form: 1,
  register: 1,
  code: 2,
  'register-consent': 2,
};

function getLoginFlowDepth(key: string): number {
  if (key.startsWith('alt:')) {
    return 2;
  }
  return LOGIN_FLOW_DEPTH[key] ?? 1;
}

export function LoginPage({
  onOAuthNavigate,
  extraAuthViews = EMPTY_EXTRA_AUTH_VIEWS,
  contextNotice,
  matchAuthOutcome,
  matchAuthError,
}: LoginPageProps = {}) {
  const m = useMessages();
  const { locale, setLocale } = useLocale();
  const { formatError, formatErrorCode, applyFormError } = usePortalErrorFormatter();
  const location = useLocation();
  const navigate = useNavigate();
  const router = useRouter();
  const queryClient = useQueryClient();
  const lifecycle = usePortalLifecycle();
  const siteMetaQuery = useSiteMetaQuery();

  // Keep only the navigation stage in history; a reload never restores a code step without its challenge.
  const loginStage = useRouterState({
    select: ({ location: { state } }) => readLoginStage(state),
  });

  function pushStage(stage: 'form' | 'code' | 'register-consent') {
    router.history.push(router.history.location.href, { loginStage: stage });
  }

  const [dismissedInvite, setDismissedInvite] = useState<DismissedInviteContext | null>(() =>
    readDismissedInviteFromSession(),
  );

  const searchParams = new URLSearchParams(location.searchStr);
  const rawReturnTo = sanitizeReturnTo(searchParams.get('return_to'));
  const rawInviteToken = searchParams.get('invite_token')?.trim() ?? '';
  const rawQueryError = searchParams.get('error')?.trim() ?? '';
  const isDismissedInviteContext =
    dismissedInvite !== null &&
    ((dismissedInvite.token !== '' && rawInviteToken === dismissedInvite.token) ||
      (dismissedInvite.returnTo !== '' && rawReturnTo === dismissedInvite.returnTo));
  const returnTo = isDismissedInviteContext && rawReturnTo.startsWith(TENANT_INVITE_PATH_PREFIX) ? '/' : rawReturnTo;
  const inviteTokenFromQuery = isDismissedInviteContext ? '' : rawInviteToken;
  const queryError = isDismissedInviteContext && TENANT_INVITE_ERROR_CODES.has(rawQueryError) ? '' : rawQueryError;
  const rawQueryOutcome = searchParams.get('outcome')?.trim() ?? '';
  const queryOutcome = parseQueryAuthOutcome(rawQueryOutcome);
  const isTenantInviteReturnTo = returnTo.startsWith(TENANT_INVITE_PATH_PREFIX);
  const hasTenantInviteContext = Boolean(inviteTokenFromQuery) || isTenantInviteReturnTo;

  const capabilities = siteMetaQuery.data?.capabilities;
  const authCaps = parseAuthCapabilities(capabilities, supportsWebAuthn());

  const [userViewMode, setUserViewMode] = useState<CoreViewMode | null>(null);
  const [alternateViewState, setAlternateViewState] = useState<AlternateViewState>({ mode: 'auto' });
  const [userLoginTab, setUserLoginTab] = useState<LoginTab | null>(null);
  const [sharedEmail, setSharedEmail] = useState('');
  const [sharedInviteCode, setSharedInviteCode] = useState('');
  const [showInviteCodeInput, setShowInviteCodeInput] = useState(queryOutcome === AuthOutcome.INVITE_REQUIRED);

  const [otpChallengeId, setOtpChallengeId] = useState('');
  const [otpCooldown, setOtpCooldown] = useState(0);
  const [otpCooldownEmail, setOtpCooldownEmail] = useState('');
  const [pendingRegisterConsent, setPendingRegisterConsent] = useState<RegisterValues | null>(null);
  const [registerConsentNotice, setRegisterConsentNotice] = useState<SignupNotice | null>(null);
  const [registerDraftPassword, setRegisterDraftPassword] = useState('');
  const [pendingRegisterFieldErrors, setPendingRegisterFieldErrors] = useState<RegisterFieldErrorMap | null>(null);
  const [awaitingLegalDocsRefresh, setAwaitingLegalDocsRefresh] = useState(false);
  const [staleLegalDocsPendingRefresh, setStaleLegalDocsPendingRefresh] = useState(false);

  const [runtimeNotice, setRuntimeNotice] = useState<LoginNotice | null>(null);
  const [activeAction, setActiveAction] = useState<LoginAction | null>(null);
  const [exiting, setExiting] = useState(false);
  const [conditionalRearmTick, setConditionalRearmTick] = useState(0);
  const [googleOneTapDisarmed, setGoogleOneTapDisarmed] = useState(false);
  const [lastUsedMethod] = useState<CanonicalAuthMethod | null>(() => readLastAuthMethod());
  const busy = activeAction !== null || exiting;
  const pendingOtpSendRef = useRef<AbortController | null>(null);
  const conditionalPasskeyRef = useRef<AbortController | null>(null);
  const conditionalSettlementRef = useRef<Promise<void> | null>(null);
  const conditionalExpiredRef = useRef(false);
  const cachedPasskeyChallengeRef = useRef<CachedPasskeyChallenge | null>(null);
  const immediatePasskeyAttemptedRef = useRef(false);
  const immediatePasskeyProbingRef = useRef(false);
  const showMethodsRef = useRef(false);
  const cancelGoogleOneTapRef = useRef<(() => void) | null>(null);
  const exitTimerRef = useRef<number | null>(null);
  const mountedRef = useRef(true);

  const cancelGoogleOneTap = useCallback(() => {
    const cancel = cancelGoogleOneTapRef.current;
    cancelGoogleOneTapRef.current = null;
    cancel?.();
  }, []);

  const disarmGoogleOneTap = useCallback(() => {
    setGoogleOneTapDisarmed(true);
    cancelGoogleOneTap();
  }, [cancelGoogleOneTap]);

  /** Cancels any pending Conditional UI autofill request and awaits its browser settlement to prevent OperationError. */
  const abortConditionalPasskey = useCallback(async () => {
    const pending = conditionalPasskeyRef.current;
    const settlement = conditionalSettlementRef.current;
    conditionalPasskeyRef.current = null;
    pending?.abort();
    if (settlement) {
      await settlement.catch(() => undefined);
    }
  }, []);

  /** Reuses an unexpired unsubmitted passkey login challenge to avoid burning IP rate-limit tokens across view toggles. */
  const acquirePasskeyLoginChallenge = useCallback(async (signal?: AbortSignal): Promise<CachedPasskeyChallenge> => {
    const cached = cachedPasskeyChallengeRef.current;
    if (cached && Date.now() < cached.expiresAtMs) {
      return cached;
    }
    const resp = await authClient.beginPasskeyLogin({}, signal ? { signal } : undefined);
    const next: CachedPasskeyChallenge = {
      challengeId: resp.challengeId,
      optionsJson: resp.optionsJson,
      expiresAtMs: Date.now() + PASSKEY_CHALLENGE_REUSE_MS,
    };
    cachedPasskeyChallengeRef.current = next;
    return next;
  }, []);

  /** Detaches an in-flight email-code request so its late result cannot pull the user back. */
  const cancelPendingOtpSend = useCallback(() => {
    const pending = pendingOtpSendRef.current;
    if (!pending) return;
    pendingOtpSendRef.current = null;
    pending.abort();
    setActiveAction((current) => (current === 'send_otp' ? null : current));
  }, [setActiveAction]);

  useEffect(() => {
    mountedRef.current = true;
    clearPendingConditionalPasskeyUpgrade();
    return () => {
      mountedRef.current = false;
      pendingOtpSendRef.current?.abort();
      pendingOtpSendRef.current = null;
      conditionalPasskeyRef.current?.abort();
      conditionalPasskeyRef.current = null;
      cancelGoogleOneTapRef.current?.();
      cancelGoogleOneTapRef.current = null;
      if (exitTimerRef.current !== null) {
        window.clearTimeout(exitTimerRef.current);
        exitTimerRef.current = null;
      }
    };
  }, []);

  useEffect(() => {
    if (rawQueryError || rawQueryOutcome) {
      clearPendingOAuthMethod();
    }
  }, [rawQueryError, rawQueryOutcome]);

  useEffect(() => {
    if (!isDismissedInviteContext || !dismissedInvite) return;
    const nextParams = new URLSearchParams(location.searchStr);
    let changed = false;
    if (dismissedInvite.token !== '' && rawInviteToken === dismissedInvite.token && nextParams.has('invite_token')) {
      nextParams.delete('invite_token');
      changed = true;
    }
    if (rawReturnTo.startsWith(TENANT_INVITE_PATH_PREFIX) && nextParams.has('return_to')) {
      nextParams.delete('return_to');
      changed = true;
    }
    if (TENANT_INVITE_ERROR_CODES.has(rawQueryError) && nextParams.has('error')) {
      nextParams.delete('error');
      changed = true;
    }
    if (!changed) return;
    const nextQuery = nextParams.toString();
    const nextHref = nextQuery ? `${location.pathname}?${nextQuery}` : location.pathname;
    router.history.replace(nextHref, router.history.location.state);
  }, [
    dismissedInvite,
    isDismissedInviteContext,
    location.pathname,
    location.searchStr,
    rawInviteToken,
    rawQueryError,
    rawReturnTo,
    router,
  ]);

  useCrossTabLoginSync({
    returnTo,
    enabled: !exiting,
    onBeforeNavigate: () => {
      cancelPendingOtpSend();
      cancelGoogleOneTap();
      void abortConditionalPasskey();
    },
  });

  useEffect(() => router.history.subscribe(() => cancelPendingOtpSend()), [cancelPendingOtpSend, router]);

  useEffect(() => {
    if (otpCooldown <= 0) return undefined;
    const id = window.setInterval(() => {
      setOtpCooldown((prev) => (prev <= 1 ? 0 : prev - 1));
    }, 1000);
    return () => window.clearInterval(id);
  }, [otpCooldown]);

  const queryOutcomeMatch =
    queryOutcome !== null && queryOutcome !== AuthOutcome.INVITE_REQUIRED
      ? (matchAuthOutcome?.(queryOutcome) ?? null)
      : null;

  const activeAlternateView = (() => {
    if (alternateViewState.mode === 'closed') return null;
    if (alternateViewState.mode === 'selected') {
      return extraAuthViews.find((view) => view.id === alternateViewState.viewId) ?? null;
    }
    if (queryOutcomeMatch) {
      return extraAuthViews.find((view) => view.id === queryOutcomeMatch.viewId) ?? null;
    }
    return null;
  })();

  const derivedQueryNotice: LoginNotice | null = (() => {
    if (queryError === OAUTH_LINK_REQUIRED_CODE) {
      return { text: m.auth_oauthLinkRequiredNotice(), tone: 'warning' };
    }
    if (queryError === MFA_EXPIRED_CODE) {
      return { text: m.auth_mfaExpiredNotice(), tone: 'warning' };
    }
    if (queryError === TENANT_INVITATION_NOT_FOUND_CODE) {
      return {
        text: hasTenantInviteContext
          ? m.auth_tenantInviteUnavailableNotice()
          : formatErrorCode(queryError, m.common_unknownError()),
        tone: 'danger',
        offerClearInvite: hasTenantInviteContext,
      };
    }
    if (queryError === TENANT_INVITE_SIGNUP_DISABLED_CODE) {
      return {
        text: formatErrorCode(queryError, m.common_unknownError()),
        tone: 'danger',
        offerClearInvite: hasTenantInviteContext,
      };
    }
    if (queryError) {
      return { text: formatErrorCode(queryError, m.common_unknownError()), tone: 'warning' };
    }
    if (queryOutcome === AuthOutcome.INVITE_REQUIRED) {
      return { text: m.auth_inviteRequiredNotice(), tone: 'warning' };
    }
    if (queryOutcomeMatch?.noticeText) {
      return { text: queryOutcomeMatch.noticeText, tone: 'warning' };
    }
    return null;
  })();

  const notice = runtimeNotice ?? derivedQueryNotice;
  const effectiveOtpCooldown =
    otpCooldown > 0 && sharedEmail.trim().toLowerCase() === otpCooldownEmail ? otpCooldown : 0;

  function showTenantInviteNotice(code: string, error: unknown) {
    const text =
      code === TENANT_INVITATION_NOT_FOUND_CODE && hasTenantInviteContext
        ? m.auth_tenantInviteUnavailableNotice()
        : formatError(error, m.common_unknownError());
    setRuntimeNotice({
      text,
      tone: 'danger',
      offerClearInvite: hasTenantInviteContext,
    });
  }

  function clearRegisterDraft() {
    setPendingRegisterConsent(null);
    setRegisterConsentNotice(null);
    setRegisterDraftPassword('');
    setPendingRegisterFieldErrors(null);
    setAwaitingLegalDocsRefresh(false);
    setStaleLegalDocsPendingRefresh(false);
  }

  function exitRegisterConsentStep() {
    setPendingRegisterConsent(null);
    setRegisterConsentNotice(null);
    setAwaitingLegalDocsRefresh(false);
    setStaleLegalDocsPendingRefresh(false);
    if (readLoginStage(router.history.location.state) === 'register-consent') {
      router.history.back();
    }
  }

  function refetchSiteMeta() {
    setAwaitingLegalDocsRefresh(true);
    void siteMetaQuery
      .refetch()
      .then((res) => {
        if (mountedRef.current && !res.isError) {
          setStaleLegalDocsPendingRefresh(false);
        }
      })
      .finally(() => {
        if (mountedRef.current) {
          setAwaitingLegalDocsRefresh(false);
        }
      });
  }

  function handleContinueWithoutInvite() {
    if (busy) return;
    cancelPendingOtpSend();
    const nextDismissed: DismissedInviteContext = {
      token: rawInviteToken,
      returnTo: rawReturnTo.startsWith(TENANT_INVITE_PATH_PREFIX) ? rawReturnTo : '',
    };
    setDismissedInvite(nextDismissed);
    writeDismissedInviteToSession(nextDismissed);
    const nextParams = new URLSearchParams(location.searchStr);
    nextParams.delete('invite_token');
    nextParams.delete('error');
    if (isTenantInviteReturnTo) {
      nextParams.delete('return_to');
    }
    const nextQuery = nextParams.toString();
    const nextHref = nextQuery ? `${location.pathname}?${nextQuery}` : location.pathname;
    setRuntimeNotice(null);
    setPendingRegisterFieldErrors(null);
    setOtpCooldown(0);
    setOtpCooldownEmail('');
    router.history.replace(nextHref, router.history.location.state);
  }

  function applyAlternateMatch(match: LoginAlternateViewMatch | null): boolean {
    if (!match) return false;
    const targetView = extraAuthViews.find((view) => view.id === match.viewId);
    if (targetView) {
      clearRegisterDraft();
      cancelPendingOtpSend();
      setOtpChallengeId('');
      if (readLoginStage(router.history.location.state) === 'code') {
        router.history.replace(router.history.location.href, {});
      }
      setRuntimeNotice(match.noticeText ? { text: match.noticeText, tone: 'warning' } : null);
      setAlternateViewState({ mode: 'selected', viewId: targetView.id });
      return true;
    }
    if (match.noticeText) {
      setRuntimeNotice({ text: match.noticeText, tone: 'warning' });
      return true;
    }
    return false;
  }

  function handleLoginPreconditionError(error: unknown, onBeforeNotice?: () => void): boolean {
    const parsed = parseApiError(error);
    if (TENANT_INVITE_ERROR_CODES.has(parsed.code)) {
      onBeforeNotice?.();
      showTenantInviteNotice(parsed.code, error);
      return true;
    }
    if (parsed.code === OAUTH_LINK_REQUIRED_CODE) {
      onBeforeNotice?.();
      setRuntimeNotice({ text: m.auth_oauthLinkRequiredNotice(), tone: 'warning' });
      return true;
    }
    if (parsed.code === SIGNUP_INVITATION_INVALID_CODE) {
      onBeforeNotice?.();
      setShowInviteCodeInput(true);
      setOtpCooldown(0);
      setOtpCooldownEmail('');
      setRuntimeNotice({ text: formatError(error, m.common_unknownError()), tone: 'danger' });
      return true;
    }
    if (isSignupAdmissionError(error) || parsed.code === INITIAL_SETUP_ALREADY_DONE_CODE) {
      if (parsed.code === INITIAL_SETUP_ALREADY_DONE_CODE) {
        void queryClient.invalidateQueries({ queryKey: portalQueryKeys.siteMeta });
      }
      onBeforeNotice?.();
      setRuntimeNotice({ text: formatError(error, m.common_unknownError()), tone: 'danger' });
      return true;
    }
    return false;
  }

  function handleAuthError(error: unknown) {
    if (isUserCanceledError(error)) {
      return;
    }
    if (applyAlternateMatch(matchAuthError?.(error) ?? null)) {
      return;
    }
    if (handleLoginPreconditionError(error)) {
      return;
    }
    toast.error(formatError(error, m.common_unknownError()));
  }

  const isInitialSetup = authCaps.needsInitialSetup;
  const viewMode: CoreViewMode =
    userViewMode ??
    (!isInitialSetup &&
    queryOutcome === AuthOutcome.INVITE_REQUIRED &&
    !authCaps.supportsEmailOtp &&
    authCaps.supportsPassword
      ? 'register'
      : 'login');

  const effectiveLoginTab: LoginTab = (() => {
    if (authCaps.supportsPassword && authCaps.supportsEmailOtp) {
      return (
        userLoginTab ??
        (!isInitialSetup &&
        (queryOutcome === AuthOutcome.INVITE_REQUIRED || authCaps.primaryAuthMethod === AUTH_METHOD_EMAIL_OTP)
          ? 'otp'
          : 'password')
      );
    }
    if (authCaps.supportsEmailOtp) {
      return 'otp';
    }
    return 'password';
  })();

  const hasOpenPasswordSignup =
    authCaps.openSignup || authCaps.allowTenantInviteSignup || Boolean(inviteTokenFromQuery);
  const canSelfRegisterPassword =
    authCaps.supportsPassword && !isInitialSetup && (hasOpenPasswordSignup || showInviteCodeInput);

  const hasPrimaryForm = authCaps.supportsPassword || authCaps.supportsEmailOtp;
  const hasOAuth = authCaps.oauthProviders.length > 0;
  const isRegisterConsentStep = Boolean(pendingRegisterConsent) && loginStage === 'register-consent';
  const isCodeStep =
    authCaps.supportsEmailOtp &&
    Boolean(otpChallengeId) &&
    loginStage === 'code' &&
    (isInitialSetup || (viewMode === 'login' && effectiveLoginTab === 'otp'));
  const canChooseMethods = hasOAuth && hasPrimaryForm;
  const showMethods =
    canChooseMethods &&
    !isInitialSetup &&
    viewMode === 'login' &&
    !isCodeStep &&
    !isRegisterConsentStep &&
    !showInviteCodeInput &&
    loginStage !== 'form';
  useLayoutEffect(() => {
    showMethodsRef.current = showMethods;
  }, [showMethods]);
  const canInviteCodeRegisterPassword =
    authCaps.supportsPassword &&
    !isInitialSetup &&
    !canSelfRegisterPassword &&
    (showMethods || effectiveLoginTab === 'password');

  const resolvedFlowKey = siteMetaQuery.isPending
    ? 'loading'
    : siteMetaQuery.isError && !siteMetaQuery.data
      ? 'error'
      : activeAlternateView
        ? `alt:${activeAlternateView.id}`
        : isRegisterConsentStep
          ? 'register-consent'
          : isCodeStep
            ? 'code'
            : isInitialSetup
              ? 'setup'
              : viewMode === 'register'
                ? 'register'
                : showMethods
                  ? 'methods'
                  : 'form';

  const [flowTrack, setFlowTrack] = useState<{ readonly key: string; readonly direction: AuthFlowDirection }>({
    key: resolvedFlowKey,
    direction: 'initial',
  });
  if (flowTrack.key !== resolvedFlowKey) {
    const prevKey = flowTrack.key;
    const nextDirection: AuthFlowDirection =
      prevKey === 'loading' || prevKey === 'error'
        ? 'initial'
        : getLoginFlowDepth(resolvedFlowKey) < getLoginFlowDepth(prevKey)
          ? 'back'
          : 'forward';
    setFlowTrack({
      key: resolvedFlowKey,
      direction: nextDirection,
    });
  }

  async function completeAuthenticated(
    activeTenantId: string | undefined,
    user: { readonly id?: string; readonly locale?: string } | undefined,
  ) {
    prepareAuthenticatedSession(queryClient, {
      activeTenantId,
      userId: user?.id,
      onResetSession: lifecycle.onLoggedOut,
    });
    if (user?.id) {
      try {
        await reconcileSignInLocale({ id: user.id, locale: user.locale ?? '' });
      } catch {
        // Keep the per-tab locale guard active so stale GetMe responses do not revert the UI.
      }
    }
    if (prefersReducedMotion()) {
      await navigate({ href: returnTo, replace: true });
      return;
    }
    setExiting(true);
    await new Promise<void>((resolve) => {
      exitTimerRef.current = window.setTimeout(() => {
        exitTimerRef.current = null;
        resolve();
      }, EXIT_DURATION_MS);
    });
    if (!mountedRef.current) return;
    await navigate({ href: returnTo, replace: true });
  }

  function exitCodeStep() {
    cancelPendingOtpSend();
    setOtpChallengeId('');
    if (readLoginStage(router.history.location.state) === 'code') {
      router.history.back();
    }
  }

  async function handleOutcome(resp: AuthOutcomePayload) {
    switch (resp.outcome) {
      case AuthOutcome.AUTHENTICATED:
        await completeAuthenticated(resp.activeTenantId, resp.user);
        return;
      case AuthOutcome.MFA_REQUIRED: {
        setPendingMfaChallenge({
          ticket: resp.mfaTicket ?? '',
          methods: resp.mfaMethods ?? [],
          returnTo,
        });
        const params = new URLSearchParams();
        if (returnTo && returnTo !== '/') {
          params.set('return_to', returnTo);
        }
        if (resp.mfaMethods && resp.mfaMethods.length > 0) {
          params.set('methods', resp.mfaMethods.join(','));
        }
        const suffix = params.toString();
        await navigate({ href: suffix ? `/login/mfa?${suffix}` : '/login/mfa', replace: true });
        return;
      }
      case AuthOutcome.SIGNUP_REQUIRED: {
        const signupHref =
          returnTo && returnTo !== '/'
            ? `/signup/complete?return_to=${encodeURIComponent(returnTo)}`
            : '/signup/complete';
        await navigate({ href: signupHref, replace: true });
        return;
      }
      case AuthOutcome.INVITE_REQUIRED:
        setRuntimeNotice({ text: m.auth_inviteRequiredNotice(), tone: 'warning' });
        setShowInviteCodeInput(true);
        setOtpCooldown(0);
        setOtpCooldownEmail('');
        exitCodeStep();
        if (authCaps.supportsPassword && effectiveLoginTab === 'password') {
          setUserViewMode('register');
        } else if (authCaps.supportsEmailOtp) {
          setUserViewMode('login');
          setUserLoginTab('otp');
        }
        return;
      default:
        if (!applyAlternateMatch(matchAuthOutcome?.(resp.outcome) ?? null)) {
          toast.error(m.common_unknownError());
        }
    }
  }

  // Only enable Conditional UI autofill when the email form is the primary landing screen.
  // When a method chooser is shown first, clicking "Continue with email" explicitly opted out of Passkey.
  const allowConditionalPasskeyAutofill = !canChooseMethods && authCaps.supportsPasskey;

  const shouldRunConditionalPasskey =
    !siteMetaQuery.isPending &&
    !(siteMetaQuery.isError && !siteMetaQuery.data) &&
    !isInitialSetup &&
    viewMode === 'login' &&
    !showMethods &&
    !isCodeStep &&
    !isRegisterConsentStep &&
    !activeAlternateView &&
    hasPrimaryForm &&
    allowConditionalPasskeyAutofill &&
    !exiting;

  async function submitPasskeyAssertion(challengeId: string, assertionJson: string) {
    try {
      const finishResp = await authClient.finishPasskeyLogin({
        challengeId,
        credentialAssertionResponseJson: assertionJson,
      });
      if (finishResp.outcome === AuthOutcome.AUTHENTICATED) {
        recordLastAuthMethod(AUTH_METHOD_PASSKEY);
      }
      await handleOutcome(finishResp);
    } catch (error) {
      if (isApiErrorCode(error, PASSKEY_NOT_FOUND_CODE)) {
        const credentialId = extractPasskeyCredentialId(assertionJson);
        if (credentialId && authCaps.webAuthnRpId) {
          void signalUnknownPasskeyCredential(authCaps.webAuthnRpId, credentialId);
        }
      }
      throw error;
    }
  }

  const completeConditionalPasskey = useEffectEvent(async (challengeId: string, assertionJson: string) => {
    if (busy || !mountedRef.current) return;
    disarmGoogleOneTap();
    setActiveAction('passkey');
    setRuntimeNotice(null);
    cachedPasskeyChallengeRef.current = null;
    try {
      await submitPasskeyAssertion(challengeId, assertionJson);
    } catch (error) {
      handleAuthError(error);
      // A stale or deleted passkey selected from autofill fails server verification; re-arm Conditional UI
      // so the user can choose another valid passkey without reloading the page.
      setConditionalRearmTick((prev) => prev + 1);
    } finally {
      setActiveAction((current) => (current === 'passkey' ? null : current));
    }
  });

  const isEntryScreen = !canChooseMethods || showMethods;
  const shouldRunGoogleOneTap =
    !siteMetaQuery.isPending &&
    !(siteMetaQuery.isError && !siteMetaQuery.data) &&
    authCaps.supportsGoogleOneTap &&
    authCaps.oauthProviders.includes('google') &&
    isEntryScreen &&
    !isInitialSetup &&
    !isCodeStep &&
    viewMode !== 'register' &&
    !isRegisterConsentStep &&
    !activeAlternateView &&
    !exiting &&
    !googleOneTapDisarmed;

  const handleGoogleOneTapCredential = useEffectEvent(async (credential: string) => {
    if (busy || !mountedRef.current) return;
    disarmGoogleOneTap();
    void abortConditionalPasskey();
    setActiveAction('google_one_tap');
    setRuntimeNotice(null);
    try {
      const resp = await authClient.completeGoogleOneTap({
        credential,
        tenantInvitationToken: inviteTokenFromQuery,
        signupInviteCode: sharedInviteCode.trim(),
        locale,
      });
      if (
        resp.outcome === AuthOutcome.AUTHENTICATED ||
        resp.outcome === AuthOutcome.MFA_REQUIRED ||
        resp.outcome === AuthOutcome.SIGNUP_REQUIRED
      ) {
        recordLastAuthMethod(`${AUTH_METHOD_OAUTH_PREFIX}google`);
      }
      await handleOutcome(resp);
    } catch (error) {
      handleAuthError(error);
    } finally {
      if (mountedRef.current) {
        setActiveAction((current) => (current === 'google_one_tap' ? null : current));
      }
    }
  });

  useEffect(() => {
    if (!shouldRunGoogleOneTap) {
      cancelGoogleOneTap();
      return undefined;
    }

    const controller = new AbortController();
    let canceled = false;
    let cancelPrompt: (() => void) | null = null;

    const cleanupOneTap = () => {
      canceled = true;
      controller.abort();
      cancelPrompt?.();
      cancelPrompt = null;
      if (cancelGoogleOneTapRef.current === cleanupOneTap) {
        cancelGoogleOneTapRef.current = null;
      }
    };
    cancelGoogleOneTapRef.current = cleanupOneTap;

    void authClient
      .beginGoogleOneTap({}, { signal: controller.signal })
      .then((resp) => {
        if (canceled || controller.signal.aborted) return;
        if (!resp.enabled || !resp.clientId || !resp.nonce) return;
        cancelPrompt = showGoogleOneTap({
          clientId: resp.clientId,
          nonce: resp.nonce,
          onCredential: (credential) => {
            void handleGoogleOneTapCredential(credential);
          },
        });
      })
      .catch(() => {
        // Progressive enhancement; keep standard login controls unobstructed when unavailable.
      });

    return cleanupOneTap;
  }, [cancelGoogleOneTap, shouldRunGoogleOneTap]);

  function handleEmailFocus() {
    // Only re-arm on focus after our own TTL expiry timer aborted a stale challenge,
    // never after the user explicitly canceled a browser/extension Passkey prompt.
    if (conditionalExpiredRef.current && shouldRunConditionalPasskey && !conditionalPasskeyRef.current && !busy) {
      conditionalExpiredRef.current = false;
      setConditionalRearmTick((prev) => prev + 1);
    }
  }

  useEffect(() => {
    if (!shouldRunConditionalPasskey) {
      conditionalExpiredRef.current = false;
      void abortConditionalPasskey();
      return undefined;
    }

    const priorSettlement = conditionalSettlementRef.current;
    const controller = new AbortController();
    conditionalPasskeyRef.current = controller;
    conditionalExpiredRef.current = false;
    let expiryTimer: number | null = null;
    let runTask: Promise<void> | null = null;

    runTask = (async () => {
      try {
        if (priorSettlement) {
          await priorSettlement.catch(() => undefined);
        }
        if (controller.signal.aborted) return;

        const available = await isConditionalMediationAvailable();
        if (!available || controller.signal.aborted) return;

        const challenge = await acquirePasskeyLoginChallenge(controller.signal);
        if (controller.signal.aborted) return;

        const remainingMs = Math.max(0, challenge.expiresAtMs - Date.now());
        expiryTimer = window.setTimeout(() => {
          expiryTimer = null;
          conditionalExpiredRef.current = true;
          if (cachedPasskeyChallengeRef.current?.challengeId === challenge.challengeId) {
            cachedPasskeyChallengeRef.current = null;
          }
          if (conditionalPasskeyRef.current === controller) {
            conditionalPasskeyRef.current = null;
          }
          controller.abort();
        }, remainingMs);

        const assertionJson = await performConditionalPasskeyAssertion(challenge.optionsJson, controller.signal);
        if (!assertionJson || controller.signal.aborted || !mountedRef.current) return;

        if (conditionalPasskeyRef.current === controller) {
          conditionalPasskeyRef.current = null;
        }
        if (conditionalSettlementRef.current === runTask) {
          conditionalSettlementRef.current = null;
        }
        await completeConditionalPasskey(challenge.challengeId, assertionJson);
      } catch {
        // Conditional UI is an opportunistic autofill enhancement; suppress background cancellations and setup errors.
      } finally {
        if (expiryTimer !== null) {
          window.clearTimeout(expiryTimer);
          expiryTimer = null;
        }
        if (conditionalPasskeyRef.current === controller) {
          conditionalPasskeyRef.current = null;
        }
        if (conditionalSettlementRef.current === runTask) {
          conditionalSettlementRef.current = null;
        }
      }
    })();

    conditionalSettlementRef.current = runTask;

    return () => {
      if (expiryTimer !== null) {
        window.clearTimeout(expiryTimer);
        expiryTimer = null;
      }
      if (conditionalPasskeyRef.current === controller) {
        conditionalPasskeyRef.current = null;
      }
      controller.abort();
    };
  }, [abortConditionalPasskey, acquirePasskeyLoginChallenge, conditionalRearmTick, shouldRunConditionalPasskey]);

  async function handlePasswordLogin(values: PasswordLoginValues, setError: FormSetError<'email' | 'password'>) {
    if (busy) return;
    disarmGoogleOneTap();
    void abortConditionalPasskey();
    setActiveAction('password');
    setRuntimeNotice(null);
    setSharedEmail(values.email);
    try {
      const resp = await authClient.loginWithPassword({
        email: values.email,
        password: values.password,
      });
      if (resp.outcome === AuthOutcome.AUTHENTICATED || resp.outcome === AuthOutcome.MFA_REQUIRED) {
        recordLastAuthMethod(AUTH_METHOD_PASSWORD);
      }
      if (resp.outcome === AuthOutcome.AUTHENTICATED && authCaps.supportsPasskey) {
        // Defer Conditional Creation until the authenticated shell mounts so first-factor recovery codes can be shown.
        markPendingConditionalPasskeyUpgrade(resp.user?.id);
      }
      await handleOutcome(resp);
    } catch (error) {
      if (applyAlternateMatch(matchAuthError?.(error) ?? null)) {
        return;
      }
      const result = applyFormError(error, {
        fields: ['email', 'password'] as const,
        setError,
        fieldLabels: { email: m.auth_emailLabel(), password: m.auth_passwordLabel() },
        fallback: m.common_unknownError(),
      });
      if (result.summary) {
        toast.error(result.summary);
      }
      setConditionalRearmTick((prev) => prev + 1);
    } finally {
      setActiveAction(null);
    }
  }

  async function handleSendOtp(
    emailValue: string,
    inviteCodeValue: string,
    setError: FormSetError<'email' | 'inviteCode' | 'otpCode'>,
  ): Promise<boolean> {
    const normalizedEmail = emailValue.trim().toLowerCase();
    const cooldownActiveForEmail = otpCooldown > 0 && normalizedEmail === otpCooldownEmail;
    if (!emailValue || busy || cooldownActiveForEmail) return false;
    disarmGoogleOneTap();
    void abortConditionalPasskey();
    const controller = new AbortController();
    pendingOtpSendRef.current = controller;
    setActiveAction('send_otp');
    setRuntimeNotice(null);
    setSharedEmail(emailValue);
    setSharedInviteCode(inviteCodeValue);
    try {
      const resp = await authClient.sendEmailOTP(
        {
          email: emailValue,
          locale,
          tenantInvitationToken: inviteTokenFromQuery,
          signupInviteCode: isInitialSetup ? '' : inviteCodeValue,
        },
        { signal: controller.signal },
      );
      if (controller.signal.aborted) return false;
      if (pendingOtpSendRef.current === controller) {
        pendingOtpSendRef.current = null;
        setActiveAction(null);
      }
      const alreadyOnCodeStep = Boolean(otpChallengeId) && loginStage === 'code';
      setOtpChallengeId(resp.challengeId);
      setOtpCooldown(60);
      setOtpCooldownEmail(normalizedEmail);
      if (!alreadyOnCodeStep) {
        pushStage('code');
      }
      toast.success(m.auth_otpSent());
      return true;
    } catch (error) {
      if (controller.signal.aborted || isUserCanceledError(error)) return false;
      if (applyAlternateMatch(matchAuthError?.(error) ?? null)) {
        return false;
      }
      const isCurrentlyCodeStep = Boolean(otpChallengeId) && loginStage === 'code';
      const mountedFields: readonly ('email' | 'inviteCode')[] = isCurrentlyCodeStep
        ? []
        : showInviteCodeInput
          ? ['email', 'inviteCode']
          : ['email'];
      const result = applyFormError(error, {
        fields: mountedFields,
        aliases: { signup_invite_code: 'inviteCode', invite_code: 'inviteCode' },
        setError,
        fieldLabels: {
          email: m.auth_emailLabel(),
          signup_invite_code: m.auth_inviteCodeLabel(),
          invite_code: m.auth_inviteCodeLabel(),
        },
        fallback: m.common_unknownError(),
      });
      if (result.summary) {
        toast.error(result.summary);
      }
      setConditionalRearmTick((prev) => prev + 1);
      return false;
    } finally {
      if (pendingOtpSendRef.current === controller) {
        pendingOtpSendRef.current = null;
        setActiveAction(null);
      }
    }
  }

  async function handleVerifyOtp(
    values: OtpLoginValues,
    setError: FormSetError<'email' | 'inviteCode' | 'otpCode'>,
  ): Promise<OtpVerifyResult> {
    if (!otpChallengeId || busy) return { status: 'ignored' };
    setActiveAction('verify_otp');
    setRuntimeNotice(null);
    setSharedEmail(values.email);
    setSharedInviteCode(values.inviteCode);
    try {
      const resp = await authClient.verifyEmailOTP({
        email: values.email,
        challengeId: otpChallengeId,
        code: values.otpCode,
        tenantInvitationToken: inviteTokenFromQuery,
        userDisplayName: '',
        tenantDisplayName: '',
        signupInviteCode: isInitialSetup ? '' : values.inviteCode,
      });
      if (isInitialSetup) {
        await queryClient.invalidateQueries({ queryKey: portalQueryKeys.siteMeta });
      }
      if (
        resp.outcome === AuthOutcome.AUTHENTICATED ||
        resp.outcome === AuthOutcome.MFA_REQUIRED ||
        resp.outcome === AuthOutcome.SIGNUP_REQUIRED
      ) {
        recordLastAuthMethod(AUTH_METHOD_EMAIL_OTP);
      }
      await handleOutcome(resp);
      return { status: 'verified' };
    } catch (error) {
      if (isUserCanceledError(error)) {
        return { status: 'keep_code', errorMessage: null };
      }
      if (applyAlternateMatch(matchAuthError?.(error) ?? null)) {
        return { status: 'clear_code' };
      }
      const parsed = parseApiError(error);
      if (TENANT_INVITE_ERROR_CODES.has(parsed.code)) {
        exitCodeStep();
        showTenantInviteNotice(parsed.code, error);
        return { status: 'clear_code' };
      }
      const result = applyFormError(error, {
        fields: ['otpCode'] as const,
        aliases: {
          code: 'otpCode',
          otp_code: 'otpCode',
        },
        setError,
        fieldLabels: {
          email: m.auth_emailLabel(),
          code: m.auth_otpCodeLabel(),
          otp_code: m.auth_otpCodeLabel(),
          signup_invite_code: m.auth_inviteCodeLabel(),
          invite_code: m.auth_inviteCodeLabel(),
        },
        fallback: m.common_unknownError(),
      });
      if (result.applied || OTP_CODE_ERROR_CODES.has(parsed.code)) {
        if (!result.applied && result.summary) {
          setError('otpCode', { type: 'server', message: result.summary }, { shouldFocus: true });
        }
        return { status: 'clear_code' };
      }
      const hasInviteCodeViolation =
        parsed.code === SIGNUP_INVITATION_INVALID_CODE ||
        result.unmatchedViolations.some((v) => v.field === 'signup_invite_code' || v.field === 'invite_code');
      const hasEmailViolation = result.unmatchedViolations.some((v) => v.field === 'email');
      if (
        hasInviteCodeViolation ||
        hasEmailViolation ||
        isSignupAdmissionError(error) ||
        parsed.code === INITIAL_SETUP_ALREADY_DONE_CODE
      ) {
        if (hasInviteCodeViolation) {
          setShowInviteCodeInput(true);
          setOtpCooldown(0);
          setOtpCooldownEmail('');
        }
        if (parsed.code === INITIAL_SETUP_ALREADY_DONE_CODE) {
          void queryClient.invalidateQueries({ queryKey: portalQueryKeys.siteMeta });
        }
        exitCodeStep();
        setRuntimeNotice({
          text: result.summary ?? formatError(error, m.common_unknownError()),
          tone: 'danger',
        });
        return { status: 'clear_code' };
      }
      return {
        status: 'keep_code',
        errorMessage: result.summary ?? formatError(error, m.common_unknownError()),
      };
    } finally {
      setActiveAction(null);
    }
  }

  const clearPendingRegisterFieldErrors = useCallback(() => {
    setPendingRegisterFieldErrors(null);
  }, []);

  async function executeRegisterSubmission(values: RegisterValues, setError?: FormSetError<RegisterFieldName>) {
    if (busy) return;
    setActiveAction('register');
    setRuntimeNotice(null);
    setSharedEmail(values.email);
    setSharedInviteCode(values.inviteCode);
    try {
      const resp = await authClient.registerWithPassword({
        email: values.email,
        password: values.password,
        displayName: '',
        tenantDisplayName: '',
        tenantInvitationToken: inviteTokenFromQuery,
        signupInviteCode: isInitialSetup ? '' : values.inviteCode,
        locale,
        acceptedAgreements: [...toAcceptedAgreements(authCaps.requiredLegalDocuments)],
      });
      if (isInitialSetup) {
        await queryClient.invalidateQueries({ queryKey: portalQueryKeys.siteMeta });
      }
      if (resp.outcome === AuthOutcome.INVITE_REQUIRED) {
        if (!setError) {
          setRegisterDraftPassword(values.password);
          exitRegisterConsentStep();
        }
        setPendingRegisterFieldErrors(null);
      } else {
        clearRegisterDraft();
      }
      if (resp.outcome === AuthOutcome.AUTHENTICATED) {
        recordLastAuthMethod(AUTH_METHOD_PASSWORD);
      }
      await handleOutcome(resp);
    } catch (error) {
      if (isUserCanceledError(error)) {
        return;
      }
      if (isLegalAcceptanceRequiredError(error)) {
        setStaleLegalDocsPendingRefresh(true);
        refetchSiteMeta();
        if (!isRegisterConsentStep) {
          setPendingRegisterConsent(values);
          setRegisterDraftPassword(values.password);
          pushStage('register-consent');
        }
        setRegisterConsentNotice({ tone: 'warning', text: m.auth_signupAgreementsUpdatedNotice() });
        return;
      }
      if (applyAlternateMatch(matchAuthError?.(error) ?? null)) {
        return;
      }
      const parsed = parseApiError(error);
      if (TENANT_INVITE_ERROR_CODES.has(parsed.code)) {
        if (!setError) {
          setRegisterDraftPassword(values.password);
          exitRegisterConsentStep();
        }
        setPendingRegisterFieldErrors(null);
        showTenantInviteNotice(parsed.code, error);
        return;
      }
      if (parsed.code === SIGNUP_INVITATION_INVALID_CODE) {
        if (!setError) {
          setRegisterDraftPassword(values.password);
          exitRegisterConsentStep();
        }
        setPendingRegisterFieldErrors(null);
        if (setError && !isInitialSetup && showInviteCodeInput) {
          setError(
            'inviteCode',
            { type: 'server', message: formatError(error, m.common_unknownError()) },
            { shouldFocus: true },
          );
        } else {
          setShowInviteCodeInput(true);
          setRuntimeNotice({ text: formatError(error, m.common_unknownError()), tone: 'danger' });
        }
        return;
      }
      if (isSignupAdmissionError(error) || parsed.code === INITIAL_SETUP_ALREADY_DONE_CODE) {
        if (parsed.code === INITIAL_SETUP_ALREADY_DONE_CODE) {
          void queryClient.invalidateQueries({ queryKey: portalQueryKeys.siteMeta });
        }
        if (!setError) {
          setRegisterDraftPassword(values.password);
          exitRegisterConsentStep();
        }
        setPendingRegisterFieldErrors(null);
        setRuntimeNotice({ text: formatError(error, m.common_unknownError()), tone: 'danger' });
        return;
      }
      const mountedFields: readonly RegisterFieldName[] =
        !isInitialSetup && showInviteCodeInput ? ['email', 'password', 'inviteCode'] : ['email', 'password'];
      if (!setError) {
        const fieldErrors: RegisterFieldErrorMap = {};
        const result = applyFormError(error, {
          fields: mountedFields,
          aliases: {
            signup_invite_code: 'inviteCode',
            invite_code: 'inviteCode',
          },
          setError: (field, fieldErr) => {
            if (fieldErr.message) {
              fieldErrors[field] = fieldErr.message;
            }
          },
          fieldLabels: {
            email: m.auth_emailLabel(),
            password: m.auth_passwordLabel(),
            signup_invite_code: m.auth_inviteCodeLabel(),
            invite_code: m.auth_inviteCodeLabel(),
          },
          fallback: m.common_unknownError(),
        });
        if (result.summary) {
          toast.error(result.summary);
        }
        setRegisterDraftPassword(values.password);
        setPendingRegisterFieldErrors(Object.keys(fieldErrors).length > 0 ? fieldErrors : null);
        exitRegisterConsentStep();
        return;
      }
      const result = applyFormError(error, {
        fields: mountedFields,
        aliases: {
          signup_invite_code: 'inviteCode',
          invite_code: 'inviteCode',
        },
        setError,
        fieldLabels: {
          email: m.auth_emailLabel(),
          password: m.auth_passwordLabel(),
          signup_invite_code: m.auth_inviteCodeLabel(),
          invite_code: m.auth_inviteCodeLabel(),
        },
        fallback: m.common_unknownError(),
      });
      if (result.summary) {
        toast.error(result.summary);
      }
    } finally {
      setActiveAction(null);
    }
  }

  const isRefreshingLegalDocs = awaitingLegalDocsRefresh || siteMetaQuery.isFetching;
  const registerConsentPrimaryDisabled =
    isRefreshingLegalDocs ||
    staleLegalDocsPendingRefresh ||
    (siteMetaQuery.isError && authCaps.requiredLegalDocuments.length === 0);

  async function handleRegister(values: RegisterValues, setError: FormSetError<RegisterFieldName>) {
    if (busy) return;
    setPendingRegisterFieldErrors(null);
    setSharedEmail(values.email);
    setSharedInviteCode(values.inviteCode);
    if (authCaps.requiredLegalDocuments.length > 0) {
      setRegisterDraftPassword(values.password);
      setRegisterConsentNotice(null);
      setStaleLegalDocsPendingRefresh(false);
      setPendingRegisterConsent(values);
      pushStage('register-consent');
      return;
    }
    await executeRegisterSubmission(values, setError);
  }

  async function handleConfirmRegisterConsent() {
    if (!pendingRegisterConsent || busy || registerConsentPrimaryDisabled) return;
    setRegisterConsentNotice(null);
    await executeRegisterSubmission(pendingRegisterConsent);
  }

  function handleCancelRegisterConsent() {
    if (busy) return;
    exitRegisterConsentStep();
  }

  async function handlePasskeyLogin() {
    if (busy) return;
    disarmGoogleOneTap();
    setActiveAction('passkey');
    setRuntimeNotice(null);
    let phase: 'begin' | 'assert' | 'finish' = 'begin';
    try {
      await abortConditionalPasskey();
      const challenge = await acquirePasskeyLoginChallenge();
      phase = 'assert';
      const assertionJson = await performPasskeyAssertion(challenge.optionsJson);
      cachedPasskeyChallengeRef.current = null;
      phase = 'finish';
      await submitPasskeyAssertion(challenge.challengeId, assertionJson);
    } catch (error) {
      handleAuthError(error);
      if (phase !== 'begin') {
        setConditionalRearmTick((prev) => prev + 1);
      }
    } finally {
      setActiveAction(null);
    }
  }

  async function handleContinueWithEmail() {
    if (busy || immediatePasskeyProbingRef.current) return;
    setRuntimeNotice(null);
    cancelGoogleOneTap();
    if (!authCaps.supportsPasskey || immediatePasskeyAttemptedRef.current) {
      pushStage('form');
      return;
    }
    immediatePasskeyAttemptedRef.current = true;
    immediatePasskeyProbingRef.current = true;
    let assertionJson: string | null = null;
    try {
      const immediateAvailable = await isImmediatePasskeyAvailable();
      if (!mountedRef.current || !showMethodsRef.current) return;
      if (!immediateAvailable) {
        pushStage('form');
        return;
      }
      setActiveAction('passkey');
      await abortConditionalPasskey();
      const challenge = await acquirePasskeyLoginChallenge();
      if (!mountedRef.current || !showMethodsRef.current) return;
      assertionJson = await performImmediatePasskeyAssertion(challenge.optionsJson);
      if (!mountedRef.current || !showMethodsRef.current) return;
      if (!assertionJson) {
        pushStage('form');
        return;
      }
      cachedPasskeyChallengeRef.current = null;
      await submitPasskeyAssertion(challenge.challengeId, assertionJson);
    } catch (error) {
      if (!mountedRef.current) return;
      if (assertionJson) {
        handleAuthError(error);
      } else if (showMethodsRef.current) {
        pushStage('form');
      }
    } finally {
      immediatePasskeyProbingRef.current = false;
      if (mountedRef.current) {
        setActiveAction((current) => (current === 'passkey' ? null : current));
      }
    }
  }

  const languageSwitcher = (
    <Select
      variant="quiet"
      aria-label={m.appearance_languageLabel()}
      value={locale}
      disabled={busy}
      data-sentry-unmask=""
      options={SUPPORTED_LOCALES.map((item) => ({ value: item.code, label: item.label }))}
      onValueChange={(value) => {
        const next = normalizeLocale(value);
        if (next === locale) return;
        setLocale(next);
        markPreLoginLocaleOverride(next);
      }}
    />
  );

  if (siteMetaQuery.isPending) {
    return (
      <AuthShell headline={m.auth_welcomeTitle()} topRight={languageSwitcher} busy>
        <div className="flex items-center justify-center gap-2 py-6 text-[13.5px] text-ink-3">
          <Spinner />
          <span data-sentry-unmask="">{m.common_loading()}</span>
        </div>
      </AuthShell>
    );
  }

  if (siteMetaQuery.isError && !siteMetaQuery.data) {
    return (
      <AuthShell headline={m.auth_welcomeTitle()} topRight={languageSwitcher}>
        <QueryErrorState
          error={siteMetaQuery.error}
          fallback={m.auth_siteMetaLoadError()}
          onRetry={() => void siteMetaQuery.refetch()}
          retrying={siteMetaQuery.isFetching}
          className="w-full"
        />
      </AuthShell>
    );
  }

  function handleBackFromAlternateView() {
    setOtpChallengeId('');
    if (readLoginStage(router.history.location.state) === 'code') {
      router.history.back();
    } else if (searchParams.has('outcome')) {
      const nextParams = new URLSearchParams(location.searchStr);
      nextParams.delete('outcome');
      const nextQuery = nextParams.toString();
      const nextHref = nextQuery ? `${location.pathname}?${nextQuery}` : location.pathname;
      router.history.replace(nextHref, router.history.location.state);
    }
    setRuntimeNotice(null);
    setAlternateViewState({ mode: 'closed' });
    setUserViewMode('login');
  }

  if (activeAlternateView) {
    return (
      <AuthShell
        headline={activeAlternateView.title}
        subtitle={activeAlternateView.subtitle}
        noticeText={notice?.text ?? null}
        noticeTone={notice?.tone ?? 'warning'}
        flowKey={resolvedFlowKey}
        flowDirection={flowTrack.direction}
        topRight={languageSwitcher}
      >
        {activeAlternateView.render({
          email: sharedEmail,
          onEmailChange: setSharedEmail,
          noticeText: notice?.text ?? null,
          onBackToLogin: handleBackFromAlternateView,
        })}
      </AuthShell>
    );
  }

  const headline = isRegisterConsentStep
    ? m.auth_signupCompleteTitle()
    : isCodeStep
      ? m.auth_otpCodeTitle()
      : isInitialSetup
        ? m.auth_initialSetupTitle()
        : viewMode === 'register'
          ? m.auth_registerTitle()
          : m.auth_welcomeTitle();

  const subtitle: ReactNode =
    isRegisterConsentStep && pendingRegisterConsent ? (
      <SignupIdentitySubtitle email={pendingRegisterConsent.email} />
    ) : isCodeStep ? undefined : isInitialSetup ? (
      m.auth_initialSetupSubtitle()
    ) : viewMode === 'register' ? (
      m.auth_registerSubtitle()
    ) : undefined;
  const unmaskSubtitle = !isRegisterConsentStep;

  const showLoginHelpLink = !isInitialSetup;
  const loginHelpHref = ossPortalHref.loginHelp(returnTo !== '/' ? { return_to: returnTo } : undefined);
  const otpHelpHref = ossPortalHref.loginHelp({
    topic: 'otp',
    return_to: returnTo !== '/' ? returnTo : undefined,
  });
  const accountAccessHelpHref = ossPortalHref.loginHelp({
    topic: 'account-access',
    return_to: returnTo !== '/' ? returnTo : undefined,
  });

  function handleHelpLinkClick(event: MouseEvent<HTMLAnchorElement>, href: string) {
    if (busy) {
      event.preventDefault();
      return;
    }
    if (
      !event.defaultPrevented &&
      event.button === 0 &&
      !event.metaKey &&
      !event.ctrlKey &&
      !event.shiftKey &&
      !event.altKey
    ) {
      event.preventDefault();
      clearRegisterDraft();
      cancelPendingOtpSend();
      void navigate({ href });
    }
  }

  const hasFooterLinks =
    canSelfRegisterPassword || canInviteCodeRegisterPassword || extraAuthViews.length > 0 || showLoginHelpLink;

  const footerLinkButtons = hasFooterLinks && (
    <div className="flex flex-wrap items-center justify-center gap-x-4 gap-y-0.5 text-[13px]">
      {canSelfRegisterPassword && (
        <button
          type="button"
          data-sentry-unmask=""
          disabled={busy}
          className="login-quiet-btn cursor-pointer"
          onClick={() => {
            cancelPendingOtpSend();
            setRuntimeNotice(null);
            setUserViewMode('register');
          }}
        >
          {m.auth_switchToRegister()}
        </button>
      )}
      {canInviteCodeRegisterPassword && (
        <button
          type="button"
          data-sentry-unmask=""
          disabled={busy}
          className="login-quiet-btn cursor-pointer"
          onClick={() => {
            cancelPendingOtpSend();
            setRuntimeNotice(null);
            setShowInviteCodeInput(true);
            setUserViewMode('register');
          }}
        >
          {m.auth_haveInviteCode()}
        </button>
      )}
      {extraAuthViews.map((altView) => (
        <button
          key={altView.id}
          type="button"
          data-sentry-unmask=""
          disabled={busy}
          className="login-quiet-btn cursor-pointer"
          onClick={() => {
            clearRegisterDraft();
            cancelPendingOtpSend();
            setRuntimeNotice(null);
            setAlternateViewState({ mode: 'selected', viewId: altView.id });
          }}
        >
          {altView.triggerLabel}
        </button>
      ))}
      {showLoginHelpLink && (
        <a
          href={loginHelpHref}
          data-sentry-unmask=""
          aria-disabled={busy || undefined}
          tabIndex={busy ? -1 : undefined}
          onClick={(event) => handleHelpLinkClick(event, loginHelpHref)}
          className="login-quiet-btn inline-flex items-center justify-center"
        >
          {m.auth_troubleSigningIn()}
        </a>
      )}
    </div>
  );

  const showFormBack =
    authCaps.hasAnyMethod &&
    !isInitialSetup &&
    viewMode === 'login' &&
    !showMethods &&
    !isCodeStep &&
    canChooseMethods &&
    (loginStage === 'form' || showInviteCodeInput);

  function handleBackFromForm() {
    cancelPendingOtpSend();
    setRuntimeNotice(null);
    setShowInviteCodeInput(false);
    if (loginStage === 'form') {
      if (dismissedInvite !== null) {
        // Entry [0] in history may still carry the cleared invite_token/return_to; replace in place to keep the clean URL.
        router.history.replace(router.history.location.href, {});
      } else {
        router.history.back();
      }
    }
  }

  const primaryOAuthProvider = authCaps.primaryAuthMethod?.startsWith(AUTH_METHOD_OAUTH_PREFIX)
    ? authCaps.primaryAuthMethod.slice(AUTH_METHOD_OAUTH_PREFIX.length)
    : null;
  const isEmailPrimary =
    authCaps.primaryAuthMethod === AUTH_METHOD_EMAIL_OTP || authCaps.primaryAuthMethod === AUTH_METHOD_PASSWORD;
  const isPasskeyPrimary = authCaps.primaryAuthMethod === AUTH_METHOD_PASSKEY;

  const lastUsedOAuthProvider = lastUsedMethod?.startsWith(AUTH_METHOD_OAUTH_PREFIX)
    ? lastUsedMethod.slice(AUTH_METHOD_OAUTH_PREFIX.length)
    : null;
  const isEmailLastUsed = lastUsedMethod === AUTH_METHOD_EMAIL_OTP || lastUsedMethod === AUTH_METHOD_PASSWORD;
  const isPasskeyLastUsed = lastUsedMethod === AUTH_METHOD_PASSKEY;

  const primaryNoticeText = notice?.text.trim() ? notice.text : null;
  const contextNoticeText = contextNotice?.text.trim() ? contextNotice.text : null;
  const useContextNotice = !isRegisterConsentStep && !primaryNoticeText && Boolean(contextNoticeText);
  const resolvedNoticeText = isRegisterConsentStep ? null : (primaryNoticeText ?? contextNoticeText);
  const resolvedNoticeTone = primaryNoticeText
    ? (notice?.tone ?? 'warning')
    : useContextNotice
      ? (contextNotice?.tone ?? 'info')
      : 'warning';
  const resolvedNoticeUnmask = useContextNotice ? Boolean(contextNotice?.unmaskText) : true;
  const resolvedNoticeAction =
    !isRegisterConsentStep && primaryNoticeText && notice?.offerClearInvite && hasTenantInviteContext ? (
      <Button
        type="button"
        variant="secondary"
        size="xs"
        data-sentry-unmask=""
        disabled={busy}
        onClick={handleContinueWithoutInvite}
      >
        {m.auth_continueWithoutInvite()}
      </Button>
    ) : useContextNotice ? (
      contextNotice?.action
    ) : undefined;

  return (
    <>
      <AuthShell
        headline={headline}
        subtitle={subtitle}
        unmaskSubtitle={unmaskSubtitle}
        noticeText={resolvedNoticeText}
        noticeTone={resolvedNoticeTone}
        unmaskNotice={resolvedNoticeUnmask}
        noticeAction={resolvedNoticeAction}
        flowKey={resolvedFlowKey}
        flowDirection={flowTrack.direction}
        topRight={languageSwitcher}
        exiting={exiting}
      >
        {siteMetaQuery.isError && (
          <InlineRefreshErrorBanner
            error={siteMetaQuery.error}
            fallback={m.auth_siteMetaLoadError()}
            onRetry={refetchSiteMeta}
            retrying={siteMetaQuery.isFetching}
            className="mb-3 w-full"
          />
        )}
        {!authCaps.hasAnyMethod ? (
          <div className="flex w-full flex-col items-center gap-2">
            <CalloutBanner tone="warning" className="w-full">
              <span data-sentry-unmask="">
                {authCaps.serverSupportsPasskey
                  ? m.auth_passkeyBrowserUnsupportedNotice()
                  : m.auth_noAuthMethodsNotice()}
              </span>
            </CalloutBanner>
            {showLoginHelpLink && (
              <a
                href={accountAccessHelpHref}
                data-sentry-unmask=""
                aria-disabled={busy || undefined}
                tabIndex={busy ? -1 : undefined}
                onClick={(event) => handleHelpLinkClick(event, accountAccessHelpHref)}
                className="login-quiet-btn inline-flex items-center justify-center"
              >
                {m.auth_troubleSigningIn()}
              </a>
            )}
          </div>
        ) : isRegisterConsentStep ? (
          <SignupConsentActions
            documents={authCaps.requiredLegalDocuments}
            notice={registerConsentNotice}
            primaryLabel={
              authCaps.requiredLegalDocuments.length > 0
                ? m.auth_signupConsentAgreeSubmit()
                : m.auth_signupCompleteSubmit()
            }
            cancelLabel={m.common_cancel()}
            submitting={activeAction === 'register'}
            refreshing={isRefreshingLegalDocs}
            primaryDisabled={registerConsentPrimaryDisabled}
            onConfirm={() => void handleConfirmRegisterConsent()}
            onCancel={handleCancelRegisterConsent}
          />
        ) : isCodeStep ? (
          <div className="flex w-full flex-col items-center">
            <OtpLoginForm
              isInitialSetup={isInitialSetup}
              defaultEmail={sharedEmail}
              defaultInviteCode={sharedInviteCode}
              enablePasskeyAutofill={false}
              openSignup={authCaps.openSignup}
              inviteTokenFromQuery={inviteTokenFromQuery}
              showInviteCodeInput={!isInitialSetup && showInviteCodeInput}
              onShowInviteCodeInput={() => setShowInviteCodeInput(true)}
              busy={busy}
              sendingOtp={activeAction === 'send_otp'}
              verifyingOtp={activeAction === 'verify_otp'}
              isCodeStep
              otpCooldown={effectiveOtpCooldown}
              onEmailChange={setSharedEmail}
              onInviteCodeChange={setSharedInviteCode}
              onResetOtpChallenge={exitCodeStep}
              onSendOtp={handleSendOtp}
              onVerifyOtp={handleVerifyOtp}
            />
            {showLoginHelpLink && (
              <a
                href={otpHelpHref}
                data-sentry-unmask=""
                aria-disabled={busy || undefined}
                tabIndex={busy ? -1 : undefined}
                onClick={(event) => handleHelpLinkClick(event, otpHelpHref)}
                className="login-quiet-btn inline-flex items-center justify-center"
              >
                {m.auth_troubleSigningIn()}
              </a>
            )}
          </div>
        ) : isInitialSetup ? (
          <div className="flex w-full flex-col gap-3">
            {authCaps.supportsPassword && authCaps.supportsEmailOtp && (
              <div className="login-tabs-root">
                <SegmentedTabs<LoginTab>
                  value={effectiveLoginTab}
                  disabled={busy && activeAction !== 'send_otp'}
                  onValueChange={(tab) => {
                    cancelPendingOtpSend();
                    if (tab !== 'password') {
                      clearRegisterDraft();
                    }
                    setUserLoginTab(tab);
                  }}
                  className="login-tabs"
                  items={[
                    { value: 'password', label: <span data-sentry-unmask="">{m.auth_tabPassword()}</span> },
                    { value: 'otp', label: <span data-sentry-unmask="">{m.auth_tabOtp()}</span> },
                  ]}
                />
              </div>
            )}

            {authCaps.supportsPassword && effectiveLoginTab === 'password' && (
              <RegisterForm
                isInitialSetup
                openSignup={authCaps.openSignup}
                inviteTokenFromQuery={inviteTokenFromQuery}
                showInviteCodeInput={false}
                onShowInviteCodeInput={() => setShowInviteCodeInput(true)}
                defaultEmail={sharedEmail}
                defaultPassword={registerDraftPassword}
                defaultInviteCode=""
                pendingFieldErrors={pendingRegisterFieldErrors}
                onClearPendingFieldErrors={clearPendingRegisterFieldErrors}
                busy={busy}
                loading={activeAction === 'register'}
                onEmailChange={setSharedEmail}
                onInviteCodeChange={setSharedInviteCode}
                onSubmitRegister={handleRegister}
              />
            )}

            {authCaps.supportsEmailOtp && effectiveLoginTab === 'otp' && (
              <OtpLoginForm
                isInitialSetup
                defaultEmail={sharedEmail}
                defaultInviteCode=""
                enablePasskeyAutofill={false}
                openSignup={authCaps.openSignup}
                inviteTokenFromQuery={inviteTokenFromQuery}
                showInviteCodeInput={false}
                onShowInviteCodeInput={() => setShowInviteCodeInput(true)}
                busy={busy}
                sendingOtp={activeAction === 'send_otp'}
                verifyingOtp={activeAction === 'verify_otp'}
                isCodeStep={false}
                otpCooldown={effectiveOtpCooldown}
                onEmailChange={setSharedEmail}
                onInviteCodeChange={setSharedInviteCode}
                onResetOtpChallenge={exitCodeStep}
                onSendOtp={handleSendOtp}
                onVerifyOtp={handleVerifyOtp}
              />
            )}

            {hasPrimaryForm && hasOAuth && (
              <div className="my-0.5 flex items-center gap-3">
                <span className="login-divider h-px flex-1" />
                <span data-sentry-unmask="" className="text-[12px] font-medium text-ink-3 opacity-75">
                  {m.common_or()}
                </span>
                <span className="login-divider h-px flex-1" />
              </div>
            )}

            <OAuthProviderButtons
              providers={authCaps.oauthProviders}
              providerDisplayNames={authCaps.oauthProviderDisplayNames}
              returnTo={returnTo}
              inviteToken={inviteTokenFromQuery}
              signupInviteCode=""
              disabled={busy}
              primaryProvider={null}
              lastUsedProvider={null}
              onBeforeStart={cancelGoogleOneTap}
              onNavigate={onOAuthNavigate}
            />

            {!hasPrimaryForm && !hasOAuth && (
              <CalloutBanner tone="warning" className="w-full">
                <span data-sentry-unmask="">{m.auth_initialSetupUnavailableNotice()}</span>
              </CalloutBanner>
            )}
          </div>
        ) : viewMode === 'register' && authCaps.supportsPassword ? (
          <RegisterForm
            isInitialSetup={false}
            openSignup={authCaps.openSignup}
            inviteTokenFromQuery={inviteTokenFromQuery}
            showInviteCodeInput={showInviteCodeInput}
            onShowInviteCodeInput={() => setShowInviteCodeInput(true)}
            defaultEmail={sharedEmail}
            defaultPassword={registerDraftPassword}
            defaultInviteCode={sharedInviteCode}
            pendingFieldErrors={pendingRegisterFieldErrors}
            onClearPendingFieldErrors={clearPendingRegisterFieldErrors}
            busy={busy}
            loading={activeAction === 'register'}
            onEmailChange={setSharedEmail}
            onInviteCodeChange={setSharedInviteCode}
            onSubmitRegister={handleRegister}
            onSwitchToLogin={() => {
              setRuntimeNotice(null);
              clearRegisterDraft();
              setUserViewMode('login');
            }}
          />
        ) : showMethods ? (
          <div className="flex w-full flex-col gap-2.5">
            {(() => {
              const oauthButtons = (
                <OAuthProviderButtons
                  key="oauth"
                  providers={authCaps.oauthProviders}
                  providerDisplayNames={authCaps.oauthProviderDisplayNames}
                  returnTo={returnTo}
                  inviteToken={inviteTokenFromQuery}
                  signupInviteCode={sharedInviteCode.trim()}
                  disabled={busy}
                  primaryProvider={primaryOAuthProvider}
                  lastUsedProvider={lastUsedOAuthProvider}
                  onBeforeStart={cancelGoogleOneTap}
                  onNavigate={onOAuthNavigate}
                />
              );
              const emailButton = (
                <Button
                  key="email"
                  type="button"
                  variant={isEmailPrimary ? 'primary' : 'secondary'}
                  size="md"
                  data-sentry-unmask=""
                  leadingIcon={<Mail size={18} aria-hidden="true" />}
                  disabled={busy}
                  onClick={() => void handleContinueWithEmail()}
                  className={cn('w-full gap-2.5', isEmailPrimary ? 'login-primary-btn' : 'login-oauth-btn')}
                >
                  <span className={isEmailPrimary ? undefined : 'login-oauth-label'}>{m.auth_continueWithEmail()}</span>
                  {isEmailLastUsed && (
                    <span data-sentry-unmask="" className="login-last-used-badge">
                      {m.auth_lastUsed()}
                    </span>
                  )}
                </Button>
              );
              const passkeyButton = authCaps.supportsPasskey ? (
                <Button
                  key="passkey"
                  type="button"
                  variant={isPasskeyPrimary ? 'primary' : 'secondary'}
                  size="md"
                  data-sentry-unmask=""
                  loading={activeAction === 'passkey'}
                  leadingIcon={<Fingerprint size={18} aria-hidden="true" />}
                  disabled={busy}
                  onClick={() => void handlePasskeyLogin()}
                  className={cn('w-full gap-2.5', isPasskeyPrimary ? 'login-primary-btn' : 'login-oauth-btn')}
                >
                  <span className={isPasskeyPrimary ? undefined : 'login-oauth-label'}>
                    {m.auth_signInWithPasskey()}
                  </span>
                  {isPasskeyLastUsed && (
                    <span data-sentry-unmask="" className="login-last-used-badge">
                      {m.auth_lastUsed()}
                    </span>
                  )}
                </Button>
              ) : null;
              if (isEmailPrimary) {
                return [emailButton, oauthButtons, passkeyButton];
              }
              if (isPasskeyPrimary) {
                return [passkeyButton, oauthButtons, emailButton];
              }
              return [oauthButtons, emailButton, passkeyButton];
            })()}

            {hasFooterLinks && <div className="mt-1">{footerLinkButtons}</div>}
          </div>
        ) : (
          <div className="flex w-full flex-col gap-3">
            {!hasPrimaryForm && hasOAuth && (
              <>
                {showInviteCodeInput ? (
                  <FieldStack>
                    <Input
                      type="text"
                      enterKeyHint="done"
                      placeholder={m.auth_inviteCodePlaceholder()}
                      aria-label={m.auth_inviteCodeLabel()}
                      disabled={busy}
                      value={sharedInviteCode}
                      onChange={(event) => setSharedInviteCode(event.target.value)}
                      className="login-input"
                      {...RAW_TEXT_INPUT_PROPS}
                    />
                  </FieldStack>
                ) : (
                  !authCaps.openSignup &&
                  !inviteTokenFromQuery && (
                    <button
                      type="button"
                      data-sentry-unmask=""
                      disabled={busy}
                      className="login-quiet-btn self-start cursor-pointer text-[12px]"
                      onClick={() => setShowInviteCodeInput(true)}
                    >
                      {m.auth_haveInviteCode()}
                    </button>
                  )
                )}
                <OAuthProviderButtons
                  providers={authCaps.oauthProviders}
                  providerDisplayNames={authCaps.oauthProviderDisplayNames}
                  returnTo={returnTo}
                  inviteToken={inviteTokenFromQuery}
                  signupInviteCode={sharedInviteCode.trim()}
                  disabled={busy}
                  primaryProvider={primaryOAuthProvider}
                  lastUsedProvider={lastUsedOAuthProvider}
                  onBeforeStart={cancelGoogleOneTap}
                  onNavigate={onOAuthNavigate}
                />
              </>
            )}

            {authCaps.supportsPassword && authCaps.supportsEmailOtp && (
              <div className="login-tabs-root">
                <SegmentedTabs<LoginTab>
                  value={effectiveLoginTab}
                  disabled={busy && activeAction !== 'send_otp'}
                  onValueChange={(tab) => {
                    cancelPendingOtpSend();
                    setUserLoginTab(tab);
                  }}
                  className="login-tabs"
                  items={[
                    { value: 'password', label: <span data-sentry-unmask="">{m.auth_tabPassword()}</span> },
                    { value: 'otp', label: <span data-sentry-unmask="">{m.auth_tabOtp()}</span> },
                  ]}
                />
              </div>
            )}

            {hasPrimaryForm && effectiveLoginTab === 'password' && authCaps.supportsPassword && (
              <PasswordLoginForm
                defaultEmail={sharedEmail}
                enablePasskeyAutofill={allowConditionalPasskeyAutofill}
                busy={busy}
                loading={activeAction === 'password'}
                onEmailChange={setSharedEmail}
                onEmailFocus={handleEmailFocus}
                onSubmitCredentials={handlePasswordLogin}
              />
            )}

            {hasPrimaryForm && effectiveLoginTab === 'otp' && authCaps.supportsEmailOtp && (
              <OtpLoginForm
                defaultEmail={sharedEmail}
                defaultInviteCode={sharedInviteCode}
                enablePasskeyAutofill={allowConditionalPasskeyAutofill}
                openSignup={authCaps.openSignup}
                inviteTokenFromQuery={inviteTokenFromQuery}
                showInviteCodeInput={showInviteCodeInput}
                onShowInviteCodeInput={() => setShowInviteCodeInput(true)}
                busy={busy}
                sendingOtp={activeAction === 'send_otp'}
                verifyingOtp={activeAction === 'verify_otp'}
                isCodeStep={false}
                otpCooldown={effectiveOtpCooldown}
                onEmailChange={setSharedEmail}
                onEmailFocus={handleEmailFocus}
                onInviteCodeChange={setSharedInviteCode}
                onResetOtpChallenge={exitCodeStep}
                onSendOtp={handleSendOtp}
                onVerifyOtp={handleVerifyOtp}
              />
            )}

            {!hasOAuth && hasPrimaryForm && authCaps.supportsPasskey && (
              <div className="my-0.5 flex items-center gap-3">
                <span className="login-divider h-px flex-1" />
                <span data-sentry-unmask="" className="text-[12px] font-medium text-ink-3 opacity-75">
                  {m.common_or()}
                </span>
                <span className="login-divider h-px flex-1" />
              </div>
            )}

            {!canChooseMethods && authCaps.supportsPasskey && (
              <Button
                type="button"
                variant={
                  (!hasPrimaryForm && !hasOAuth) || (!hasPrimaryForm && isPasskeyPrimary) ? 'primary' : 'secondary'
                }
                size="md"
                data-sentry-unmask=""
                loading={activeAction === 'passkey'}
                leadingIcon={<Fingerprint size={18} aria-hidden="true" />}
                disabled={busy}
                onClick={() => void handlePasskeyLogin()}
                className={
                  (!hasPrimaryForm && !hasOAuth) || (!hasPrimaryForm && isPasskeyPrimary)
                    ? 'login-primary-btn w-full gap-2.5'
                    : 'login-oauth-btn w-full gap-2.5'
                }
              >
                {(!hasPrimaryForm && !hasOAuth) || (!hasPrimaryForm && isPasskeyPrimary) ? (
                  m.auth_signInWithPasskey()
                ) : (
                  <span className="login-oauth-label">{m.auth_signInWithPasskey()}</span>
                )}
                {isPasskeyLastUsed && (
                  <span data-sentry-unmask="" className="login-last-used-badge">
                    {m.auth_lastUsed()}
                  </span>
                )}
              </Button>
            )}

            {(showFormBack || hasFooterLinks) && (
              <div className="mt-1 flex flex-col items-center">
                {showFormBack && (
                  <button
                    type="button"
                    data-sentry-unmask=""
                    disabled={busy && activeAction !== 'send_otp'}
                    onClick={handleBackFromForm}
                    className="login-quiet-btn inline-flex w-full cursor-pointer items-center justify-center"
                  >
                    {m.common_back()}
                  </button>
                )}
                {footerLinkButtons}
              </div>
            )}
          </div>
        )}
      </AuthShell>
    </>
  );
}
