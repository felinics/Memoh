import { zodResolver } from '@hookform/resolvers/zod';
import { AuthOutcome } from '@memoh/api-sdk';
import { Button, CalloutBanner, FieldStack, Input, InputOTP, SecretInput, SegmentedTabs, Spinner } from '@memoh/ui';
import { useQueryClient } from '@tanstack/react-query';
import { useLocation, useNavigate } from '@tanstack/react-router';
import { Fingerprint } from 'lucide-react';
import { useEffect, useMemo, useState, type ReactNode } from 'react';
import { Controller, useForm, useWatch } from 'react-hook-form';
import { toast } from 'sonner';
import { z } from 'zod';
import { authClient } from '#shared/api/clients';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { OAUTH_LINK_REQUIRED_CODE, isLegalAcceptanceRequiredError, type FormSetError } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { parseAuthCapabilities } from '#shared/auth/capabilities';
import { usePortalLifecycle } from '#shared/auth/lifecycleContext';
import { sanitizeReturnTo } from '#shared/auth/returnTo';
import { prepareAuthenticatedSession } from '#shared/auth/teamLifecycle';
import { useSiteMetaQuery } from '#shared/auth/useAuth';
import { useLocale, useMessages } from '#shared/i18n';
import { performPasskeyAssertion, supportsWebAuthn } from '#shared/lib/webauthn';
import { setPendingMfaChallenge } from '#shared/session/mfaSession';
import { QueryErrorState } from '#shared/ui/QueryErrorState';
import { AuthShell } from './AuthShell';
import { OAuthProviderButtons } from './OAuthProviderButtons';
import { PendingSignupDialog, SignupConsentDialog, type SignupDialogNotice } from './SignupConsentDialog';
import { toAcceptedAgreements, type LegalDocumentDescriptor } from './legalDocuments';

type CoreViewMode = 'login' | 'register';
type LoginTab = 'password' | 'otp';
type LoginAction = 'password' | 'send_otp' | 'verify_otp' | 'register' | 'passkey';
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
type RegisterSubmitStatus = 'completed' | 'legal_updated' | 'error';

interface AuthOutcomePayload {
  readonly outcome: AuthOutcome;
  readonly user?: { readonly id?: string };
  readonly activeTeamId?: string;
  readonly mfaTicket?: string;
  readonly mfaMethods?: readonly string[];
}

interface PasswordLoginFormProps {
  readonly defaultEmail: string;
  readonly busy: boolean;
  readonly loading: boolean;
  readonly onEmailChange: (email: string) => void;
  readonly onSubmitCredentials: (
    values: PasswordLoginValues,
    setError: FormSetError<'email' | 'password'>,
  ) => Promise<void>;
}

