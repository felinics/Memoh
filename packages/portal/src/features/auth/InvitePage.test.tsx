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
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { toast } from 'sonner';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { TENANT_INVITATION_NOT_FOUND_CODE } from '#shared/api/errors';
import { getMessages, setActiveLocale } from '#shared/i18n';
import { InvitePage } from './InvitePage';

const mocks = vi.hoisted(() => ({
  getMe: vi.fn<() => Promise<unknown>>(),
  getSiteMeta: vi.fn<() => Promise<unknown>>(),
  logout: vi.fn<() => Promise<unknown>>(),
  inspectTenantInvitation: vi.fn<(req: unknown) => Promise<unknown>>(),
  acceptTenantInvitation: vi.fn<(req: unknown) => Promise<unknown>>(),
  declineTenantInvitation: vi.fn<(req: unknown) => Promise<unknown>>(),
}));

vi.mock('#shared/api/clients', () => ({
  accountClient: { getMe: mocks.getMe },
  authClient: { logout: mocks.logout },
  siteClient: { getSiteMeta: mocks.getSiteMeta },
  tenantClient: {
    inspectTenantInvitation: mocks.inspectTenantInvitation,
    acceptTenantInvitation: mocks.acceptTenantInvitation,
    declineTenantInvitation: mocks.declineTenantInvitation,
  },
}));

function apiError(overrides: Partial<ConstructorParameters<typeof MemohApiError>[0]>): MemohApiError {
  return new MemohApiError({
    kind: 'internal',
    code: 'internal_error',
    status: 500,
    message: 'Unexpected failure',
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

const unauthenticated = () =>
  apiError({ kind: 'unauthenticated', code: 'auth.unauthenticated', status: 401, message: 'Session expired' });

function LoginEcho() {
  const location = useLocation();
  return <div data-testid="login-route">{`${location.pathname}${location.searchStr}`}</div>;
}

function renderInvitePage() {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
  const rootRoute = createRootRoute({ component: () => <Outlet /> });
  const inviteRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/teams/invites/$token',
    component: InvitePage,
  });
  const loginRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/login',
    component: LoginEcho,
  });
  const homeRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/',
    component: () => <div data-testid="home-route">Home</div>,
  });
  const router = createRouter({
    routeTree: rootRoute.addChildren([inviteRoute, loginRoute, homeRoute]),
    history: createMemoryHistory({ initialEntries: ['/teams/invites/tok_123'] }),
  });

  const rendered = render(
    <QueryClientProvider client={qc}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  );
  return { ...rendered, router };
}

