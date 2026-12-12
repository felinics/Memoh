import { AuthOutcome } from '@memoh/api-sdk';
import { useQueryClient } from '@tanstack/react-query';
import { KeyRound } from 'lucide-react';
import { useEffect, useState, type FormEvent } from 'react';
import { useNavigate, useSearchParams } from 'react-router';
import { toast } from 'sonner';
import { authClient } from '#shared/api/clients';
import { OAUTH_LINK_REQUIRED_CODE, formatErrorMessage, isLegalAcceptanceRequiredError } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { parseAuthCapabilities } from '#shared/auth/capabilities';
import { sanitizeReturnTo } from '#shared/auth/returnTo';
import { useSiteMetaQuery } from '#shared/auth/useAuth';
import { usePortalExtensions } from '#shared/extensions/types';
import { useI18n } from '#shared/i18n';
import { performPasskeyAssertion, supportsWebAuthn } from '#shared/lib/webauthn';
import { setPendingMfaChallenge } from '#shared/session/mfaSession';
import { setPendingSignupReturnTo } from '#shared/session/signupSession';
import { setActiveTeamId } from '#shared/session/teamStore';
import { Button, CalloutBanner, Input, SegmentedTabs, Spinner } from '#shared/ui';
import { AuthShell } from './AuthShell';
import { LegalConsentField } from './LegalConsentField';
import { OAuthProviderButtons } from './OAuthProviderButtons';
import { toAcceptedAgreements } from './legalDocuments';

type CoreViewMode = 'login' | 'register';
type LoginTab = 'password' | 'otp';

export interface LoginPageProps {
  /** Optional navigation override used by unit tests to verify OAuth/OIDC redirects. */
  readonly onOAuthNavigate?: (url: string) => void;
}

