import { AuthOutcome, MemohApiError, TenancyMode } from '@memoh/api-sdk';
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
import { StrictMode } from 'react';
import { toast } from 'sonner';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  ADMISSION_DENIED_CODE,
  CaptchaCanceledError,
  LEGAL_ACCEPTANCE_REQUIRED_CODE,
  PASSKEY_NOT_FOUND_CODE,
  StepUpCanceledError,
  TENANT_INVITATION_NOT_FOUND_CODE,
  TENANT_INVITE_SIGNUP_DISABLED_CODE,
} from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import {
  PENDING_OAUTH_METHOD_STORAGE_KEY,
  readLastAuthMethod,
  recordLastAuthMethod,
  setPendingOAuthMethod,
} from '#shared/auth/lastAuthMethod';
import {
  SUPPORTED_LOCALES,
  clearPreLoginLocaleOverride,
  getActiveLocale,
  getMessages,
  readPreLoginLocaleOverride,
  setActiveLocale,
} from '#shared/i18n';
import { resetLoginLocaleState } from '#shared/auth/loginLocale';
import { hasPendingConditionalPasskeyUpgrade } from '#shared/session/conditionalPasskeyUpgrade';
import { PORTAL_LOGIN_STORAGE_KEY } from '#shared/session/sessionSync';
import {
  LoginPage,
  type LoginAlternateView,
  type LoginAlternateViewRenderProps,
  type LoginPageProps,
} from './LoginPage';

const mocks = vi.hoisted(() => ({
  getSiteMeta: vi.fn<() => Promise<unknown>>(),
  getMe: vi.fn<() => Promise<unknown>>(),
  getMFAStatus: vi.fn<() => Promise<unknown>>(),
  beginPasskeyRegistration: vi.fn<() => Promise<unknown>>(),
  finishPasskeyRegistration: vi.fn<(req: unknown) => Promise<unknown>>(),
  updateMyProfile: vi.fn<(req: unknown) => Promise<unknown>>(),
  loginWithPassword: vi.fn<(req: unknown) => Promise<unknown>>(),
  registerWithPassword: vi.fn<(req: unknown) => Promise<unknown>>(),
  sendEmailOTP: vi.fn<(req: unknown, options?: { readonly signal?: AbortSignal }) => Promise<unknown>>(),
  verifyEmailOTP: vi.fn<(req: unknown) => Promise<unknown>>(),
  beginPasskeyLogin: vi.fn<(req: unknown, options?: { readonly signal?: AbortSignal }) => Promise<unknown>>(),
  finishPasskeyLogin: vi.fn<(req: unknown) => Promise<unknown>>(),
  beginGoogleOneTap: vi.fn<(req: unknown, options?: { readonly signal?: AbortSignal }) => Promise<unknown>>(),
  completeGoogleOneTap: vi.fn<(req: unknown) => Promise<unknown>>(),
}));

