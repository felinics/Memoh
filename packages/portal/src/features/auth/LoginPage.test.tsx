import { create } from '@bufbuild/protobuf';
import {
  AuthOutcome,
  LegalDocumentSchema,
  MemohApiError,
  PendingSignupSchema,
  SignupTeamMode,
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
import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { toast } from 'sonner';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { ADMISSION_DENIED_CODE, LEGAL_ACCEPTANCE_REQUIRED_CODE } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import {
  SUPPORTED_LOCALES,
  clearPreLoginLocaleOverride,
  getActiveLocale,
  getMessages,
  readPreLoginLocaleOverride,
  setActiveLocale,
} from '#shared/i18n';
import { resetLoginLocaleState } from '#shared/auth/loginLocale';
import {
  LoginPage,
  type LoginAlternateView,
  type LoginAlternateViewRenderProps,
  type LoginPageProps,
} from './LoginPage';

const mocks = vi.hoisted(() => ({
  getSiteMeta: vi.fn<() => Promise<unknown>>(),
  updateMyProfile: vi.fn<(req: unknown) => Promise<unknown>>(),
  loginWithPassword: vi.fn<(req: unknown) => Promise<unknown>>(),
  registerWithPassword: vi.fn<(req: unknown) => Promise<unknown>>(),
  sendEmailOTP: vi.fn<(req: unknown, options?: { readonly signal?: AbortSignal }) => Promise<unknown>>(),
  verifyEmailOTP: vi.fn<(req: unknown) => Promise<unknown>>(),
  beginPasskeyLogin: vi.fn<(req: unknown, options?: { readonly signal?: AbortSignal }) => Promise<unknown>>(),
  finishPasskeyLogin: vi.fn<(req: unknown) => Promise<unknown>>(),
  getPendingSignup: vi.fn<() => Promise<unknown>>(),
  completeSignup: vi.fn<(req: unknown) => Promise<unknown>>(),
  cancelPendingSignup: vi.fn<() => Promise<unknown>>(),
}));

vi.mock('#shared/api/clients', () => ({
  siteClient: {
    getSiteMeta: mocks.getSiteMeta,
  },
  accountClient: {
    updateMyProfile: mocks.updateMyProfile,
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

function LoginHelpEcho() {
  const location = useLocation();
  return <div data-testid="login-help-route">{`${location.pathname}${location.searchStr}`}</div>;
}

function renderLoginPage(options?: {
  readonly initialEntry?: string;
  readonly loginProps?: LoginPageProps;
  readonly onOAuthNavigate?: (url: string) => void;
  readonly queryClient?: QueryClient;
}) {
  const qc =
    options?.queryClient ??
    new QueryClient({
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
  const loginHelpRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/login/help',
    component: LoginHelpEcho,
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
    routeTree: rootRoute.addChildren([loginRoute, loginHelpRoute, signupCompleteRoute, homeRoute, notificationsRoute]),
    history: createMemoryHistory({
      initialEntries: [options?.initialEntry ?? '/login'],
    }),
  });

  const rendered = render(
    <QueryClientProvider client={qc}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  );
  return { ...rendered, router };
}

describe('LoginPage', () => {
  beforeEach(() => {
    window.localStorage.clear();
    setActiveLocale('en-US');
    vi.resetAllMocks();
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

    // Switch to OTP tab, send code, then click Back to return to Step 1 email input.
    fireEvent.click(screen.getByRole('tab', { name: zh.auth_tabOtp() }));
    fireEvent.change(screen.getByLabelText(zh.auth_emailLabel()), { target: { value: 'alice@example.com' } });
    fireEvent.click(screen.getByRole('button', { name: zh.auth_sendOtp() }));

    expect(await screen.findByRole('heading', { name: zh.auth_otpCodeTitle() })).toBeTruthy();
    expect(screen.getByText('alice@example.com')).toBeTruthy();

    fireEvent.click(screen.getByRole('button', { name: zh.common_back() }));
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
      expect(mocks.sendEmailOTP).toHaveBeenCalledWith(
        {
          email: 'bob@example.com',
          locale: 'en-US',
          teamInvitationToken: '',
          signupInviteCode: 'BETA-2026',
        },
        { signal: expect.any(AbortSignal) },
      );
    });

    const otpGroup = await screen.findByLabelText('Verification code');
    const otpSlots = within(otpGroup).getAllByRole('textbox');
    expect(otpSlots).toHaveLength(6);
    await user.click(otpSlots[0]);
    await user.paste('123456');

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
        teamMode: SignupTeamMode.CREATE_PERSONAL,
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

    expect(await screen.findByRole('heading', { name: 'Enter the code' })).toBeTruthy();
    expect(screen.getByLabelText('Verification code')).toBeTruthy();
  });

  it('unmasks static login chrome and unblocks the interactive hero bots while keeping password inputs blocked', async () => {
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
    const botsContainer = container.querySelector('.login-bots');
    const botSvgs = botsContainer?.querySelectorAll('svg') ?? [];
    const emailInput = screen.getByLabelText('Email address');
    const passwordInput = screen.getByLabelText('Password');

    expect(heading.closest('[data-sentry-unmask]')).toBeTruthy();
    expect(signInButton.closest('[data-sentry-unmask]')).toBeTruthy();
    expect(passwordTab.querySelector('[data-sentry-unmask]')).toBeTruthy();
    expect(otpTab.querySelector('[data-sentry-unmask]')).toBeTruthy();
    expect(botsContainer?.hasAttribute('data-sentry-unblock')).toBe(true);
    expect(botSvgs).toHaveLength(3);
    for (const svg of botSvgs) {
      expect(svg.hasAttribute('data-sentry-unblock')).toBe(true);
    }
    expect(emailInput.closest('[data-sentry-unmask]')).toBeNull();
    expect(passwordInput.closest('[data-sentry-unmask]')).toBeNull();
    expect(passwordInput.closest('[data-sentry-block]')).toBeTruthy();

    fireEvent.click(otpTab);
    const sendCodeButton = screen.getByRole('button', { name: 'Send code' });
    expect(sendCodeButton.closest('[data-sentry-unmask]')).toBeTruthy();

    fireEvent.change(screen.getByLabelText('Email address'), { target: { value: 'private-otp@example.com' } });
    fireEvent.click(sendCodeButton);

    const codeHeading = await screen.findByRole('heading', { name: 'Enter the code' });
    const backButton = screen.getByRole('button', { name: 'Back' });
    const otpEmailDisplay = screen.getByText('private-otp@example.com');
    const otpGroup = screen.getByLabelText('Verification code');

    expect(codeHeading.closest('[data-sentry-unmask]')).toBeTruthy();
    expect(backButton.closest('[data-sentry-unmask]')).toBeTruthy();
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

  it('disables mobile text rewriting on auth inputs and sets keyboard hints', async () => {
    mocks.getSiteMeta.mockResolvedValue(passwordAndOtpSiteMeta());

    renderLoginPage();

    const emailInput = await screen.findByLabelText<HTMLInputElement>('Email address');
    expect(emailInput.getAttribute('inputmode')).toBe('email');
    expect(emailInput.getAttribute('autocapitalize')).toBe('none');
    expect(emailInput.getAttribute('autocorrect')).toBe('off');
    expect(emailInput.getAttribute('spellcheck')).toBe('false');
    expect(emailInput.getAttribute('enterkeyhint')).toBe('next');

    const passwordInput = screen.getByLabelText<HTMLInputElement>('Password');
    expect(passwordInput.getAttribute('autocapitalize')).toBe('none');
    expect(passwordInput.getAttribute('spellcheck')).toBe('false');
    expect(passwordInput.getAttribute('enterkeyhint')).toBe('go');

    fireEvent.click(screen.getByRole('tab', { name: 'Email code' }));
    const otpEmailInput = screen.getByLabelText<HTMLInputElement>('Email address');
    expect(otpEmailInput.getAttribute('inputmode')).toBe('email');
    expect(otpEmailInput.getAttribute('enterkeyhint')).toBe('send');
  });

  it('keeps the login form usable with an inline retry banner when a site config refresh fails', async () => {
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    mocks.getSiteMeta.mockResolvedValueOnce(passwordAndOtpSiteMeta());

    renderLoginPage({ queryClient: qc });
    expect(await screen.findByRole('button', { name: 'Sign in' })).toBeTruthy();

    mocks.getSiteMeta.mockRejectedValueOnce(new Error('network unavailable'));
    await act(async () => {
      await qc.refetchQueries({ queryKey: portalQueryKeys.siteMeta });
    });

    expect(await screen.findByText(/Unable to load site configuration/)).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Sign in' })).toBeTruthy();
    expect(screen.getByLabelText('Email address')).toBeTruthy();

    mocks.getSiteMeta.mockResolvedValueOnce(passwordAndOtpSiteMeta());
    fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    await waitFor(() => {
      expect(screen.queryByText(/Unable to load site configuration/)).toBeNull();
    });
    expect(screen.getByRole('button', { name: 'Sign in' })).toBeTruthy();
  });

  it('lets the user leave the email-code tab while a code send is pending and drops its late result', async () => {
    mocks.getSiteMeta.mockResolvedValue(passwordAndOtpSiteMeta());
    let resolveOtp!: (val: unknown) => void;
    mocks.sendEmailOTP.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolveOtp = resolve;
        }),
    );

    renderLoginPage();

    fireEvent.click(await screen.findByRole('tab', { name: 'Email code' }));
    fireEvent.change(screen.getByLabelText('Email address'), { target: { value: 'otp@example.com' } });
    const sendBtn = screen.getByRole('button', { name: 'Send code' });
    fireEvent.click(sendBtn);
    await waitFor(() => {
      expect(sendBtn.getAttribute('data-loading')).toBe('true');
    });

    const passwordTab = screen.getByRole<HTMLButtonElement>('tab', { name: 'Password' });
    expect(passwordTab.disabled).toBe(false);
    fireEvent.click(passwordTab);

    const signInBtn = await screen.findByRole<HTMLButtonElement>('button', { name: 'Sign in' });
    expect(screen.getByLabelText<HTMLInputElement>('Email address').disabled).toBe(false);
    const callOptions = mocks.sendEmailOTP.mock.calls[0]?.[1];
    expect(callOptions?.signal?.aborted).toBe(true);

    await act(async () => {
      resolveOtp({ challengeId: 'chal_late' });
      await Promise.resolve();
    });

    fireEvent.click(screen.getByRole('tab', { name: 'Email code' }));
    expect(screen.queryByRole('heading', { name: 'Enter the code' })).toBeNull();
    expect(screen.getByRole('button', { name: 'Send code' })).toBeTruthy();
    expect(signInBtn).toBeTruthy();
  });

  it('allows Back while a code resend is pending and ignores the late resend result', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      mocks.getSiteMeta.mockResolvedValue(otpOnlySiteMeta());
      mocks.sendEmailOTP.mockResolvedValueOnce({ challengeId: 'chal_first' });
      let resolveResend!: (val: unknown) => void;
      mocks.sendEmailOTP.mockImplementationOnce(
        () =>
          new Promise((resolve) => {
            resolveResend = resolve;
          }),
      );

      renderLoginPage();

      fireEvent.change(await screen.findByLabelText('Email address'), { target: { value: 'resend@example.com' } });
      fireEvent.click(screen.getByRole('button', { name: 'Send code' }));
      expect(await screen.findByRole('heading', { name: 'Enter the code' })).toBeTruthy();

      await act(async () => {
        await vi.advanceTimersByTimeAsync(61_000);
      });
      fireEvent.click(await screen.findByRole('button', { name: 'Resend code' }));
      await waitFor(() => {
        expect(mocks.sendEmailOTP).toHaveBeenCalledTimes(2);
      });

      const backBtn = screen.getByRole<HTMLButtonElement>('button', { name: 'Back' });
      expect(backBtn.disabled).toBe(false);
      fireEvent.click(backBtn);

      const emailInput = await screen.findByLabelText<HTMLInputElement>('Email address');
      expect(emailInput.value).toBe('resend@example.com');
      expect(emailInput.disabled).toBe(false);

      await act(async () => {
        resolveResend({ challengeId: 'chal_late_resend' });
        await Promise.resolve();
      });
      expect(screen.queryByRole('heading', { name: 'Enter the code' })).toBeNull();
    } finally {
      vi.useRealTimers();
    }
  });

  it('auto-verifies on 6-digit OTP entry and renders an invalid code inline under the input instead of a toast', async () => {
    const user = userEvent.setup();
    const toastErrorSpy = vi.spyOn(toast, 'error').mockImplementation(() => 'toast-id');
    try {
      mocks.getSiteMeta.mockResolvedValue(otpOnlySiteMeta());
      mocks.sendEmailOTP.mockResolvedValue({ challengeId: 'chal_bad_code' });
      mocks.verifyEmailOTP.mockRejectedValueOnce(
        new MemohApiError({
          code: 'iam.otp_invalid',
          kind: 'unauthenticated',
          status: 401,
          message: 'invalid or expired verification challenge',
          retryable: false,
          retryAfterMs: null,
          requestId: null,
          traceId: null,
          fieldViolations: [],
          metadata: {},
          cause: undefined,
        }),
      );

      renderLoginPage();

      fireEvent.change(await screen.findByLabelText('Email address'), { target: { value: 'code@example.com' } });
      fireEvent.click(screen.getByRole('button', { name: 'Send code' }));

      const otpGroup = await screen.findByLabelText('Verification code');
      const otpSlots = within(otpGroup).getAllByRole<HTMLInputElement>('textbox');
      await user.click(otpSlots[0]);
      await user.paste('000000');

      const alert = await screen.findByRole('alert');
      expect(alert.textContent).toBe(getMessages('en-US').error_code_iam_otp_invalid());
      expect(toastErrorSpy).not.toHaveBeenCalled();

      // Slots clear on failed attempt so the user can enter a fresh code immediately.
      await waitFor(() => {
        expect(otpSlots[0]?.value).toBe('');
      });

      await user.type(otpSlots[0], '1');
      await waitFor(() => {
        expect(screen.queryByRole('alert')).toBeNull();
      });
    } finally {
      toastErrorSpy.mockRestore();
    }
  });

  it('shows method-chooser-first stage with Google promoted to primary pill and supports Back during pending OTP send', async () => {
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'hosted',
      cellId: 'us-east-1',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US'],
      capabilities: {
        openSignup: true,
        waitlistEnabled: false,
        allowTeamInviteSignup: true,
        authMethods: ['oauth_github', 'oauth_google', 'email_otp', 'password'],
        features: [],
        tenancyMode: TenancyMode.MULTI,
        needsInitialSetup: false,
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

    const googleBtn = await screen.findByRole('button', { name: 'Continue with Google' });
    const githubBtn = screen.getByRole('button', { name: 'Continue with GitHub' });
    const emailBtn = screen.getByRole('button', { name: 'Continue with email' });

    // Google is promoted to the solid primary pill and ordered ahead of other OAuth providers.
    expect(googleBtn.className).toContain('login-primary-btn');
    expect(githubBtn.className).toContain('login-oauth-btn');
    expect(Boolean(googleBtn.compareDocumentPosition(githubBtn) & Node.DOCUMENT_POSITION_FOLLOWING)).toBe(true);
    expect(screen.queryByLabelText('Email address')).toBeNull();

    // Enter email stage via method chooser.
    fireEvent.click(emailBtn);
    expect(await screen.findByLabelText('Email address')).toBeTruthy();

    fireEvent.click(screen.getByRole('tab', { name: 'Email code' }));
    fireEvent.change(screen.getByLabelText('Email address'), { target: { value: 'chooser@example.com' } });
    fireEvent.click(screen.getByRole('button', { name: 'Send code' }));

    await waitFor(() => {
      expect(mocks.sendEmailOTP).toHaveBeenCalledTimes(1);
    });

    // Back renders centered inside the form column (not page corner chrome), stays enabled while send_otp is pending, and returns cleanly to the method chooser.
    const backBtn = screen.getByRole<HTMLButtonElement>('button', { name: 'Back' });
    expect(backBtn.closest('.login-flow')).toBeTruthy();
    expect(backBtn.className).toContain('login-quiet-btn');
    expect(backBtn.disabled).toBe(false);
    fireEvent.click(backBtn);

    expect(await screen.findByRole('button', { name: 'Continue with email' })).toBeTruthy();
    const callOptions = mocks.sendEmailOTP.mock.calls[0]?.[1];
    expect(callOptions?.signal?.aborted).toBe(true);

    await act(async () => {
      resolveOtp({ challengeId: 'chal_aborted_method_back' });
      await Promise.resolve();
    });
    expect(screen.queryByRole('heading', { name: 'Enter the code' })).toBeNull();
  });

  it('pops history only once when PendingSignupDialog returns INVITE_REQUIRED from OTP code step', async () => {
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
        authMethods: ['oauth_google', 'email_otp'],
        features: [],
        tenancyMode: TenancyMode.MULTI,
        needsInitialSetup: false,
      },
    });
    mocks.sendEmailOTP.mockResolvedValue({ challengeId: 'chal_pending_inv' });
    mocks.verifyEmailOTP.mockResolvedValue({ outcome: AuthOutcome.SIGNUP_REQUIRED });
    mocks.getPendingSignup.mockResolvedValue({
      pendingSignup: create(PendingSignupSchema, {
        email: 'invited@example.com',
        teamMode: SignupTeamMode.CREATE_PERSONAL,
        returnTo: '/',
        requiredLegalDocuments: [],
      }),
    });
    mocks.completeSignup.mockResolvedValue({ outcome: AuthOutcome.INVITE_REQUIRED });

    const { router } = renderLoginPage();
    const backSpy = vi.spyOn(router.history, 'back');

    // Method chooser -> email form -> OTP code step -> PendingSignupDialog -> INVITE_REQUIRED.
    fireEvent.click(await screen.findByRole('button', { name: 'Continue with email' }));
    fireEvent.change(await screen.findByLabelText('Email address'), { target: { value: 'invited@example.com' } });
    fireEvent.click(screen.getByRole('button', { name: 'Send code' }));

    const otpGroup = await screen.findByLabelText('Verification code');
    const otpSlots = within(otpGroup).getAllByRole('textbox');
    await user.click(otpSlots[0]);
    await user.paste('654321');

    const dialog = await screen.findByRole('dialog');
    await user.click(within(dialog).getByRole('button', { name: 'Create account' }));

    expect(await screen.findByLabelText('Signup invite code')).toBeTruthy();
    expect(backSpy).toHaveBeenCalledTimes(1);
    expect(router.state.location.pathname).toBe('/login');
  });

  it('allows OAuth users landing on ?outcome=INVITE_REQUIRED to return to the method chooser with their invite code', async () => {
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'hosted',
      cellId: 'us-east-1',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US'],
      capabilities: {
        openSignup: false,
        waitlistEnabled: false,
        allowTeamInviteSignup: false,
        authMethods: ['oauth_google', 'email_otp'],
        features: [],
        tenancyMode: TenancyMode.MULTI,
        needsInitialSetup: false,
      },
    });
    const onOAuthNavigate = vi.fn<(url: string) => void>();

    const { router } = renderLoginPage({
      initialEntry: '/login?outcome=INVITE_REQUIRED',
      onOAuthNavigate,
    });
    const backSpy = vi.spyOn(router.history, 'back');

    const inviteInput = await screen.findByLabelText('Signup invite code');
    fireEvent.change(inviteInput, { target: { value: 'INV-77' } });

    const backBtn = screen.getByRole('button', { name: 'Back' });
    fireEvent.click(backBtn);

    const googleBtn = await screen.findByRole('button', { name: 'Continue with Google' });
    expect(backSpy).not.toHaveBeenCalled();
    expect(router.state.location.pathname).toBe('/login');

    fireEvent.click(googleBtn);
    expect(onOAuthNavigate).toHaveBeenCalledWith('/auth/v1/oauth/google/start?signup_invite_code=INV-77&locale=en-US');
  });

  it('shows the localized expired MFA notice when redirected with ?error=iam.mfa_expired', async () => {
    mocks.getSiteMeta.mockResolvedValue(passwordAndOtpSiteMeta());

    renderLoginPage({ initialEntry: '/login?error=iam.mfa_expired' });

    expect(await screen.findByText('This verification has expired. Sign in again to continue.')).toBeTruthy();
  });

  it('tracks forward/back flow direction and invokes WAAPI header FLIP on section offsetTop shift', async () => {
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'oss',
      cellId: 'local',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US'],
      capabilities: {
        tenancyMode: TenancyMode.SINGLE,
        authMethods: ['password', 'oauth_google'],
        openSignup: false,
      },
    });

    const cancelSpy = vi.fn<() => void>();
    const animateSpy = vi.fn<() => { readonly cancel: () => void }>(() => ({ cancel: cancelSpy }));
    const originalAnimateDescriptor = Object.getOwnPropertyDescriptor(HTMLElement.prototype, 'animate');
    Object.defineProperty(HTMLElement.prototype, 'animate', {
      configurable: true,
      writable: true,
      value: animateSpy,
    });

    try {
      const { container } = renderLoginPage({ initialEntry: '/login' });
      const continueEmailBtn = await screen.findByRole('button', { name: 'Continue with email' });
      const section = container.querySelector('section')!;
      let fakeTop = 180;
      Object.defineProperty(section, 'offsetTop', {
        configurable: true,
        get: () => fakeTop,
      });

      expect(container.querySelector('.login-flow')?.getAttribute('data-direction')).toBe('initial');

      fakeTop = 140;
      fireEvent.click(continueEmailBtn);
      await screen.findByLabelText('Email address');
      expect(container.querySelector('.login-flow')?.getAttribute('data-direction')).toBe('forward');
      expect(animateSpy).toHaveBeenCalled();

      fakeTop = 180;
      fireEvent.click(screen.getByRole('button', { name: 'Back' }));
      await screen.findByRole('button', { name: 'Continue with email' });
      expect(container.querySelector('.login-flow')?.getAttribute('data-direction')).toBe('back');
    } finally {
      if (originalAnimateDescriptor) {
        Object.defineProperty(HTMLElement.prototype, 'animate', originalAnimateDescriptor);
      } else {
        Reflect.deleteProperty(HTMLElement.prototype, 'animate');
      }
    }
  });

  it('persists an explicit pre-login language selection via UpdateMyProfile on sign-in', async () => {
    const user = userEvent.setup();
    resetLoginLocaleState('logout');
    clearPreLoginLocaleOverride();
    mocks.getSiteMeta.mockResolvedValue({
      ...passwordAndOtpSiteMeta(),
      capabilities: {
        ...passwordAndOtpSiteMeta().capabilities,
        features: [],
      },
    });
    mocks.loginWithPassword.mockResolvedValue({
      outcome: AuthOutcome.AUTHENTICATED,
      activeTeamId: 'team_1',
      user: { id: 'usr_loc_1', locale: 'en-US' },
    });
    mocks.updateMyProfile.mockResolvedValue({
      user: { id: 'usr_loc_1', locale: 'zh-CN' },
    });

    renderLoginPage({ initialEntry: '/login' });

    await screen.findByLabelText('Email address');
    const zhLabel = SUPPORTED_LOCALES.find((entry) => entry.code === 'zh-CN')?.label ?? 'zh-CN';
    const langSelect = screen.getByRole('combobox', { name: 'Display language' });
    await user.click(langSelect);
    await user.click(await screen.findByRole('option', { name: zhLabel }));

    expect(getActiveLocale()).toBe('zh-CN');
    expect(readPreLoginLocaleOverride()).toBe('zh-CN');

    const localized = getMessages();
    fireEvent.change(screen.getByLabelText(localized.auth_emailLabel()), { target: { value: 'alice@example.com' } });
    fireEvent.change(screen.getByLabelText(localized.auth_passwordLabel()), { target: { value: 'secret123!' } });
    fireEvent.click(screen.getByRole('button', { name: localized.auth_signIn() }));

    await waitFor(() => {
      expect(mocks.loginWithPassword).toHaveBeenCalledWith({
        email: 'alice@example.com',
        password: 'secret123!',
      });
      expect(mocks.updateMyProfile).toHaveBeenCalledWith({ locale: 'zh-CN' });
    });
    expect(readPreLoginLocaleOverride()).toBeNull();
    expect(getActiveLocale()).toBe('zh-CN');
    resetLoginLocaleState('logout');
  });

  describe('passkey Conditional UI', () => {
    const originalPublicKeyCredential = window.PublicKeyCredential;
    const originalCredentials = navigator.credentials;

    class MockPublicKeyCredential {
      readonly id: string;
      readonly rawId: ArrayBuffer;
      readonly type = 'public-key' as const;
      readonly response: AuthenticatorAssertionResponse;

      static isConditionalMediationAvailable?: () => Promise<boolean>;

      constructor(id: string) {
        this.id = id;
        this.rawId = new Uint8Array([1, 2, 3]).buffer;
        this.response = {
          authenticatorData: new Uint8Array([4, 5]).buffer,
          clientDataJSON: new Uint8Array([6, 7]).buffer,
          signature: new Uint8Array([8, 9]).buffer,
          userHandle: new Uint8Array([10]).buffer,
        };
      }
    }

    function installPasskeyBrowser(getMock: (opts?: CredentialRequestOptions) => Promise<Credential | null>) {
      MockPublicKeyCredential.isConditionalMediationAvailable = () => Promise.resolve(true);
      Object.defineProperty(window, 'PublicKeyCredential', {
        configurable: true,
        writable: true,
        value: MockPublicKeyCredential,
      });
      Object.defineProperty(navigator, 'credentials', {
        configurable: true,
        writable: true,
        value: { get: getMock, create: vi.fn<() => Promise<Credential | null>>() },
      });
    }

    afterEach(() => {
      MockPublicKeyCredential.isConditionalMediationAvailable = undefined;
      Object.defineProperty(window, 'PublicKeyCredential', {
        configurable: true,
        writable: true,
        value: originalPublicKeyCredential,
      });
      Object.defineProperty(navigator, 'credentials', {
        configurable: true,
        writable: true,
        value: originalCredentials,
      });
    });

    it('sets email webauthn autocomplete and signs in automatically via Conditional UI', async () => {
      let resolveConditional!: (cred: Credential | null) => void;
      const getMock = vi.fn<(opts?: CredentialRequestOptions) => Promise<Credential | null>>().mockImplementation(
        () =>
          new Promise<Credential | null>((resolve) => {
            resolveConditional = resolve;
          }),
      );
      installPasskeyBrowser(getMock);

      mocks.getSiteMeta.mockResolvedValue({
        edition: 'oss',
        cellId: 'local',
        defaultLocale: 'en-US',
        supportedLocales: ['en-US'],
        capabilities: {
          tenancyMode: TenancyMode.SINGLE,
          authMethods: ['password', 'email_otp', 'passkey'],
          features: ['iam.passkey'],
          openSignup: false,
        },
      });
      mocks.beginPasskeyLogin.mockResolvedValue({
        challengeId: 'chl_cond_1',
        optionsJson: JSON.stringify({ publicKey: { challenge: 'AQID', rpId: 'localhost' } }),
      });
      mocks.finishPasskeyLogin.mockResolvedValue({
        outcome: AuthOutcome.AUTHENTICATED,
        activeTeamId: 'team_cond',
      });

      renderLoginPage();

      const emailInput = await screen.findByLabelText<HTMLInputElement>('Email address');
      expect(emailInput.autocomplete).toBe('email webauthn');

      await waitFor(() => {
        expect(mocks.beginPasskeyLogin).toHaveBeenCalledTimes(1);
        expect(getMock).toHaveBeenCalledTimes(1);
      });
      const firstCallOpts = getMock.mock.calls[0]?.[0] as CredentialRequestOptions | undefined;
      expect(firstCallOpts?.mediation).toBe('conditional');

      // Switching between Password and Email code tabs preserves Conditional UI without re-calling BeginPasskeyLogin.
      fireEvent.click(screen.getByRole('tab', { name: 'Email code' }));
      expect(screen.getByLabelText<HTMLInputElement>('Email address').autocomplete).toBe('email webauthn');
      expect(mocks.beginPasskeyLogin).toHaveBeenCalledTimes(1);

      act(() => {
        resolveConditional(new MockPublicKeyCredential('cred-autofill'));
      });

      await waitFor(() => {
        expect(mocks.finishPasskeyLogin).toHaveBeenCalledWith(
          expect.objectContaining({
            challengeId: 'chl_cond_1',
          }),
        );
      });
      expect(await screen.findByTestId('home-route')).toBeTruthy();
    });

    it('awaits aborted Conditional UI settlement before explicit Passkey login and reuses the cached challenge', async () => {
      let conditionalSignal: AbortSignal | undefined;
      let releaseConditionalAbort!: () => void;
      let explicitStartedBeforeAbortSettled = false;
      let conditionalSettled = false;

      const getMock = vi
        .fn<(opts?: CredentialRequestOptions) => Promise<Credential | null>>()
        .mockImplementation((opts?: CredentialRequestOptions) => {
          if (opts?.mediation === 'conditional') {
            conditionalSignal = opts.signal;
            return new Promise<Credential | null>((_resolve, reject) => {
              opts.signal?.addEventListener('abort', () => {
                releaseConditionalAbort = () => {
                  conditionalSettled = true;
                  reject(new DOMException('Aborted', 'AbortError'));
                };
              });
            });
          }
          if (!conditionalSettled) {
            explicitStartedBeforeAbortSettled = true;
          }
          return Promise.resolve(new MockPublicKeyCredential('cred-explicit'));
        });
      installPasskeyBrowser(getMock);

      mocks.getSiteMeta.mockResolvedValue({
        edition: 'oss',
        cellId: 'local',
        defaultLocale: 'en-US',
        supportedLocales: ['en-US'],
        capabilities: {
          tenancyMode: TenancyMode.SINGLE,
          authMethods: ['password', 'passkey'],
          features: ['iam.passkey'],
          openSignup: false,
        },
      });
      mocks.beginPasskeyLogin.mockResolvedValue({
        challengeId: 'chl_cond',
        optionsJson: JSON.stringify({ publicKey: { challenge: 'AQID', rpId: 'localhost' } }),
      });
      mocks.finishPasskeyLogin.mockResolvedValue({
        outcome: AuthOutcome.AUTHENTICATED,
        activeTeamId: 'team_explicit',
      });

      renderLoginPage();

      await waitFor(() => {
        expect(getMock).toHaveBeenCalledTimes(1);
      });
      expect(conditionalSignal?.aborted).toBe(false);

      fireEvent.click(screen.getByRole('button', { name: 'Sign in with Passkey' }));

      await waitFor(() => {
        expect(conditionalSignal?.aborted).toBe(true);
      });
      // Explicit navigator.credentials.get must NOT fire until the aborted conditional ceremony finishes settling.
      expect(getMock).toHaveBeenCalledTimes(1);

      act(() => {
        releaseConditionalAbort();
      });

      await waitFor(() => {
        expect(mocks.finishPasskeyLogin).toHaveBeenCalledWith(
          expect.objectContaining({
            challengeId: 'chl_cond',
          }),
        );
      });
      expect(explicitStartedBeforeAbortSettled).toBe(false);
      expect(mocks.beginPasskeyLogin).toHaveBeenCalledTimes(1);
      expect(await screen.findByTestId('home-route')).toBeTruthy();
    });

    it('re-arms Conditional UI using the cached challenge after a failed password sign-in', async () => {
      const getMock = vi.fn<(opts?: CredentialRequestOptions) => Promise<Credential | null>>().mockImplementation(
        (opts?: CredentialRequestOptions) =>
          new Promise<Credential | null>((_resolve, reject) => {
            opts?.signal?.addEventListener('abort', () => {
              reject(new DOMException('Aborted', 'AbortError'));
            });
          }),
      );
      installPasskeyBrowser(getMock);

      mocks.getSiteMeta.mockResolvedValue({
        edition: 'oss',
        cellId: 'local',
        defaultLocale: 'en-US',
        supportedLocales: ['en-US'],
        capabilities: {
          tenancyMode: TenancyMode.SINGLE,
          authMethods: ['password', 'passkey'],
          features: ['iam.passkey'],
          openSignup: false,
        },
      });
      mocks.beginPasskeyLogin.mockResolvedValue({
        challengeId: 'chl_rearm',
        optionsJson: JSON.stringify({ publicKey: { challenge: 'AQID', rpId: 'localhost' } }),
      });
      mocks.loginWithPassword.mockRejectedValueOnce(
        new MemohApiError({
          kind: 'unauthenticated',
          code: 'iam.invalid_credentials',
          status: 401,
          message: 'Invalid credentials',
          retryable: false,
          retryAfterMs: null,
          requestId: null,
          traceId: null,
          fieldViolations: [],
          metadata: {},
          cause: undefined,
        }),
      );

      renderLoginPage();

      await waitFor(() => {
        expect(getMock).toHaveBeenCalledTimes(1);
      });

      fireEvent.change(screen.getByLabelText('Email address'), { target: { value: 'alice@example.com' } });
      fireEvent.change(screen.getByLabelText('Password'), { target: { value: 'wrong-pass' } });
      fireEvent.click(screen.getByRole('button', { name: 'Sign in' }));

      await waitFor(() => {
        expect(mocks.loginWithPassword).toHaveBeenCalledTimes(1);
        expect(getMock).toHaveBeenCalledTimes(2);
      });
      expect(mocks.beginPasskeyLogin).toHaveBeenCalledTimes(1);
    });

    it('keeps email login free of Conditional UI interception after choosing Continue with email on method chooser', async () => {
      const getMock = vi.fn<(opts?: CredentialRequestOptions) => Promise<Credential | null>>();
      installPasskeyBrowser(getMock);

      mocks.getSiteMeta.mockResolvedValue({
        edition: 'oss',
        cellId: 'local',
        defaultLocale: 'en-US',
        supportedLocales: ['en-US'],
        capabilities: {
          tenancyMode: TenancyMode.SINGLE,
          authMethods: ['oauth_google', 'email_otp', 'passkey'],
          features: ['iam.passkey'],
          openSignup: false,
        },
      });
      mocks.sendEmailOTP.mockResolvedValueOnce({
        challengeId: 'chl_otp_clean',
      });

      renderLoginPage();

      const emailChooserBtn = await screen.findByRole('button', { name: 'Continue with email' });
      expect(mocks.beginPasskeyLogin).not.toHaveBeenCalled();

      fireEvent.click(emailChooserBtn);

      const emailInput = await screen.findByLabelText<HTMLInputElement>('Email address');
      expect(emailInput.autocomplete).toBe('email');
      expect(mocks.beginPasskeyLogin).not.toHaveBeenCalled();
      expect(getMock).not.toHaveBeenCalled();

      fireEvent.change(emailInput, { target: { value: 'alice@example.com' } });
      fireEvent.click(screen.getByRole('button', { name: 'Send code' }));

      await waitFor(() => {
        expect(mocks.sendEmailOTP).toHaveBeenCalledWith(
          expect.objectContaining({ email: 'alice@example.com' }),
          expect.any(Object),
        );
      });
      expect(getMock).not.toHaveBeenCalled();
    });

    it('does not re-trigger Conditional UI on email refocus after user dismisses a passkey prompt', async () => {
      const getMock = vi
        .fn<(opts?: CredentialRequestOptions) => Promise<Credential | null>>()
        .mockRejectedValue(new DOMException('The operation either timed out or was not allowed.', 'NotAllowedError'));
      installPasskeyBrowser(getMock);

      mocks.getSiteMeta.mockResolvedValue({
        edition: 'oss',
        cellId: 'local',
        defaultLocale: 'en-US',
        supportedLocales: ['en-US'],
        capabilities: {
          tenancyMode: TenancyMode.SINGLE,
          authMethods: ['password', 'passkey'],
          features: ['iam.passkey'],
          openSignup: false,
        },
      });
      mocks.beginPasskeyLogin.mockResolvedValue({
        challengeId: 'chl_dismissed',
        optionsJson: JSON.stringify({ publicKey: { challenge: 'AQID', rpId: 'localhost' } }),
      });

      renderLoginPage();

      const emailInput = await screen.findByLabelText<HTMLInputElement>('Email address');
      await waitFor(() => {
        expect(getMock).toHaveBeenCalledTimes(1);
      });

      // Returning focus to the email input after user dismissal must NOT re-trigger Passkey prompt.
      fireEvent.focus(emailInput);
      await waitFor(() => {
        expect(getMock).toHaveBeenCalledTimes(1);
      });
    });

    it('re-arms Conditional UI after a stale autofilled passkey fails server verification', async () => {
      const toastErrorSpy = vi.spyOn(toast, 'error').mockImplementation(() => 'toast-id');
      let resolveFirst!: (cred: Credential | null) => void;
      const getMock = vi
        .fn<(opts?: CredentialRequestOptions) => Promise<Credential | null>>()
        .mockImplementationOnce(
          () =>
            new Promise<Credential | null>((resolve) => {
              resolveFirst = resolve;
            }),
        )
        .mockImplementation(
          (opts?: CredentialRequestOptions) =>
            new Promise<Credential | null>((_resolve, reject) => {
              opts?.signal?.addEventListener('abort', () => {
                reject(new DOMException('Aborted', 'AbortError'));
              });
            }),
        );
      installPasskeyBrowser(getMock);

      mocks.getSiteMeta.mockResolvedValue({
        edition: 'oss',
        cellId: 'local',
        defaultLocale: 'en-US',
        supportedLocales: ['en-US'],
        capabilities: {
          tenancyMode: TenancyMode.SINGLE,
          authMethods: ['password', 'passkey'],
          features: ['iam.passkey'],
          openSignup: false,
        },
      });
      mocks.beginPasskeyLogin
        .mockResolvedValueOnce({
          challengeId: 'chl_stale_1',
          optionsJson: JSON.stringify({ publicKey: { challenge: 'AQID', rpId: 'localhost' } }),
        })
        .mockResolvedValueOnce({
          challengeId: 'chl_fresh_2',
          optionsJson: JSON.stringify({ publicKey: { challenge: 'BAUG', rpId: 'localhost' } }),
        });
      mocks.finishPasskeyLogin.mockRejectedValueOnce(
        new MemohApiError({
          kind: 'unauthenticated',
          code: 'iam.passkey_invalid',
          status: 401,
          message: 'Passkey invalid',
          retryable: false,
          retryAfterMs: null,
          requestId: null,
          traceId: null,
          fieldViolations: [],
          metadata: {},
          cause: undefined,
        }),
      );

      try {
        renderLoginPage();

        await waitFor(() => {
          expect(getMock).toHaveBeenCalledTimes(1);
        });

        act(() => {
          resolveFirst(new MockPublicKeyCredential('cred-deleted'));
        });

        await waitFor(() => {
          expect(mocks.finishPasskeyLogin).toHaveBeenCalledTimes(1);
          expect(getMock).toHaveBeenCalledTimes(2);
        });
        expect(mocks.beginPasskeyLogin).toHaveBeenCalledTimes(2);
        expect(toastErrorSpy).toHaveBeenCalledWith(getMessages('en-US').error_code_iam_passkey_invalid());
      } finally {
        toastErrorSpy.mockRestore();
      }
    });

    it('stays silent when the user dismisses the explicit passkey prompt', async () => {
      const toastErrorSpy = vi.spyOn(toast, 'error').mockImplementation(() => 'toast-id');
      const getMock = vi
        .fn<(opts?: CredentialRequestOptions) => Promise<Credential | null>>()
        .mockRejectedValue(new DOMException('The operation either timed out or was not allowed.', 'NotAllowedError'));
      installPasskeyBrowser(getMock);

      mocks.getSiteMeta.mockResolvedValue({
        edition: 'oss',
        cellId: 'local',
        defaultLocale: 'en-US',
        supportedLocales: ['en-US'],
        capabilities: {
          tenancyMode: TenancyMode.SINGLE,
          authMethods: ['passkey'],
          features: ['iam.passkey'],
          openSignup: false,
        },
      });
      mocks.beginPasskeyLogin.mockResolvedValue({
        challengeId: 'chl_pk_only',
        optionsJson: JSON.stringify({ publicKey: { challenge: 'AQID', rpId: 'localhost' } }),
      });

      try {
        renderLoginPage();
        const passkeyBtn = await screen.findByRole('button', { name: 'Sign in with Passkey' });
        expect(passkeyBtn.className).toContain('login-primary-btn');

        fireEvent.click(passkeyBtn);
        await waitFor(() => {
          expect(getMock).toHaveBeenCalledTimes(1);
        });
        expect(toastErrorSpy).not.toHaveBeenCalled();
      } finally {
        toastErrorSpy.mockRestore();
      }
    });

    it('uses plain email autocomplete when passkey support is disabled', async () => {
      mocks.getSiteMeta.mockResolvedValue(passwordAndOtpSiteMeta());

      renderLoginPage();

      const emailInput = await screen.findByLabelText<HTMLInputElement>('Email address');
      expect(emailInput.autocomplete).toBe('email');
      expect(mocks.beginPasskeyLogin).not.toHaveBeenCalled();
    });
  });

  it('supports email OTP initial setup through code verification when needsInitialSetup is true', async () => {
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'oss',
      cellId: 'self-hosted',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US'],
      capabilities: {
        openSignup: false,
        waitlistEnabled: false,
        allowTeamInviteSignup: false,
        authMethods: ['email_otp'],
        features: [],
        tenancyMode: TenancyMode.SINGLE,
        needsInitialSetup: true,
      },
    });
    mocks.sendEmailOTP.mockResolvedValueOnce({ challengeId: 'chal_setup_otp' });
    mocks.verifyEmailOTP.mockResolvedValueOnce({
      outcome: AuthOutcome.AUTHENTICATED,
      activeTeamId: 'team_init_otp',
    });

    renderLoginPage();

    expect(await screen.findByRole('heading', { name: 'Set up your Memoh instance' })).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Have an invite code?' })).toBeNull();

    fireEvent.change(screen.getByLabelText('Email address'), { target: { value: 'owner@example.com' } });
    fireEvent.click(screen.getByRole('button', { name: 'Send code' }));

    await waitFor(() => {
      expect(mocks.sendEmailOTP).toHaveBeenCalledWith(
        expect.objectContaining({ email: 'owner@example.com', signupInviteCode: '' }),
        expect.any(Object),
      );
    });

    const otpGroup = await screen.findByLabelText('Verification code');
    const [firstSlot] = within(otpGroup).getAllByRole('textbox');
    const user = userEvent.setup();
    if (firstSlot) {
      await user.click(firstSlot);
    }
    await user.paste('654321');

    await waitFor(() => {
      expect(mocks.verifyEmailOTP).toHaveBeenCalledWith(
        expect.objectContaining({
          email: 'owner@example.com',
          challengeId: 'chal_setup_otp',
          code: '654321',
          signupInviteCode: '',
        }),
      );
    });
    expect(await screen.findByTestId('home-route')).toBeTruthy();
  });

  it('localizes OAuth callback ?error= codes on /login and safely falls back for unknown codes', async () => {
    mocks.getSiteMeta.mockResolvedValue(passwordAndOtpSiteMeta());

    renderLoginPage({ initialEntry: '/login?error=iam.oauth_canceled' });
    expect(await screen.findByText(getMessages('en-US').error_code_iam_oauth_canceled())).toBeTruthy();

    cleanup();
    renderLoginPage({ initialEntry: '/login?error=vendor.not_mapped' });
    expect(await screen.findByText(getMessages('en-US').common_unknownError())).toBeTruthy();
    expect(screen.queryByText(/vendor\.not_mapped/)).toBeNull();
  });

  it('routes ?outcome=INVITE_REQUIRED to an invite-capable form for OAuth+Password+OTP, OAuth+Password, and OAuth-only', async () => {
    // 1. OAuth + Password + Email OTP -> OTP tab with invite code input visible.
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'hosted',
      cellId: 'local',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US'],
      capabilities: {
        openSignup: false,
        waitlistEnabled: false,
        allowTeamInviteSignup: false,
        authMethods: ['oauth_google', 'password', 'email_otp'],
        features: [],
        tenancyMode: TenancyMode.MULTI,
        needsInitialSetup: false,
      },
    });

    renderLoginPage({ initialEntry: '/login?outcome=INVITE_REQUIRED' });
    expect(await screen.findByLabelText('Signup invite code')).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Send code' })).toBeTruthy();

    // 2. OAuth + Password (no OTP) -> RegisterForm with invite code input visible.
    cleanup();
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'hosted',
      cellId: 'local',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US'],
      capabilities: {
        openSignup: false,
        waitlistEnabled: false,
        allowTeamInviteSignup: false,
        authMethods: ['oauth_google', 'password'],
        features: [],
        tenancyMode: TenancyMode.MULTI,
        needsInitialSetup: false,
      },
    });

    renderLoginPage({ initialEntry: '/login?outcome=INVITE_REQUIRED' });
    expect(await screen.findByLabelText('Signup invite code')).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Create account' })).toBeTruthy();

    // 3. OAuth-only -> invite code input above OAuth buttons forwards signup_invite_code.
    cleanup();
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'hosted',
      cellId: 'local',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US'],
      capabilities: {
        openSignup: false,
        waitlistEnabled: false,
        allowTeamInviteSignup: false,
        authMethods: ['oauth_google'],
        features: [],
        tenancyMode: TenancyMode.MULTI,
        needsInitialSetup: false,
      },
    });
    const onOAuthNavigate = vi.fn<(url: string) => void>();
    renderLoginPage({ initialEntry: '/login?outcome=INVITE_REQUIRED', onOAuthNavigate });

    const inviteInput = await screen.findByLabelText('Signup invite code');
    fireEvent.change(inviteInput, { target: { value: 'JOIN-2026' } });
    fireEvent.click(screen.getByRole('button', { name: 'Continue with Google' }));
    expect(onOAuthNavigate).toHaveBeenCalledWith(
      '/auth/v1/oauth/google/start?signup_invite_code=JOIN-2026&locale=en-US',
    );
  });

  it('lets closed password-only users open invite-code registration and resets OAuth buttons on bfcache pageshow', async () => {
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'oss',
      cellId: 'closed',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US'],
      capabilities: {
        openSignup: false,
        waitlistEnabled: false,
        allowTeamInviteSignup: false,
        authMethods: ['password'],
        features: [],
        tenancyMode: TenancyMode.MULTI,
        needsInitialSetup: false,
      },
    });

    renderLoginPage();
    fireEvent.click(await screen.findByRole('button', { name: 'Have an invite code?' }));
    expect(await screen.findByLabelText('Signup invite code')).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Create account' })).toBeTruthy();

    // bfcache restore resets OAuth button loading state.
    cleanup();
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'oss',
      cellId: 'sso',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US'],
      capabilities: {
        openSignup: false,
        waitlistEnabled: false,
        allowTeamInviteSignup: false,
        authMethods: ['oauth_google'],
        features: [],
        tenancyMode: TenancyMode.SINGLE,
        needsInitialSetup: false,
      },
    });
    const onOAuthNavigate = vi.fn<(url: string) => void>();
    renderLoginPage({ onOAuthNavigate });

    const googleBtn = await screen.findByRole<HTMLButtonElement>('button', { name: 'Continue with Google' });
    fireEvent.click(googleBtn);
    expect(googleBtn.disabled).toBe(true);

    const bfcacheEvent = Object.assign(new Event('pageshow'), { persisted: true });
    act(() => {
      window.dispatchEvent(bfcacheEvent);
    });
    await waitFor(() => {
      expect(googleBtn.disabled).toBe(false);
    });
  });

  it('shows a browser-unsupported passkey notice instead of no-methods when server only advertises passkey', async () => {
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'oss',
      cellId: 'pk-only',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US'],
      capabilities: {
        openSignup: false,
        waitlistEnabled: false,
        allowTeamInviteSignup: false,
        authMethods: ['passkey'],
        features: ['iam.passkey'],
        tenancyMode: TenancyMode.SINGLE,
        needsInitialSetup: false,
      },
    });

    renderLoginPage();
    expect(await screen.findByText(getMessages('en-US').auth_passkeyBrowserUnsupportedNotice())).toBeTruthy();
    expect(screen.queryByText(getMessages('en-US').auth_noAuthMethodsNotice())).toBeNull();
  });

  it('renders Trouble signing in? entry link preserving return_to, links OTP code step to ?topic=otp, and hides it during initial setup', async () => {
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
        needsInitialSetup: true,
      },
    });
    renderLoginPage();
    expect(await screen.findByRole('heading', { name: 'Set up your Memoh instance' })).toBeTruthy();
    expect(screen.queryByRole('link', { name: 'Trouble signing in?' })).toBeNull();

    cleanup();
    mocks.getSiteMeta.mockResolvedValue(otpOnlySiteMeta());
    mocks.sendEmailOTP.mockResolvedValue({ challengeId: 'chal_help_1' });

    renderLoginPage({ initialEntry: '/login?return_to=%2Fnotifications' });
    const helpLink = await screen.findByRole('link', { name: 'Trouble signing in?' });
    expect(helpLink.getAttribute('href')).toBe('/login/help?return_to=%2Fnotifications');

    fireEvent.change(screen.getByLabelText('Email address'), { target: { value: 'alice@example.com' } });
    fireEvent.click(screen.getByRole('button', { name: 'Send code' }));
    expect(await screen.findByRole('heading', { name: 'Enter the code' })).toBeTruthy();

    const otpHelpLink = screen.getByRole('link', { name: 'Trouble signing in?' });
    expect(otpHelpLink.getAttribute('href')).toBe('/login/help?topic=otp&return_to=%2Fnotifications');

    fireEvent.click(otpHelpLink);
    expect((await screen.findByTestId('login-help-route')).textContent).toBe(
      '/login/help?topic=otp&return_to=%2Fnotifications',
    );
  });
});

function passwordAndOtpSiteMeta() {
  return {
    edition: 'oss',
    cellId: 'local',
    defaultLocale: 'en-US',
    supportedLocales: ['en-US'],
    capabilities: {
      tenancyMode: TenancyMode.SINGLE,
      authMethods: ['password', 'email_otp'],
      openSignup: false,
    },
  };
}

function otpOnlySiteMeta() {
  return {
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
  };
}
