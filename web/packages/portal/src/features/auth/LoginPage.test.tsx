import { AuthOutcome, MemohApiError, TenancyMode } from '@memoh/api-sdk';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { MemoryRouter, Route, Routes, useLocation } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { LEGAL_ACCEPTANCE_REQUIRED_CODE } from '#shared/api/errors';
import {
  PortalExtensionsProvider,
  resolvePortalExtensions,
  type PortalAuthViewProps,
  type PortalPlugin,
} from '#shared/extensions/types';
import { I18nProvider } from '#shared/i18n';
import { LoginPage } from './LoginPage';

const mocks = vi.hoisted(() => ({
  getSiteMeta: vi.fn<() => Promise<unknown>>(),
  loginWithPassword: vi.fn<(req: unknown) => Promise<unknown>>(),
  registerWithPassword: vi.fn<(req: unknown) => Promise<unknown>>(),
  sendEmailOTP: vi.fn<(req: unknown) => Promise<unknown>>(),
  verifyEmailOTP: vi.fn<(req: unknown) => Promise<unknown>>(),
  beginPasskeyLogin: vi.fn<() => Promise<unknown>>(),
  finishPasskeyLogin: vi.fn<(req: unknown) => Promise<unknown>>(),
}));

vi.mock('#shared/api/clients', () => ({
  siteClient: {
    getSiteMeta: mocks.getSiteMeta,
  },
  authClient: {
    loginWithPassword: mocks.loginWithPassword,
    registerWithPassword: mocks.registerWithPassword,
    sendEmailOTP: mocks.sendEmailOTP,
    verifyEmailOTP: mocks.verifyEmailOTP,
    beginPasskeyLogin: mocks.beginPasskeyLogin,
    finishPasskeyLogin: mocks.finishPasskeyLogin,
  },
}));

function MockWaitlistView({ email, onBackToLogin }: PortalAuthViewProps) {
  return (
    <div>
      <div data-testid="waitlist-view">Waitlist form for {email || 'guest'}</div>
      <button type="button" onClick={onBackToLogin}>
        Return to login
      </button>
    </div>
  );
}

const mockWaitlistPlugin: PortalPlugin = {
  id: 'mock-waitlist',
  authViews: [
    {
      id: 'waitlist',
      triggerOutcome: 'WAITLIST_REQUIRED',
      isEnabled: (caps) => Boolean(caps?.waitlistEnabled),
      getTriggerLabel: () => 'Join the waitlist',
      getTitle: () => 'Request early access',
      getSubtitle: () => 'Leave your email and we will notify you.',
      getOutcomeNotice: () => 'Signups are currently gated by waitlist.',
      Component: MockWaitlistView,
    },
  ],
};

function SignupCompleteEcho() {
  const location = useLocation();
  return <div data-testid="signup-complete-route">{`${location.pathname}${location.search}`}</div>;
}

function renderLoginPage(options?: {
  readonly initialEntry?: string;
  readonly plugins?: readonly PortalPlugin[];
  readonly onOAuthNavigate?: (url: string) => void;
}) {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  const extensions = resolvePortalExtensions(options?.plugins ?? []);

  return render(
    <QueryClientProvider client={qc}>
      <I18nProvider>
        <PortalExtensionsProvider extensions={extensions}>
          <MemoryRouter initialEntries={[options?.initialEntry ?? '/login']}>
            <Routes>
              <Route path="/login" element={<LoginPage onOAuthNavigate={options?.onOAuthNavigate} />} />
              <Route path="/signup/complete" element={<SignupCompleteEcho />} />
              <Route path="/" element={<div data-testid="home-route">Home</div>} />
              <Route path="/notifications" element={<div data-testid="notifications-route">Notifications</div>} />
            </Routes>
          </MemoryRouter>
        </PortalExtensionsProvider>
      </I18nProvider>
    </QueryClientProvider>,
  );
}