vi.mock('#shared/api/clients', () => ({
  siteClient: {
    getSiteMeta: mocks.getSiteMeta,
  },
  accountClient: {
    getMe: mocks.getMe,
    getMFAStatus: mocks.getMFAStatus,
    beginPasskeyRegistration: mocks.beginPasskeyRegistration,
    finishPasskeyRegistration: mocks.finishPasskeyRegistration,
    updateMyProfile: mocks.updateMyProfile,
  },
  authClient: {
    loginWithPassword: mocks.loginWithPassword,
    registerWithPassword: mocks.registerWithPassword,
    sendEmailOTP: mocks.sendEmailOTP,
    verifyEmailOTP: mocks.verifyEmailOTP,
    beginPasskeyLogin: mocks.beginPasskeyLogin,
    finishPasskeyLogin: mocks.finishPasskeyLogin,
    beginGoogleOneTap: mocks.beginGoogleOneTap,
    completeGoogleOneTap: mocks.completeGoogleOneTap,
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
  const loginMfaRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/login/mfa',
    component: () => <div data-testid="mfa-route">MFA</div>,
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
    routeTree: rootRoute.addChildren([
      loginRoute,
      loginHelpRoute,
      loginMfaRoute,
      signupCompleteRoute,
      homeRoute,
      notificationsRoute,
    ]),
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
    window.sessionStorage.clear();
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
        allowTenantInviteSignup: false,
        authMethods: ['password'],
        features: [],
        tenancyMode: TenancyMode.SINGLE,
        needsInitialSetup: true,
      },
    });
    mocks.registerWithPassword.mockResolvedValue({
      outcome: AuthOutcome.AUTHENTICATED,
      activeTenantId: 'tenant_init',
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
          tenantDisplayName: '',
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
        allowTenantInviteSignup: true,
        authMethods: ['password'],
        features: [],
        tenancyMode: TenancyMode.SINGLE,
        needsInitialSetup: false,
      },
    });
    mocks.loginWithPassword.mockResolvedValue({
      outcome: AuthOutcome.AUTHENTICATED,
      activeTenantId: 'tenant_1',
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
        allowTenantInviteSignup: false,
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
        allowTenantInviteSignup: false,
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
        allowTenantInviteSignup: false,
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
        allowTenantInviteSignup: false,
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
        allowTenantInviteSignup: false,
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
        allowTenantInviteSignup: false,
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
        allowTenantInviteSignup: false,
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
        allowTenantInviteSignup: false,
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
        allowTenantInviteSignup: true,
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
          tenantInvitationToken: '',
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
        allowTenantInviteSignup: false,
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
      initialEntry: '/login?outcome=WAITLIST_REQUIRED',
      loginProps: {
        extraAuthViews: mockAlternateAuthViews,
        matchAuthOutcome: (outcome) =>
          outcome === AuthOutcome.WAITLIST_REQUIRED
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
        allowTenantInviteSignup: true,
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
        allowTenantInviteSignup: true,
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
        allowTenantInviteSignup: false,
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
        allowTenantInviteSignup: false,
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

  it('navigates to /signup/complete preserving return_to on OTP AUTH_OUTCOME_SIGNUP_REQUIRED', async () => {
    const user = userEvent.setup();
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'hosted',
      cellId: 'us-east-1',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US'],
      capabilities: {
        openSignup: true,
        waitlistEnabled: false,
        allowTenantInviteSignup: true,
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

    const otpGroup = await screen.findByLabelText('Verification code');
    const otpSlots = within(otpGroup).getAllByRole('textbox');
    await user.click(otpSlots[0]);
    await user.paste('654321');

    const signupRoute = await screen.findByTestId('signup-complete-route');
    expect(signupRoute.textContent).toBe('/signup/complete?return_to=%2Fnotifications');
    expect(screen.queryByRole('dialog')).toBeNull();
  });

  it('transitions to an AuthShell consent step on password registration submit and handles stale agreement recovery', async () => {
    mocks.getSiteMeta
      .mockResolvedValueOnce({
        edition: 'oss',
        cellId: 'self-hosted',
        defaultLocale: 'en-US',
        supportedLocales: ['en-US'],
        capabilities: {
          openSignup: true,
          allowTenantInviteSignup: true,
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
          allowTenantInviteSignup: true,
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
        activeTenantId: 'tenant_pw_1',
      });

    const { container } = renderLoginPage();

    fireEvent.click(await screen.findByRole('button', { name: "Don't have an account? Sign up" }));

    expect(screen.queryByPlaceholderText('How we should address you')).toBeNull();
    expect(screen.queryByLabelText('Signup invite code')).toBeNull();
    expect(screen.queryByRole('checkbox')).toBeNull();

    fireEvent.change(screen.getByLabelText('Email address'), { target: { value: 'pw@example.com' } });
    fireEvent.change(screen.getByLabelText('Password'), { target: { value: 'StrongPass123!' } });

    const submitButton = screen.getByRole<HTMLButtonElement>('button', { name: 'Create account' });
    expect(submitButton.disabled).toBe(false);
    fireEvent.click(submitButton);

    expect(await screen.findByRole('button', { name: 'Agree & create account' })).toBeTruthy();
    expect(screen.queryByRole('dialog')).toBeNull();
    expect(container.querySelector('.login-scope')).toBeTruthy();
    expect(mocks.registerWithPassword).not.toHaveBeenCalled();
    expect(screen.getByText('pw@example.com')).toBeTruthy();
    expect(screen.getByRole('link', { name: 'Terms of Service' }).getAttribute('href')).toBe(
      'https://example.com/legal/terms',
    );
    expect(screen.queryByRole('checkbox')).toBeNull();

    fireEvent.click(screen.getByRole('button', { name: 'Agree & create account' }));

    expect(await screen.findByText(/The required documents have been updated/)).toBeTruthy();
    await waitFor(() => {
      expect(screen.getByRole('link', { name: 'Terms of Service' }).getAttribute('href')).toBe(
        'https://example.com/legal/terms-v2',
      );
    });

    fireEvent.click(screen.getByRole('button', { name: 'Agree & create account' }));

    await waitFor(() => {
      expect(mocks.registerWithPassword).toHaveBeenLastCalledWith(
        expect.objectContaining({
          email: 'pw@example.com',
          displayName: '',
          tenantDisplayName: '',
          acceptedAgreements: [
            { type: 'terms_of_service', version: '2026-12-15' },
            { type: 'privacy_policy', version: '2026-12-15' },
          ],
        }),
      );
    });
    expect(await screen.findByTestId('home-route')).toBeTruthy();
  });

  it('returns to the password form with inline errors when consent submission gets server invalid_input', async () => {
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'oss',
      cellId: 'self-hosted',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US'],
      capabilities: {
        openSignup: true,
        waitlistEnabled: false,
        allowTenantInviteSignup: true,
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

    fireEvent.click(await screen.findByRole('button', { name: 'Agree & create account' }));

    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toContain('12');
    expect((screen.getByLabelText('Password') as HTMLInputElement).value).toBe('short');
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
        allowTenantInviteSignup: false,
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

  it('returns OTP step 2 to step 1 with invite input and inline alert banner on unmounted signup_invite_code violation', async () => {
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
          allowTenantInviteSignup: false,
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

      const inviteInput = await screen.findByLabelText<HTMLInputElement>('Signup invite code');
      expect(inviteInput).toBeTruthy();
      expect(screen.queryByLabelText('Verification code')).toBeNull();
      expect(screen.getByLabelText<HTMLInputElement>('Email address').value).toBe('step2@example.com');
      const alert = screen.getByRole('alert');
      expect(alert.textContent).toBe(
        getMessages('en-US').error_fieldSummary({
          field: getMessages('en-US').auth_inviteCodeLabel(),
          reason: getMessages('en-US').error_violation_invalid_reference(),
        }),
      );
      expect(toastErrorSpy).not.toHaveBeenCalled();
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
        allowTenantInviteSignup: true,
        authMethods: ['oauth_github', 'oauth_google', 'email_otp', 'password'],
        primaryAuthMethod: 'oauth_google',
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

  it('navigates directly to /signup/complete when OTP verification returns SIGNUP_REQUIRED from multi-method chooser', async () => {
    const user = userEvent.setup();
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'hosted',
      cellId: 'us-east-1',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US'],
      capabilities: {
        openSignup: false,
        waitlistEnabled: false,
        allowTenantInviteSignup: false,
        authMethods: ['oauth_google', 'email_otp'],
        features: [],
        tenancyMode: TenancyMode.MULTI,
        needsInitialSetup: false,
      },
    });
    mocks.sendEmailOTP.mockResolvedValue({ challengeId: 'chal_pending_inv' });
    mocks.verifyEmailOTP.mockResolvedValue({ outcome: AuthOutcome.SIGNUP_REQUIRED });

    const { router } = renderLoginPage();

    fireEvent.click(await screen.findByRole('button', { name: 'Continue with email' }));
    fireEvent.change(await screen.findByLabelText('Email address'), { target: { value: 'invited@example.com' } });
    fireEvent.click(screen.getByRole('button', { name: 'Send code' }));

    const otpGroup = await screen.findByLabelText('Verification code');
    const otpSlots = within(otpGroup).getAllByRole('textbox');
    await user.click(otpSlots[0]);
    await user.paste('654321');

    const signupRoute = await screen.findByTestId('signup-complete-route');
    expect(signupRoute.textContent).toBe('/signup/complete');
    expect(router.state.location.pathname).toBe('/signup/complete');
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
        allowTenantInviteSignup: false,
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
      activeTenantId: 'tenant_1',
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
        activeTenantId: 'tenant_cond',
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
        activeTenantId: 'tenant_explicit',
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
        allowTenantInviteSignup: false,
        authMethods: ['email_otp'],
        features: [],
        tenancyMode: TenancyMode.SINGLE,
        needsInitialSetup: true,
      },
    });
    mocks.sendEmailOTP.mockResolvedValueOnce({ challengeId: 'chal_setup_otp' });
    mocks.verifyEmailOTP.mockResolvedValueOnce({
      outcome: AuthOutcome.AUTHENTICATED,
      activeTenantId: 'tenant_init_otp',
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
        allowTenantInviteSignup: false,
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
        allowTenantInviteSignup: false,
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
        allowTenantInviteSignup: false,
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
        allowTenantInviteSignup: false,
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
        allowTenantInviteSignup: false,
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
        allowTenantInviteSignup: false,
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
        allowTenantInviteSignup: false,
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

  it('suppresses pre-consent notice stacking on SignupConsentActions and silently ignores user cancellation', async () => {
    const toastErrorSpy = vi.spyOn(toast, 'error').mockImplementation(() => '');
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'oss',
      cellId: 'self-hosted',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US'],
      capabilities: {
        openSignup: false,
        waitlistEnabled: false,
        allowTenantInviteSignup: false,
        authMethods: ['password'],
        features: [],
        tenancyMode: TenancyMode.SINGLE,
        needsInitialSetup: false,
        requiredLegalDocuments: [{ type: 'terms_of_service', version: 'v1', url: 'https://example.com/tos' }],
      },
    });
    mocks.registerWithPassword.mockRejectedValueOnce(new StepUpCanceledError());

    renderLoginPage({ initialEntry: '/login?outcome=INVITE_REQUIRED' });
    expect(await screen.findByText(/Registration requires a valid team invitation/i)).toBeTruthy();

    fireEvent.change(screen.getByLabelText('Email address'), { target: { value: 'newuser@example.com' } });
    fireEvent.change(screen.getByLabelText('Password'), { target: { value: 'StrongPass123!' } });
    fireEvent.click(screen.getByRole('button', { name: 'Create account' }));

    expect(await screen.findByRole('button', { name: 'Agree & create account' })).toBeTruthy();
    expect(screen.queryByText(/Registration requires a valid team invitation/i)).toBeNull();

    fireEvent.click(screen.getByRole('button', { name: 'Agree & create account' }));

    await waitFor(() => {
      expect(mocks.registerWithPassword).toHaveBeenCalledTimes(1);
    });
    // Canceling an interactive verification dialog keeps the user on the consent step with zero error toast.
    expect(screen.getByRole('button', { name: 'Agree & create account' })).toBeTruthy();
    expect(toastErrorSpy).not.toHaveBeenCalled();
  });

  it('exits OTP step 2 on iam.tenant_invitation_not_found with persistent banner, per-email cooldown reset, and one-click invite removal', async () => {
    const user = userEvent.setup();
    const toastErrorSpy = vi.spyOn(toast, 'error').mockImplementation(() => 'toast-id');
    try {
      mocks.getSiteMeta.mockResolvedValue({
        edition: 'hosted',
        cellId: 'us-east-1',
        defaultLocale: 'en-US',
        supportedLocales: ['en-US'],
        capabilities: {
          openSignup: true,
          waitlistEnabled: false,
          allowTenantInviteSignup: true,
          authMethods: ['oauth_google', 'email_otp'],
          features: [],
          tenancyMode: TenancyMode.MULTI,
          needsInitialSetup: false,
        },
      });
      mocks.sendEmailOTP.mockResolvedValue({ challengeId: 'chal_tenant_inv' });
      mocks.verifyEmailOTP.mockRejectedValueOnce(
        new MemohApiError({
          code: TENANT_INVITATION_NOT_FOUND_CODE,
          kind: 'not_found',
          status: 404,
          message: 'tenant invitation not found or no longer eligible',
          retryable: false,
          retryAfterMs: null,
          requestId: null,
          traceId: null,
          fieldViolations: [],
          metadata: {},
          cause: undefined,
        }),
      );

      const onOAuthNavigate = vi.fn<(url: string) => void>();
      const { router } = renderLoginPage({
        initialEntry: '/login?return_to=%2Fteams%2Finvites%2Fmc_tinv_dead&invite_token=mc_tinv_dead',
        onOAuthNavigate,
      });

      fireEvent.click(await screen.findByRole('button', { name: 'Continue with email' }));
      fireEvent.change(await screen.findByLabelText('Email address'), {
        target: { value: 'wrong@example.com' },
      });
      fireEvent.click(screen.getByRole('button', { name: 'Send code' }));

      const otpGroup = await screen.findByLabelText('Verification code');
      const otpSlots = within(otpGroup).getAllByRole('textbox');
      await user.click(otpSlots[0]);
      await user.paste('654321');

      const alert = await screen.findByRole('alert');
      expect(alert.textContent).toContain(getMessages('en-US').auth_tenantInviteUnavailableNotice());
      expect(screen.queryByLabelText('Verification code')).toBeNull();
      expect(toastErrorSpy).not.toHaveBeenCalled();

      // Returning to step 1 preserves the typed email; changing to the invited email immediately clears the resend cooldown.
      const emailInput = screen.getByLabelText<HTMLInputElement>('Email address');
      expect(emailInput.value).toBe('wrong@example.com');
      expect(screen.getByRole<HTMLButtonElement>('button', { name: /Resend in/ }).disabled).toBe(true);

      fireEvent.change(emailInput, { target: { value: 'invited@example.com' } });
      expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Send code' }).disabled).toBe(false);

      // Clicking the recovery action strips invite_token and the dead invite return_to while staying on the email form.
      fireEvent.change(emailInput, { target: { value: 'wrong@example.com' } });
      fireEvent.click(screen.getByRole('button', { name: 'Continue without invitation' }));

      await waitFor(() => {
        expect(router.state.location.href).toBe('/login');
      });
      expect(screen.queryByRole('alert')).toBeNull();
      expect(screen.getByLabelText<HTMLInputElement>('Email address').value).toBe('wrong@example.com');
      const sendBtn = screen.getByRole<HTMLButtonElement>('button', { name: 'Send code' });
      expect(sendBtn.disabled).toBe(false);

      // Clicking Back to return to the method chooser must keep the cleaned /login URL and not resurrect invite_token.
      fireEvent.click(screen.getByRole('button', { name: 'Back' }));
      const googleBtn = await screen.findByRole('button', { name: 'Continue with Google' });
      expect(router.state.location.href).toBe('/login');
      fireEvent.click(googleBtn);
      expect(onOAuthNavigate).toHaveBeenCalledWith('/auth/v1/oauth/google/start?locale=en-US');

      // Re-entering the email form submits without the cleared tenant invitation token.
      fireEvent.click(screen.getByRole('button', { name: 'Continue with email' }));
      fireEvent.click(await screen.findByRole('button', { name: 'Send code' }));
      await waitFor(() => {
        expect(mocks.sendEmailOTP).toHaveBeenLastCalledWith(
          expect.objectContaining({
            email: 'wrong@example.com',
            tenantInvitationToken: '',
          }),
          expect.anything(),
        );
      });
    } finally {
      toastErrorSpy.mockRestore();
    }
  });

  it('preserves non-invite return_to when clearing invite_token after iam.tenant_invite_signup_disabled', async () => {
    const user = userEvent.setup();
    const toastErrorSpy = vi.spyOn(toast, 'error').mockImplementation(() => 'toast-id');
    try {
      mocks.getSiteMeta.mockResolvedValue(otpOnlySiteMeta());
      mocks.sendEmailOTP.mockResolvedValue({ challengeId: 'chal_inv_disabled' });
      mocks.verifyEmailOTP.mockRejectedValueOnce(
        new MemohApiError({
          code: TENANT_INVITE_SIGNUP_DISABLED_CODE,
          kind: 'permission_denied',
          status: 403,
          message: 'tenant invitation signup is disabled',
          retryable: false,
          retryAfterMs: null,
          requestId: null,
          traceId: null,
          fieldViolations: [],
          metadata: {},
          cause: undefined,
        }),
      );

      const { router } = renderLoginPage({
        initialEntry: '/login?return_to=%2Fnotifications&invite_token=mc_tinv_123',
      });

      fireEvent.change(await screen.findByLabelText('Email address'), { target: { value: 'new@example.com' } });
      fireEvent.click(screen.getByRole('button', { name: 'Send code' }));

      const otpGroup = await screen.findByLabelText('Verification code');
      const otpSlots = within(otpGroup).getAllByRole('textbox');
      await user.click(otpSlots[0]);
      await user.paste('112233');

      const alert = await screen.findByRole('alert');
      expect(alert.textContent).toContain(getMessages('en-US').error_code_iam_tenant_invite_signup_disabled());
      expect(toastErrorSpy).not.toHaveBeenCalled();

      fireEvent.click(screen.getByRole('button', { name: 'Continue without invitation' }));
      await waitFor(() => {
        expect(router.state.location.href).toBe('/login?return_to=%2Fnotifications');
      });
      expect(screen.queryByRole('alert')).toBeNull();
    } finally {
      toastErrorSpy.mockRestore();
    }
  });

  it('preserves entered OTP digits and shows an inline Retry button without toast on transient verification failures', async () => {
    const user = userEvent.setup();
    const toastErrorSpy = vi.spyOn(toast, 'error').mockImplementation(() => 'toast-id');
    try {
      mocks.getSiteMeta.mockResolvedValue(otpOnlySiteMeta());
      mocks.sendEmailOTP.mockResolvedValue({ challengeId: 'chal_transient' });
      let resolveRetry!: (value: unknown) => void;
      mocks.verifyEmailOTP
        .mockRejectedValueOnce(
          new MemohApiError({
            code: 'internal_error',
            kind: 'internal',
            status: 500,
            message: 'RAW_SERVER_ERROR_NEVER_SHOWN',
            retryable: true,
            retryAfterMs: null,
            requestId: 'req_otp_500',
            traceId: null,
            fieldViolations: [],
            metadata: {},
            cause: undefined,
          }),
        )
        .mockImplementationOnce(
          () =>
            new Promise((resolve) => {
              resolveRetry = resolve;
            }),
        );

      renderLoginPage();

      fireEvent.change(await screen.findByLabelText('Email address'), { target: { value: 'retry@example.com' } });
      fireEvent.click(screen.getByRole('button', { name: 'Send code' }));

      const otpGroup = await screen.findByLabelText('Verification code');
      const otpSlots = within(otpGroup).getAllByRole<HTMLInputElement>('textbox');
      await user.click(otpSlots[0]);
      await user.paste('246810');

      const alert = await screen.findByRole('alert');
      expect(alert.textContent).toContain('req_otp_500');
      expect(alert.textContent).not.toContain('RAW_SERVER_ERROR_NEVER_SHOWN');
      expect(toastErrorSpy).not.toHaveBeenCalled();

      // Digits stay intact and are not flagged invalid since the server failed transiently.
      expect(otpSlots.map((slot) => slot.value).join('')).toBe('246810');
      expect(otpSlots[0]?.getAttribute('aria-invalid')).toBeNull();

      const retryBtn = screen.getByRole<HTMLButtonElement>('button', { name: 'Retry' });
      await waitFor(() => {
        expect(document.activeElement).toBe(retryBtn);
      });

      fireEvent.click(retryBtn);

      // Retry button remains mounted in its loading state while the re-verification request is in flight.
      await waitFor(() => {
        expect(retryBtn.getAttribute('data-loading')).toBe('true');
        expect(mocks.verifyEmailOTP).toHaveBeenCalledTimes(2);
      });

      resolveRetry({
        outcome: AuthOutcome.AUTHENTICATED,
        activeTenantId: 'tnt_ok',
        user: { id: 'usr_ok', locale: 'en-US' },
      });

      await waitFor(() => {
        expect(mocks.verifyEmailOTP).toHaveBeenLastCalledWith(
          expect.objectContaining({
            email: 'retry@example.com',
            challengeId: 'chal_transient',
            code: '246810',
          }),
        );
      });
      expect(await screen.findByTestId('home-route')).toBeTruthy();
    } finally {
      toastErrorSpy.mockRestore();
    }
  });

  it('keeps entered OTP digits and shows a Verify button with zero error when interactive verification is canceled', async () => {
    const user = userEvent.setup();
    const toastErrorSpy = vi.spyOn(toast, 'error').mockImplementation(() => 'toast-id');
    try {
      mocks.getSiteMeta.mockResolvedValue(otpOnlySiteMeta());
      mocks.sendEmailOTP.mockResolvedValue({ challengeId: 'chal_cancel' });
      mocks.verifyEmailOTP.mockRejectedValueOnce(new CaptchaCanceledError()).mockResolvedValueOnce({
        outcome: AuthOutcome.AUTHENTICATED,
        activeTenantId: 'tnt_after_cancel',
        user: { id: 'usr_after_cancel', locale: 'en-US' },
      });

      renderLoginPage();

      fireEvent.change(await screen.findByLabelText('Email address'), { target: { value: 'cancel@example.com' } });
      fireEvent.click(screen.getByRole('button', { name: 'Send code' }));

      const otpGroup = await screen.findByLabelText('Verification code');
      const otpSlots = within(otpGroup).getAllByRole<HTMLInputElement>('textbox');
      await user.click(otpSlots[0]);
      await user.paste('135790');

      const verifyBtn = await screen.findByRole('button', { name: 'Verify' });
      expect(otpSlots.map((slot) => slot.value).join('')).toBe('135790');
      expect(screen.queryByRole('alert')).toBeNull();
      expect(toastErrorSpy).not.toHaveBeenCalled();

      fireEvent.click(verifyBtn);
      await waitFor(() => {
        expect(mocks.verifyEmailOTP).toHaveBeenCalledTimes(2);
      });
      expect(await screen.findByTestId('home-route')).toBeTruthy();
    } finally {
      toastErrorSpy.mockRestore();
    }
  });

  it('surfaces tenant invitation failure on password registration and OAuth callback with one-click invite cleanup', async () => {
    const toastErrorSpy = vi.spyOn(toast, 'error').mockImplementation(() => 'toast-id');
    try {
      mocks.getSiteMeta.mockResolvedValue({
        edition: 'oss',
        cellId: 'local',
        defaultLocale: 'en-US',
        supportedLocales: ['en-US'],
        capabilities: {
          tenancyMode: TenancyMode.MULTI,
          authMethods: ['password'],
          openSignup: true,
          allowTenantInviteSignup: true,
        },
      });
      mocks.registerWithPassword.mockRejectedValueOnce(
        new MemohApiError({
          code: TENANT_INVITATION_NOT_FOUND_CODE,
          kind: 'not_found',
          status: 404,
          message: 'tenant invitation not found or no longer eligible',
          retryable: false,
          retryAfterMs: null,
          requestId: null,
          traceId: null,
          fieldViolations: [],
          metadata: {},
          cause: undefined,
        }),
      );

      const { router } = renderLoginPage({
        initialEntry: '/login?return_to=%2Fteams%2Finvites%2Fmc_tinv_reg&invite_token=mc_tinv_reg',
      });

      fireEvent.click(await screen.findByRole('button', { name: "Don't have an account? Sign up" }));
      fireEvent.change(screen.getByLabelText('Email address'), { target: { value: 'reg@example.com' } });
      fireEvent.change(screen.getByLabelText('Password'), { target: { value: 'strong-password-123' } });
      fireEvent.click(screen.getByRole('button', { name: 'Create account' }));

      const alert = await screen.findByRole('alert');
      expect(alert.textContent).toContain(getMessages('en-US').auth_tenantInviteUnavailableNotice());
      expect(toastErrorSpy).not.toHaveBeenCalled();

      fireEvent.click(screen.getByRole('button', { name: 'Continue without invitation' }));
      await waitFor(() => {
        expect(router.state.location.href).toBe('/login');
      });
      expect(screen.queryByRole('alert')).toBeNull();

      cleanup();

      // OAuth error redirect carrying ?error=iam.tenant_invitation_not_found&return_to=/teams/invites/... also offers cleanup.
      const oauthRendered = renderLoginPage({
        initialEntry: '/login?error=iam.tenant_invitation_not_found&return_to=%2Fteams%2Finvites%2Fmc_tinv_oauth',
      });
      const oauthAlert = await screen.findByRole('alert');
      expect(oauthAlert.textContent).toContain(getMessages('en-US').auth_tenantInviteUnavailableNotice());
      fireEvent.click(screen.getByRole('button', { name: 'Continue without invitation' }));
      await waitFor(() => {
        expect(oauthRendered.router.state.location.href).toBe('/login');
      });
      expect(screen.queryByRole('alert')).toBeNull();
    } finally {
      toastErrorSpy.mockRestore();
    }
  });

  it('respects configurable primaryAuthMethod, preserves server OAuth order, renders Last used badge, and tracks pending OAuth state', async () => {
    const onOAuthNavigate = vi.fn<(url: string) => void>();

    // 1. Unset primaryAuthMethod preserves exact server order with zero primary pills, and shows Last used badge on GitHub.
    recordLastAuthMethod('oauth_github');
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'hosted',
      capabilities: {
        openSignup: true,
        authMethods: ['oauth_github', 'oauth_google', 'email_otp'],
        primaryAuthMethod: '',
        features: [],
        tenancyMode: TenancyMode.MULTI,
        needsInitialSetup: false,
      },
    });

    renderLoginPage({ onOAuthNavigate });
    const githubBtn = await screen.findByRole('button', { name: /Continue with GitHub/ });
    const googleBtn = screen.getByRole('button', { name: /Continue with Google/ });
    const emailBtn = screen.getByRole('button', { name: /Continue with email/ });

    expect(githubBtn.className).toContain('login-oauth-btn');
    expect(githubBtn.className).not.toContain('login-primary-btn');
    expect(googleBtn.className).toContain('login-oauth-btn');
    expect(emailBtn.className).not.toContain('login-primary-btn');
    expect(Boolean(githubBtn.compareDocumentPosition(googleBtn) & Node.DOCUMENT_POSITION_FOLLOWING)).toBe(true);
    expect(within(githubBtn).getByText('Last used')).toBeTruthy();

    // Clicking OAuth persists pending OAuth method before redirecting.
    fireEvent.click(googleBtn);
    expect(window.sessionStorage.getItem(PENDING_OAUTH_METHOD_STORAGE_KEY)).toBe('oauth_google');
    expect(onOAuthNavigate).toHaveBeenCalledTimes(1);
    cleanup();

    // 2. Landing with ?error= clears any stale pending OAuth method.
    setPendingOAuthMethod('google');
    renderLoginPage({ initialEntry: '/login?error=iam.oauth_canceled' });
    await screen.findByText(getMessages('en-US').error_code_iam_oauth_canceled());
    await waitFor(() => {
      expect(window.sessionStorage.getItem(PENDING_OAUTH_METHOD_STORAGE_KEY)).toBeNull();
    });
    cleanup();

    // 3. primaryAuthMethod = 'email_otp' promotes only Continue with email, while Last used badge sits on Passkey without stealing primary styling.
    recordLastAuthMethod('passkey');
    const originalPKC = window.PublicKeyCredential;
    const originalCreds = navigator.credentials;
    Object.defineProperty(window, 'PublicKeyCredential', {
      configurable: true,
      writable: true,
      value: function MockPKC() {},
    });
    Object.defineProperty(navigator, 'credentials', {
      configurable: true,
      writable: true,
      value: { get: vi.fn<() => Promise<Credential | null>>() },
    });
    try {
      mocks.getSiteMeta.mockResolvedValue({
        edition: 'hosted',
        capabilities: {
          openSignup: true,
          authMethods: ['oauth_google', 'email_otp', 'passkey'],
          primaryAuthMethod: 'email_otp',
          features: ['iam.passkey'],
          tenancyMode: TenancyMode.MULTI,
          needsInitialSetup: false,
        },
      });
      renderLoginPage();
      const emailPrimaryBtn = await screen.findByRole('button', { name: 'Continue with email' });
      const passkeyBtn = screen.getByRole('button', { name: /Sign in with Passkey/ });
      const oauthBtn = screen.getByRole('button', { name: 'Continue with Google' });
      expect(emailPrimaryBtn.className).toContain('login-primary-btn');
      expect(passkeyBtn.className).not.toContain('login-primary-btn');
      expect(oauthBtn.className).not.toContain('login-primary-btn');
      expect(within(passkeyBtn).getByText('Last used')).toBeTruthy();
    } finally {
      Object.defineProperty(window, 'PublicKeyCredential', {
        configurable: true,
        writable: true,
        value: originalPKC,
      });
      Object.defineProperty(navigator, 'credentials', {
        configurable: true,
        writable: true,
        value: originalCreds,
      });
    }
  });

  it('runs Google One Tap on the entry screen, submits credentials, records oauth_google, and cancels on step change', async () => {
    let capturedCallback: ((resp: { readonly credential?: string }) => void) | null = null;
    const gsiInitialize = vi.fn<(cfg: { readonly callback: (resp: { readonly credential?: string }) => void }) => void>(
      (cfg) => {
        capturedCallback = cfg.callback;
      },
    );
    const gsiPrompt = vi.fn<() => void>();
    const gsiCancel = vi.fn<() => void>();
    const prevGoogle = Reflect.get(window, 'google');
    Reflect.set(window, 'google', {
      accounts: {
        id: {
          initialize: gsiInitialize,
          prompt: gsiPrompt,
          cancel: gsiCancel,
        },
      },
    });

    try {
      mocks.getSiteMeta.mockResolvedValue({
        edition: 'hosted',
        capabilities: {
          openSignup: true,
          authMethods: ['oauth_google', 'email_otp'],
          features: ['iam.google_one_tap'],
          tenancyMode: TenancyMode.MULTI,
          needsInitialSetup: false,
        },
      });
      mocks.beginGoogleOneTap.mockResolvedValue({
        enabled: true,
        clientId: 'gid-client-123',
        nonce: 'nonce-abc',
      });
      mocks.completeGoogleOneTap.mockResolvedValueOnce({
        outcome: AuthOutcome.AUTHENTICATED,
        activeTenantId: 'tenant_onetap_1',
        user: { id: 'usr_onetap_1', locale: 'en-US' },
      });

      renderLoginPage({ initialEntry: '/login?return_to=%2Fnotifications&invite_token=tinv_ot_1' });

      await waitFor(() => {
        expect(mocks.beginGoogleOneTap).toHaveBeenCalledTimes(1);
        expect(gsiInitialize).toHaveBeenCalledWith(
          expect.objectContaining({
            client_id: 'gid-client-123',
            nonce: 'nonce-abc',
            use_fedcm_for_prompt: true,
          }),
        );
        expect(gsiPrompt).toHaveBeenCalledTimes(1);
      });

      act(() => {
        capturedCallback?.({ credential: 'id_token_google_jwt' });
      });

      await waitFor(() => {
        expect(mocks.completeGoogleOneTap).toHaveBeenCalledWith({
          credential: 'id_token_google_jwt',
          tenantInvitationToken: 'tinv_ot_1',
          signupInviteCode: '',
          locale: 'en-US',
        });
      });
      expect(await screen.findByTestId('notifications-route')).toBeTruthy();
      expect(readLastAuthMethod()).toBe('oauth_google');

      // Cancels One Tap prompt when stepping into the email form.
      cleanup();
      gsiInitialize.mockClear();
      gsiPrompt.mockClear();
      gsiCancel.mockClear();
      mocks.beginGoogleOneTap.mockClear();

      renderLoginPage();
      await waitFor(() => {
        expect(gsiPrompt).toHaveBeenCalledTimes(1);
      });
      fireEvent.click(screen.getByRole('button', { name: 'Continue with email' }));
      expect(await screen.findByLabelText('Email address')).toBeTruthy();
      expect(gsiCancel).toHaveBeenCalled();

      // Does not re-prompt after completeGoogleOneTap fails or after a Passkey prompt is canceled.
      cleanup();
      gsiInitialize.mockClear();
      gsiPrompt.mockClear();
      gsiCancel.mockClear();
      mocks.beginGoogleOneTap.mockClear();
      const toastErrorSpy = vi.spyOn(toast, 'error').mockImplementation(() => 'toast-id');
      mocks.completeGoogleOneTap.mockRejectedValueOnce(
        new MemohApiError({
          code: 'iam.oauth_link_required',
          kind: 'failed_precondition',
          status: 412,
          message: 'Link required',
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
          expect(mocks.beginGoogleOneTap).toHaveBeenCalledTimes(1);
          expect(gsiPrompt).toHaveBeenCalledTimes(1);
        });

        act(() => {
          capturedCallback?.({ credential: 'id_token_rejected' });
        });
        expect(await screen.findByText(getMessages('en-US').auth_oauthLinkRequiredNotice())).toBeTruthy();
        expect(toastErrorSpy).not.toHaveBeenCalled();
        expect(mocks.beginGoogleOneTap).toHaveBeenCalledTimes(1);
        expect(gsiPrompt).toHaveBeenCalledTimes(1);

        // Passkey cancel also keeps One Tap disarmed instead of re-prompting when busy flips back to false.
        cleanup();
        gsiInitialize.mockClear();
        gsiPrompt.mockClear();
        gsiCancel.mockClear();
        mocks.beginGoogleOneTap.mockClear();
        const origPKC = window.PublicKeyCredential;
        const origCreds = navigator.credentials;
        Object.defineProperty(window, 'PublicKeyCredential', {
          configurable: true,
          writable: true,
          value: function MockCancelPKC() {},
        });
        Object.defineProperty(navigator, 'credentials', {
          configurable: true,
          writable: true,
          value: {
            get: vi
              .fn<() => Promise<Credential | null>>()
              .mockRejectedValue(new DOMException('Canceled', 'NotAllowedError')),
          },
        });
        try {
          mocks.getSiteMeta.mockResolvedValue({
            edition: 'hosted',
            capabilities: {
              openSignup: true,
              authMethods: ['oauth_google', 'email_otp', 'passkey'],
              features: ['iam.google_one_tap', 'iam.passkey'],
              tenancyMode: TenancyMode.MULTI,
              needsInitialSetup: false,
            },
          });
          mocks.beginPasskeyLogin.mockResolvedValueOnce({
            challengeId: 'chl_ot_cancel',
            optionsJson: JSON.stringify({ publicKey: { challenge: 'AQID', rpId: 'localhost' } }),
          });
          renderLoginPage();
          await waitFor(() => {
            expect(mocks.beginGoogleOneTap).toHaveBeenCalledTimes(1);
            expect(gsiPrompt).toHaveBeenCalledTimes(1);
          });
          fireEvent.click(screen.getByRole('button', { name: 'Sign in with Passkey' }));
          await waitFor(() => {
            expect(mocks.beginPasskeyLogin).toHaveBeenCalledTimes(1);
            expect(gsiCancel).toHaveBeenCalled();
          });
          await waitFor(() => {
            expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Sign in with Passkey' }).disabled).toBe(
              false,
            );
          });
          expect(mocks.beginGoogleOneTap).toHaveBeenCalledTimes(1);
          expect(gsiPrompt).toHaveBeenCalledTimes(1);
        } finally {
          Object.defineProperty(window, 'PublicKeyCredential', {
            configurable: true,
            writable: true,
            value: origPKC,
          });
          Object.defineProperty(navigator, 'credentials', {
            configurable: true,
            writable: true,
            value: origCreds,
          });
        }
      } finally {
        toastErrorSpy.mockRestore();
      }
    } finally {
      if (prevGoogle === undefined) {
        Reflect.deleteProperty(window, 'google');
      } else {
        Reflect.set(window, 'google', prevGoogle);
      }
    }
  });

  it('syncs /login to returnTo when another tab broadcasts session start and GetMe confirms live session', async () => {
    mocks.getSiteMeta.mockResolvedValue(passwordAndOtpSiteMeta());
    mocks.getMe
      .mockRejectedValueOnce(new Error('not logged in'))
      .mockResolvedValueOnce({ user: { id: 'usr_tab_1', email: 'alice@example.com' } });

    renderLoginPage({ initialEntry: '/login?return_to=%2Fnotifications' });
    await screen.findByLabelText('Email address');

    // Rejected GetMe stays on /login.
    act(() => {
      window.dispatchEvent(
        new StorageEvent('storage', {
          key: PORTAL_LOGIN_STORAGE_KEY,
          newValue: JSON.stringify({
            type: 'session_started',
            eventId: 'evt-login-ignore-1',
            senderId: 'other-tab',
            userId: 'usr_tab_1',
            at: Date.now(),
          }),
        }),
      );
    });
    await waitFor(() => {
      expect(mocks.getMe).toHaveBeenCalledTimes(1);
    });
    expect(screen.queryByTestId('notifications-route')).toBeNull();

    // Confirmed GetMe navigates smoothly to returnTo.
    act(() => {
      window.dispatchEvent(
        new StorageEvent('storage', {
          key: PORTAL_LOGIN_STORAGE_KEY,
          newValue: JSON.stringify({
            type: 'session_started',
            eventId: 'evt-login-ok-2',
            senderId: 'other-tab',
            userId: 'usr_tab_1',
            at: Date.now(),
          }),
        }),
      );
    });
    expect(await screen.findByTestId('notifications-route')).toBeTruthy();
    expect(mocks.getMe).toHaveBeenCalledTimes(2);
  });

  describe('Passkey Immediate UI Mode, Signal unknown credential, and Conditional Creation', () => {
    const originalPublicKeyCredential = window.PublicKeyCredential;
    const originalCredentials = navigator.credentials;

    class ModernMockPublicKeyCredential {
      readonly id: string;
      readonly rawId: ArrayBuffer;
      readonly type = 'public-key' as const;
      readonly response: AuthenticatorAssertionResponse | AuthenticatorAttestationResponse;

      static isConditionalMediationAvailable?: () => Promise<boolean>;
      static getClientCapabilities?: () => Promise<Record<string, boolean>>;
      static signalUnknownCredential?: (opts: {
        readonly rpId: string;
        readonly credentialId: string;
      }) => Promise<void>;

      constructor(id: string, kind: 'assertion' | 'attestation' = 'assertion') {
        this.id = id;
        this.rawId = new Uint8Array([1, 2, 3]).buffer;
        this.response =
          kind === 'assertion'
            ? {
                authenticatorData: new Uint8Array([4, 5]).buffer,
                clientDataJSON: new Uint8Array([6, 7]).buffer,
                signature: new Uint8Array([8, 9]).buffer,
                userHandle: new Uint8Array([10]).buffer,
              }
            : {
                attestationObject: new Uint8Array([11, 12]).buffer,
                clientDataJSON: new Uint8Array([13, 14]).buffer,
                getTransports: () => ['internal'],
                getAuthenticatorData: () => new Uint8Array([4, 5]).buffer,
                getPublicKey: () => null,
                getPublicKeyAlgorithm: () => -7,
              };
      }
    }

    afterEach(() => {
      ModernMockPublicKeyCredential.isConditionalMediationAvailable = undefined;
      ModernMockPublicKeyCredential.getClientCapabilities = undefined;
      ModernMockPublicKeyCredential.signalUnknownCredential = undefined;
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

    it('attempts Immediate UI Mode on Continue with email, falls back silently on null, and only tries once per mount', async () => {
      const toastErrorSpy = vi.spyOn(toast, 'error').mockImplementation(() => 'toast-id');
      const getMock = vi
        .fn<(opts?: CredentialRequestOptions & { readonly uiMode?: string }) => Promise<Credential | null>>()
        .mockRejectedValueOnce(new DOMException('No local credential', 'NotAllowedError'))
        .mockResolvedValueOnce(new ModernMockPublicKeyCredential('cred-immediate-ok'));

      ModernMockPublicKeyCredential.getClientCapabilities = () => Promise.resolve({ immediateGet: true });
      Object.defineProperty(window, 'PublicKeyCredential', {
        configurable: true,
        writable: true,
        value: ModernMockPublicKeyCredential,
      });
      Object.defineProperty(navigator, 'credentials', {
        configurable: true,
        writable: true,
        value: { get: getMock, create: vi.fn<() => Promise<Credential | null>>() },
      });

      mocks.getSiteMeta.mockResolvedValue({
        edition: 'hosted',
        capabilities: {
          tenancyMode: TenancyMode.MULTI,
          authMethods: ['oauth_google', 'email_otp', 'passkey'],
          features: ['iam.passkey'],
          webauthnRpId: 'memoh.example',
          openSignup: true,
        },
      });
      mocks.beginPasskeyLogin.mockResolvedValue({
        challengeId: 'chl_imm_1',
        optionsJson: JSON.stringify({ publicKey: { challenge: 'AQID', rpId: 'memoh.example' } }),
      });
      mocks.finishPasskeyLogin.mockResolvedValue({
        outcome: AuthOutcome.AUTHENTICATED,
        activeTenantId: 'tenant_imm_1',
      });

      try {
        // 1. No credential -> opens email form silently without error toast; going Back and clicking again does not re-attempt.
        renderLoginPage();
        fireEvent.click(await screen.findByRole('button', { name: 'Continue with email' }));
        expect(await screen.findByLabelText('Email address')).toBeTruthy();
        expect(getMock).toHaveBeenCalledTimes(1);
        expect(getMock.mock.calls[0]?.[0]).toEqual(expect.objectContaining({ uiMode: 'immediate' }));
        expect(toastErrorSpy).not.toHaveBeenCalled();

        fireEvent.click(screen.getByRole('button', { name: 'Back' }));
        fireEvent.click(await screen.findByRole('button', { name: 'Continue with email' }));
        expect(await screen.findByLabelText('Email address')).toBeTruthy();
        expect(getMock).toHaveBeenCalledTimes(1);

        // 2. Fresh mount with matching credential -> signs in directly and records passkey as last-used.
        cleanup();
        renderLoginPage();
        fireEvent.click(await screen.findByRole('button', { name: 'Continue with email' }));
        expect(await screen.findByTestId('home-route')).toBeTruthy();
        expect(mocks.finishPasskeyLogin).toHaveBeenCalledWith(expect.objectContaining({ challengeId: 'chl_imm_1' }));
        expect(readLastAuthMethod()).toBe('passkey');

        // 3. Double-clicking Continue with email while getClientCapabilities is pending does not bypass into email form.
        cleanup();
        getMock.mockClear();
        mocks.beginPasskeyLogin.mockClear();
        mocks.finishPasskeyLogin.mockClear();
        let resolveCaps!: (caps: Record<string, boolean>) => void;
        ModernMockPublicKeyCredential.getClientCapabilities = () =>
          new Promise<Record<string, boolean>>((resolve) => {
            resolveCaps = resolve;
          });
        getMock.mockResolvedValueOnce(new ModernMockPublicKeyCredential('cred-double-click'));
        mocks.finishPasskeyLogin.mockResolvedValueOnce({
          outcome: AuthOutcome.AUTHENTICATED,
          activeTenantId: 'tenant_dbl_1',
        });

        renderLoginPage();
        const continueEmailBtn = await screen.findByRole('button', { name: 'Continue with email' });
        fireEvent.click(continueEmailBtn);
        fireEvent.click(continueEmailBtn);

        expect(screen.queryByLabelText('Email address')).toBeNull();
        act(() => {
          resolveCaps({ immediateGet: true });
        });
        expect(await screen.findByTestId('home-route')).toBeTruthy();
        expect(getMock).toHaveBeenCalledTimes(1);
      } finally {
        toastErrorSpy.mockRestore();
      }
    });

    it('signals unknown credential via WebAuthn Signal API when finishPasskeyLogin fails with iam.passkey_not_found', async () => {
      const toastErrorSpy = vi.spyOn(toast, 'error').mockImplementation(() => 'toast-id');
      const signalUnknownMock = vi
        .fn<(opts: { readonly rpId: string; readonly credentialId: string }) => Promise<void>>()
        .mockResolvedValue(undefined);
      ModernMockPublicKeyCredential.signalUnknownCredential = signalUnknownMock;
      Object.defineProperty(window, 'PublicKeyCredential', {
        configurable: true,
        writable: true,
        value: ModernMockPublicKeyCredential,
      });
      Object.defineProperty(navigator, 'credentials', {
        configurable: true,
        writable: true,
        value: {
          get: vi
            .fn<() => Promise<Credential | null>>()
            .mockResolvedValue(new ModernMockPublicKeyCredential('cred-stale-999')),
          create: vi.fn<() => Promise<Credential | null>>(),
        },
      });

      mocks.getSiteMeta.mockResolvedValue({
        edition: 'oss',
        capabilities: {
          tenancyMode: TenancyMode.SINGLE,
          authMethods: ['passkey'],
          features: ['iam.passkey'],
          webauthnRpId: 'memoh.example',
        },
      });
      mocks.beginPasskeyLogin.mockResolvedValue({
        challengeId: 'chl_unknown_1',
        optionsJson: JSON.stringify({ publicKey: { challenge: 'AQID', rpId: 'memoh.example' } }),
      });
      mocks.finishPasskeyLogin.mockRejectedValueOnce(
        new MemohApiError({
          code: PASSKEY_NOT_FOUND_CODE,
          kind: 'not_found',
          status: 404,
          message: 'Passkey not found',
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
        fireEvent.click(await screen.findByRole('button', { name: 'Sign in with Passkey' }));

        await waitFor(() => {
          expect(signalUnknownMock).toHaveBeenCalledWith({
            rpId: 'memoh.example',
            credentialId: 'cred-stale-999',
          });
        });
      } finally {
        toastErrorSpy.mockRestore();
      }
    });

    it('defers Conditional Creation to the authenticated shell via sessionStorage marker after password login', async () => {
      ModernMockPublicKeyCredential.isConditionalMediationAvailable = () => Promise.resolve(false);
      ModernMockPublicKeyCredential.getClientCapabilities = () => Promise.resolve({ conditionalCreate: true });
      Object.defineProperty(window, 'PublicKeyCredential', {
        configurable: true,
        writable: true,
        value: ModernMockPublicKeyCredential,
      });
      Object.defineProperty(navigator, 'credentials', {
        configurable: true,
        writable: true,
        value: { get: vi.fn<() => Promise<Credential | null>>(), create: vi.fn<() => Promise<Credential | null>>() },
      });

      mocks.getSiteMeta.mockResolvedValue({
        edition: 'oss',
        capabilities: {
          tenancyMode: TenancyMode.SINGLE,
          authMethods: ['password', 'passkey'],
          features: ['iam.passkey'],
          webauthnRpId: 'memoh.example',
        },
      });
      mocks.loginWithPassword.mockResolvedValue({
        outcome: AuthOutcome.AUTHENTICATED,
        activeTenantId: 'tenant_pw_1',
        user: { id: 'usr_pw_1', locale: 'en-US' },
      });

      renderLoginPage();
      fireEvent.change(await screen.findByLabelText('Email address'), { target: { value: 'alice@example.com' } });
      fireEvent.change(screen.getByLabelText('Password'), { target: { value: 'StrongPass123!' } });
      fireEvent.click(screen.getByRole('button', { name: 'Sign in' }));

      expect(await screen.findByTestId('home-route')).toBeTruthy();
      expect(readLastAuthMethod()).toBe('password');
      expect(hasPendingConditionalPasskeyUpgrade('usr_pw_1')).toBe(true);
      // LoginPage never runs fire-and-forget registration during route teardown so recovery codes cannot be dropped.
      expect(mocks.beginPasskeyRegistration).not.toHaveBeenCalled();
      expect(mocks.finishPasskeyRegistration).not.toHaveBeenCalled();
    });

    it('surfaces Google One Tap tenant invitation failure with one-click invite cleanup instead of a transient toast', async () => {
      let capturedCallback: ((resp: { readonly credential?: string }) => void) | null = null;
      const gsiInitialize = vi.fn<
        (cfg: { readonly callback: (resp: { readonly credential?: string }) => void }) => void
      >((cfg) => {
        capturedCallback = cfg.callback;
      });
      const prevGoogle = Reflect.get(window, 'google');
      Reflect.set(window, 'google', {
        accounts: {
          id: {
            initialize: gsiInitialize,
            prompt: vi.fn<() => void>(),
            cancel: vi.fn<() => void>(),
          },
        },
      });
      const toastErrorSpy = vi.spyOn(toast, 'error').mockImplementation(() => 'toast-id');

      try {
        mocks.getSiteMeta.mockResolvedValue({
          edition: 'hosted',
          capabilities: {
            openSignup: true,
            authMethods: ['oauth_google', 'email_otp'],
            features: ['iam.google_one_tap'],
            tenancyMode: TenancyMode.MULTI,
            needsInitialSetup: false,
          },
        });
        mocks.beginGoogleOneTap.mockResolvedValue({
          enabled: true,
          clientId: 'client-id.apps.googleusercontent.com',
          nonce: 'nonce_inv_1',
        });
        mocks.completeGoogleOneTap.mockRejectedValueOnce(
          new MemohApiError({
            code: TENANT_INVITATION_NOT_FOUND_CODE,
            kind: 'not_found',
            status: 404,
            message: 'tenant invitation not found',
            retryable: false,
            retryAfterMs: null,
            requestId: null,
            traceId: null,
            fieldViolations: [],
            metadata: {},
            cause: undefined,
          }),
        );

        const { router } = renderLoginPage({
          initialEntry: '/login?return_to=%2Fteams%2Finvites%2Fmc_tinv_ot&invite_token=mc_tinv_ot',
        });

        await waitFor(() => {
          expect(capturedCallback).not.toBeNull();
        });
        act(() => {
          capturedCallback?.({ credential: 'id_token_dead_invite' });
        });

        const alert = await screen.findByRole('alert');
        expect(alert.textContent).toContain(getMessages('en-US').auth_tenantInviteUnavailableNotice());
        expect(toastErrorSpy).not.toHaveBeenCalled();

        fireEvent.click(screen.getByRole('button', { name: 'Continue without invitation' }));
        await waitFor(() => {
          expect(router.state.location.href).toBe('/login');
        });
        expect(screen.queryByRole('alert')).toBeNull();
      } finally {
        toastErrorSpy.mockRestore();
        Reflect.set(window, 'google', prevGoogle);
      }
    });

    it('keeps a dismissed tenant invitation scrubbed across browser Back and remount in multi-method login', async () => {
      const user = userEvent.setup();
      mocks.getSiteMeta.mockResolvedValue({
        edition: 'hosted',
        capabilities: {
          openSignup: true,
          authMethods: ['oauth_google', 'email_otp'],
          features: [],
          tenancyMode: TenancyMode.MULTI,
          needsInitialSetup: false,
        },
      });
      mocks.sendEmailOTP.mockResolvedValue({ challengeId: 'chal_back_inv' });
      mocks.verifyEmailOTP.mockRejectedValueOnce(
        new MemohApiError({
          code: TENANT_INVITATION_NOT_FOUND_CODE,
          kind: 'not_found',
          status: 404,
          message: 'tenant invitation not found',
          retryable: false,
          retryAfterMs: null,
          requestId: null,
          traceId: null,
          fieldViolations: [],
          metadata: {},
          cause: undefined,
        }),
      );

      const dirtyUrl = '/login?return_to=%2Fteams%2Finvites%2Fmc_tinv_hist&invite_token=mc_tinv_hist';
      const { router } = renderLoginPage({ initialEntry: dirtyUrl });

      fireEvent.click(await screen.findByRole('button', { name: 'Continue with email' }));
      fireEvent.change(await screen.findByLabelText('Email address'), { target: { value: 'alice@example.com' } });
      fireEvent.click(screen.getByRole('button', { name: 'Send code' }));

      const otpGroup = await screen.findByLabelText('Verification code');
      const otpSlots = within(otpGroup).getAllByRole('textbox');
      await user.click(otpSlots[0]);
      await user.paste('123456');

      expect(await screen.findByRole('alert')).toBeTruthy();
      fireEvent.click(screen.getByRole('button', { name: 'Continue without invitation' }));
      await waitFor(() => {
        expect(router.state.location.href).toBe('/login');
      });

      // Browser Back returns to history entry 0 (which originally held the dirty params); session persistence scrubs it immediately.
      act(() => {
        router.history.back();
      });
      await waitFor(() => {
        expect(router.state.location.href).toBe('/login');
      });

      // Even a fresh remount with the same dismissed URL immediately scrubs it instead of resurrecting the dead invite.
      cleanup();
      const remounted = renderLoginPage({ initialEntry: dirtyUrl });
      await waitFor(() => {
        expect(remounted.router.state.location.href).toBe('/login');
      });
    });

    it('preserves entered 6-digit OTP and Retry button when Resend code is canceled or rate-limited', async () => {
      vi.useFakeTimers({ shouldAdvanceTime: true });
      const user = userEvent.setup({ advanceTimers: (ms) => vi.advanceTimersByTime(ms) });
      try {
        mocks.getSiteMeta.mockResolvedValue(otpOnlySiteMeta());
        mocks.sendEmailOTP
          .mockResolvedValueOnce({ challengeId: 'chal_preserve_1' })
          .mockRejectedValueOnce(new CaptchaCanceledError());
        mocks.verifyEmailOTP.mockRejectedValueOnce(
          new MemohApiError({
            code: 'internal_error',
            kind: 'internal',
            status: 500,
            message: 'temporary outage',
            retryable: true,
            retryAfterMs: null,
            requestId: 'req_preserve_500',
            traceId: null,
            fieldViolations: [],
            metadata: {},
            cause: undefined,
          }),
        );

        renderLoginPage();
        fireEvent.change(await screen.findByLabelText('Email address'), { target: { value: 'keep@example.com' } });
        fireEvent.click(screen.getByRole('button', { name: 'Send code' }));

        const otpGroup = await screen.findByLabelText('Verification code');
        const otpSlots = within(otpGroup).getAllByRole<HTMLInputElement>('textbox');
        await user.click(otpSlots[0]);
        await user.paste('654321');

        expect(await screen.findByRole('button', { name: 'Retry' })).toBeTruthy();

        await act(async () => {
          await vi.advanceTimersByTimeAsync(61_000);
        });
        fireEvent.click(await screen.findByRole('button', { name: 'Resend code' }));

        await waitFor(() => {
          expect(mocks.sendEmailOTP).toHaveBeenCalledTimes(2);
        });
        // Canceling resend must keep both the 6-digit OTP and the Retry button intact.
        expect(otpSlots.map((slot) => slot.value).join('')).toBe('654321');
        expect(screen.getByRole('button', { name: 'Retry' })).toBeTruthy();
      } finally {
        vi.useRealTimers();
      }
    });

    it('disables consent confirm during legal document refetch, clears draft password on view switch, and avoids StrictMode double toast', async () => {
      let resolveUpdatedMeta!: (value: unknown) => void;
      const metaV1 = {
        edition: 'oss',
        cellId: 'self-hosted',
        defaultLocale: 'en-US',
        supportedLocales: ['en-US'],
        capabilities: {
          openSignup: true,
          allowTenantInviteSignup: true,
          authMethods: ['password'],
          features: [],
          tenancyMode: TenancyMode.MULTI,
          needsInitialSetup: false,
          requireSignupConfirmation: true,
          requiredLegalDocuments: [
            { type: 'terms_of_service', version: '2026-12-01', url: 'https://example.com/legal/terms-v1' },
          ],
        },
      };
      mocks.getSiteMeta.mockResolvedValueOnce(metaV1).mockImplementationOnce(
        () =>
          new Promise((resolve) => {
            resolveUpdatedMeta = resolve;
          }),
      );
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
        .mockRejectedValueOnce(
          new MemohApiError({
            code: 'internal_error',
            kind: 'internal',
            status: 500,
            message: 'server hiccup',
            retryable: true,
            retryAfterMs: null,
            requestId: 'req_strict_toast',
            traceId: null,
            fieldViolations: [],
            metadata: {},
            cause: undefined,
          }),
        );

      const toastErrorSpy = vi.spyOn(toast, 'error').mockImplementation(() => 'toast-id');
      try {
        const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
        const rootRoute = createRootRoute({ component: () => <Outlet /> });
        const loginRoute = createRoute({
          getParentRoute: () => rootRoute,
          path: '/login',
          component: () => (
            <StrictMode>
              <LoginPage />
            </StrictMode>
          ),
        });
        const router = createRouter({
          routeTree: rootRoute.addChildren([loginRoute]),
          history: createMemoryHistory({ initialEntries: ['/login'] }),
        });
        render(
          <QueryClientProvider client={qc}>
            <RouterProvider router={router} />
          </QueryClientProvider>,
        );

        fireEvent.click(await screen.findByRole('button', { name: "Don't have an account? Sign up" }));
        fireEvent.change(screen.getByLabelText('Email address'), { target: { value: 'race@example.com' } });
        fireEvent.change(screen.getByLabelText('Password'), { target: { value: 'DraftSecret123!' } });
        fireEvent.click(screen.getByRole('button', { name: 'Create account' }));

        const agreeBtn = await screen.findByRole<HTMLButtonElement>('button', { name: 'Agree & create account' });
        fireEvent.click(agreeBtn);

        // Button stays disabled while legal documents are refetching so stale v1 versions cannot be re-submitted.
        expect(await screen.findByText(/The required documents have been updated/)).toBeTruthy();
        await waitFor(() => {
          expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Agree & create account' }).disabled).toBe(true);
        });
        fireEvent.click(screen.getByRole('button', { name: 'Agree & create account' }));
        expect(mocks.registerWithPassword).toHaveBeenCalledTimes(1);

        resolveUpdatedMeta({
          ...metaV1,
          capabilities: {
            ...metaV1.capabilities,
            requiredLegalDocuments: [
              { type: 'terms_of_service', version: '2026-12-20', url: 'https://example.com/legal/terms-v2' },
            ],
          },
        });
        await waitFor(() => {
          expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Agree & create account' }).disabled).toBe(
            false,
          );
        });

        // Second submission fails with 500 -> returns to RegisterForm with exactly one toast even in StrictMode.
        fireEvent.click(screen.getByRole('button', { name: 'Agree & create account' }));
        await waitFor(() => {
          expect(screen.getByLabelText<HTMLInputElement>('Password').value).toBe('DraftSecret123!');
        });
        expect(toastErrorSpy).toHaveBeenCalledTimes(1);

        // Switching back to login clears the plaintext draft password.
        fireEvent.click(screen.getByRole('button', { name: 'Already have an account? Sign in' }));
        fireEvent.click(await screen.findByRole('button', { name: "Don't have an account? Sign up" }));
        expect((await screen.findByLabelText<HTMLInputElement>('Password')).value).toBe('');
      } finally {
        toastErrorSpy.mockRestore();
      }
    });

    it('orders email button first and defaults to the Email code tab when primaryAuthMethod is email_otp', async () => {
      mocks.getSiteMeta.mockResolvedValue({
        edition: 'hosted',
        capabilities: {
          openSignup: true,
          authMethods: ['oauth_google', 'password', 'email_otp'],
          primaryAuthMethod: 'email_otp',
          features: [],
          tenancyMode: TenancyMode.MULTI,
          needsInitialSetup: false,
        },
      });

      renderLoginPage();
      const emailBtn = await screen.findByRole('button', { name: 'Continue with email' });
      const googleBtn = screen.getByRole('button', { name: 'Continue with Google' });
      expect(Boolean(emailBtn.compareDocumentPosition(googleBtn) & Node.DOCUMENT_POSITION_FOLLOWING)).toBe(true);

      fireEvent.click(emailBtn);
      expect(await screen.findByRole('button', { name: 'Send code' })).toBeTruthy();
    });
  });

  it('renders contextNotice masked by default, supports opt-in unmaskText, and yields to consent, query, runtime, or alternate-view notices', async () => {
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'oss',
      cellId: 'local',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US'],
      capabilities: {
        tenancyMode: TenancyMode.SINGLE,
        authMethods: ['password'],
        openSignup: true,
        allowTenantInviteSignup: false,
        requiredLegalDocuments: [{ type: 'terms_of_service', version: '2026-12-01', url: 'https://example.com/terms' }],
      },
    });

    const onClear = vi.fn<() => void>();
    const contextNotice = {
      text: 'Saved context will be applied after sign-in.',
      action: (
        <button type="button" onClick={onClear}>
          Clear context
        </button>
      ),
    };

    // 1. Default idle state renders contextNotice masked for Session Replay (no data-sentry-unmask) with default info tone.
    const idleView = renderLoginPage({
      loginProps: {
        contextNotice,
        extraAuthViews: mockAlternateAuthViews,
      },
    });
    const statusBanner = await screen.findByRole('status');
    expect(statusBanner.getAttribute('data-tone')).toBe('info');
    expect(statusBanner.textContent).toContain('Saved context will be applied after sign-in.');
    const maskedTextNode = within(statusBanner).getByText('Saved context will be applied after sign-in.');
    expect(maskedTextNode.hasAttribute('data-sentry-unmask')).toBe(false);
    fireEvent.click(within(statusBanner).getByRole('button', { name: 'Clear context' }));
    expect(onClear).toHaveBeenCalledTimes(1);

    // Switching into an alternate view hides contextNotice cleanly.
    fireEvent.click(screen.getByRole('button', { name: 'Request access' }));
    expect(await screen.findByTestId('alternate-auth-view')).toBeTruthy();
    expect(screen.queryByText('Saved context will be applied after sign-in.')).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Return to login' }));
    expect(await screen.findByText('Saved context will be applied after sign-in.')).toBeTruthy();

    // Entering the signup consent step hides contextNotice, and canceling restores it.
    fireEvent.click(screen.getByRole('button', { name: "Don't have an account? Sign up" }));
    fireEvent.change(screen.getByLabelText('Email address'), { target: { value: 'new-user@example.com' } });
    fireEvent.change(screen.getByLabelText('Password'), { target: { value: 'SecretPass123!' } });
    fireEvent.click(screen.getByRole('button', { name: 'Create account' }));
    expect(await screen.findByRole('button', { name: 'Agree & create account' })).toBeTruthy();
    expect(screen.queryByText('Saved context will be applied after sign-in.')).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Cancel' }));
    expect(await screen.findByText('Saved context will be applied after sign-in.')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Already have an account? Sign in' }));

    // Runtime notices take precedence over contextNotice and keep static OSS copy unmasked.
    mocks.loginWithPassword.mockResolvedValueOnce({
      outcome: AuthOutcome.INVITE_REQUIRED,
    });
    fireEvent.change(screen.getByLabelText('Email address'), { target: { value: 'guest@example.com' } });
    fireEvent.change(screen.getByLabelText('Password'), { target: { value: 'SecretPass123!' } });
    fireEvent.click(screen.getByRole('button', { name: 'Sign in' }));
    await waitFor(() => {
      const runtimeBanner = screen.getByRole('status');
      expect(runtimeBanner.textContent).toContain(getMessages('en-US').auth_inviteRequiredNotice());
      expect(
        within(runtimeBanner)
          .getByText(getMessages('en-US').auth_inviteRequiredNotice())
          .hasAttribute('data-sentry-unmask'),
      ).toBe(true);
    });
    expect(screen.queryByText('Saved context will be applied after sign-in.')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Clear context' })).toBeNull();

    idleView.unmount();
    cleanup();

    // 2. Explicit unmaskText: true marks purely static host context notices as unmasked.
    const unmaskedView = renderLoginPage({
      loginProps: {
        contextNotice: {
          text: 'Static contextual message.',
          unmaskText: true,
        },
      },
    });
    const unmaskedBanner = await screen.findByRole('status');
    expect(within(unmaskedBanner).getByText('Static contextual message.').hasAttribute('data-sentry-unmask')).toBe(
      true,
    );
    unmaskedView.unmount();
    cleanup();

    // 3. Query error notices also take precedence over contextNotice.
    renderLoginPage({
      initialEntry: '/login?error=iam.oauth_link_required',
      loginProps: {
        contextNotice,
      },
    });
    const queryBanner = await screen.findByRole('status');
    expect(queryBanner.getAttribute('data-tone')).toBe('warning');
    expect(queryBanner.textContent).toContain(getMessages('en-US').auth_oauthLinkRequiredNotice());
    expect(screen.queryByText('Saved context will be applied after sign-in.')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Clear context' })).toBeNull();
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
      allowTenantInviteSignup: false,
      authMethods: ['email_otp'],
      features: [],
      tenancyMode: TenancyMode.MULTI,
      needsInitialSetup: false,
    },
  };
}
