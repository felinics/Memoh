import { MemohApiError, TenancyMode } from '@memoh/api-sdk';
import { UiLabelsProvider } from '@memoh/ui';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import {
  Outlet,
  RouterProvider,
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
} from '@tanstack/react-router';
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import type { ReactNode } from 'react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { portalQueryKeys } from '#shared/api/queryKeys';
import {
  PENDING_OAUTH_METHOD_STORAGE_KEY,
  readLastAuthMethod,
  recordLastAuthMethod,
  setPendingOAuthMethod,
} from '#shared/auth/lastAuthMethod';
import { getMessages, setActiveLocale } from '#shared/i18n';
import { AccountSection } from './AccountSection';
import { DangerZoneCard } from './DangerZoneCard';
import { OAuthConnectionsCard } from './OAuthConnectionsCard';
import { PasswordCard } from './PasswordCard';
import { SessionsCard } from './SessionsCard';

const mocks = vi.hoisted(() => ({
  getMe: vi.fn<() => Promise<unknown>>(),
  getSiteMeta: vi.fn<() => Promise<unknown>>(),
  getMFAStatus: vi.fn<() => Promise<unknown>>(),
  getPendingEmailChange: vi.fn<() => Promise<unknown>>(),
  listPasskeys: vi.fn<() => Promise<unknown>>(),
  listOAuthIdentities: vi.fn<() => Promise<unknown>>(),
  beginOAuthLink: vi.fn<(req: unknown) => Promise<unknown>>(),
  unlinkOAuthIdentity: vi.fn<(req: unknown) => Promise<unknown>>(),
  listSessions: vi.fn<(req: unknown) => Promise<unknown>>(),
  revokeSession: vi.fn<(req: unknown) => Promise<unknown>>(),
  revokeOtherSessions: vi.fn<() => Promise<unknown>>(),
  changePassword: vi.fn<(req: unknown) => Promise<unknown>>(),
  deleteMyAccount: vi.fn<() => Promise<unknown>>(),
  listPersonalAccessTokens: vi.fn<() => Promise<unknown>>(),
  toastError: vi.fn<(msg: string, opts?: unknown) => void>(),
  toastSuccess: vi.fn<(msg: string, opts?: unknown) => void>(),
}));

vi.mock('sonner', () => ({
  toast: {
    error: mocks.toastError,
    success: mocks.toastSuccess,
  },
}));

vi.mock('#shared/api/clients', () => ({
  accountClient: {
    getMe: mocks.getMe,
    getMFAStatus: mocks.getMFAStatus,
    getPendingEmailChange: mocks.getPendingEmailChange,
    listPasskeys: mocks.listPasskeys,
    listOAuthIdentities: mocks.listOAuthIdentities,
    beginOAuthLink: mocks.beginOAuthLink,
    unlinkOAuthIdentity: mocks.unlinkOAuthIdentity,
    listSessions: mocks.listSessions,
    revokeSession: mocks.revokeSession,
    revokeOtherSessions: mocks.revokeOtherSessions,
    changePassword: mocks.changePassword,
    deleteMyAccount: mocks.deleteMyAccount,
  },
  siteClient: {
    getSiteMeta: mocks.getSiteMeta,
  },
  credentialClient: {
    listPersonalAccessTokens: mocks.listPersonalAccessTokens,
  },
}));

function makeApiError(
  code: string,
  status = 412,
  kind: 'failed_precondition' | 'unauthenticated' | 'internal' = 'failed_precondition',
) {
  return new MemohApiError({
    code,
    kind,
    status,
    message: 'RAW_BACKEND_MESSAGE',
    retryable: false,
    retryAfterMs: null,
    requestId: null,
    traceId: null,
    fieldViolations: [],
    metadata: {},
    cause: undefined,
  });
}

function renderWithQuery(ui: ReactNode, queryClient?: QueryClient) {
  const qc =
    queryClient ??
    new QueryClient({
      defaultOptions: { queries: { retry: false } },
    });
  return {
    qc,
    ...render(
      <QueryClientProvider client={qc}>
        <UiLabelsProvider labels={{ close: 'Close', copy: 'Copy', copied: 'Copied' }}>{ui}</UiLabelsProvider>
      </QueryClientProvider>,
    ),
  };
}

function renderAccountRoute(initialUrl: string, queryClient?: QueryClient) {
  const qc =
    queryClient ??
    new QueryClient({
      defaultOptions: { queries: { retry: false } },
    });
  const rootRoute = createRootRoute({ component: () => <Outlet /> });
  const accountRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/settings/account',
    component: AccountSection,
  });
  const loginRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/login',
    component: () => <div data-testid="login-route">login</div>,
  });
  const router = createRouter({
    routeTree: rootRoute.addChildren([accountRoute, loginRoute]),
    history: createMemoryHistory({ initialEntries: [initialUrl] }),
  });

  const rendered = render(
    <QueryClientProvider client={qc}>
      <UiLabelsProvider labels={{ close: 'Close', copy: 'Copy', copied: 'Copied' }}>
        <RouterProvider router={router} />
      </UiLabelsProvider>
    </QueryClientProvider>,
  );

  return { qc, router, ...rendered };
}