export function LoginPage({ onOAuthNavigate }: LoginPageProps = {}) {
  const { m, locale } = useI18n();
  const navigate = useNavigate();
  const [searchParams] = useSearchParams();
  const queryClient = useQueryClient();
  const siteMetaQuery = useSiteMetaQuery();
  const extensions = usePortalExtensions();

  const returnTo = sanitizeReturnTo(searchParams.get('return_to'));
  const inviteTokenFromQuery = searchParams.get('invite_token')?.trim() ?? '';
  const queryError = searchParams.get('error')?.trim() ?? '';
  const queryOutcome = searchParams.get('outcome')?.trim().toUpperCase() ?? '';

  const capabilities = siteMetaQuery.data?.capabilities;
  const authCaps = parseAuthCapabilities(capabilities, supportsWebAuthn());
  const enabledAuthViews = extensions.authViews.filter((view) => view.isEnabled(capabilities));
  const waitlistExtension = enabledAuthViews.find((view) => view.triggerOutcome === 'WAITLIST_REQUIRED') ?? null;

  const [viewMode, setViewMode] = useState<CoreViewMode>('login');
  const [activeExtViewId, setActiveExtViewId] = useState<string | null>(null);
  const [loginTab, setLoginTab] = useState<LoginTab>('password');
  const [email, setEmail] = useState('');
  const [password, setPassword] = useState('');
  const [displayName, setDisplayName] = useState('');
  const [teamDisplayName, setTeamDisplayName] = useState('');
  const [inviteCode, setInviteCode] = useState('');
  const [showInviteCodeInput, setShowInviteCodeInput] = useState(queryOutcome === 'INVITE_REQUIRED');

  const [otpChallengeId, setOtpChallengeId] = useState('');
  const [otpCode, setOtpCode] = useState('');
  const [otpCooldown, setOtpCooldown] = useState(0);

  const [runtimeNotice, setRuntimeNotice] = useState<string | null>(null);
  const [legalAccepted, setLegalAccepted] = useState(false);
  const [submitting, setSubmitting] = useState(false);

  useEffect(() => {
    if (otpCooldown <= 0) return undefined;
    const id = window.setInterval(() => {
      setOtpCooldown((prev) => (prev <= 1 ? 0 : prev - 1));
    }, 1000);
    return () => window.clearInterval(id);
  }, [otpCooldown]);

  const queryTriggeredExtView =
    activeExtViewId === null && queryOutcome === 'WAITLIST_REQUIRED' && waitlistExtension ? waitlistExtension : null;
  const activeExtView =
    (activeExtViewId ? enabledAuthViews.find((view) => view.id === activeExtViewId) : null) ?? queryTriggeredExtView;

  const derivedQueryNotice = (() => {
    if (queryError === OAUTH_LINK_REQUIRED_CODE) {
      return m.auth.oauthLinkRequiredNotice;
    }
    if (queryOutcome === 'INVITE_REQUIRED') {
      return m.auth.inviteRequiredNotice;
    }
    if (queryOutcome === 'WAITLIST_REQUIRED') {
      return waitlistExtension?.getOutcomeNotice?.(locale) ?? m.auth.inviteRequiredNotice;
    }
    return null;
  })();

  const noticeText = runtimeNotice ?? derivedQueryNotice;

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

  async function completeAuthenticated(activeTeamId: string | undefined) {
    if (activeTeamId) {
      setActiveTeamId(activeTeamId);
    }
    await queryClient.invalidateQueries({ queryKey: portalQueryKeys.me });
    await queryClient.invalidateQueries({ queryKey: portalQueryKeys.myTeams });
    await navigate(returnTo, { replace: true });
  }

  async function handleOutcome(resp: {
    readonly outcome: AuthOutcome;
    readonly activeTeamId?: string;
    readonly mfaTicket?: string;
    readonly mfaMethods?: readonly string[];
  }) {
    switch (resp.outcome) {
      case AuthOutcome.AUTHENTICATED:
        await completeAuthenticated(resp.activeTeamId);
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
        await navigate(suffix ? `/login/mfa?${suffix}` : '/login/mfa', { replace: true });
        return;
      }
      case AuthOutcome.SIGNUP_REQUIRED: {
        setPendingSignupReturnTo(returnTo);
        const suffix = returnTo && returnTo !== '/' ? `?return_to=${encodeURIComponent(returnTo)}` : '';
        await navigate(`/signup/complete${suffix}`, { replace: true });
        return;
      }
      case AuthOutcome.INVITE_REQUIRED:
        setRuntimeNotice(m.auth.inviteRequiredNotice);
        setShowInviteCodeInput(true);
        if (authCaps.supportsPassword && effectiveLoginTab === 'password') {
          setViewMode('register');
        }
        return;
      case AuthOutcome.WAITLIST_REQUIRED:
        if (waitlistExtension) {
          setRuntimeNotice(waitlistExtension.getOutcomeNotice?.(locale) ?? m.auth.inviteRequiredNotice);
          setActiveExtViewId(waitlistExtension.id);
        } else {
          setRuntimeNotice(m.auth.inviteRequiredNotice);
        }
        return;
      default:
        toast.error(m.common.unknownError);
    }
  }

  async function handlePasswordLogin(event: FormEvent) {
    event.preventDefault();
    if (!email.trim() || !password || submitting) return;
    setSubmitting(true);
    setRuntimeNotice(null);
    try {
      const resp = await authClient.loginWithPassword({
        email: email.trim(),
        password,
      });
      await handleOutcome(resp);
    } catch (error) {
      toast.error(formatErrorMessage(error, m.common.unknownError));
    } finally {
      setSubmitting(false);
    }
  }

  async function handleSendOtp() {
    if (!email.trim() || submitting || otpCooldown > 0) return;
    setSubmitting(true);
    setRuntimeNotice(null);
    try {
      const resp = await authClient.sendEmailOTP({
        email: email.trim(),
        locale,
        teamInvitationToken: inviteTokenFromQuery,
        signupInviteCode: inviteCode.trim(),
      });
      setOtpChallengeId(resp.challengeId);
      setOtpCooldown(60);
      toast.success(m.auth.otpSent);
    } catch (error) {
      toast.error(formatErrorMessage(error, m.common.unknownError));
    } finally {
      setSubmitting(false);
    }
  }

  async function handleVerifyOtp(event: FormEvent) {
    event.preventDefault();
    if (!otpChallengeId) {
      await handleSendOtp();
      return;
    }
    if (!email.trim() || !otpCode.trim() || submitting) return;
    setSubmitting(true);
    setRuntimeNotice(null);
    try {
      const resp = await authClient.verifyEmailOTP({
        email: email.trim(),
        challengeId: otpChallengeId,
        code: otpCode.trim(),
        teamInvitationToken: inviteTokenFromQuery,
        userDisplayName: displayName.trim(),
        teamDisplayName: teamDisplayName.trim(),
        signupInviteCode: inviteCode.trim(),
      });
      await handleOutcome(resp);
    } catch (error) {
      toast.error(formatErrorMessage(error, m.common.unknownError));
    } finally {
      setSubmitting(false);
    }
  }

  async function handleRegister(event: FormEvent) {
    event.preventDefault();
    const requiresLegalConsent = authCaps.requiredLegalDocuments.length > 0;
    if (!email.trim() || !password || submitting || (requiresLegalConsent && !legalAccepted)) return;
    setSubmitting(true);
    setRuntimeNotice(null);
    try {
      const resp = await authClient.registerWithPassword({
        email: email.trim(),
        password,
        displayName: displayName.trim(),
        teamDisplayName: teamDisplayName.trim(),
        teamInvitationToken: inviteTokenFromQuery,
        signupInviteCode: inviteCode.trim(),
        locale,
        acceptedAgreements: [...toAcceptedAgreements(authCaps.requiredLegalDocuments)],
      });
      if (isInitialSetup) {
        await queryClient.invalidateQueries({ queryKey: portalQueryKeys.siteMeta });
      }
      await handleOutcome(resp);
    } catch (error) {
      if (isLegalAcceptanceRequiredError(error)) {
        setLegalAccepted(false);
        setRuntimeNotice(m.auth.signupAgreementsUpdatedNotice);
        void siteMetaQuery.refetch();
      } else {
        toast.error(formatErrorMessage(error, m.common.unknownError));
      }
    } finally {
      setSubmitting(false);
    }
  }

  async function handlePasskeyLogin() {
    if (submitting) return;
    setSubmitting(true);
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
      toast.error(formatErrorMessage(error, m.common.unknownError));
    } finally {
      setSubmitting(false);
    }
  }

  if (siteMetaQuery.isPending) {
    return (
      <AuthShell headline={m.auth.welcomeTitle} subtitle={m.auth.welcomeSubtitle}>
        <div className="flex items-center justify-center gap-2 py-6 text-[13.5px] text-ink-3">
          <Spinner />
          <span>{m.common.loading}</span>
        </div>
      </AuthShell>
    );
  }

  if (siteMetaQuery.isError) {
    return (
      <AuthShell headline={m.auth.welcomeTitle} subtitle={m.auth.welcomeSubtitle}>
        <div className="flex w-full flex-col gap-3">
          <CalloutBanner tone="danger">{m.auth.siteMetaLoadError}</CalloutBanner>
          <Button variant="secondary" size="md" className="w-full" onClick={() => void siteMetaQuery.refetch()}>
            {m.common.retry}
          </Button>
        </div>
      </AuthShell>
    );
  }

  if (activeExtView) {
    const ExtComponent = activeExtView.Component;
    return (
      <AuthShell
        headline={activeExtView.getTitle(locale)}
        subtitle={activeExtView.getSubtitle(locale)}
        noticeText={noticeText}
      >
        <ExtComponent
          email={email}
          onEmailChange={setEmail}
          noticeText={noticeText}
          onBackToLogin={() => {
            setRuntimeNotice(null);
            setActiveExtViewId('');
            setViewMode('login');
          }}
        />
      </AuthShell>
    );
  }

  const headline = isInitialSetup
    ? m.auth.initialSetupTitle
    : viewMode === 'register'
      ? m.auth.registerTitle
      : m.auth.welcomeTitle;

  const subtitle = isInitialSetup
    ? m.auth.initialSetupSubtitle
    : viewMode === 'register'
      ? m.auth.registerSubtitle
      : m.auth.welcomeSubtitle;

  const hasPrimaryForm = authCaps.supportsPassword || authCaps.supportsEmailOtp;
  const hasSecondaryMethods = authCaps.oauthProviders.length > 0 || authCaps.supportsPasskey;

  return (
    <AuthShell headline={headline} subtitle={subtitle} noticeText={noticeText}>
      {!authCaps.hasAnyMethod ? (
        <CalloutBanner tone="warning" className="w-full">
          {m.auth.noAuthMethodsNotice}
        </CalloutBanner>
      ) : isInitialSetup ? (
        <div className="flex w-full flex-col gap-3">
          {authCaps.supportsPassword && (
            <form className="flex w-full flex-col gap-2.5" onSubmit={(event) => void handleRegister(event)}>
              <Input
                type="email"
                autoComplete="email"
                autoFocus
                required
                placeholder={m.auth.emailPlaceholder}
                aria-label={m.auth.emailLabel}
                value={email}
                onChange={(event) => setEmail(event.target.value)}
                disabled={submitting}
                className="login-input"
              />
              <Input
                type="password"
                autoComplete="new-password"
                required
                placeholder={m.auth.passwordPlaceholder}
                aria-label={m.auth.passwordLabel}
                value={password}
                onChange={(event) => setPassword(event.target.value)}
                disabled={submitting}
                className="login-input"
              />
              <Input
                type="text"
                autoComplete="name"
                placeholder={m.auth.displayNamePlaceholder}
                aria-label={m.auth.displayNameLabel}
                value={displayName}
                onChange={(event) => setDisplayName(event.target.value)}
                disabled={submitting}
                className="login-input"
              />
              <LegalConsentField
                documents={authCaps.requiredLegalDocuments}
                checked={legalAccepted}
                onCheckedChange={setLegalAccepted}
                disabled={submitting}
              />
              <Button
                type="submit"
                variant="primary"
                size="md"
                loading={submitting}
                disabled={!email.trim() || !password || (authCaps.requiredLegalDocuments.length > 0 && !legalAccepted)}
                className="mt-1 h-[38px] w-full rounded-[var(--radius-md)]"
              >
                {m.auth.initialSetupSubmit}
              </Button>
            </form>
          )}

          {authCaps.supportsPassword && authCaps.oauthProviders.length > 0 && (
            <div className="my-1 flex items-center gap-3 text-[12px] text-ink-3">
              <span className="h-px flex-1 bg-line" />
              <span>{m.common.or}</span>
              <span className="h-px flex-1 bg-line" />
            </div>
          )}

          <OAuthProviderButtons
            providers={authCaps.oauthProviders}
            returnTo={returnTo}
            inviteToken={inviteTokenFromQuery}
            signupInviteCode=""
            disabled={submitting}
            onNavigate={onOAuthNavigate}
          />
        </div>
      ) : viewMode === 'register' && authCaps.supportsPassword ? (
        <form className="flex w-full flex-col gap-2.5" onSubmit={(event) => void handleRegister(event)}>
          <Input
            type="email"
            autoComplete="email"
            required
            placeholder={m.auth.emailPlaceholder}
            aria-label={m.auth.emailLabel}
            value={email}
            onChange={(event) => setEmail(event.target.value)}
            disabled={submitting}
            className="login-input"
          />
          <Input
            type="password"
            autoComplete="new-password"
            required
            placeholder={m.auth.passwordPlaceholder}
            aria-label={m.auth.passwordLabel}
            value={password}
            onChange={(event) => setPassword(event.target.value)}
            disabled={submitting}
            className="login-input"
          />
          <Input
            type="text"
            autoComplete="name"
            placeholder={m.auth.displayNamePlaceholder}
            aria-label={m.auth.displayNameLabel}
            value={displayName}
            onChange={(event) => setDisplayName(event.target.value)}
            disabled={submitting}
            className="login-input"
          />
          <Input
            type="text"
            placeholder={m.auth.teamNamePlaceholder}
            aria-label={m.auth.teamNameLabel}
            value={teamDisplayName}
            onChange={(event) => setTeamDisplayName(event.target.value)}
            disabled={submitting}
            className="login-input"
          />
          <Input
            type="text"
            placeholder={m.auth.inviteCodePlaceholder}
            aria-label={m.auth.inviteCodeLabel}
            value={inviteCode}
            onChange={(event) => setInviteCode(event.target.value)}
            disabled={submitting}
            className="login-input"
          />
          <LegalConsentField
            documents={authCaps.requiredLegalDocuments}
            checked={legalAccepted}
            onCheckedChange={setLegalAccepted}
            disabled={submitting}
          />
          <Button
            type="submit"
            variant="primary"
            size="md"
            loading={submitting}
            disabled={!email.trim() || !password || (authCaps.requiredLegalDocuments.length > 0 && !legalAccepted)}
            className="mt-1 h-[38px] w-full rounded-[var(--radius-md)]"
          >
            {m.auth.signUp}
          </Button>
          <button
            type="button"
            className="mt-1 cursor-pointer text-[13px] text-ink-3 hover:text-ink"
            onClick={() => {
              setRuntimeNotice(null);
              setLegalAccepted(false);
              setViewMode('login');
            }}
          >
            {m.auth.switchToLogin}
          </button>
        </form>
      ) : (
        <div className="flex w-full flex-col gap-3">
          {authCaps.supportsPassword && authCaps.supportsEmailOtp && (
            <div className="flex justify-center">
              <SegmentedTabs<LoginTab>
                value={loginTab}
                onValueChange={setLoginTab}
                items={[
                  { value: 'password', label: m.auth.tabPassword },
                  { value: 'otp', label: m.auth.tabOtp },
                ]}
              />
            </div>
          )}

          {hasPrimaryForm && effectiveLoginTab === 'password' && authCaps.supportsPassword && (
            <form className="flex w-full flex-col gap-2.5" onSubmit={(event) => void handlePasswordLogin(event)}>
              <Input
                type="email"
                autoComplete="email"
                autoFocus
                required
                placeholder={m.auth.emailPlaceholder}
                aria-label={m.auth.emailLabel}
                value={email}
                onChange={(event) => setEmail(event.target.value)}
                disabled={submitting}
                className="login-input"
              />
              <Input
                type="password"
                autoComplete="current-password"
                required
                placeholder={m.auth.passwordPlaceholder}
                aria-label={m.auth.passwordLabel}
                value={password}
                onChange={(event) => setPassword(event.target.value)}
                disabled={submitting}
                className="login-input"
              />
              <Button
                type="submit"
                variant="primary"
                size="md"
                loading={submitting}
                disabled={!email.trim() || !password}
                className="mt-1 h-[38px] w-full rounded-[var(--radius-md)]"
              >
                {m.auth.signIn}
              </Button>
            </form>
          )}

          {hasPrimaryForm && effectiveLoginTab === 'otp' && authCaps.supportsEmailOtp && (
            <form className="flex w-full flex-col gap-2.5" onSubmit={(event) => void handleVerifyOtp(event)}>
              <div className="flex items-center gap-2">
                <Input
                  type="email"
                  autoComplete="email"
                  required
                  placeholder={m.auth.emailPlaceholder}
                  aria-label={m.auth.emailLabel}
                  value={email}
                  onChange={(event) => setEmail(event.target.value)}
                  disabled={submitting}
                  className="login-input flex-1"
                />
                <Button
                  type="button"
                  variant="secondary"
                  size="md"
                  disabled={submitting || !email.trim() || otpCooldown > 0}
                  onClick={() => void handleSendOtp()}
                  className="h-9 shrink-0 rounded-[var(--radius-md)] px-3.5"
                >
                  {otpCooldown > 0 ? `${otpCooldown}s` : otpChallengeId ? m.auth.resendOtp : m.auth.sendOtp}
                </Button>
              </div>
              {showInviteCodeInput ? (
                <Input
                  type="text"
                  placeholder={m.auth.inviteCodePlaceholder}
                  aria-label={m.auth.inviteCodeLabel}
                  value={inviteCode}
                  onChange={(event) => setInviteCode(event.target.value)}
                  disabled={submitting}
                  className="login-input"
                />
              ) : (
                !authCaps.openSignup &&
                !inviteTokenFromQuery && (
                  <button
                    type="button"
                    className="self-start cursor-pointer text-[12px] text-ink-3 hover:text-ink"
                    onClick={() => setShowInviteCodeInput(true)}
                  >
                    {m.auth.haveInviteCode}
                  </button>
                )
              )}
              {otpChallengeId && (
                <>
                  <Input
                    type="text"
                    inputMode="numeric"
                    autoComplete="one-time-code"
                    required
                    placeholder={m.auth.otpCodePlaceholder}
                    aria-label={m.auth.otpCodeLabel}
                    value={otpCode}
                    onChange={(event) => setOtpCode(event.target.value)}
                    disabled={submitting}
                    className="login-input"
                  />
                  <Button
                    type="submit"
                    variant="primary"
                    size="md"
                    loading={submitting}
                    disabled={!otpCode.trim()}
                    className="mt-1 h-[38px] w-full rounded-[var(--radius-md)]"
                  >
                    {m.auth.verifyOtp}
                  </Button>
                </>
              )}
            </form>
          )}

          {hasPrimaryForm && hasSecondaryMethods && (
            <div className="my-1 flex items-center gap-3 text-[12px] text-ink-3">
              <span className="h-px flex-1 bg-line" />
              <span>{m.common.or}</span>
              <span className="h-px flex-1 bg-line" />
            </div>
          )}

          <OAuthProviderButtons
            providers={authCaps.oauthProviders}
            returnTo={returnTo}
            inviteToken={inviteTokenFromQuery}
            signupInviteCode={inviteCode.trim()}
            disabled={submitting}
            onNavigate={onOAuthNavigate}
          />

          {authCaps.supportsPasskey && (
            <Button
              type="button"
              variant="secondary"
              size="md"
              disabled={submitting}
              onClick={() => void handlePasskeyLogin()}
              className="h-[38px] w-full rounded-[var(--radius-md)]"
            >
              <KeyRound size={15} />
              {m.auth.signInWithPasskey}
            </Button>
          )}

          {(canSelfRegisterPassword || enabledAuthViews.length > 0) && (
            <div className="mt-2 flex flex-wrap items-center justify-center gap-x-4 gap-y-1 text-[13px] text-ink-3">
              {canSelfRegisterPassword && (
                <button
                  type="button"
                  className="cursor-pointer hover:text-ink"
                  onClick={() => {
                    setRuntimeNotice(null);
                    setLegalAccepted(false);
                    setViewMode('register');
                  }}
                >
                  {m.auth.switchToRegister}
                </button>
              )}
              {enabledAuthViews.map((extView) => (
                <button
                  key={extView.id}
                  type="button"
                  className="cursor-pointer hover:text-ink"
                  onClick={() => {
                    setRuntimeNotice(null);
                    setActiveExtViewId(extView.id);
                  }}
                >
                  {extView.getTriggerLabel(locale)}
                </button>
              ))}
            </div>
          )}
        </div>
      )}
    </AuthShell>
  );
}
