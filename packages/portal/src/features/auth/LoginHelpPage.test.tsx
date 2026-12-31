import { MemohApiError, TenancyMode } from '@memoh/api-sdk';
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
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  SUPPORTED_LOCALES,
  clearPreLoginLocaleOverride,
  getActiveLocale,
  getMessages,
  readPreLoginLocaleOverride,
  setActiveLocale,
} from '#shared/i18n';
import { LoginHelpPage, type LoginHelpPageProps } from './LoginHelpPage';

const mocks = vi.hoisted(() => ({
  getSiteMeta: vi.fn<() => Promise<unknown>>(),
  loginWithPassword: vi.fn<() => Promise<unknown>>(),
  sendEmailOTP: vi.fn<() => Promise<unknown>>(),
  getMe: vi.fn<() => Promise<unknown>>(),
  listMyTenants: vi.fn<() => Promise<unknown>>(),
}));

vi.mock('#shared/api/clients', () => ({
  siteClient: {
    getSiteMeta: mocks.getSiteMeta,
  },
  authClient: {
    loginWithPassword: mocks.loginWithPassword,
    sendEmailOTP: mocks.sendEmailOTP,
  },
  accountClient: {
    getMe: mocks.getMe,
  },
  tenantClient: {
    listMyTenants: mocks.listMyTenants,
  },
}));

function LoginRouteEcho() {
  const location = useLocation();
  return <div data-testid="login-route">{`${location.pathname}${location.searchStr}`}</div>;
}

function renderLoginHelpPage(options?: { readonly initialEntry?: string; readonly helpProps?: LoginHelpPageProps }) {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });

  const rootRoute = createRootRoute({
    component: () => <Outlet />,
  });
  const helpRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/login/help',
    component: () => <LoginHelpPage {...options?.helpProps} />,
  });
  const loginRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/login',
    component: LoginRouteEcho,
  });

  const router = createRouter({
    routeTree: rootRoute.addChildren([helpRoute, loginRoute]),
    history: createMemoryHistory({
      initialEntries: [options?.initialEntry ?? '/login/help'],
    }),
  });

  return render(
    <QueryClientProvider client={qc}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  );
}