function PasswordLoginForm({
  defaultEmail,
  busy,
  loading,
  onEmailChange,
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
          autoComplete="email"
          autoFocus
          placeholder={m.auth_emailPlaceholder()}
          aria-label={m.auth_emailLabel()}
          aria-invalid={Boolean(errors.email)}
          disabled={busy}
          className="login-input"
          {...emailField}
        />
      </FieldStack>
      <FieldStack error={errors.password?.message}>
        <div data-sentry-block="" className="w-full">
          <SecretInput
            autoComplete="current-password"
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
  readonly defaultEmail: string;
  readonly defaultInviteCode: string;
  readonly openSignup: boolean;
  readonly inviteTokenFromQuery: string;
  readonly showInviteCodeInput: boolean;
  readonly onShowInviteCodeInput: () => void;
  readonly busy: boolean;
  readonly sendingOtp: boolean;
  readonly verifyingOtp: boolean;
  readonly otpChallengeId: string;
  readonly otpCooldown: number;
  readonly onEmailChange: (email: string) => void;
  readonly onInviteCodeChange: (code: string) => void;
  readonly onResetOtpChallenge: () => void;
  readonly onSendOtp: (
    email: string,
    inviteCode: string,
    setError: FormSetError<'email' | 'inviteCode' | 'otpCode'>,
  ) => Promise<void>;
  readonly onVerifyOtp: (
    values: OtpLoginValues,
    setError: FormSetError<'email' | 'inviteCode' | 'otpCode'>,
  ) => Promise<void>;
}

function OtpLoginForm({
  defaultEmail,
  defaultInviteCode,
  openSignup,
  inviteTokenFromQuery,
  showInviteCodeInput,
  onShowInviteCodeInput,
  busy,
  sendingOtp,
  verifyingOtp,
  otpChallengeId,
  otpCooldown,
  onEmailChange,
  onInviteCodeChange,
  onResetOtpChallenge,
  onSendOtp,
  onVerifyOtp,
}: OtpLoginFormProps) {
  const m = useMessages();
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

  useEffect(() => {
    if (!otpChallengeId) {
      setValue('otpCode', '');
      clearErrors('otpCode');
    }
  }, [clearErrors, otpChallengeId, setValue]);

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
    await onSendOtp(values.email.trim(), values.inviteCode.trim(), setError);
  }

  function handleEditEmail() {
    if (busy) return;
    setValue('otpCode', '');
    onResetOtpChallenge();
  }

  return (
    <form
      className="flex w-full flex-col gap-2.5"
      noValidate
      onSubmit={(event) => {
        if (!otpChallengeId) {
          event.preventDefault();
          void handleRequestCode();
          return;
        }
        void handleSubmit((values) => onVerifyOtp(values, setError))(event);
      }}
    >
      {otpChallengeId ? (
        <>
          <div className="login-readonly-row flex h-9 w-full items-center justify-between gap-2 px-3">
            <span className="min-w-0 flex-1 truncate text-[13.5px] font-medium text-ink select-text">
              {watchedEmail.trim()}
            </span>
            <button
              type="button"
              data-sentry-unmask=""
              disabled={busy}
              onClick={handleEditEmail}
              className="login-quiet-btn shrink-0 cursor-pointer text-[13px]"
            >
              {m.common_edit()}
            </button>
          </div>

          <FieldStack
            label={<span data-sentry-unmask="">{m.auth_otpCodeLabel()}</span>}
            error={errors.otpCode?.message}
            className="pt-1"
          >
            <div data-sentry-block="" className="flex justify-center">
              <Controller
                control={control}
                name="otpCode"
                render={({ field }) => (
                  <InputOTP
                    maxLength={6}
                    separatorAfter={3}
                    value={field.value}
                    onValueChange={field.onChange}
                    aria-label={m.auth_otpCodeLabel()}
                    aria-invalid={Boolean(errors.otpCode)}
                    disabled={busy}
                  />
                )}
              />
            </div>
          </FieldStack>

          <Button
            type="submit"
            variant="primary"
            size="md"
            data-sentry-unmask=""
            loading={verifyingOtp}
            disabled={busy || watchedOtpCode.trim().length < 6}
            className="login-primary-btn mt-1 w-full"
          >
            {m.auth_verifyOtp()}
          </Button>

          <div className="mt-0.5 flex items-center justify-center">
            <button
              type="button"
              data-sentry-unmask=""
              disabled={busy || otpCooldown > 0}
              onClick={() => void handleRequestCode()}
              className="login-quiet-btn inline-flex cursor-pointer items-center gap-1.5 text-[13px]"
            >
              {sendingOtp && <Spinner className="size-3" />}
              {otpCooldown > 0 ? m.auth_resendOtpIn({ seconds: String(otpCooldown) }) : m.auth_resendOtp()}
            </button>
          </div>
        </>
      ) : (
        <>
          <FieldStack error={errors.email?.message}>
            <Input
              type="email"
              autoComplete="email"
              autoFocus
              placeholder={m.auth_emailPlaceholder()}
              aria-label={m.auth_emailLabel()}
              aria-invalid={Boolean(errors.email)}
              disabled={busy}
              className="login-input"
              {...emailField}
            />
          </FieldStack>

          {showInviteCodeInput ? (
            <FieldStack error={errors.inviteCode?.message}>
              <Input
                type="text"
                placeholder={m.auth_inviteCodePlaceholder()}
                aria-label={m.auth_inviteCodeLabel()}
                aria-invalid={Boolean(errors.inviteCode)}
                disabled={busy}
                className="login-input"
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
          )}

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
  readonly defaultInviteCode: string;
  readonly requiredLegalDocuments: readonly LegalDocumentDescriptor[];
  readonly busy: boolean;
  readonly loading: boolean;
  readonly onEmailChange: (email: string) => void;
  readonly onInviteCodeChange: (code: string) => void;
  readonly onSubmitRegister: (
    values: RegisterValues,
    setError: FormSetError<'email' | 'password' | 'inviteCode'>,
  ) => Promise<RegisterSubmitStatus>;
  readonly onSwitchToLogin?: () => void;
}

function RegisterForm({
  isInitialSetup,
  openSignup,
  inviteTokenFromQuery,
  showInviteCodeInput,
  onShowInviteCodeInput,
  defaultEmail,
  defaultInviteCode,
  requiredLegalDocuments,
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

  const [pendingSubmitValues, setPendingSubmitValues] = useState<RegisterValues | null>(null);
  const [consentDialogNotice, setConsentDialogNotice] = useState<SignupDialogNotice | null>(null);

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
      password: '',
      inviteCode: defaultInviteCode,
    },
  });

  const watchedEmail = useWatch({ control, name: 'email' }) ?? '';
  const watchedPassword = useWatch({ control, name: 'password' }) ?? '';
  const requiresLegalConsent = requiredLegalDocuments.length > 0;
  const consentDialogOpen = pendingSubmitValues !== null;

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

  async function onSubmit(values: RegisterValues) {
    if (requiresLegalConsent) {
      setConsentDialogNotice(null);
      setPendingSubmitValues(values);
      return;
    }
    await onSubmitRegister(values, setError);
  }

  async function handleConfirmConsent() {
    if (!pendingSubmitValues || busy) return;
    setConsentDialogNotice(null);
    const status = await onSubmitRegister(pendingSubmitValues, setError);
    if (status === 'legal_updated') {
      setConsentDialogNotice({ tone: 'warning', text: m.auth_signupAgreementsUpdatedNotice() });
      return;
    }
    setPendingSubmitValues(null);
    setConsentDialogNotice(null);
  }

  function handleCancelConsent() {
    if (busy) return;
    setPendingSubmitValues(null);
    setConsentDialogNotice(null);
  }

  return (
    <>
      <form
        className="flex w-full flex-col gap-2.5"
        noValidate
        onSubmit={(event) => void handleSubmit(onSubmit)(event)}
      >
        <FieldStack error={errors.email?.message}>
          <Input
            type="email"
            autoComplete="email"
            autoFocus={isInitialSetup}
            placeholder={m.auth_emailPlaceholder()}
            aria-label={m.auth_emailLabel()}
            aria-invalid={Boolean(errors.email)}
            disabled={busy}
            className="login-input"
            {...emailField}
          />
        </FieldStack>
        <FieldStack error={errors.password?.message}>
          <div data-sentry-block="" className="w-full">
            <SecretInput
              autoComplete="new-password"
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
                placeholder={m.auth_inviteCodePlaceholder()}
                aria-label={m.auth_inviteCodeLabel()}
                aria-invalid={Boolean(errors.inviteCode)}
                disabled={busy}
                className="login-input"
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
          loading={loading && !consentDialogOpen}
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

      <SignupConsentDialog
        open={consentDialogOpen}
        title={m.auth_signupCompleteTitle()}
        email={pendingSubmitValues?.email}
        documents={requiredLegalDocuments}
        notice={consentDialogNotice}
        primaryLabel={m.auth_signupConsentAgreeSubmit()}
        cancelLabel={m.common_cancel()}
        submitting={loading && consentDialogOpen}
        onConfirm={() => void handleConfirmConsent()}
        onCancel={handleCancelConsent}
      />
    </>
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

export interface LoginPageProps {
  /** Optional navigation override used by unit tests to verify OAuth/OIDC redirects. */
  readonly onOAuthNavigate?: (url: string) => void;
  /** Optional host-composed alternate auth views rendered inside AuthShell. */
  readonly extraAuthViews?: readonly LoginAlternateView[];
  /**
   * Optional neutral matcher for non-core auth outcomes (either an RPC AuthOutcome value
   * or an uppercase ?outcome= query string) that should activate an alternate view or notice.
   */
  readonly matchAuthOutcome?: (outcome: AuthOutcome | string) => LoginAlternateViewMatch | null;
  /**
   * Optional neutral matcher for auth RPC errors that should activate an alternate view or notice
   * instead of displaying a generic toast error.
   */
  readonly matchAuthError?: (error: unknown) => LoginAlternateViewMatch | null;
}

const EMPTY_EXTRA_AUTH_VIEWS: readonly LoginAlternateView[] = [];

export function LoginPage({
  onOAuthNavigate,
  extraAuthViews = EMPTY_EXTRA_AUTH_VIEWS,
  matchAuthOutcome,
  matchAuthError,
}: LoginPageProps = {}) {
  const m = useMessages();
  const { locale } = useLocale();
  const { formatError, applyFormError } = usePortalErrorFormatter();
  const location = useLocation();
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const lifecycle = usePortalLifecycle();
  const siteMetaQuery = useSiteMetaQuery();

  const searchParams = new URLSearchParams(location.searchStr);
  const returnTo = sanitizeReturnTo(searchParams.get('return_to'));
  const inviteTokenFromQuery = searchParams.get('invite_token')?.trim() ?? '';
  const queryError = searchParams.get('error')?.trim() ?? '';
  const queryOutcome = searchParams.get('outcome')?.trim().toUpperCase() ?? '';

  const capabilities = siteMetaQuery.data?.capabilities;
  const authCaps = parseAuthCapabilities(capabilities, supportsWebAuthn());

  const [viewMode, setViewMode] = useState<CoreViewMode>('login');
  const [alternateViewState, setAlternateViewState] = useState<AlternateViewState>({ mode: 'auto' });
  const [loginTab, setLoginTab] = useState<LoginTab>('password');
  const [sharedEmail, setSharedEmail] = useState('');
  const [sharedInviteCode, setSharedInviteCode] = useState('');
  const [showInviteCodeInput, setShowInviteCodeInput] = useState(queryOutcome === 'INVITE_REQUIRED');

  const [otpChallengeId, setOtpChallengeId] = useState('');
  const [otpCooldown, setOtpCooldown] = useState(0);
  const [pendingSignupOpen, setPendingSignupOpen] = useState(false);
  const [pendingSignupAttempt, setPendingSignupAttempt] = useState(0);

  const [runtimeNotice, setRuntimeNotice] = useState<string | null>(null);
  const [activeAction, setActiveAction] = useState<LoginAction | null>(null);
  const busy = activeAction !== null;

  useEffect(() => {
    if (otpCooldown <= 0) return undefined;
    const id = window.setInterval(() => {
      setOtpCooldown((prev) => (prev <= 1 ? 0 : prev - 1));
    }, 1000);
    return () => window.clearInterval(id);
  }, [otpCooldown]);

  const queryOutcomeMatch =
    queryOutcome && queryOutcome !== 'INVITE_REQUIRED' ? (matchAuthOutcome?.(queryOutcome) ?? null) : null;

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

  const derivedQueryNotice = (() => {
    if (queryError === OAUTH_LINK_REQUIRED_CODE) {
      return m.auth_oauthLinkRequiredNotice();
    }
    if (queryOutcome === 'INVITE_REQUIRED') {
      return m.auth_inviteRequiredNotice();
    }
    if (queryOutcomeMatch?.noticeText) {
      return queryOutcomeMatch.noticeText;
    }
    return null;
  })();

  const noticeText = runtimeNotice ?? derivedQueryNotice;

  function applyAlternateMatch(match: LoginAlternateViewMatch | null): boolean {
    if (!match) return false;
    const targetView = extraAuthViews.find((view) => view.id === match.viewId);
    if (targetView) {
      setRuntimeNotice(match.noticeText ?? null);
      setAlternateViewState({ mode: 'selected', viewId: targetView.id });
      return true;
    }
    if (match.noticeText) {
      setRuntimeNotice(match.noticeText);
      return true;
    }
    return false;
  }

  function handleAuthError(error: unknown) {
    if (applyAlternateMatch(matchAuthError?.(error) ?? null)) {
      return;
    }
    toast.error(formatError(error, m.common_unknownError()));
  }

  const effectiveLoginTab: LoginTab = (() => {
    if (authCaps.supportsPassword && authCaps.supportsEmailOtp) {
      return loginTab;
    }
    if (authCaps.supportsEmailOtp) {
      return 'otp';
    }
    return 'password';
  })();

  const isInitialSetup = authCaps.needsInitialSetup;
  const canSelfRegisterPassword =
    authCaps.supportsPassword &&
    !isInitialSetup &&
    (authCaps.openSignup || authCaps.allowTeamInviteSignup || Boolean(inviteTokenFromQuery));

  async function completeAuthenticated(activeTeamId: string | undefined, userId: string | undefined) {
    prepareAuthenticatedSession(queryClient, {
      activeTeamId,
      userId,
      onResetSession: lifecycle.onLoggedOut,
    });
    await navigate({ href: returnTo, replace: true });
  }

  async function handleOutcome(resp: AuthOutcomePayload) {
    switch (resp.outcome) {
      case AuthOutcome.AUTHENTICATED:
        await completeAuthenticated(resp.activeTeamId, resp.user?.id);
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
      case AuthOutcome.SIGNUP_REQUIRED:
        setPendingSignupAttempt((prev) => prev + 1);
        setPendingSignupOpen(true);
        return;
      case AuthOutcome.INVITE_REQUIRED:
        setRuntimeNotice(m.auth_inviteRequiredNotice());
        setShowInviteCodeInput(true);
        setOtpChallengeId('');
        if (authCaps.supportsPassword && effectiveLoginTab === 'password') {
          setViewMode('register');
        }
        return;
      default:
        if (!applyAlternateMatch(matchAuthOutcome?.(resp.outcome) ?? null)) {
          toast.error(m.common_unknownError());
        }
    }
  }

  async function handlePasswordLogin(values: PasswordLoginValues, setError: FormSetError<'email' | 'password'>) {
    if (busy) return;
    setActiveAction('password');
    setRuntimeNotice(null);
    setSharedEmail(values.email);
    try {
      const resp = await authClient.loginWithPassword({
        email: values.email,
        password: values.password,
      });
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
    } finally {
      setActiveAction(null);
    }
  }

  async function handleSendOtp(
    emailValue: string,
    inviteCodeValue: string,
    setError: FormSetError<'email' | 'inviteCode' | 'otpCode'>,
  ) {
    if (!emailValue || busy || otpCooldown > 0) return;
    setActiveAction('send_otp');
    setRuntimeNotice(null);
    setSharedEmail(emailValue);
    setSharedInviteCode(inviteCodeValue);
    try {
      const resp = await authClient.sendEmailOTP({
        email: emailValue,
        locale,
        teamInvitationToken: inviteTokenFromQuery,
        signupInviteCode: inviteCodeValue,
      });
      setOtpChallengeId(resp.challengeId);
      setOtpCooldown(60);
      toast.success(m.auth_otpSent());
    } catch (error) {
      if (applyAlternateMatch(matchAuthError?.(error) ?? null)) {
        return;
      }
      const mountedFields: readonly ('email' | 'inviteCode')[] = otpChallengeId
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
    } finally {
      setActiveAction(null);
    }
  }

  async function handleVerifyOtp(values: OtpLoginValues, setError: FormSetError<'email' | 'inviteCode' | 'otpCode'>) {
    if (!otpChallengeId || busy) return;
    setActiveAction('verify_otp');
    setRuntimeNotice(null);
    setSharedEmail(values.email);
    setSharedInviteCode(values.inviteCode);
    try {
      const resp = await authClient.verifyEmailOTP({
        email: values.email,
        challengeId: otpChallengeId,
        code: values.otpCode,
        teamInvitationToken: inviteTokenFromQuery,
        userDisplayName: '',
        teamDisplayName: '',
        signupInviteCode: values.inviteCode,
      });
      await handleOutcome(resp);
    } catch (error) {
      if (applyAlternateMatch(matchAuthError?.(error) ?? null)) {
        return;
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
      if (result.summary) {
        toast.error(result.summary);
      }
    } finally {
      setActiveAction(null);
    }
  }

  async function handleRegister(
    values: RegisterValues,
    setError: FormSetError<'email' | 'password' | 'inviteCode'>,
  ): Promise<RegisterSubmitStatus> {
    if (busy) return 'error';
    setActiveAction('register');
    setRuntimeNotice(null);
    setSharedEmail(values.email);
    setSharedInviteCode(values.inviteCode);
    try {
      const resp = await authClient.registerWithPassword({
        email: values.email,
        password: values.password,
        displayName: '',
        teamDisplayName: '',
        teamInvitationToken: inviteTokenFromQuery,
        signupInviteCode: isInitialSetup ? '' : values.inviteCode,
        locale,
        acceptedAgreements: [...toAcceptedAgreements(authCaps.requiredLegalDocuments)],
      });
      if (isInitialSetup) {
        await queryClient.invalidateQueries({ queryKey: portalQueryKeys.siteMeta });
      }
      await handleOutcome(resp);
      return 'completed';
    } catch (error) {
      if (isLegalAcceptanceRequiredError(error)) {
        void siteMetaQuery.refetch();
        return 'legal_updated';
      }
      if (applyAlternateMatch(matchAuthError?.(error) ?? null)) {
        return 'error';
      }
      const mountedFields: readonly ('email' | 'password' | 'inviteCode')[] =
        !isInitialSetup && showInviteCodeInput ? ['email', 'password', 'inviteCode'] : ['email', 'password'];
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
      return 'error';
    } finally {
      setActiveAction(null);
    }
  }

  async function handlePasskeyLogin() {
    if (busy) return;
    setActiveAction('passkey');
    setRuntimeNotice(null);
    try {
      const beginResp = await authClient.beginPasskeyLogin({});
      const assertionJson = await performPasskeyAssertion(beginResp.optionsJson);
      const finishResp = await authClient.finishPasskeyLogin({
        challengeId: beginResp.challengeId,
        credentialAssertionResponseJson: assertionJson,
      });
      await handleOutcome(finishResp);
    } catch (error) {
      handleAuthError(error);
    } finally {
      setActiveAction(null);
    }
  }

  if (siteMetaQuery.isPending) {
    return (
      <AuthShell headline={m.auth_welcomeTitle()} subtitle={m.auth_welcomeSubtitle()}>
        <div className="flex items-center justify-center gap-2 py-6 text-[13.5px] text-ink-3">
          <Spinner />
          <span data-sentry-unmask="">{m.common_loading()}</span>
        </div>
      </AuthShell>
    );
  }

  if (siteMetaQuery.isError) {
    return (
      <AuthShell headline={m.auth_welcomeTitle()} subtitle={m.auth_welcomeSubtitle()}>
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

  if (activeAlternateView) {
    return (
      <AuthShell headline={activeAlternateView.title} subtitle={activeAlternateView.subtitle} noticeText={noticeText}>
        {activeAlternateView.render({
          email: sharedEmail,
          onEmailChange: setSharedEmail,
          noticeText,
          onBackToLogin: () => {
            setRuntimeNotice(null);
            setAlternateViewState({ mode: 'closed' });
            setViewMode('login');
          },
        })}
      </AuthShell>
    );
  }

  const headline = isInitialSetup
    ? m.auth_initialSetupTitle()
    : viewMode === 'register'
      ? m.auth_registerTitle()
      : m.auth_welcomeTitle();

  const subtitle = isInitialSetup
    ? m.auth_initialSetupSubtitle()
    : viewMode === 'register'
      ? m.auth_registerSubtitle()
      : m.auth_welcomeSubtitle();

  const hasPrimaryForm = authCaps.supportsPassword || authCaps.supportsEmailOtp;
  const hasOAuth = authCaps.oauthProviders.length > 0;

  return (
    <>
      <AuthShell headline={headline} subtitle={subtitle} noticeText={noticeText}>
        {!authCaps.hasAnyMethod ? (
          <CalloutBanner tone="warning" className="w-full">
            <span data-sentry-unmask="">{m.auth_noAuthMethodsNotice()}</span>
          </CalloutBanner>
        ) : isInitialSetup ? (
          <div className="flex w-full flex-col gap-3">
            {authCaps.supportsPassword && (
              <RegisterForm
                isInitialSetup
                openSignup={authCaps.openSignup}
                inviteTokenFromQuery={inviteTokenFromQuery}
                showInviteCodeInput={false}
                onShowInviteCodeInput={() => setShowInviteCodeInput(true)}
                defaultEmail={sharedEmail}
                defaultInviteCode=""
                requiredLegalDocuments={authCaps.requiredLegalDocuments}
                busy={busy}
                loading={activeAction === 'register'}
                onEmailChange={setSharedEmail}
                onInviteCodeChange={setSharedInviteCode}
                onSubmitRegister={handleRegister}
              />
            )}

            {authCaps.supportsPassword && hasOAuth && (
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
              onNavigate={onOAuthNavigate}
            />
          </div>
        ) : viewMode === 'register' && authCaps.supportsPassword ? (
          <RegisterForm
            isInitialSetup={false}
            openSignup={authCaps.openSignup}
            inviteTokenFromQuery={inviteTokenFromQuery}
            showInviteCodeInput={showInviteCodeInput}
            onShowInviteCodeInput={() => setShowInviteCodeInput(true)}
            defaultEmail={sharedEmail}
            defaultInviteCode={sharedInviteCode}
            requiredLegalDocuments={authCaps.requiredLegalDocuments}
            busy={busy}
            loading={activeAction === 'register'}
            onEmailChange={setSharedEmail}
            onInviteCodeChange={setSharedInviteCode}
            onSubmitRegister={handleRegister}
            onSwitchToLogin={() => {
              setRuntimeNotice(null);
              setViewMode('login');
            }}
          />
        ) : (
          <div className="flex w-full flex-col gap-3">
            <OAuthProviderButtons
              providers={authCaps.oauthProviders}
              providerDisplayNames={authCaps.oauthProviderDisplayNames}
              returnTo={returnTo}
              inviteToken={inviteTokenFromQuery}
              signupInviteCode={sharedInviteCode.trim()}
              disabled={busy}
              onNavigate={onOAuthNavigate}
            />

            {hasOAuth && (hasPrimaryForm || authCaps.supportsPasskey) && (
              <div className="my-0.5 flex items-center gap-3">
                <span className="login-divider h-px flex-1" />
                <span data-sentry-unmask="" className="text-[12px] font-medium text-ink-3 opacity-75">
                  {m.common_or()}
                </span>
                <span className="login-divider h-px flex-1" />
              </div>
            )}

            {authCaps.supportsPassword && authCaps.supportsEmailOtp && (
              <div className="login-tabs-root">
                <SegmentedTabs<LoginTab>
                  value={loginTab}
                  disabled={busy}
                  onValueChange={setLoginTab}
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
                busy={busy}
                loading={activeAction === 'password'}
                onEmailChange={setSharedEmail}
                onSubmitCredentials={handlePasswordLogin}
              />
            )}

            {hasPrimaryForm && effectiveLoginTab === 'otp' && authCaps.supportsEmailOtp && (
              <OtpLoginForm
                defaultEmail={sharedEmail}
                defaultInviteCode={sharedInviteCode}
                openSignup={authCaps.openSignup}
                inviteTokenFromQuery={inviteTokenFromQuery}
                showInviteCodeInput={showInviteCodeInput}
                onShowInviteCodeInput={() => setShowInviteCodeInput(true)}
                busy={busy}
                sendingOtp={activeAction === 'send_otp'}
                verifyingOtp={activeAction === 'verify_otp'}
                otpChallengeId={otpChallengeId}
                otpCooldown={otpCooldown}
                onEmailChange={setSharedEmail}
                onInviteCodeChange={setSharedInviteCode}
                onResetOtpChallenge={() => setOtpChallengeId('')}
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

            {authCaps.supportsPasskey && (
              <Button
                type="button"
                variant="secondary"
                size="md"
                data-sentry-unmask=""
                loading={activeAction === 'passkey'}
                leadingIcon={<Fingerprint size={17} aria-hidden="true" />}
                disabled={busy}
                onClick={() => void handlePasskeyLogin()}
                className="login-oauth-btn h-[38px] w-full rounded-[var(--radius-md)]"
              >
                <span className="login-oauth-label">{m.auth_signInWithPasskey()}</span>
              </Button>
            )}

            {(canSelfRegisterPassword || extraAuthViews.length > 0) && (
              <div className="mt-1.5 flex flex-wrap items-center justify-center gap-x-4 gap-y-1 text-[13px]">
                {canSelfRegisterPassword && (
                  <button
                    type="button"
                    data-sentry-unmask=""
                    disabled={busy}
                    className="login-quiet-btn cursor-pointer"
                    onClick={() => {
                      setRuntimeNotice(null);
                      setViewMode('register');
                    }}
                  >
                    {m.auth_switchToRegister()}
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
                      setRuntimeNotice(null);
                      setAlternateViewState({ mode: 'selected', viewId: altView.id });
                    }}
                  >
                    {altView.triggerLabel}
                  </button>
                ))}
              </div>
            )}
          </div>
        )}
      </AuthShell>

      <PendingSignupDialog
        key={pendingSignupAttempt}
        open={pendingSignupOpen}
        fallbackReturnTo={returnTo}
        cancelLabel={m.common_cancel()}
        dismissLabel={m.auth_backToLogin()}
        onDismiss={() => {
          setPendingSignupOpen(false);
          setOtpChallengeId('');
        }}
        onNonAuthOutcome={async (outcome) => {
          setPendingSignupOpen(false);
          setOtpChallengeId('');
          await handleOutcome({ outcome });
        }}
      />
    </>
  );
}