describe('LoginPage', () => {
  beforeEach(() => {
    window.localStorage.clear();
    window.localStorage.setItem('memoh:locale', 'en-US');
    vi.clearAllMocks();
  });

  afterEach(() => {
    cleanup();
  });

  it('renders OSS initial setup owner registration flow when needsInitialSetup is true', async () => {
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'oss',
      cellId: 'self-hosted',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US', 'zh-CN', 'ja-JP'],
      capabilities: {
        openSignup: false,
        waitlistEnabled: false,
        allowTeamInviteSignup: false,
        authMethods: ['password'],
        features: [],
        tenancyMode: TenancyMode.SINGLE,
        needsInitialSetup: true,
      },
    });
    mocks.registerWithPassword.mockResolvedValue({
      outcome: AuthOutcome.AUTHENTICATED,
      activeTeamId: 'team_init',
    });

    renderLoginPage();

    expect(await screen.findByRole('heading', { name: 'Set up your Memoh instance' })).toBeTruthy();

    fireEvent.change(screen.getByLabelText('Email address'), { target: { value: 'owner@example.com' } });
    fireEvent.change(screen.getByLabelText('Password'), { target: { value: 'StrongPass123!' } });
    fireEvent.change(screen.getByLabelText('Display name'), { target: { value: 'Instance Owner' } });
    fireEvent.click(screen.getByRole('button', { name: 'Create owner account' }));

    await waitFor(() => {
      expect(mocks.registerWithPassword).toHaveBeenCalledWith(
        expect.objectContaining({
          email: 'owner@example.com',
          password: 'StrongPass123!',
          displayName: 'Instance Owner',
        }),
      );
    });
    expect(await screen.findByTestId('home-route')).toBeTruthy();
  });

  it('renders OSS password login flow and navigates to return_to after sign-in', async () => {
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'oss',
      cellId: 'self-hosted',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US'],
      capabilities: {
        openSignup: true,
        waitlistEnabled: false,
        allowTeamInviteSignup: true,
        authMethods: ['password'],
        features: [],
        tenancyMode: TenancyMode.SINGLE,
        needsInitialSetup: false,
      },
    });
    mocks.loginWithPassword.mockResolvedValue({
      outcome: AuthOutcome.AUTHENTICATED,
      activeTeamId: 'team_1',
    });

    renderLoginPage({ initialEntry: '/login?return_to=%2Fnotifications' });

    expect(await screen.findByRole('button', { name: 'Sign in' })).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Send code' })).toBeNull();

    fireEvent.change(screen.getByLabelText('Email address'), { target: { value: 'alice@example.com' } });
    fireEvent.change(screen.getByLabelText('Password'), { target: { value: 'SecretPass123!' } });
    fireEvent.click(screen.getByRole('button', { name: 'Sign in' }));

    await waitFor(() => {
      expect(mocks.loginWithPassword).toHaveBeenCalledWith({
        email: 'alice@example.com',
        password: 'SecretPass123!',
      });
    });
    expect(await screen.findByTestId('notifications-route')).toBeTruthy();
  });

  it('renders OIDC-only login without fabricating password/OTP forms and builds exact redirect URL', async () => {
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'oss',
      cellId: 'corp-sso',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US'],
      capabilities: {
        openSignup: false,
        waitlistEnabled: false,
        allowTeamInviteSignup: false,
        authMethods: ['oauth_oidc'],
        features: [],
        tenancyMode: TenancyMode.SINGLE,
        needsInitialSetup: false,
      },
    });

    const onOAuthNavigate = vi.fn<(url: string) => void>();
    renderLoginPage({
      initialEntry: '/login?return_to=%2Fnotifications&invite_token=inv_99',
      onOAuthNavigate,
    });

    const oidcButton = await screen.findByRole('button', { name: 'Continue with SSO / OIDC' });
    expect(screen.queryByLabelText('Password')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Send code' })).toBeNull();

    fireEvent.click(oidcButton);
    expect(onOAuthNavigate).toHaveBeenCalledWith(
      '/auth/v1/oauth/oidc/start?return_to=%2Fnotifications&invite_token=inv_99&locale=en-US',
    );
  });

  it('renders OTP-only flow with invite code toggle and waitlist plugin slot', async () => {
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'hosted',
      cellId: 'us-east-1',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US'],
      capabilities: {
        openSignup: false,
        waitlistEnabled: true,
        allowTeamInviteSignup: true,
        authMethods: ['email_otp'],
        features: [],
        tenancyMode: TenancyMode.MULTI,
        needsInitialSetup: false,
      },
    });
    mocks.sendEmailOTP.mockResolvedValue({ challengeId: 'chal_otp_1' });
    mocks.verifyEmailOTP.mockResolvedValue({ outcome: AuthOutcome.WAITLIST_REQUIRED });

    renderLoginPage({ plugins: [mockWaitlistPlugin] });

    expect(await screen.findByRole('button', { name: 'Send code' })).toBeTruthy();
    expect(screen.queryByLabelText('Password')).toBeNull();

    fireEvent.click(screen.getByRole('button', { name: 'Have an invite code?' }));
    fireEvent.change(screen.getByLabelText('Signup invite code'), { target: { value: 'BETA-2026' } });
    fireEvent.change(screen.getByLabelText('Email address'), { target: { value: 'bob@example.com' } });
    fireEvent.click(screen.getByRole('button', { name: 'Send code' }));

    await waitFor(() => {
      expect(mocks.sendEmailOTP).toHaveBeenCalledWith({
        email: 'bob@example.com',
        locale: 'en-US',
        teamInvitationToken: '',
        signupInviteCode: 'BETA-2026',
      });
    });

    const otpInput = await screen.findByLabelText('Verification code');
    fireEvent.change(otpInput, { target: { value: '123456' } });
    fireEvent.click(screen.getByRole('button', { name: 'Verify & sign in' }));

    expect(await screen.findByTestId('waitlist-view')).toBeTruthy();
    expect(screen.getByText('Signups are currently gated by waitlist.')).toBeTruthy();

    fireEvent.click(screen.getByRole('button', { name: 'Return to login' }));
    expect(await screen.findByRole('button', { name: 'Join the waitlist' })).toBeTruthy();
  });

  it('displays OAuth link required notice for ?error=iam.oauth_link_required', async () => {
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'oss',
      cellId: 'local',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US'],
      capabilities: {
        openSignup: true,
        waitlistEnabled: false,
        allowTeamInviteSignup: true,
        authMethods: ['password', 'oauth_github'],
        features: [],
        tenancyMode: TenancyMode.SINGLE,
        needsInitialSetup: false,
      },
    });

    renderLoginPage({ initialEntry: '/login?error=iam.oauth_link_required' });

    expect(
      await screen.findByText(/An account with this email already exists\. Sign in with your existing method first/),
    ).toBeTruthy();
  });

  it('displays invite required notice and opens invite code input for ?outcome=INVITE_REQUIRED', async () => {
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'hosted',
      cellId: 'local',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US'],
      capabilities: {
        openSignup: false,
        waitlistEnabled: false,
        allowTeamInviteSignup: true,
        authMethods: ['email_otp'],
        features: [],
        tenancyMode: TenancyMode.MULTI,
        needsInitialSetup: false,
      },
    });

    renderLoginPage({ initialEntry: '/login?outcome=INVITE_REQUIRED' });

    expect(
      await screen.findByText('Registration requires a valid team invitation or signup invite code.'),
    ).toBeTruthy();
    expect(screen.getByLabelText('Signup invite code')).toBeTruthy();
  });

  it('shows error banner with retry when GetSiteMeta fails and recovers on retry', async () => {
    mocks.getSiteMeta.mockRejectedValueOnce(new Error('network unavailable')).mockResolvedValueOnce({
      edition: 'oss',
      cellId: 'local',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US'],
      capabilities: {
        openSignup: false,
        waitlistEnabled: false,
        allowTeamInviteSignup: false,
        authMethods: ['password'],
        features: [],
        tenancyMode: TenancyMode.SINGLE,
        needsInitialSetup: false,
      },
    });

    renderLoginPage();

    expect(
      await screen.findByText('Unable to load site configuration. Check your connection and try again.'),
    ).toBeTruthy();

    fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    expect(await screen.findByRole('button', { name: 'Sign in' })).toBeTruthy();
  });

  it('shows noAuthMethodsNotice without fabricating any login form when authMethods is empty', async () => {
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'oss',
      cellId: 'locked',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US'],
      capabilities: {
        openSignup: false,
        waitlistEnabled: false,
        allowTeamInviteSignup: false,
        authMethods: [],
        features: [],
        tenancyMode: TenancyMode.SINGLE,
        needsInitialSetup: false,
      },
    });

    renderLoginPage();

    expect(await screen.findByText('No customer sign-in methods are enabled on this server.')).toBeTruthy();
    expect(screen.queryByLabelText('Email address')).toBeNull();
    expect(screen.queryByLabelText('Password')).toBeNull();
  });

  it('routes OTP AUTH_OUTCOME_SIGNUP_REQUIRED to /signup/complete preserving safe return_to', async () => {
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'hosted',
      cellId: 'us-east-1',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US'],
      capabilities: {
        openSignup: true,
        waitlistEnabled: false,
        allowTeamInviteSignup: true,
        authMethods: ['email_otp'],
        features: [],
        tenancyMode: TenancyMode.MULTI,
        needsInitialSetup: false,
        requireSignupConfirmation: true,
        requiredLegalDocuments: [],
      },
    });
    mocks.sendEmailOTP.mockResolvedValue({ challengeId: 'chal_signup_1' });
    mocks.verifyEmailOTP.mockResolvedValue({ outcome: AuthOutcome.SIGNUP_REQUIRED });

    renderLoginPage({ initialEntry: '/login?return_to=%2Fnotifications' });

    fireEvent.change(await screen.findByLabelText('Email address'), { target: { value: 'newuser@example.com' } });
    fireEvent.click(screen.getByRole('button', { name: 'Send code' }));

    fireEvent.change(await screen.findByLabelText('Verification code'), { target: { value: '654321' } });
    fireEvent.click(screen.getByRole('button', { name: 'Verify & sign in' }));

    const routeEcho = await screen.findByTestId('signup-complete-route');
    expect(routeEcho.textContent).toBe('/signup/complete?return_to=%2Fnotifications');
  });

  it('enforces explicit Clickwrap consent in password registration mode and handles stale agreement recovery', async () => {
    mocks.getSiteMeta
      .mockResolvedValueOnce({
        edition: 'oss',
        cellId: 'self-hosted',
        defaultLocale: 'en-US',
        supportedLocales: ['en-US'],
        capabilities: {
          openSignup: true,
          waitlistEnabled: false,
          allowTeamInviteSignup: true,
          authMethods: ['password'],
          features: [],
          tenancyMode: TenancyMode.MULTI,
          needsInitialSetup: false,
          requireSignupConfirmation: true,
          requiredLegalDocuments: [
            { type: 'terms_of_service', version: '2026-12-01', url: 'https://example.com/legal/terms' },
            { type: 'privacy_policy', version: '2026-12-01', url: 'https://example.com/legal/privacy' },
          ],
        },
      })
      .mockResolvedValueOnce({
        edition: 'oss',
        cellId: 'self-hosted',
        defaultLocale: 'en-US',
        supportedLocales: ['en-US'],
        capabilities: {
          openSignup: true,
          waitlistEnabled: false,
          allowTeamInviteSignup: true,
          authMethods: ['password'],
          features: [],
          tenancyMode: TenancyMode.MULTI,
          needsInitialSetup: false,
          requireSignupConfirmation: true,
          requiredLegalDocuments: [
            { type: 'terms_of_service', version: '2026-12-15', url: 'https://example.com/legal/terms-v2' },
            { type: 'privacy_policy', version: '2026-12-15', url: 'https://example.com/legal/privacy-v2' },
          ],
        },
      });

    mocks.registerWithPassword
      .mockRejectedValueOnce(
        new MemohApiError({
          code: LEGAL_ACCEPTANCE_REQUIRED_CODE,
          kind: 'invalid_input',
          status: 400,
          message: 'updated terms required',
          retryable: false,
          retryAfterMs: null,
          requestId: null,
          traceId: null,
          fieldViolations: [],
          metadata: {},
          cause: undefined,
        }),
      )
      .mockResolvedValueOnce({
        outcome: AuthOutcome.AUTHENTICATED,
        activeTeamId: 'team_pw_1',
      });

    renderLoginPage();

    fireEvent.click(await screen.findByRole('button', { name: "Don't have an account? Sign up" }));

    fireEvent.change(screen.getByLabelText('Email address'), { target: { value: 'pw@example.com' } });
    fireEvent.change(screen.getByLabelText('Password'), { target: { value: 'StrongPass123!' } });

    const submitButton = screen.getByRole<HTMLButtonElement>('button', { name: 'Create account' });
    const checkbox = screen.getByRole('checkbox', { name: /Terms of Service/i });
    expect(submitButton.disabled).toBe(true);
    expect(checkbox.getAttribute('aria-checked')).toBe('false');

    fireEvent.click(checkbox);
    expect(submitButton.disabled).toBe(false);
    fireEvent.click(submitButton);

    expect(await screen.findByText(/The required documents have been updated/)).toBeTruthy();
    await waitFor(() => {
      expect(screen.getByRole('link', { name: 'Terms of Service' }).getAttribute('href')).toBe(
        'https://example.com/legal/terms-v2',
      );
    });
    expect(screen.getByRole('checkbox').getAttribute('aria-checked')).toBe('false');
    expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Create account' }).disabled).toBe(true);

    fireEvent.click(screen.getByRole('checkbox'));
    fireEvent.click(screen.getByRole('button', { name: 'Create account' }));

    await waitFor(() => {
      expect(mocks.registerWithPassword).toHaveBeenLastCalledWith(
        expect.objectContaining({
          email: 'pw@example.com',
          acceptedAgreements: [
            { type: 'terms_of_service', version: '2026-12-15' },
            { type: 'privacy_policy', version: '2026-12-15' },
          ],
        }),
      );
    });
    expect(await screen.findByTestId('home-route')).toBeTruthy();
  });
});
