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
import { act, cleanup, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { readLastAuthMethod } from '#shared/auth/lastAuthMethod';
import { getMessages, setActiveLocale } from '#shared/i18n';
import { getPendingMfaChallenge, clearPendingMfaChallenge } from '#shared/session/mfaSession';
import { PORTAL_LOGIN_STORAGE_KEY } from '#shared/session/sessionSync';
import { MagicLinkPage } from './MagicLinkPage';

const mocks = vi.hoisted(() => ({
  getSiteMeta: vi.fn<() => Promise<unknown>>(),
  verifyEmailMagicLink: vi.fn<(req: unknown) => Promise<unknown>>(),
  getMe: vi.fn<() => Promise<unknown>>(),
}));

vi.mock('#shared/api/clients', () => ({
  siteClient: {
    getSiteMeta: mocks.getSiteMeta,
  },
  authClient: {
    verifyEmailMagicLink: mocks.verifyEmailMagicLink,
  },
  accountClient: {
    getMe: mocks.getMe,
  },
}));

function makeApiError(overrides: Partial<ConstructorParameters<typeof MemohApiError>[0]>): MemohApiError {
  return new MemohApiError({
    code: 'internal_error',
    kind: 'internal',
    status: 500,
    message: 'Unexpected error',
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

function RouteEcho({ testId }: { readonly testId: string }) {
  const location = useLocation();
  return <div data-testid={testId}>{`${location.pathname}${location.searchStr}`}</div>;
}

function renderMagicLinkPage(initialEntry = '/login/magic') {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });

  const rootRoute = createRootRoute({ component: () => <Outlet /> });
  const magicRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/login/magic',
    component: MagicLinkPage,
  });
  const loginRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/login',
    component: () => <RouteEcho testId="login-route" />,
  });
  const mfaRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/login/mfa',
    component: () => <RouteEcho testId="mfa-route" />,
  });
  const signupRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/signup/complete',
    component: () => <RouteEcho testId="signup-route" />,
  });
  const homeRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/',
    component: () => <RouteEcho testId="home-route" />,
  });
  const notificationsRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/notifications',
    component: () => <RouteEcho testId="notifications-route" />,
  });

  const router = createRouter({
    routeTree: rootRoute.addChildren([magicRoute, loginRoute, mfaRoute, signupRoute, homeRoute, notificationsRoute]),
    history: createMemoryHistory({ initialEntries: [initialEntry] }),
  });

  return {
    qc,
    router,
    ...render(
      <QueryClientProvider client={qc}>
        <RouterProvider router={router} />
      </QueryClientProvider>,
    ),
  };
}

