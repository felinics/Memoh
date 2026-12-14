import { TenancyMode } from '@memoh/api-sdk';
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
import { cleanup, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { setActiveLocale } from '#shared/i18n';
import { InvitePage } from '#features/auth/InvitePage';
import { AccountSection } from './AccountSection';
import { EmailChangeCard } from './EmailChangeCard';
import { MfaPasskeyCard } from './MfaPasskeyCard';
import { OAuthConnectionsCard } from './OAuthConnectionsCard';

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
  listPersonalAccessTokens: vi.fn<(req: unknown) => Promise<unknown>>(),
  inspectTeamInvitation: vi.fn<(req: unknown) => Promise<unknown>>(),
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
  },
  siteClient: {
    getSiteMeta: mocks.getSiteMeta,
  },
  credentialClient: {
    listPersonalAccessTokens: mocks.listPersonalAccessTokens,
  },
  teamClient: {
    inspectTeamInvitation: mocks.inspectTeamInvitation,
  },
}));

function wrap(ui: React.ReactNode) {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  return render(
    <QueryClientProvider client={qc}>
      <UiLabelsProvider labels={{ close: 'Close', copy: 'Copy', copied: 'Copied' }}>{ui}</UiLabelsProvider>
    </QueryClientProvider>,
  );
}