describe('InvitePage session resolution', () => {
  beforeEach(() => {
    setActiveLocale('en-US');
    vi.clearAllMocks();
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'oss',
      cellId: 'local',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US'],
      capabilities: { tenancyMode: TenancyMode.MULTI, authMethods: ['password'] },
    });
    mocks.logout.mockResolvedValue({});
    mocks.inspectTenantInvitation.mockResolvedValue({
      tenantName: 'Acme Corp',
      tenantSlug: 'acme',
      role: 'MEMBER',
      status: 'PENDING',
      maskedEmail: 'a***@example.com',
    });
  });

  afterEach(() => {
    cleanup();
  });

  it('shows the sign-in prompt only when the profile request is rejected with 401', async () => {
    mocks.getMe.mockRejectedValueOnce(unauthenticated());

    renderInvitePage();

    expect(await screen.findByRole('button', { name: 'Sign in' })).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Retry' })).toBeNull();
  });

  it('offers a retry instead of a sign-in prompt when the profile request fails transiently', async () => {
    mocks.getMe
      .mockRejectedValueOnce(apiError({ kind: 'network', code: 'client.network_error', status: 0, retryable: true }))
      .mockResolvedValueOnce({ user: { id: 'usr_1', email: 'alice@example.com' } });

    renderInvitePage();

    const retry = await screen.findByRole('button', { name: 'Retry' });
    expect(screen.queryByRole('button', { name: 'Sign in' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Accept invitation' })).toBeNull();

    fireEvent.click(retry);
    expect(await screen.findByRole('button', { name: 'Accept invitation' })).toBeTruthy();
    expect(mocks.getMe).toHaveBeenCalledTimes(2);
  });

  it('swaps the actions for the sign-in prompt without a toast when accepting hits an expired session', async () => {
    const toastErrorSpy = vi.spyOn(toast, 'error').mockImplementation(() => 'toast-id');
    try {
      mocks.getMe
        .mockResolvedValueOnce({ user: { id: 'usr_1', email: 'alice@example.com' } })
        .mockRejectedValueOnce(unauthenticated());
      mocks.acceptTenantInvitation.mockRejectedValueOnce(unauthenticated());

      renderInvitePage();

      fireEvent.click(await screen.findByRole('button', { name: 'Accept invitation' }));

      expect(await screen.findByRole('button', { name: 'Sign in' })).toBeTruthy();
      expect(screen.queryByRole('button', { name: 'Accept invitation' })).toBeNull();
      await waitFor(() => {
        expect(mocks.getMe).toHaveBeenCalledTimes(2);
      });
      expect(toastErrorSpy).not.toHaveBeenCalled();
    } finally {
      toastErrorSpy.mockRestore();
    }
  });

  it('keeps a localized toast for non-session accept failures', async () => {
    const toastErrorSpy = vi.spyOn(toast, 'error').mockImplementation(() => 'toast-id');
    try {
      mocks.getMe.mockResolvedValue({ user: { id: 'usr_1', email: 'alice@example.com' } });
      mocks.acceptTenantInvitation.mockRejectedValueOnce(apiError({}));

      renderInvitePage();

      fireEvent.click(await screen.findByRole('button', { name: 'Accept invitation' }));

      await waitFor(() => {
        expect(toastErrorSpy).toHaveBeenCalledTimes(1);
      });
      expect(screen.getByRole('button', { name: 'Accept invitation' })).toBeTruthy();
    } finally {
      toastErrorSpy.mockRestore();
    }
  });

  it('runs confirmed logout and navigates to /login with return_to when switching accounts while signed in', async () => {
    mocks.getMe.mockResolvedValue({ user: { id: 'usr_1', email: 'alice@example.com' } });

    renderInvitePage();

    const switchBtn = await screen.findByRole('button', { name: 'Sign in with another account' });
    fireEvent.click(switchBtn);

    const loginRoute = await screen.findByTestId('login-route');
    expect(mocks.logout).toHaveBeenCalledTimes(1);
    expect(loginRoute.textContent).toBe('/login?return_to=%2Fteams%2Finvites%2Ftok_123&invite_token=tok_123');
  });

  it('keeps the user on InvitePage and toasts a retryable error if switching accounts fails with 5xx', async () => {
    const toastErrorSpy = vi.spyOn(toast, 'error').mockImplementation(() => 'toast-id');
    try {
      mocks.getMe.mockResolvedValue({ user: { id: 'usr_1', email: 'alice@example.com' } });
      mocks.logout.mockRejectedValueOnce(apiError({ status: 500, requestId: 'req_inv_logout' }));

      renderInvitePage();

      fireEvent.click(await screen.findByRole('button', { name: 'Sign in with another account' }));

      await waitFor(() => {
        expect(toastErrorSpy).toHaveBeenCalledTimes(1);
      });
      expect(toastErrorSpy.mock.calls[0]?.[0]).toContain('You may still be signed in. Try signing out again.');
      expect(screen.queryByTestId('login-route')).toBeNull();
      expect(screen.getByRole('button', { name: 'Sign in with another account' })).toBeTruthy();
    } finally {
      toastErrorSpy.mockRestore();
    }
  });

  it('blocks non-pending invitations from entering /login with a stale invite_token', async () => {
    mocks.inspectTenantInvitation.mockResolvedValue({
      tenantName: 'Acme Corp',
      tenantSlug: 'acme',
      role: 'MEMBER',
      status: 'EXPIRED',
      maskedEmail: 'a***@example.com',
    });
    mocks.getMe.mockRejectedValueOnce(unauthenticated());

    renderInvitePage();

    expect(await screen.findByText(getMessages('en-US').auth_inviteExpiredNotice())).toBeTruthy();
    expect(screen.getByText('Acme Corp')).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Accept invitation' })).toBeNull();

    fireEvent.click(screen.getByRole('button', { name: 'Sign in' }));
    const loginRoute = await screen.findByTestId('login-route');
    expect(loginRoute.textContent).toBe('/login');
  });

  it('shows accepted status and routes signed-in users home without accept or decline buttons', async () => {
    mocks.inspectTenantInvitation.mockResolvedValue({
      tenantName: 'Acme Corp',
      tenantSlug: 'acme',
      role: 'MEMBER',
      status: 'ACCEPTED',
      maskedEmail: 'a***@example.com',
    });
    mocks.getMe.mockResolvedValue({ user: { id: 'usr_1', email: 'alice@example.com' } });

    renderInvitePage();

    expect(await screen.findByText(getMessages('en-US').auth_inviteAlreadyAccepted())).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Accept invitation' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Decline' })).toBeNull();

    fireEvent.click(screen.getByRole('button', { name: 'Go to home' }));
    expect(await screen.findByTestId('home-route')).toBeTruthy();
  });

  it('offers Retry instead of Sign in when GetMe fails transiently on a non-pending invitation', async () => {
    mocks.inspectTenantInvitation.mockResolvedValue({
      tenantName: 'Acme Corp',
      tenantSlug: 'acme',
      role: 'MEMBER',
      status: 'EXPIRED',
      maskedEmail: 'a***@example.com',
    });
    mocks.getMe
      .mockRejectedValueOnce(apiError({ kind: 'network', code: 'client.network_error', status: 0, retryable: true }))
      .mockResolvedValueOnce({ user: { id: 'usr_1', email: 'alice@example.com' } });

    renderInvitePage();

    const retry = await screen.findByRole('button', { name: 'Retry' });
    expect(screen.queryByRole('button', { name: 'Sign in' })).toBeNull();

    fireEvent.click(retry);
    expect(await screen.findByRole('button', { name: 'Go to home' })).toBeTruthy();
    expect(mocks.getMe).toHaveBeenCalledTimes(2);
  });

  it('renders an inline account-mismatch notice and refreshes preview when accepting returns iam.tenant_invitation_not_found', async () => {
    const toastErrorSpy = vi.spyOn(toast, 'error').mockImplementation(() => 'toast-id');
    try {
      mocks.getMe.mockResolvedValue({ user: { id: 'usr_1', email: 'wrong@example.com' } });
      mocks.acceptTenantInvitation.mockRejectedValueOnce(
        apiError({
          kind: 'not_found',
          code: TENANT_INVITATION_NOT_FOUND_CODE,
          status: 404,
          message: 'tenant invitation not found or no longer eligible',
        }),
      );

      const { router } = renderInvitePage();

      fireEvent.click(await screen.findByRole('button', { name: 'Accept invitation' }));

      const alert = await screen.findByRole('alert');
      expect(alert.textContent).toBe(getMessages('en-US').auth_inviteAccountMismatchNotice());
      expect(toastErrorSpy).not.toHaveBeenCalled();
      expect(screen.getByRole('button', { name: 'Sign in with another account' })).toBeTruthy();
      await waitFor(() => {
        expect(mocks.inspectTenantInvitation).toHaveBeenCalledTimes(2);
      });

      // Navigating to another invitation token clears the previous mismatch banner.
      await router.navigate({ to: '/teams/invites/$token', params: { token: 'tok_other' } });
      await waitFor(() => {
        expect(screen.queryByRole('alert')).toBeNull();
      });
    } finally {
      toastErrorSpy.mockRestore();
    }
  });
});