describe('Account settings resilience and UX edge cases', () => {
  beforeEach(() => {
    window.localStorage.clear();
    setActiveLocale('en-US');
    vi.clearAllMocks();
    mocks.getMe.mockResolvedValue({
      user: { id: 'usr_1', email: 'alice@example.com', displayName: 'Alice', locale: 'en-US' },
    });
    mocks.getSiteMeta.mockResolvedValue({
      capabilities: {
        tenancyMode: TenancyMode.SINGLE,
        authMethods: ['password', 'oauth_google', 'oauth_github'],
        oauthProviderDisplayNames: { github: 'GitHub' },
        features: ['iam.email_change'],
      },
    });
    mocks.getMFAStatus.mockResolvedValue({
      hasPassword: true,
      totpEnabled: false,
      passkeyCount: 0,
      recoveryCodesRemaining: 0,
    });
    mocks.getPendingEmailChange.mockResolvedValue({ pending: null });
    mocks.listPasskeys.mockResolvedValue({ items: [] });
    mocks.listOAuthIdentities.mockResolvedValue({ items: [] });
    mocks.listSessions.mockResolvedValue({ items: [], nextPageToken: '', prevPageToken: '' });
    mocks.listPersonalAccessTokens.mockResolvedValue({ items: [], nextPageToken: '', prevPageToken: '' });
  });

  afterEach(() => {
    cleanup();
  });

  it('shows Sign out other sessions on a 1-item paginated page and resets pageToken after revoking that sole item', async () => {
    const user = userEvent.setup();
    mocks.listSessions.mockImplementation((req) => {
      const token = (req as { readonly pageToken?: string }).pageToken ?? '';
      if (token === 'page_2') {
        return Promise.resolve({
          items: [
            {
              id: 'sess_21',
              userAgentSummary: 'Mozilla/5.0 (X11; Linux x86_64) Firefox/135.0',
              ipMasked: '10.0.0.21',
              isCurrent: false,
            },
          ],
          nextPageToken: '',
          prevPageToken: 'page_1',
        });
      }
      return Promise.resolve({
        items: [
          {
            id: 'sess_current',
            userAgentSummary: 'Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) Chrome/134.0',
            ipMasked: '10.0.0.1',
            lastSeenAt: { seconds: 1_766_100_000n, nanos: 0 },
            isCurrent: true,
          },
        ],
        nextPageToken: 'page_2',
        prevPageToken: '',
      });
    });
    mocks.revokeSession.mockResolvedValueOnce({});

    renderWithQuery(<SessionsCard />);

    // Page 1 has only the current session, yet nextPageToken indicates other sessions exist.
    expect(await screen.findByText('Chrome, macOS')).toBeTruthy();
    const currentDescription = screen.getByText(/^10\.0\.0\.1, /);
    expect(currentDescription.textContent).not.toContain('·');
    expect(screen.getByRole('button', { name: 'Sign out other sessions' })).toBeTruthy();

    // Navigate to page 2, which has a single non-current session.
    await user.click(screen.getByRole('button', { name: 'Next' }));
    expect(await screen.findByText('Firefox, Linux')).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Sign out other sessions' })).toBeTruthy();

    // Revoking the sole session on page 2 resets pageToken back to '' instead of staying on an empty page_2.
    await user.click(screen.getByRole('button', { name: 'Revoke' }));
    const confirmDialog = await screen.findByRole('alertdialog');
    await user.click(within(confirmDialog).getByRole('button', { name: 'Revoke' }));

    await waitFor(() => {
      expect(mocks.revokeSession).toHaveBeenCalledWith({ sessionId: 'sess_21' });
    });
    await waitFor(() => {
      const lastCall = mocks.listSessions.mock.calls.at(-1)?.[0] as { readonly pageToken?: string } | undefined;
      expect(lastCall?.pageToken).toBe('');
    });
  });

  it('shows Current password helper text, switches button copy for Set vs Update password, and binds invalid_credentials inline', async () => {
    const user = userEvent.setup();
    const en = getMessages('en-US');

    const { rerender } = renderWithQuery(<PasswordCard hasPassword={false} />);
    expect(screen.queryByLabelText('Current password')).toBeNull();
    expect(screen.getByRole('button', { name: en.account_setPassword() })).toBeTruthy();

    rerender(
      <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
        <UiLabelsProvider labels={{ close: 'Close', copy: 'Copy', copied: 'Copied' }}>
          <PasswordCard hasPassword />
        </UiLabelsProvider>
      </QueryClientProvider>,
    );
    expect(screen.getByText(en.account_currentPasswordHint())).toBeTruthy();
    expect(screen.getByRole('button', { name: en.account_updatePassword() })).toBeTruthy();

    mocks.changePassword.mockRejectedValueOnce(makeApiError('iam.invalid_credentials', 401, 'unauthenticated'));
    await user.type(screen.getByLabelText('Current password'), 'wrong-pass');
    await user.type(screen.getByLabelText('New password'), 'new-strong-pass-123');
    await user.click(screen.getByRole('button', { name: en.account_updatePassword() }));

    expect(await screen.findByText(en.account_currentPasswordIncorrect())).toBeTruthy();
    expect(mocks.toastError).not.toHaveBeenCalled();
  });

  it('surfaces localized OAuth link errors and linked-success toasts from URL params and scrubs the query string', async () => {
    const en = getMessages('en-US');
    const { router } = renderAccountRoute('/settings/account?error=iam.oauth_already_linked');

    await waitFor(() => {
      expect(mocks.toastError).toHaveBeenCalledWith(
        en.error_code_iam_oauth_already_linked(),
        expect.objectContaining({ id: 'oauth-link-result' }),
      );
    });
    await waitFor(() => {
      expect(router.state.location.searchStr).toBe('');
    });

    cleanup();
    vi.clearAllMocks();
    mocks.getMe.mockResolvedValue({
      user: { id: 'usr_1', email: 'alice@example.com', displayName: 'Alice', locale: 'en-US' },
    });
    mocks.getSiteMeta.mockResolvedValue({
      capabilities: {
        tenancyMode: TenancyMode.SINGLE,
        authMethods: ['password', 'oauth_github'],
        oauthProviderDisplayNames: { github: 'GitHub' },
        features: ['iam.email_change'],
      },
    });
    mocks.getMFAStatus.mockResolvedValue({
      hasPassword: true,
      totpEnabled: false,
      passkeyCount: 0,
      recoveryCodesRemaining: 0,
    });
    mocks.getPendingEmailChange.mockResolvedValue({ pending: null });
    mocks.listOAuthIdentities.mockResolvedValue({ items: [] });

    const { router: successRouter } = renderAccountRoute('/settings/account?oauth_linked=github');
    await waitFor(() => {
      expect(mocks.toastSuccess).toHaveBeenCalledWith(
        en.account_oauthLinked({ provider: 'GitHub' }),
        expect.objectContaining({ id: 'oauth-link-result' }),
      );
    });
    await waitFor(() => {
      expect(successRouter.state.location.searchStr).toBe('');
    });

    // Unknown/unconfigured oauth_linked values must be scrubbed silently without spoofing a toast.
    cleanup();
    mocks.toastSuccess.mockClear();
    mocks.toastError.mockClear();
    const { router: spoofRouter } = renderAccountRoute('/settings/account?oauth_linked=unconfigured-spoof-provider');
    await waitFor(() => {
      expect(spoofRouter.state.location.searchStr).toBe('');
    });
    expect(mocks.toastSuccess).not.toHaveBeenCalled();
    expect(mocks.toastError).not.toHaveBeenCalled();
  });

  it('clears OAuth pendingAction on bfcache pageshow and closes destructive dialogs on non-retryable preconditions', async () => {
    const user = userEvent.setup();
    mocks.listOAuthIdentities.mockResolvedValue({
      items: [{ id: 'id_google', provider: 'google', providerEmail: 'alice@gmail.com' }],
    });
    mocks.beginOAuthLink.mockResolvedValueOnce({ authorizeUrl: '' });
    // Keep Connect pending via an unresolved promise, then simulate bfcache pageshow restore.
    let resolveLink!: (val: unknown) => void;
    mocks.beginOAuthLink.mockReset();
    mocks.beginOAuthLink.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolveLink = resolve;
        }),
    );

    renderWithQuery(<OAuthConnectionsCard />);
    const connectBtn = await screen.findByRole<HTMLButtonElement>('button', { name: 'Connect' });
    await user.click(connectBtn);
    await waitFor(() => {
      expect(connectBtn.getAttribute('data-loading')).toBe('true');
    });

    // Simulate returning from IdP via browser back-forward cache.
    const pageShow = new Event('pageshow') as PageTransitionEvent;
    Object.defineProperty(pageShow, 'persisted', { value: true });
    fireEvent(window, pageShow);

    await waitFor(() => {
      expect(connectBtn.getAttribute('data-loading')).toBeNull();
    });
    resolveLink({ authorizeUrl: '' });

    // Unlink anti-lockout closes the confirmation AlertDialog.
    mocks.unlinkOAuthIdentity.mockRejectedValueOnce(makeApiError('iam.anti_lockout'));
    await user.click(screen.getByRole('button', { name: 'Unlink' }));
    const unlinkDialog = await screen.findByRole('alertdialog');
    await user.click(within(unlinkDialog).getByRole('button', { name: 'Unlink' }));
    await waitFor(() => {
      expect(screen.queryByRole('alertdialog')).toBeNull();
    });

    // DangerZoneCard sole-owner precondition closes the confirmation AlertDialog.
    cleanup();
    mocks.deleteMyAccount.mockRejectedValueOnce(makeApiError('iam.sole_owner_must_transfer_or_delete_tenant'));
    const rootRoute = createRootRoute({ component: () => <Outlet /> });
    const accountRoute = createRoute({
      getParentRoute: () => rootRoute,
      path: '/settings/account',
      component: DangerZoneCard,
    });
    const loginRoute = createRoute({
      getParentRoute: () => rootRoute,
      path: '/login',
      component: () => <div />,
    });
    const router = createRouter({
      routeTree: rootRoute.addChildren([accountRoute, loginRoute]),
      history: createMemoryHistory({ initialEntries: ['/settings/account'] }),
    });
    renderWithQuery(<RouterProvider router={router} />);

    await user.click(await screen.findByRole('button', { name: 'Delete account' }));
    const deleteDialog = await screen.findByRole('alertdialog');
    await user.click(within(deleteDialog).getByRole('button', { name: 'Delete account' }));
    await waitFor(() => {
      expect(screen.queryByRole('alertdialog')).toBeNull();
    });
  });

  it('preserves loaded ProfileCard and PasswordCard UI with InlineRefreshErrorBanner on background refetch error', async () => {
    const user = userEvent.setup();
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    renderAccountRoute('/settings/account', qc);

    // Wait for initial Profile load.
    const displayNameInput = await screen.findByLabelText<HTMLInputElement>('Display name');
    expect(displayNameInput.value).toBe('Alice');

    // Trigger a failing background refetch of meQuery; ProfileCard stays visible with refresh banner.
    mocks.getMe.mockRejectedValueOnce(makeApiError('internal_error', 500, 'internal'));
    await qc.invalidateQueries({ queryKey: portalQueryKeys.me });
    expect(await screen.findByRole('button', { name: 'Retry' })).toBeTruthy();
    expect(screen.getByLabelText<HTMLInputElement>('Display name').value).toBe('Alice');

    // Switch to Security tab: PasswordCard loads, then survives a failing background mfaQuery refetch.
    await user.click(screen.getByRole('tab', { name: 'Security' }));
    expect(await screen.findByLabelText('Current password')).toBeTruthy();

    mocks.getMFAStatus.mockRejectedValueOnce(makeApiError('internal_error', 500, 'internal'));
    await qc.invalidateQueries({ queryKey: portalQueryKeys.mfaStatus });
    expect(await screen.findAllByRole('button', { name: 'Retry' })).not.toHaveLength(0);
    expect(screen.getByLabelText('Current password')).toBeTruthy();
  });

  it('clears persisted last-used auth method and pending OAuth marker when DangerZoneCard deletes the account', async () => {
    const user = userEvent.setup();
    recordLastAuthMethod('oauth_google');
    setPendingOAuthMethod('github');
    expect(readLastAuthMethod()).toBe('oauth_google');
    expect(window.sessionStorage.getItem(PENDING_OAUTH_METHOD_STORAGE_KEY)).toBe('oauth_github');
    mocks.deleteMyAccount.mockResolvedValueOnce({});

    const rootRoute = createRootRoute({ component: () => <Outlet /> });
    const accountRoute = createRoute({
      getParentRoute: () => rootRoute,
      path: '/settings/account',
      component: DangerZoneCard,
    });
    const loginRoute = createRoute({
      getParentRoute: () => rootRoute,
      path: '/login',
      component: () => <div data-testid="login-route">login</div>,
    });
    const router = createRouter({
      routeTree: rootRoute.addChildren([accountRoute, loginRoute]),
      history: createMemoryHistory({ initialEntries: ['/settings/account'] }),
    });
    renderWithQuery(<RouterProvider router={router} />);

    await user.click(await screen.findByRole('button', { name: 'Delete account' }));
    const deleteDialog = await screen.findByRole('alertdialog');
    await user.click(within(deleteDialog).getByRole('button', { name: 'Delete account' }));

    expect(await screen.findByTestId('login-route')).toBeTruthy();
    expect(readLastAuthMethod()).toBeNull();
    expect(window.sessionStorage.getItem(PENDING_OAUTH_METHOD_STORAGE_KEY)).toBeNull();
  });
});