describe('MagicLinkPage', () => {
  beforeEach(() => {
    window.localStorage.clear();
    window.sessionStorage.clear();
    window.history.replaceState(null, '', '/login/magic');
    clearPendingMfaChallenge();
    setActiveLocale('en-US');
    vi.clearAllMocks();
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'oss',
      capabilities: {
        tenancyMode: TenancyMode.SINGLE,
        authMethods: ['email_otp'],
        features: [],
        needsInitialSetup: false,
      },
    });
  });

  afterEach(() => {
    window.history.replaceState(null, '', '/');
    clearPendingMfaChallenge();
    cleanup();
  });

  it('scrubs #mc_mlk_ fragment immediately without auto-verifying on mount and signs in on explicit click', async () => {
    const user = userEvent.setup();
    window.history.replaceState(
      null,
      '',
      '/login/magic?return_to=%2Fnotifications&invite_token=tinv_1#mc_mlk_secret123',
    );
    mocks.verifyEmailMagicLink.mockResolvedValueOnce({
      outcome: AuthOutcome.AUTHENTICATED,
      activeTenantId: 'tnt_1',
      user: { id: 'usr_1', locale: 'en-US' },
    });

    renderMagicLinkPage('/login/magic?return_to=%2Fnotifications&invite_token=tinv_1');

    // Hash scrubbed immediately, zero RPC calls before explicit click (scanner-safe).
    await waitFor(() => {
      expect(window.location.hash).toBe('');
    });
    expect(mocks.verifyEmailMagicLink).not.toHaveBeenCalled();

    const submitBtn = screen.getByRole('button', { name: 'Sign in' });
    await user.click(submitBtn);

    await waitFor(() => {
      expect(mocks.verifyEmailMagicLink).toHaveBeenCalledWith({
        magicToken: 'mc_mlk_secret123',
        tenantInvitationToken: 'tinv_1',
        signupInviteCode: '',
        userDisplayName: '',
        tenantDisplayName: '',
      });
    });

    expect((await screen.findByTestId('notifications-route')).textContent).toBe('/notifications');
    expect(readLastAuthMethod()).toBe('email_otp');
  });

  it('routes MFA_REQUIRED, SIGNUP_REQUIRED, INVITE_REQUIRED, and non-core auth outcomes cleanly', async () => {
    const user = userEvent.setup();

    // MFA_REQUIRED
    window.history.replaceState(null, '', '/login/magic#mc_mlk_mfa_tok');
    mocks.verifyEmailMagicLink.mockResolvedValueOnce({
      outcome: AuthOutcome.MFA_REQUIRED,
      mfaTicket: 'mfa_tkt_1',
      mfaMethods: ['passkey', 'totp'],
    });
    renderMagicLinkPage('/login/magic?return_to=%2Fnotifications');
    await user.click(await screen.findByRole('button', { name: 'Sign in' }));
    expect((await screen.findByTestId('mfa-route')).textContent).toBe(
      '/login/mfa?return_to=%2Fnotifications&methods=passkey%2Ctotp',
    );
    expect(getPendingMfaChallenge()?.ticket).toBe('mfa_tkt_1');
    expect(readLastAuthMethod()).toBe('email_otp');
    cleanup();

    // SIGNUP_REQUIRED
    window.history.replaceState(null, '', '/login/magic#mc_mlk_signup_tok');
    mocks.verifyEmailMagicLink.mockResolvedValueOnce({
      outcome: AuthOutcome.SIGNUP_REQUIRED,
    });
    renderMagicLinkPage('/login/magic?return_to=%2Fnotifications');
    await user.click(await screen.findByRole('button', { name: 'Sign in' }));
    expect((await screen.findByTestId('signup-route')).textContent).toBe('/signup/complete?return_to=%2Fnotifications');
    cleanup();

    // INVITE_REQUIRED
    window.history.replaceState(null, '', '/login/magic#mc_mlk_inv_tok');
    mocks.verifyEmailMagicLink.mockResolvedValueOnce({
      outcome: AuthOutcome.INVITE_REQUIRED,
    });
    renderMagicLinkPage('/login/magic');
    await user.click(await screen.findByRole('button', { name: 'Sign in' }));
    expect((await screen.findByTestId('login-route')).textContent).toBe('/login?outcome=INVITE_REQUIRED');
    cleanup();

    // Non-core outcome redirects via AuthOutcome[outcome] name without hardcoding host outcomes in OSS.
    const nonCoreOutcome = AuthOutcome.WAITLIST_REQUIRED;
    window.history.replaceState(null, '', '/login/magic#mc_mlk_other_tok');
    mocks.verifyEmailMagicLink.mockResolvedValueOnce({
      outcome: nonCoreOutcome,
    });
    renderMagicLinkPage('/login/magic');
    await user.click(await screen.findByRole('button', { name: 'Sign in' }));
    expect((await screen.findByTestId('login-route')).textContent).toBe(
      `/login?outcome=${AuthOutcome[nonCoreOutcome]}`,
    );
  });

  it('shows invalid-link state when fragment is missing or token is expired and allows retry on transient errors', async () => {
    const user = userEvent.setup();
    const en = getMessages('en-US');

    // Missing hash token -> warning banner + Back to sign in.
    renderMagicLinkPage('/login/magic');
    expect(await screen.findByText(en.auth_magicLinkInvalid())).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Sign in' })).toBeNull();
    await user.click(screen.getByRole('button', { name: 'Back to sign in' }));
    expect((await screen.findByTestId('login-route')).textContent).toBe('/login');
    cleanup();

    // Transient failure stays retryable, then expired code transitions to terminal invalid state.
    window.history.replaceState(null, '', '/login/magic#mc_mlk_retry_tok');
    mocks.verifyEmailMagicLink
      .mockRejectedValueOnce(makeApiError({ code: 'internal_error', kind: 'internal', status: 500 }))
      .mockRejectedValueOnce(makeApiError({ code: 'iam.otp_invalid', kind: 'unauthenticated', status: 401 }));

    renderMagicLinkPage('/login/magic');
    await user.click(await screen.findByRole('button', { name: 'Sign in' }));
    expect(await screen.findByText(en.error_kind_internal())).toBeTruthy();

    await user.click(screen.getByRole('button', { name: 'Sign in' }));
    expect(await screen.findByText(en.error_code_iam_otp_invalid())).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Sign in' })).toBeNull();
  });

  it('navigates smoothly when another tab broadcasts session start and GetMe confirms live session', async () => {
    window.history.replaceState(null, '', '/login/magic#mc_mlk_sync_tok');
    mocks.getMe.mockResolvedValueOnce({ user: { id: 'usr_tab_2', email: 'sync@example.com' } });

    renderMagicLinkPage('/login/magic?return_to=%2Fnotifications');
    expect(await screen.findByRole('button', { name: 'Sign in' })).toBeTruthy();

    act(() => {
      window.dispatchEvent(
        new StorageEvent('storage', {
          key: PORTAL_LOGIN_STORAGE_KEY,
          newValue: JSON.stringify({
            type: 'session_started',
            eventId: 'evt-magic-sync-1',
            senderId: 'other-tab',
            userId: 'usr_tab_2',
            at: Date.now(),
          }),
        }),
      );
    });

    expect((await screen.findByTestId('notifications-route')).textContent).toBe('/notifications');
    expect(mocks.getMe).toHaveBeenCalledTimes(1);
  });

  it('recovers from dead tenant invitation via Continue without invitation and strips dirty invite return_to', async () => {
    const user = userEvent.setup();
    const en = getMessages('en-US');

    // Case 1: query-provided dead invite token can be dismissed in place and retried cleanly without an invitation.
    window.history.replaceState(
      null,
      '',
      '/login/magic?invite_token=tinv_dead&return_to=%2Fteams%2Finvites%2Ftinv_dead#mc_mlk_inv_recover',
    );
    mocks.verifyEmailMagicLink
      .mockRejectedValueOnce(makeApiError({ code: 'iam.tenant_invitation_not_found', kind: 'not_found', status: 404 }))
      .mockResolvedValueOnce({
        outcome: AuthOutcome.AUTHENTICATED,
        activeTenantId: 'tnt_clean',
        user: { id: 'usr_clean', locale: 'en-US' },
      });

    const first = renderMagicLinkPage('/login/magic?invite_token=tinv_dead&return_to=%2Fteams%2Finvites%2Ftinv_dead');
    await user.click(await screen.findByRole('button', { name: 'Sign in' }));

    expect(await screen.findByText(en.auth_tenantInviteUnavailableNotice())).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Sign in' })).toBeNull();

    await user.click(screen.getByRole('button', { name: 'Continue without invitation' }));
    await waitFor(() => {
      expect(first.router.state.location.href).toBe('/login/magic');
    });

    await user.click(await screen.findByRole('button', { name: 'Sign in' }));
    await waitFor(() => {
      expect(mocks.verifyEmailMagicLink).toHaveBeenLastCalledWith({
        magicToken: 'mc_mlk_inv_recover',
        tenantInvitationToken: '',
        signupInviteCode: '',
        userDisplayName: '',
        tenantDisplayName: '',
      });
    });
    expect((await screen.findByTestId('home-route')).textContent).toBe('/');
    cleanup();

    // Case 2: server-bound dead invite (no invite_token query param) navigates straight to clean /login.
    window.history.replaceState(null, '', '/login/magic?return_to=%2Fteams%2Finvites%2Ftinv_srv#mc_mlk_srv_dead');
    mocks.verifyEmailMagicLink.mockRejectedValueOnce(
      makeApiError({ code: 'iam.tenant_invitation_not_found', kind: 'not_found', status: 404 }),
    );
    renderMagicLinkPage('/login/magic?return_to=%2Fteams%2Finvites%2Ftinv_srv');
    await user.click(await screen.findByRole('button', { name: 'Sign in' }));
    expect(await screen.findByText(en.auth_tenantInviteUnavailableNotice())).toBeTruthy();

    await user.click(screen.getByRole('button', { name: 'Continue without invitation' }));
    expect((await screen.findByTestId('login-route')).textContent).toBe('/login');
  });
});