describe('Account and InvitePage loading states', () => {
  beforeEach(() => {
    window.localStorage.clear();
    setActiveLocale('en-US');
    vi.clearAllMocks();
    mocks.getSiteMeta.mockResolvedValue({
      capabilities: {
        tenancyMode: TenancyMode.SINGLE,
        authMethods: ['password', 'oauth_google', 'oauth_github'],
        features: ['iam.email_change'],
      },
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

  it('shows ProfileCard and PasswordCard skeletons across Account tabs while meQuery and mfaQuery are pending', async () => {
    const user = userEvent.setup();
    let resolveMe!: (val: unknown) => void;
    let resolveMfa!: (val: unknown) => void;
    mocks.getMe.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolveMe = resolve;
        }),
    );
    mocks.getMFAStatus.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolveMfa = resolve;
        }),
    );

    wrap(<AccountSection />);

    // ProfileCard must not show unhydrated Save button while meQuery is pending.
    expect(screen.queryByRole('button', { name: 'Save' })).toBeNull();
    resolveMe({ user: { id: 'usr_1', email: 'alice@example.com', displayName: 'Alice', locale: 'en-US' } });
    expect(await screen.findByRole('button', { name: 'Save' })).toBeTruthy();

    // Switch to Security tab while mfaQuery is still pending: PasswordCard must not render hasPassword=false.
    await user.click(screen.getByRole('tab', { name: 'Security' }));
    expect(screen.queryByRole('button', { name: 'Update password' })).toBeNull();

    resolveMfa({ hasPassword: true, totpEnabled: false, recoveryCodesRemaining: 0 });

    const currentPasswordInput = await screen.findByLabelText('Current password');
    expect(currentPasswordInput).toBeTruthy();
    expect(currentPasswordInput.closest('[data-sentry-block]')).toBeTruthy();

    // Switch to Tokens tab and verify PersonalTokensCard mounts cleanly.
    await user.click(screen.getByRole('tab', { name: 'Tokens' }));
    expect(await screen.findByText('Personal access tokens')).toBeTruthy();
  });

  it('shows skeleton in EmailChangeCard and MfaPasskeyCard before queries settle', async () => {
    let resolvePendingEmail!: (val: unknown) => void;
    let resolveMfa!: (val: unknown) => void;
    mocks.getPendingEmailChange.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolvePendingEmail = resolve;
        }),
    );
    mocks.getMFAStatus.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolveMfa = resolve;
        }),
    );

    wrap(
      <>
        <EmailChangeCard currentEmail="alice@example.com" />
        <MfaPasskeyCard />
      </>,
    );

    // Neither Begin email change nor Set up TOTP should flash while pending.
    expect(screen.queryByRole('button', { name: 'Change email' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Set up TOTP' })).toBeNull();

    resolvePendingEmail({
      pending: { requestId: 'req_1', newEmail: 'new@example.com', requiresOldEmailConfirm: false },
    });
    resolveMfa({ hasPassword: true, totpEnabled: true, recoveryCodesRemaining: 5 });

    expect(await screen.findByRole('button', { name: 'Verify' })).toBeTruthy();
    expect(await screen.findByRole('button', { name: 'Disable TOTP' })).toBeTruthy();
  });

  it('spins only the clicked OAuth provider button and cross-disables unlink', async () => {
    const user = userEvent.setup();
    mocks.listOAuthIdentities.mockResolvedValue({
      items: [{ id: 'id_apple', provider: 'apple', providerEmail: 'alice@icloud.com' }],
    });

    let resolveLink!: (val: unknown) => void;
    mocks.beginOAuthLink.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolveLink = resolve;
        }),
    );

    wrap(<OAuthConnectionsCard />);

    const connectButtons = await screen.findAllByRole<HTMLButtonElement>('button', { name: 'Connect' });
    const unlinkButton = screen.getByRole<HTMLButtonElement>('button', { name: 'Unlink' });
    expect(connectButtons).toHaveLength(2);
    expect(screen.getByText('Apple')).toBeTruthy();
    expect(screen.getByText('Google')).toBeTruthy();
    expect(screen.getByText('GitHub')).toBeTruthy();
    expect(screen.getAllByText('Not connected')).toHaveLength(2);

    await user.click(connectButtons[0]);

    await waitFor(() => {
      expect(connectButtons[0]?.getAttribute('data-loading')).toBe('true');
      expect(connectButtons[1]?.getAttribute('data-loading')).toBeNull();
      expect(connectButtons[1]?.disabled).toBe(true);
      expect(unlinkButton.disabled).toBe(true);
    });

    resolveLink({ authorizeUrl: '' });
    await waitFor(() => {
      expect(unlinkButton.disabled).toBe(false);
    });

    // Unlink requires explicit AlertDialog confirmation before calling the RPC.
    mocks.unlinkOAuthIdentity.mockResolvedValueOnce({});
    await user.click(unlinkButton);
    expect(mocks.unlinkOAuthIdentity).not.toHaveBeenCalled();
    expect(await screen.findByText('Unlink Apple?')).toBeTruthy();
    const unlinkButtons = screen.getAllByRole('button', { name: 'Unlink' });
    const confirmUnlink = unlinkButtons[unlinkButtons.length - 1];
    expect(confirmUnlink).toBeTruthy();
    if (confirmUnlink) {
      await user.click(confirmUnlink);
    }
    await waitFor(() => {
      expect(mocks.unlinkOAuthIdentity).toHaveBeenCalledWith({ provider: 'apple' });
    });
  });

  it('displays server-configured oauthProviderDisplayNames for linked, linkable, and unlink dialog in OAuthConnectionsCard', async () => {
    const user = userEvent.setup();
    mocks.getSiteMeta.mockResolvedValue({
      capabilities: {
        tenancyMode: TenancyMode.SINGLE,
        authMethods: ['password', 'oauth_oidc', 'oauth_corp_sso'],
        oauthProviderDisplayNames: {
          oidc: 'Authelia',
          corp_sso: 'Acme Corp',
        },
        features: [],
      },
    });
    mocks.listOAuthIdentities.mockResolvedValue({
      items: [{ id: 'id_oidc', provider: 'oidc', providerEmail: 'alice@authelia.local' }],
    });

    wrap(<OAuthConnectionsCard />);

    expect(await screen.findByText('Authelia')).toBeTruthy();
    expect(screen.getByText('Acme Corp')).toBeTruthy();
    expect(screen.getByText('Not connected')).toBeTruthy();

    await user.click(screen.getByRole('button', { name: 'Unlink' }));
    expect(await screen.findByText('Unlink Authelia?')).toBeTruthy();
  });

  it('waits for meQuery on InvitePage so signed-in users never flash the Sign in CTA', async () => {
    mocks.inspectTeamInvitation.mockResolvedValue({
      teamName: 'Acme Corp',
      teamSlug: 'acme',
      role: 'MEMBER',
      status: 'PENDING',
      maskedEmail: 'a***@example.com',
    });

    let resolveMe!: (val: unknown) => void;
    mocks.getMe.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolveMe = resolve;
        }),
    );

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const rootRoute = createRootRoute({ component: () => <Outlet /> });
    const inviteRoute = createRoute({
      getParentRoute: () => rootRoute,
      path: '/teams/invites/$token',
      component: InvitePage,
    });
    const router = createRouter({
      routeTree: rootRoute.addChildren([inviteRoute]),
      history: createMemoryHistory({ initialEntries: ['/teams/invites/tok_123'] }),
    });

    render(
      <QueryClientProvider client={qc}>
        <RouterProvider router={router} />
      </QueryClientProvider>,
    );

    expect(await screen.findByText('Acme Corp')).toBeTruthy();
    expect(screen.getByText('Member')).toBeTruthy();
    expect(screen.queryByText('MEMBER')).toBeNull();
    expect(mocks.getSiteMeta).toHaveBeenCalledTimes(1);
    expect(screen.queryByRole('button', { name: 'Sign in' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Accept invitation' })).toBeNull();

    resolveMe({ user: { id: 'usr_1', email: 'alice@example.com' } });
    expect(await screen.findByRole('button', { name: 'Accept invitation' })).toBeTruthy();
  });
});
