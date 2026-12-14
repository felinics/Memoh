import { create } from '@bufbuild/protobuf';
import {
  AuthOutcome,
  LegalDocumentSchema,
  MemohApiError,
  PendingSignupSchema,
  SignupWorkspaceMode,
  TenancyMode,
} from '@memoh/api-sdk';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import {
  Outlet,
  RouterProvider,
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  useLocation,
} from '@tanstack/react-router';
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { toast } from 'sonner';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { ADMISSION_DENIED_CODE, LEGAL_ACCEPTANCE_REQUIRED_CODE } from '#shared/api/errors';
import { getMessages, setActiveLocale } from '#shared/i18n';
import {
  LoginPage,
  type LoginAlternateView,
  type LoginAlternateViewRenderProps,
  type LoginPageProps,
} from './LoginPage';

const mocks = vi.hoisted(() => ({
  getSiteMeta: vi.fn<() => Promise<unknown>>(),
  loginWithPassword: vi.fn<(req: unknown) => Promise<unknown>>(),
  registerWithPassword: vi.fn<(req: unknown) => Promise<unknown>>(),
  sendEmailOTP: vi.fn<(req: unknown) => Promise<unknown>>(),
  verifyEmailOTP: vi.fn<(req: unknown) => Promise<unknown>>(),
  beginPasskeyLogin: vi.fn<() => Promise<unknown>>(),
  finishPasskeyLogin: vi.fn<(req: unknown) => Promise<unknown>>(),
  getPendingSignup: vi.fn<() => Promise<unknown>>(),
  completeSignup: vi.fn<(req: unknown) => Promise<unknown>>(),
  cancelPendingSignup: vi.fn<() => Promise<unknown>>(),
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
    getPendingSignup: mocks.getPendingSignup,
    completeSignup: mocks.completeSignup,
    cancelPendingSignup: mocks.cancelPendingSignup,
  },
}));

const CUSTOM_ACCESS_OUTCOME: AuthOutcome = AuthOutcome.UNSPECIFIED;

function MockAccessRequestView({ email, onBackToLogin }: LoginAlternateViewRenderProps) {
  return (
    <div>
      <div data-testid="alternate-auth-view">Access request form for {email || 'guest'}</div>
      <button type="button" onClick={onBackToLogin}>
        Return to login
      </button>
    </div>
  );
}

const mockAlternateAuthViews: readonly LoginAlternateView[] = [
  {
    id: 'access-request',
    triggerLabel: 'Request access',
    title: 'Request early access',
    subtitle: 'Leave your email and we will notify you.',
    render: (props) => <MockAccessRequestView {...props} />,
  },
];

function SignupCompleteEcho() {
  const location = useLocation();
  return <div data-testid="signup-complete-route">{`${location.pathname}${location.searchStr}`}</div>;
}

function renderLoginPage(options?: {
  readonly initialEntry?: string;
  readonly loginProps?: LoginPageProps;
  readonly onOAuthNavigate?: (url: string) => void;
}) {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });

  const rootRoute = createRootRoute({
    component: () => <Outlet />,
  });
  const loginRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/login',
    component: () => <LoginPage onOAuthNavigate={options?.onOAuthNavigate} {...options?.loginProps} />,
  });
  const signupCompleteRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/signup/complete',
    component: SignupCompleteEcho,
  });
  const homeRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/',
    component: () => <div data-testid="home-route">Home</div>,
  });
  const notificationsRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/notifications',
    component: () => <div data-testid="notifications-route">Notifications</div>,
  });

  const router = createRouter({
    routeTree: rootRoute.addChildren([loginRoute, signupCompleteRoute, homeRoute, notificationsRoute]),
    history: createMemoryHistory({
      initialEntries: [options?.initialEntry ?? '/login'],
    }),
  });

  return render(
    <QueryClientProvider client={qc}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  );
}

