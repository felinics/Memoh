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
  inspectTenantInvitation: vi.fn<(req: unknown) => Promise<unknown>>(),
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
  tenantClient: {
    inspectTenantInvitation: mocks.inspectTenantInvitation,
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

  it('shows ProfileCard and PasswordCard skeletons in AccountSection while meQuery and mfaQuery are pending', async () => {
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

    const { container } = wrap(<AccountSection />);

    // ProfileCard must not show unhydrated Edit trigger while meQuery is pending.
    expect(screen.queryByRole('button', { name: 'Edit' })).toBeNull();
    expect(screen.queryByText('User ID')).toBeNull();
    // PasswordCard must not render hasPassword=false while mfaQuery is still pending.
    expect(screen.queryByRole('button', { name: 'Update password' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Set password' })).toBeNull();

    resolveMe({
      user: { id: 'usr_1', email: 'alice@example.com', displayName: 'Alice', handle: 'alice', locale: 'en-US' },
    });
    expect(await screen.findByText('Alice')).toBeTruthy();
    expect(screen.getByText('@alice')).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Edit' })).toBeTruthy();
    expect(container.querySelector('[data-deeplink-anchor="account.profile"]')?.textContent).not.toContain(
      'alice@example.com',
    );

    // Quiet User ID footer row renders below DangerZoneCard with unmasked label and masked InlineCopyText value.
    const userIdLabel = screen.getByText('User ID');
    const userIdValue = screen.getByText('usr_1');
    const dangerAnchor = container.querySelector('[data-deeplink-anchor="account.danger"]');
    expect(userIdLabel.closest('[data-sentry-unmask]')).toBeTruthy();
    expect(userIdValue.closest('[data-sentry-unmask]')).toBeNull();
    expect(userIdValue.closest('[data-slot="inline-copy-text"]')).toBeTruthy();
    expect(dangerAnchor).toBeTruthy();
    expect((dangerAnchor?.compareDocumentPosition(userIdLabel) ?? 0) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();

    resolveMfa({ hasPassword: true, totpEnabled: false, recoveryCodesRemaining: 0 });

    const currentPasswordInput = await screen.findByLabelText('Current password');
    expect(currentPasswordInput).toBeTruthy();
    expect(currentPasswordInput.closest('[data-sentry-block]')).toBeTruthy();

    // PersonalTokensCard mounts directly on the single-scroll Account page without tab switching.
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
      pending: { requestId: 'req_1', newEmail: 'new@example.com' },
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
    mocks.inspectTenantInvitation.mockResolvedValue({
      tenantName: 'Acme Corp',
      tenantSlug: 'acme',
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

  it('renders optional afterProfileSlot directly beneath ProfileCard in AccountSection', async () => {
    mocks.getMe.mockResolvedValueOnce({
      user: { id: 'usr_1', email: 'alice@example.com', displayName: 'Alice', handle: 'alice', locale: 'en-US' },
    });
    mocks.getMFAStatus.mockResolvedValueOnce({
      totpEnabled: false,
      passkeyCount: 0,
      recoveryCodesRemaining: 0,
      hasPassword: false,
    });

    wrap(<AccountSection afterProfileSlot={<div data-testid="custom-after-profile">Host Card</div>} />);

    const slot = await screen.findByTestId('custom-after-profile');
    expect(slot).toBeTruthy();
    expect(await screen.findByText('@alice')).toBeTruthy();
    const profileAnchor = document.querySelector('[data-deeplink-anchor="account.profile"]');
    expect(profileAnchor?.nextElementSibling).toBe(slot);
  });

  it('renders a read-only Email section below afterProfileSlot when iam.email_change is unavailable', async () => {
    mocks.getSiteMeta.mockResolvedValueOnce({
      capabilities: {
        tenancyMode: TenancyMode.SINGLE,
        authMethods: ['password'],
        features: [],
      },
    });
    mocks.getMe.mockResolvedValueOnce({
      user: { id: 'usr_1', email: 'alice@example.com', displayName: 'Alice', handle: 'alice', locale: 'en-US' },
    });
    mocks.getMFAStatus.mockResolvedValueOnce({
      totpEnabled: false,
      passkeyCount: 0,
      recoveryCodesRemaining: 0,
      hasPassword: true,
    });

    const { container } = wrap(<AccountSection afterProfileSlot={<div data-testid="slot-marker">Slot</div>} />);

    const emailText = await screen.findByText('alice@example.com');
    expect(emailText).toBeTruthy();
    expect(emailText.closest('[data-sentry-unmask]')).toBeNull();
    const profileAnchor = container.querySelector('[data-deeplink-anchor="account.profile"]');
    const emailAnchor = container.querySelector('[data-deeplink-anchor="account.email"]');
    const slotMarker = screen.getByTestId('slot-marker');
    expect(profileAnchor?.textContent).not.toContain('alice@example.com');
    expect(emailAnchor?.textContent).toContain('Email');
    expect(emailAnchor?.textContent).toContain('alice@example.com');
    expect(slotMarker.nextElementSibling).toBe(emailAnchor);
    expect(screen.queryByRole('button', { name: 'Change email' })).toBeNull();
  });
});