describe('LoginHelpPage', () => {
  beforeEach(() => {
    window.localStorage.clear();
    clearPreLoginLocaleOverride();
    setActiveLocale('en-US');
    vi.resetAllMocks();
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'oss',
      cellId: 'self-hosted',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US', 'zh-CN', 'ja-JP'],
      capabilities: {
        openSignup: false,
        waitlistEnabled: false,
        allowTenantInviteSignup: true,
        authMethods: ['password', 'email_otp', 'oauth_oidc'],
        oauthProviderDisplayNames: { oidc: 'Authelia' },
        features: ['iam.totp', 'iam.passkey'],
        tenancyMode: TenancyMode.SINGLE,
        needsInitialSetup: false,
      },
    });
  });

  afterEach(() => {
    cleanup();
    clearPreLoginLocaleOverride();
  });

  it('renders anti-phishing callout and all 6 diagnostic topics with strictly zero-enumeration behavior', async () => {
    renderLoginHelpPage();

    expect(await screen.findByRole('heading', { name: 'Sign-in help' })).toBeTruthy();
    expect(screen.getByText('Never share verification or recovery codes')).toBeTruthy();
    expect(screen.getByText(/Staff and administrators will never ask for your email verification codes/)).toBeTruthy();

    // Strictly zero-enumeration: no account/email inputs and only SiteService/GetSiteMeta is called.
    expect(screen.queryByRole('textbox')).toBeNull();
    expect(mocks.getSiteMeta).toHaveBeenCalledTimes(1);
    expect(mocks.loginWithPassword).not.toHaveBeenCalled();
    expect(mocks.sendEmailOTP).not.toHaveBeenCalled();
    expect(mocks.getMe).not.toHaveBeenCalled();
    expect(mocks.listMyTenants).not.toHaveBeenCalled();

    const m = getMessages('en-US');

    // 1. OTP topic
    fireEvent.click(screen.getByRole('button', { name: m.auth_helpTopicOtpTitle() }));
    const otpRegion = screen.getByRole('region', { name: m.auth_helpTopicOtpTitle() });
    expect(otpRegion.textContent).toContain('spam');
    expect(otpRegion.textContent).toContain('resend countdown');
    expect(otpRegion.textContent).toContain('Password, Email code, Authelia');
    expect(otpRegion.textContent).toContain('New registrations on this site are restricted');

    // 2. MFA topic
    fireEvent.click(screen.getByRole('button', { name: m.auth_helpTopicMfaTitle() }));
    const mfaRegion = screen.getByRole('region', { name: m.auth_helpTopicMfaTitle() });
    expect(mfaRegion.textContent).toContain('scan the QR code');
    expect(mfaRegion.textContent).toContain('iCloud Keychain');
    expect(mfaRegion.textContent).toContain('save on a phone or tablet');
    expect(mfaRegion.textContent).toContain('Use recovery code instead');
    expect(mfaRegion.textContent).toContain('skips that screen');
    expect(mfaRegion.textContent).toContain('memoh-oss reset-mfa --email <email>');

    // 3. Unauthorized email change topic
    fireEvent.click(screen.getByRole('button', { name: m.auth_helpTopicEmailChangeTitle() }));
    const emailRegion = screen.getByRole('region', { name: m.auth_helpTopicEmailChangeTitle() });
    expect(emailRegion.textContent).toContain('#mc_ecc_');
    expect(emailRegion.textContent).toContain('signs out all active sessions');

    // 4. Tenant suspended topic
    fireEvent.click(screen.getByRole('button', { name: m.auth_helpTopicTenantSuspendedTitle() }));
    const tenantRegion = screen.getByRole('region', { name: m.auth_helpTopicTenantSuspendedTitle() });
    expect(tenantRegion.textContent).toContain('does not block your user account from signing in');

    // 5. Sole owner unreachable topic
    fireEvent.click(screen.getByRole('button', { name: m.auth_helpTopicOwnerUnreachableTitle() }));
    const ownerRegion = screen.getByRole('region', { name: m.auth_helpTopicOwnerUnreachableTitle() });
    expect(ownerRegion.textContent).toContain(
      'memoh-oss transfer-tenant-owner --tenant <tenant_id_or_slug> --email <email>',
    );

    // 6. Account suspended or inaccessible topic
    fireEvent.click(screen.getByRole('button', { name: m.auth_helpTopicAccountAccessTitle() }));
    const accessRegion = screen.getByRole('region', { name: m.auth_helpTopicAccountAccessTitle() });
    expect(accessRegion.textContent).toContain('instance administrator');
    expect(accessRegion.textContent).toContain('Password, Email code, Authelia');

    // Zero backend lookup calls occurred across all topic interactions.
    expect(mocks.loginWithPassword).not.toHaveBeenCalled();
    expect(mocks.sendEmailOTP).not.toHaveBeenCalled();
    expect(mocks.getMe).not.toHaveBeenCalled();
    expect(mocks.listMyTenants).not.toHaveBeenCalled();
  });

  it('auto-expands the requested topic from ?topic=mfa and notes when email OTP is disabled on the site', async () => {
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'oss',
      capabilities: {
        openSignup: true,
        waitlistEnabled: false,
        allowTenantInviteSignup: true,
        authMethods: ['password'],
        features: ['iam.totp'],
        tenancyMode: TenancyMode.SINGLE,
        needsInitialSetup: false,
      },
    });

    renderLoginHelpPage({ initialEntry: '/login/help?topic=mfa' });

    const m = getMessages('en-US');
    const mfaTrigger = await screen.findByRole('button', { name: m.auth_helpTopicMfaTitle() });
    expect(mfaTrigger.getAttribute('aria-expanded')).toBe('true');
    expect(screen.getByRole('region', { name: m.auth_helpTopicMfaTitle() }).textContent).toContain(
      'memoh-oss reset-mfa --email <email>',
    );

    fireEvent.click(screen.getByRole('button', { name: m.auth_helpTopicOtpTitle() }));
    const otpRegion = screen.getByRole('region', { name: m.auth_helpTopicOtpTitle() });
    expect(otpRegion.textContent).toContain('Email code sign-in is not enabled on this site');
    expect(otpRegion.textContent).toContain('Enabled sign-in methods on this site: Password');
  });

  it('handles GetSiteMeta failures gracefully with InlineRefreshErrorBanner while keeping topics readable and retries cleanly', async () => {
    mocks.getSiteMeta
      .mockRejectedValueOnce(
        new MemohApiError({
          kind: 'dependency',
          code: 'site.unavailable',
          status: 503,
          message: 'RAW_UPSTREAM_FAILURE',
          retryable: true,
          retryAfterMs: null,
          requestId: 'req_help_503',
          traceId: null,
          fieldViolations: [],
          metadata: {},
          cause: undefined,
        }),
      )
      .mockResolvedValueOnce({
        edition: 'oss',
        capabilities: {
          openSignup: true,
          waitlistEnabled: false,
          allowTenantInviteSignup: true,
          authMethods: ['email_otp'],
          features: [],
          tenancyMode: TenancyMode.SINGLE,
          needsInitialSetup: false,
        },
      });

    renderLoginHelpPage({ initialEntry: '/login/help?topic=otp' });

    const alert = await screen.findByRole('alert');
    expect(alert.textContent).not.toContain('RAW_UPSTREAM_FAILURE');

    // Diagnostic topics remain fully usable even while SiteMeta failed to load.
    const m = getMessages('en-US');
    expect(screen.getByRole('region', { name: m.auth_helpTopicOtpTitle() }).textContent).toContain('spam');
    expect(screen.getByText('Never share verification or recovery codes')).toBeTruthy();

    fireEvent.click(within(alert).getByRole('button', { name: 'Retry' }));
    await waitFor(() => {
      expect(screen.queryByRole('alert')).toBeNull();
    });
    expect(screen.getByRole('region', { name: m.auth_helpTopicOtpTitle() }).textContent).toContain(
      'Enabled sign-in methods on this site: Email code',
    );
  });

  it('preserves sanitized return_to on Back to sign in and strips unsafe return_to targets', async () => {
    renderLoginHelpPage({ initialEntry: '/login/help?return_to=%2Fsettings%2Fteam%3Fmodal%3Dinvite' });

    const backLink = await screen.findByRole('link', { name: 'Back to sign in' });
    expect(backLink.getAttribute('href')).toBe('/login?return_to=%2Fsettings%2Fteam%3Fmodal%3Dinvite');

    fireEvent.click(backLink);
    expect((await screen.findByTestId('login-route')).textContent).toBe(
      '/login?return_to=%2Fsettings%2Fteam%3Fmodal%3Dinvite',
    );

    cleanup();
    renderLoginHelpPage({ initialEntry: '/login/help?return_to=%2F%2Fevil.example%2Fphish' });
    const safeBackLink = await screen.findByRole('link', { name: 'Back to sign in' });
    expect(safeBackLink.getAttribute('href')).toBe('/login');
  });

  it('supports explicit host composition slots that override self-hosted escalation and append host notes', async () => {
    renderLoginHelpPage({
      initialEntry: '/login/help?topic=mfa',
      helpProps: {
        topSlot: <div data-testid="host-top-slot">Host top notice</div>,
        footerSlot: <div data-testid="host-footer-slot">Host footer note</div>,
        topicSlots: {
          mfa: {
            escalation: (ctx) => (
              <div data-testid="host-mfa-escalation">
                Hosted MFA policy (openSignup={String(ctx.authCapabilities.openSignup)})
              </div>
            ),
            extra: <div data-testid="host-mfa-extra">Extra hosted MFA tip</div>,
          },
        },
      },
    });

    expect(await screen.findByTestId('host-top-slot')).toBeTruthy();
    expect(screen.getByTestId('host-footer-slot')).toBeTruthy();
    expect(screen.getByTestId('host-mfa-escalation').textContent).toContain('Hosted MFA policy (openSignup=false)');
    expect(screen.getByTestId('host-mfa-extra')).toBeTruthy();
    expect(screen.queryByText(/memoh-oss reset-mfa/)).toBeNull();
  });

  it('renders localized copy in zh-CN and ja-JP and supports switching pre-login language', async () => {
    const user = userEvent.setup();
    renderLoginHelpPage({ initialEntry: '/login/help?topic=email-change' });

    expect(await screen.findByRole('heading', { name: 'Sign-in help' })).toBeTruthy();
    const zhLabel = SUPPORTED_LOCALES.find((entry) => entry.code === 'zh-CN')?.label ?? 'zh-CN';
    await user.click(screen.getByRole('combobox', { name: 'Display language' }));
    await user.click(await screen.findByRole('option', { name: zhLabel }));

    const zh = getMessages('zh-CN');
    expect(await screen.findByRole('heading', { name: zh.auth_helpTitle() })).toBeTruthy();
    expect(screen.getByText(zh.auth_helpAntiPhishingTitle())).toBeTruthy();
    expect(screen.getByRole('region', { name: zh.auth_helpTopicEmailChangeTitle() }).textContent).toContain('#mc_ecc_');
    expect(getActiveLocale()).toBe('zh-CN');
    expect(readPreLoginLocaleOverride()).toBe('zh-CN');

    cleanup();
    setActiveLocale('ja-JP');
    const ja = getMessages('ja-JP');
    renderLoginHelpPage({ initialEntry: '/login/help?topic=team-suspended' });
    expect(await screen.findByRole('heading', { name: ja.auth_helpTitle() })).toBeTruthy();
    expect(screen.getByRole('region', { name: ja.auth_helpTopicTenantSuspendedTitle() }).textContent).toContain(
      ja.auth_helpTopicTenantSuspendedStepSignIn(),
    );
  });
});