describe('LoginPage', () => {
  beforeEach(() => {
    window.localStorage.clear();
    setActiveLocale('en-US');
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
    expect(screen.queryByPlaceholderText('How we should address you')).toBeNull();
    expect(screen.queryByRole('checkbox')).toBeNull();

    fireEvent.change(screen.getByLabelText('Email address'), { target: { value: 'owner@example.com' } });
    fireEvent.change(screen.getByLabelText('Password'), { target: { value: 'StrongPass123!' } });
    fireEvent.click(screen.getByRole('button', { name: 'Create owner account' }));

    await waitFor(() => {
      expect(mocks.registerWithPassword).toHaveBeenCalledWith(
        expect.objectContaining({
          email: 'owner@example.com',
          password: 'StrongPass123!',
          displayName: '',
          teamDisplayName: '',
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

  it('displays Zod FieldError validation alert on invalid email address before calling RPC', async () => {
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'oss',
      cellId: 'self-hosted',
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

    fireEvent.change(await screen.findByLabelText('Email address'), { target: { value: 'not-an-email' } });
    fireEvent.change(screen.getByLabelText('Password'), { target: { value: 'SecretPass123!' } });
    fireEvent.click(screen.getByRole('button', { name: 'Sign in' }));

    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toBe(getMessages('en-US').auth_validationInvalidEmail());
    expect(mocks.loginWithPassword).not.toHaveBeenCalled();
  });

  it('displays localized Zod validation alert in zh-CN and lets OTP step 2 return to edit email', async () => {
    setActiveLocale('zh-CN');
    const zh = getMessages('zh-CN');
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'oss',
      cellId: 'self-hosted',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US', 'zh-CN', 'ja-JP'],
      capabilities: {
        openSignup: true,
        waitlistEnabled: false,
        allowTeamInviteSignup: false,
        authMethods: ['password', 'email_otp'],
        features: [],
        tenancyMode: TenancyMode.SINGLE,
        needsInitialSetup: false,
      },
    });
    mocks.sendEmailOTP.mockResolvedValue({ challengeId: 'chal_edit_1' });

    renderLoginPage();

    fireEvent.change(await screen.findByLabelText(zh.auth_emailLabel()), { target: { value: 'invalid' } });
    fireEvent.change(screen.getByLabelText(zh.auth_passwordLabel()), { target: { value: 'SecretPass123!' } });
    fireEvent.click(screen.getByRole('button', { name: zh.auth_signIn() }));

    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toBe(zh.auth_validationInvalidEmail());

    // Switch to OTP tab, send code, then click Edit to return to Step 1 email input.
    fireEvent.click(screen.getByRole('tab', { name: zh.auth_tabOtp() }));
    fireEvent.change(screen.getByLabelText(zh.auth_emailLabel()), { target: { value: 'alice@example.com' } });
    fireEvent.click(screen.getByRole('button', { name: zh.auth_sendOtp() }));

    expect(await screen.findByRole('button', { name: zh.auth_verifyOtp() })).toBeTruthy();
    expect(screen.getByText('alice@example.com')).toBeTruthy();

    fireEvent.click(screen.getByRole('button', { name: zh.common_edit() }));
    const editableInput = await screen.findByLabelText<HTMLInputElement>(zh.auth_emailLabel());
    expect(editableInput.value).toBe('alice@example.com');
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

    const oidcButton = await screen.findByRole('button', { name: 'Continue with OIDC' });
    expect(screen.queryByLabelText('Password')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Send code' })).toBeNull();

    fireEvent.click(oidcButton);
    expect(onOAuthNavigate).toHaveBeenCalledWith(
      '/auth/v1/oauth/oidc/start?return_to=%2Fnotifications&invite_token=inv_99&locale=en-US',
    );
  });

  it('renders custom OIDC display name from oauthProviderDisplayNames', async () => {
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'oss',
      cellId: 'self-hosted',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US'],
      capabilities: {
        openSignup: false,
        waitlistEnabled: false,
        allowTeamInviteSignup: false,
        authMethods: ['oauth_oidc'],
        oauthProviderDisplayNames: { oidc: 'Authelia' },
        features: [],
        tenancyMode: TenancyMode.SINGLE,
        needsInitialSetup: false,
      },
    });

    const onOAuthNavigate = vi.fn<(url: string) => void>();
    renderLoginPage({ onOAuthNavigate });

    const autheliaButton = await screen.findByRole('button', { name: 'Continue with Authelia' });
    fireEvent.click(autheliaButton);
    expect(onOAuthNavigate).toHaveBeenCalledWith('/auth/v1/oauth/oidc/start?locale=en-US');
  });

  it('renders custom SPI OAuth provider with humanized fallback and display name override', async () => {
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'oss',
      cellId: 'self-hosted',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US'],
      capabilities: {
        openSignup: false,
        waitlistEnabled: false,
        allowTeamInviteSignup: false,
        authMethods: ['oauth_corp_sso'],
        features: [],
        tenancyMode: TenancyMode.SINGLE,
        needsInitialSetup: false,
      },
    });

    renderLoginPage();
    expect(await screen.findByRole('button', { name: 'Continue with Corp Sso' })).toBeTruthy();

    cleanup();

    mocks.getSiteMeta.mockResolvedValue({
      edition: 'oss',
      cellId: 'self-hosted',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US'],
      capabilities: {
        openSignup: false,
        waitlistEnabled: false,
        allowTeamInviteSignup: false,
        authMethods: ['oauth_corp_sso'],
        oauthProviderDisplayNames: { corp_sso: 'Acme Corp' },
        features: [],
        tenancyMode: TenancyMode.SINGLE,
        needsInitialSetup: false,
      },
    });

    renderLoginPage();
    expect(await screen.findByRole('button', { name: 'Continue with Acme Corp' })).toBeTruthy();
  });

  it('renders localized zh-CN OAuth button copy for default OIDC and custom display name', async () => {
    setActiveLocale('zh-CN');
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'oss',
      cellId: 'self-hosted',
      defaultLocale: 'zh-CN',
      supportedLocales: ['en-US', 'zh-CN', 'ja-JP'],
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

    renderLoginPage();
    expect(await screen.findByRole('button', { name: '\u4f7f\u7528 OIDC \u7ee7\u7eed' })).toBeTruthy();

    cleanup();

    mocks.getSiteMeta.mockResolvedValue({
      edition: 'oss',
      cellId: 'self-hosted',
      defaultLocale: 'zh-CN',
      supportedLocales: ['en-US', 'zh-CN', 'ja-JP'],
      capabilities: {
        openSignup: false,
        waitlistEnabled: false,
        allowTeamInviteSignup: false,
        authMethods: ['oauth_oidc'],
        oauthProviderDisplayNames: { oidc: 'Authelia' },
        features: [],
        tenancyMode: TenancyMode.SINGLE,
        needsInitialSetup: false,
      },
    });

    renderLoginPage();
    expect(await screen.findByRole('button', { name: '\u4f7f\u7528 Authelia \u7ee7\u7eed' })).toBeTruthy();
  });

  it('renders OTP-only flow with invite code toggle and neutral extraAuthViews via matchAuthOutcome', async () => {
    const user = userEvent.setup();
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
    mocks.verifyEmailOTP.mockResolvedValue({ outcome: CUSTOM_ACCESS_OUTCOME });

    renderLoginPage({
      loginProps: {
        extraAuthViews: mockAlternateAuthViews,
        matchAuthOutcome: (outcome) =>
          outcome === CUSTOM_ACCESS_OUTCOME
            ? { viewId: 'access-request', noticeText: 'Signups currently require approval.' }
            : null,
      },
    });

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

    const otpGroup = await screen.findByLabelText('Verification code');
    const otpSlots = within(otpGroup).getAllByRole('textbox');
    expect(otpSlots).toHaveLength(6);
    await user.click(otpSlots[0]);
    await user.paste('123456');
    await user.click(screen.getByRole('button', { name: 'Verify & sign in' }));

    expect(await screen.findByTestId('alternate-auth-view')).toBeTruthy();
    expect(screen.getByText('Access request form for bob@example.com')).toBeTruthy();
    expect(screen.getByText('Signups currently require approval.')).toBeTruthy();

    fireEvent.click(screen.getByRole('button', { name: 'Return to login' }));
    expect(await screen.findByRole('button', { name: 'Request access' })).toBeTruthy();
  });

  it('activates extraAuthViews on matched query outcome and matchAuthError', async () => {
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'hosted',
      cellId: 'us-east-1',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US'],
      capabilities: {
        openSignup: false,
        waitlistEnabled: true,
        allowTeamInviteSignup: false,
        authMethods: ['password'],
        features: [],
        tenancyMode: TenancyMode.MULTI,
        needsInitialSetup: false,
      },
    });
    mocks.loginWithPassword.mockRejectedValueOnce(
      new MemohApiError({
        code: ADMISSION_DENIED_CODE,
        kind: 'permission_denied',
        status: 403,
        message: 'Admission denied',
        retryable: false,
        retryAfterMs: null,
        requestId: null,
        traceId: null,
        fieldViolations: [],
        metadata: {},
        cause: undefined,
      }),
    );

    renderLoginPage({
      initialEntry: '/login?outcome=CUSTOM_APPROVAL',
      loginProps: {
        extraAuthViews: mockAlternateAuthViews,
        matchAuthOutcome: (outcome) =>
          outcome === 'CUSTOM_APPROVAL'
            ? { viewId: 'access-request', noticeText: 'Approval required before sign-in.' }
            : null,
        matchAuthError: (error) =>
          error instanceof MemohApiError && error.code === ADMISSION_DENIED_CODE
            ? { viewId: 'access-request', noticeText: 'Request access to continue.' }
            : null,
      },
    });

    expect(await screen.findByTestId('alternate-auth-view')).toBeTruthy();
    expect(screen.getByText('Approval required before sign-in.')).toBeTruthy();

    fireEvent.click(screen.getByRole('button', { name: 'Return to login' }));
    expect(await screen.findByRole('button', { name: 'Sign in' })).toBeTruthy();

    fireEvent.change(screen.getByLabelText('Email address'), { target: { value: 'carol@example.com' } });
    fireEvent.change(screen.getByLabelText('Password'), { target: { value: 'Pass1234!' } });
    fireEvent.click(screen.getByRole('button', { name: 'Sign in' }));

    expect(await screen.findByTestId('alternate-auth-view')).toBeTruthy();
    expect(screen.getByText('Access request form for carol@example.com')).toBeTruthy();
    expect(screen.getByText('Request access to continue.')).toBeTruthy();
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

  it('opens an inline consent dialog on OTP AUTH_OUTCOME_SIGNUP_REQUIRED and completes signup to return_to', async () => {
    const user = userEvent.setup();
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
    mocks.getPendingSignup.mockResolvedValue({
      pendingSignup: create(PendingSignupSchema, {
        email: 'newuser@example.com',
        authMethod: 'EMAIL_OTP',
        workspaceMode: SignupWorkspaceMode.CREATE_PERSONAL,
        locale: 'en-US',
        returnTo: '/',
        requiredLegalDocuments: [
          create(LegalDocumentSchema, {
            type: 'terms_of_service',
            version: '2026-12-01',
            url: 'https://example.com/legal/terms',
          }),
          create(LegalDocumentSchema, {
            type: 'privacy_policy',
            version: '2026-12-01',
            url: 'https://example.com/legal/privacy',
          }),
        ],
      }),
    });
    mocks.completeSignup.mockResolvedValue({
      outcome: AuthOutcome.AUTHENTICATED,
      activeTeamId: 'team_otp_new',
      returnTo: '/',
    });

    renderLoginPage({ initialEntry: '/login?return_to=%2Fnotifications' });

    fireEvent.change(await screen.findByLabelText('Email address'), { target: { value: 'newuser@example.com' } });
    fireEvent.click(screen.getByRole('button', { name: 'Send code' }));

    const otpGroup = await screen.findByLabelText('Verification code');
    const otpSlots = within(otpGroup).getAllByRole('textbox');
    await user.click(otpSlots[0]);
    await user.paste('654321');
    await user.click(screen.getByRole('button', { name: 'Verify & sign in' }));

    const dialog = await screen.findByRole('dialog');
    expect(dialog.className).toContain('login-scope');
    expect(dialog.className).toContain('login-dialog-popup');
    expect(await within(dialog).findByText('newuser@example.com')).toBeTruthy();
    expect(within(dialog).getByRole('link', { name: 'Terms of Service' }).getAttribute('href')).toBe(
      'https://example.com/legal/terms',
    );
    expect(within(dialog).queryByRole('textbox')).toBeNull();
    expect(within(dialog).queryByRole('checkbox')).toBeNull();
    expect(screen.queryByTestId('signup-complete-route')).toBeNull();

    await user.click(within(dialog).getByRole('button', { name: 'Agree & create account' }));

    await waitFor(() => {
      expect(mocks.completeSignup).toHaveBeenCalledWith({
        displayName: '',
        teamDisplayName: '',
        locale: 'en-US',
        acceptedAgreements: [
          { type: 'terms_of_service', version: '2026-12-01' },
          { type: 'privacy_policy', version: '2026-12-01' },
        ],
      });
    });
    expect(await screen.findByTestId('notifications-route')).toBeTruthy();
  });

  it('opens a consent dialog on password registration submit and handles stale agreement recovery', async () => {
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

    expect(screen.queryByPlaceholderText('How we should address you')).toBeNull();
    expect(screen.queryByLabelText('Signup invite code')).toBeNull();
    expect(screen.queryByRole('checkbox')).toBeNull();

    fireEvent.change(screen.getByLabelText('Email address'), { target: { value: 'pw@example.com' } });
    fireEvent.change(screen.getByLabelText('Password'), { target: { value: 'StrongPass123!' } });

    const submitButton = screen.getByRole<HTMLButtonElement>('button', { name: 'Create account' });
    expect(submitButton.disabled).toBe(false);
    fireEvent.click(submitButton);

    const dialog = await screen.findByRole('dialog');
    expect(dialog.className).toContain('login-scope');
    expect(dialog.className).toContain('login-dialog-popup');
    expect(mocks.registerWithPassword).not.toHaveBeenCalled();
    expect(within(dialog).getByText('pw@example.com')).toBeTruthy();
    expect(within(dialog).getByRole('link', { name: 'Terms of Service' }).getAttribute('href')).toBe(
      'https://example.com/legal/terms',
    );
    expect(within(dialog).queryByRole('checkbox')).toBeNull();

    fireEvent.click(within(dialog).getByRole('button', { name: 'Agree & create account' }));

    expect(await within(dialog).findByText(/The required documents have been updated/)).toBeTruthy();
    await waitFor(() => {
      expect(within(dialog).getByRole('link', { name: 'Terms of Service' }).getAttribute('href')).toBe(
        'https://example.com/legal/terms-v2',
      );
    });

    fireEvent.click(within(dialog).getByRole('button', { name: 'Agree & create account' }));

    await waitFor(() => {
      expect(mocks.registerWithPassword).toHaveBeenLastCalledWith(
        expect.objectContaining({
          email: 'pw@example.com',
          displayName: '',
          teamDisplayName: '',
          acceptedAgreements: [
            { type: 'terms_of_service', version: '2026-12-15' },
            { type: 'privacy_policy', version: '2026-12-15' },
          ],
        }),
      );
    });
    expect(await screen.findByTestId('home-route')).toBeTruthy();
  });

  it('closes the password consent dialog and shows inline password errors on server invalid_input', async () => {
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
        tenancyMode: TenancyMode.MULTI,
        needsInitialSetup: false,
        requireSignupConfirmation: true,
        requiredLegalDocuments: [
          { type: 'terms_of_service', version: '2026-12-01', url: 'https://example.com/legal/terms' },
        ],
      },
    });
    mocks.registerWithPassword.mockRejectedValueOnce(
      new MemohApiError({
        code: 'iam.invalid_input',
        kind: 'invalid_input',
        status: 400,
        message: 'password too short',
        retryable: false,
        retryAfterMs: null,
        requestId: null,
        traceId: null,
        fieldViolations: [
          {
            field: 'password',
            code: 'min_length',
            description: 'password must be at least 12 characters',
            params: { min: '12' },
          },
        ],
        metadata: {},
        cause: undefined,
      }),
    );

    renderLoginPage();

    fireEvent.click(await screen.findByRole('button', { name: "Don't have an account? Sign up" }));
    fireEvent.change(screen.getByLabelText('Email address'), { target: { value: 'pw@example.com' } });
    fireEvent.change(screen.getByLabelText('Password'), { target: { value: 'short' } });
    fireEvent.click(screen.getByRole('button', { name: 'Create account' }));

    const dialog = await screen.findByRole('dialog');
    fireEvent.click(within(dialog).getByRole('button', { name: 'Agree & create account' }));

    await waitFor(() => {
      expect(screen.queryByRole('dialog')).toBeNull();
    });
    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toContain('12');
  });

  it('spins only the clicked Send code button during OTP send and disables sibling inputs', async () => {
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'oss',
      cellId: 'local',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US'],
      capabilities: {
        tenancyMode: TenancyMode.SINGLE,
        authMethods: ['password', 'email_otp'],
        openSignup: false,
      },
    });

    let resolveOtp!: (val: unknown) => void;
    mocks.sendEmailOTP.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolveOtp = resolve;
        }),
    );

    renderLoginPage();

    fireEvent.click(await screen.findByRole('tab', { name: 'Email code' }));
    const emailInput = screen.getByLabelText<HTMLInputElement>('Email address');
    fireEvent.change(emailInput, { target: { value: 'otp@example.com' } });

    const sendBtn = screen.getByRole<HTMLButtonElement>('button', { name: 'Send code' });
    fireEvent.click(sendBtn);

    await waitFor(() => {
      expect(sendBtn.getAttribute('data-loading')).toBe('true');
      expect(emailInput.disabled).toBe(true);
    });

    resolveOtp({ challengeId: 'chal_1' });

    const verifyBtn = await screen.findByRole<HTMLButtonElement>('button', { name: 'Verify & sign in' });
    expect(verifyBtn.getAttribute('data-loading')).toBeNull();
  });

  it('unmasks static login chrome and unblocks the brand logo while keeping password inputs blocked', async () => {
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'oss',
      cellId: 'local',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US'],
      capabilities: {
        tenancyMode: TenancyMode.SINGLE,
        authMethods: ['password', 'email_otp'],
        openSignup: true,
      },
    });
    mocks.sendEmailOTP.mockResolvedValue({ challengeId: 'chal_replay_1' });

    const { container } = renderLoginPage();

    const signInButton = await screen.findByRole('button', { name: 'Sign in' });
    const heading = screen.getByRole('heading', { level: 1 });
    const passwordTab = screen.getByRole('tab', { name: 'Password' });
    const otpTab = screen.getByRole('tab', { name: 'Email code' });
    const logoImg = container.querySelector('img');
    const emailInput = screen.getByLabelText('Email address');
    const passwordInput = screen.getByLabelText('Password');

    expect(heading.closest('[data-sentry-unmask]')).toBeTruthy();
    expect(signInButton.closest('[data-sentry-unmask]')).toBeTruthy();
    expect(passwordTab.querySelector('[data-sentry-unmask]')).toBeTruthy();
    expect(otpTab.querySelector('[data-sentry-unmask]')).toBeTruthy();
    expect(logoImg?.hasAttribute('data-sentry-unblock')).toBe(true);
    expect(emailInput.closest('[data-sentry-unmask]')).toBeNull();
    expect(passwordInput.closest('[data-sentry-unmask]')).toBeNull();
    expect(passwordInput.closest('[data-sentry-block]')).toBeTruthy();

    fireEvent.click(otpTab);
    const sendCodeButton = screen.getByRole('button', { name: 'Send code' });
    expect(sendCodeButton.closest('[data-sentry-unmask]')).toBeTruthy();

    fireEvent.change(screen.getByLabelText('Email address'), { target: { value: 'private-otp@example.com' } });
    fireEvent.click(sendCodeButton);

    const verifyButton = await screen.findByRole('button', { name: 'Verify & sign in' });
    const editButton = screen.getByRole('button', { name: 'Edit' });
    const otpEmailDisplay = screen.getByText('private-otp@example.com');
    const otpGroup = screen.getByLabelText('Verification code');

    expect(verifyButton.closest('[data-sentry-unmask]')).toBeTruthy();
    expect(editButton.closest('[data-sentry-unmask]')).toBeTruthy();
    expect(otpEmailDisplay.closest('[data-sentry-unmask]')).toBeNull();
    expect(otpGroup.closest('[data-sentry-block]')).toBeTruthy();
  });

  it('returns OTP step 2 to step 1 with invite input revealed on INVITE_REQUIRED', async () => {
    const user = userEvent.setup();
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'hosted',
      cellId: 'us-east-1',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US'],
      capabilities: {
        openSignup: false,
        waitlistEnabled: false,
        allowTeamInviteSignup: false,
        authMethods: ['email_otp'],
        features: [],
        tenancyMode: TenancyMode.MULTI,
        needsInitialSetup: false,
      },
    });
    mocks.sendEmailOTP.mockResolvedValue({ challengeId: 'chal_invite_req' });
    mocks.verifyEmailOTP.mockResolvedValue({ outcome: AuthOutcome.INVITE_REQUIRED });

    renderLoginPage();

    const emailInput = await screen.findByLabelText<HTMLInputElement>('Email address');
    fireEvent.change(emailInput, { target: { value: 'newuser@example.com' } });
    fireEvent.click(screen.getByRole('button', { name: 'Send code' }));

    const otpGroup = await screen.findByLabelText('Verification code');
    const otpSlots = within(otpGroup).getAllByRole('textbox');
    await user.click(otpSlots[0]);
    await user.paste('654321');
    await user.click(screen.getByRole('button', { name: 'Verify & sign in' }));

    const inviteInput = await screen.findByLabelText<HTMLInputElement>('Signup invite code');
    expect(inviteInput).toBeTruthy();
    expect(screen.queryByLabelText('Verification code')).toBeNull();
    expect(screen.getByLabelText<HTMLInputElement>('Email address').value).toBe('newuser@example.com');
    expect(screen.getByText(getMessages('en-US').auth_inviteRequiredNotice())).toBeTruthy();
  });

  it('surfaces unmounted email/invite field violations as toast during OTP step 2 verification', async () => {
    const user = userEvent.setup();
    const toastErrorSpy = vi.spyOn(toast, 'error').mockImplementation(() => 'toast-id');
    try {
      mocks.getSiteMeta.mockResolvedValue({
        edition: 'hosted',
        cellId: 'us-east-1',
        defaultLocale: 'en-US',
        supportedLocales: ['en-US'],
        capabilities: {
          openSignup: false,
          waitlistEnabled: false,
          allowTeamInviteSignup: false,
          authMethods: ['email_otp'],
          features: [],
          tenancyMode: TenancyMode.MULTI,
          needsInitialSetup: false,
        },
      });
      mocks.sendEmailOTP.mockResolvedValue({ challengeId: 'chal_step2_err' });
      mocks.verifyEmailOTP.mockRejectedValueOnce(
        new MemohApiError({
          code: 'INVALID_ARGUMENT',
          kind: 'invalid_input',
          status: 400,
          message: 'Validation failed',
          retryable: false,
          retryAfterMs: null,
          requestId: null,
          traceId: null,
          fieldViolations: [
            {
              field: 'signup_invite_code',
              code: 'invalid_reference',
              description: 'Invite code has expired',
              params: {},
            },
          ],
          metadata: {},
          cause: undefined,
        }),
      );

      renderLoginPage();

      fireEvent.change(await screen.findByLabelText('Email address'), {
        target: { value: 'step2@example.com' },
      });
      fireEvent.click(screen.getByRole('button', { name: 'Send code' }));

      const otpGroup = await screen.findByLabelText('Verification code');
      const otpSlots = within(otpGroup).getAllByRole('textbox');
      await user.click(otpSlots[0]);
      await user.paste('123456');
      await user.click(screen.getByRole('button', { name: 'Verify & sign in' }));

      await waitFor(() => {
        expect(toastErrorSpy).toHaveBeenCalledWith(
          getMessages('en-US').error_fieldSummary({
            field: getMessages('en-US').auth_inviteCodeLabel(),
            reason: getMessages('en-US').error_violation_invalid_reference(),
          }),
        );
      });
    } finally {
      toastErrorSpy.mockRestore();
    }
  });
});
