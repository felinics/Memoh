import { create } from '@bufbuild/protobuf';
import { TimestampSchema } from '@bufbuild/protobuf/wkt';
import { OptOutPolicy, Severity, TenancyMode } from '@memoh/api-sdk';
import { UiLabelsProvider } from '@memoh/ui';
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
import { cleanup, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { AccountSection } from '#features/account/AccountSection';
import { NotificationsPanel } from '#features/notifications/NotificationsPanel';
import { AppearanceSection } from '#features/preferences/AppearanceSection';
import { TenantSection } from '#features/tenant/TenantSection';
import { getMessages, setActiveLocale } from '#shared/i18n';
import { setActiveTenantId } from '#shared/session/tenantStore';

const mocks = vi.hoisted(() => ({
  getMe: vi.fn<() => Promise<unknown>>(),
  getSiteMeta: vi.fn<() => Promise<unknown>>(),
  getMFAStatus: vi.fn<() => Promise<unknown>>(),
  getPendingEmailChange: vi.fn<() => Promise<unknown>>(),
  listPasskeys: vi.fn<() => Promise<unknown>>(),
  listOAuthIdentities: vi.fn<() => Promise<unknown>>(),
  listSessions: vi.fn<() => Promise<unknown>>(),
  listPersonalAccessTokens: vi.fn<() => Promise<unknown>>(),
  beginTOTPEnrollment: vi.fn<() => Promise<unknown>>(),
  getCurrentTenant: vi.fn<() => Promise<unknown>>(),
  listMyTenants: vi.fn<() => Promise<unknown>>(),
  listTenantMembers: vi.fn<() => Promise<unknown>>(),
  listTenantInvitations: vi.fn<() => Promise<unknown>>(),
  listTenantAPIKeys: vi.fn<() => Promise<unknown>>(),
  listInboxItems: vi.fn<(req: unknown) => Promise<unknown>>(),
  getPreferences: vi.fn<() => Promise<unknown>>(),
  markInboxItemRead: vi.fn<(req: unknown) => Promise<unknown>>(),
}));

vi.mock('#shared/api/clients', () => ({
  accountClient: {
    getMe: mocks.getMe,
    getMFAStatus: mocks.getMFAStatus,
    getPendingEmailChange: mocks.getPendingEmailChange,
    listPasskeys: mocks.listPasskeys,
    listOAuthIdentities: mocks.listOAuthIdentities,
    listSessions: mocks.listSessions,
    beginTOTPEnrollment: mocks.beginTOTPEnrollment,
  },
  siteClient: { getSiteMeta: mocks.getSiteMeta },
  credentialClient: {
    listPersonalAccessTokens: mocks.listPersonalAccessTokens,
    listTenantAPIKeys: mocks.listTenantAPIKeys,
  },
  tenantClient: {
    getCurrentTenant: mocks.getCurrentTenant,
    listMyTenants: mocks.listMyTenants,
    listTenantMembers: mocks.listTenantMembers,
    listTenantInvitations: mocks.listTenantInvitations,
  },
  notificationClient: {
    listInboxItems: mocks.listInboxItems,
    getPreferences: mocks.getPreferences,
    markInboxItemRead: mocks.markInboxItemRead,
  },
}));

function RouteProbe() {
  const location = useLocation();
  return <div data-testid="route-probe">{location.href}</div>;
}

function renderSectionRouter(initialEntry: string) {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  });

  const rootRoute = createRootRoute({ component: () => <Outlet /> });
  const accountRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/settings/account',
    component: () => (
      <>
        <RouteProbe />
        <AccountSection />
      </>
    ),
  });
  const tenantRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/settings/team',
    component: () => (
      <>
        <RouteProbe />
        <TenantSection />
      </>
    ),
  });
  const notificationsRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/settings/notifications',
    component: () => (
      <>
        <RouteProbe />
        <NotificationsPanel />
      </>
    ),
  });
  const appearanceRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/settings/appearance',
    component: () => (
      <>
        <RouteProbe />
        <AppearanceSection />
      </>
    ),
  });

  const router = createRouter({
    routeTree: rootRoute.addChildren([accountRoute, tenantRoute, notificationsRoute, appearanceRoute]),
    history: createMemoryHistory({ initialEntries: [initialEntry] }),
  });

  const view = render(
    <QueryClientProvider client={qc}>
      <UiLabelsProvider labels={{ close: 'Close', copy: 'Copy', copied: 'Copied' }}>
        <RouterProvider router={router} />
      </UiLabelsProvider>
    </QueryClientProvider>,
  );

  return { ...view, router, qc };
}

describe('OSS sections URL-synced deep links and inbox actionPath navigation', () => {
  beforeEach(() => {
    window.localStorage.clear();
    setActiveLocale('en-US');
    setActiveTenantId('tnt_1');
    vi.clearAllMocks();

    mocks.getMe.mockResolvedValue({
      user: { id: 'usr_1', email: 'alice@example.com', displayName: 'Alice', locale: 'en-US' },
    });
    mocks.getSiteMeta.mockResolvedValue({
      capabilities: {
        tenancyMode: TenancyMode.MULTI,
        authMethods: ['password'],
        features: ['iam.email_change', 'iam.multi_tenant', 'iam.passkey', 'notifications.in_app'],
      },
    });
    mocks.getMFAStatus.mockResolvedValue({
      hasPassword: true,
      totpEnabled: false,
      recoveryCodesRemaining: 0,
    });
    mocks.getPendingEmailChange.mockResolvedValue({ pending: null });
    mocks.listPasskeys.mockResolvedValue({ items: [] });
    mocks.listOAuthIdentities.mockResolvedValue({ items: [] });
    mocks.listSessions.mockResolvedValue({ items: [], nextPageToken: '', prevPageToken: '' });
    mocks.listPersonalAccessTokens.mockResolvedValue({ items: [], nextPageToken: '', prevPageToken: '' });
    mocks.listMyTenants.mockResolvedValue({
      items: [
        {
          tenant: { id: 'tnt_1', slug: 'acme', displayName: 'Acme', status: 'ACTIVE' },
          member: { tenantId: 'tnt_1', userId: 'usr_1', role: 'OWNER' },
        },
      ],
    });
    mocks.getCurrentTenant.mockResolvedValue({
      tenant: { id: 'tnt_1', slug: 'acme', displayName: 'Acme', status: 'ACTIVE' },
      myRole: 'OWNER',
    });
    mocks.listTenantMembers.mockResolvedValue({ items: [], nextPageToken: '', prevPageToken: '' });
    mocks.listTenantInvitations.mockResolvedValue({ items: [], nextPageToken: '', prevPageToken: '' });
    mocks.listTenantAPIKeys.mockResolvedValue({ items: [], nextPageToken: '', prevPageToken: '' });
    mocks.listInboxItems.mockResolvedValue({ items: [], nextPageToken: '', prevPageToken: '' });
    mocks.getPreferences.mockResolvedValue({
      preferences: [
        {
          category: 'SECURITY',
          optOutPolicy: OptOutPolicy.CONFIGURABLE,
          channels: [{ channel: 'in_app', enabled: true }],
        },
      ],
    });
    mocks.markInboxItemRead.mockResolvedValue({});
  });

  afterEach(() => {
    setActiveTenantId(null);
    cleanup();
  });

  it('renders all AccountSection cards in a single vertical scroll without sub-tabs, opens ?modal=mfa-setup safely, and opens Passkeys dialog on ?focus=account.security.passkeys', async () => {
    const user = userEvent.setup();
    const en = getMessages('en-US');
    const { container, router } = renderSectionRouter('/settings/account?modal=mfa-setup');

    // ?modal=mfa-setup opens TOTP enrollment intro without firing RPCs on GET.
    const dialog = await screen.findByRole('dialog', { name: en.account_enableTotp() });
    expect(within(dialog).getByText(en.account_totpSetupIntroDesc())).toBeTruthy();
    expect(within(dialog).getByRole<HTMLButtonElement>('button', { name: en.account_enableTotp() }).disabled).toBe(
      false,
    );
    expect(mocks.beginTOTPEnrollment).not.toHaveBeenCalled();

    // No Account sub-tabs; all cards mount together in deterministic vertical order.
    expect(screen.queryAllByRole('tab')).toHaveLength(0);
    const orderedAnchors = Array.from(container.querySelectorAll('[data-deeplink-anchor]')).map((el) =>
      el.getAttribute('data-deeplink-anchor'),
    );
    expect(orderedAnchors).toEqual([
      'account.profile',
      'account.email',
      'account.oauth',
      'account.security.password',
      'account.security.mfa',
      'account.security.passkeys',
      'account.security.sessions',
      'account.tokens',
      'account.danger',
    ]);

    await user.click(within(dialog).getByRole('button', { name: 'Cancel' }));
    await waitFor(() => {
      expect(screen.queryByRole('dialog')).toBeNull();
      expect(router.state.location.searchStr).toBe('');
    });

    // Passkeys opens its focused management dialog on ?focus=account.security.passkeys and stays open after scrubbing.
    expect(screen.queryByRole('dialog', { name: 'Passkeys' })).toBeNull();
    await router.navigate({ href: '/settings/account?focus=account.security.passkeys' });
    const passkeysDialog = await screen.findByRole('dialog', { name: 'Passkeys' });
    await waitFor(() => {
      expect(router.state.location.searchStr).toBe('');
    });
    expect(screen.getByRole('dialog', { name: 'Passkeys' })).toBe(passkeysDialog);

    await user.click(within(passkeysDialog).getByRole('button', { name: 'Done' }));
    await waitFor(() => {
      expect(screen.queryByRole('dialog', { name: 'Passkeys' })).toBeNull();
    });
  });

  it.each(['account.security.password', 'account.security.sessions'])(
    'highlights #%s hash deep-link directly inside single-stream AccountSection without sub-tabs',
    async (anchorId) => {
      const { container } = renderSectionRouter(`/settings/account#${anchorId}`);

      expect(screen.queryAllByRole('tab')).toHaveLength(0);
      await waitFor(() => {
        const targetAnchor = container.querySelector(`[data-deeplink-anchor="${anchorId}"]`);
        expect(targetAnchor).toBeTruthy();
        expect(targetAnchor?.getAttribute('data-deeplink-highlight')).toBe('true');
      });
      expect(container.querySelector('[data-deeplink-anchor="account.profile"]')).toBeTruthy();
    },
  );

  it('opens the Passkeys management dialog directly from #account.security.passkeys inside single-stream AccountSection', async () => {
    const user = userEvent.setup();
    const { container } = renderSectionRouter('/settings/account#account.security.passkeys');

    expect(screen.queryAllByRole('tab')).toHaveLength(0);
    await waitFor(() => {
      const targetAnchor = container.querySelector('[data-deeplink-anchor="account.security.passkeys"]');
      expect(targetAnchor).toBeTruthy();
      expect(targetAnchor?.getAttribute('data-deeplink-highlight')).toBe('true');
    });

    const passkeysDialog = await screen.findByRole('dialog', { name: 'Passkeys' });
    expect(passkeysDialog).toBeTruthy();
    await user.click(within(passkeysDialog).getByRole('button', { name: 'Done' }));
    await waitFor(() => {
      expect(screen.queryByRole('dialog', { name: 'Passkeys' })).toBeNull();
    });
    expect(container.querySelector('[data-deeplink-anchor="account.profile"]')).toBeTruthy();
  });

  it('syncs TenantSection ?modal=invite and ?modal=create-team and scrubs ?modal= on close', async () => {
    const user = userEvent.setup();
    const { container, router } = renderSectionRouter('/settings/team?modal=invite');

    const inviteDialog = await screen.findByRole('dialog');
    expect(within(inviteDialog).getByRole('button', { name: 'Invite member' })).toBeTruthy();
    expect(container.querySelector('[data-deeplink-anchor="team.general"]')).toBeTruthy();
    expect(container.querySelector('[data-deeplink-anchor="team.members"]')).toBeTruthy();
    expect(container.querySelector('[data-deeplink-anchor="team.invitations"]')).toBeTruthy();
    expect(container.querySelector('[data-deeplink-anchor="team.api-keys"]')).toBeTruthy();
    expect(container.querySelector('[data-deeplink-anchor="team.lifecycle"]')).toBeTruthy();

    await user.click(within(inviteDialog).getByRole('button', { name: 'Cancel' }));
    await waitFor(() => {
      expect(screen.queryByRole('dialog')).toBeNull();
      expect(router.state.location.searchStr).toBe('');
    });

    await user.click(screen.getByRole('button', { name: 'Create team' }));
    await waitFor(() => {
      expect(router.state.location.searchStr).toBe('?modal=create-team');
      expect(screen.getByRole('dialog')).toBeTruthy();
    });
  });

  it('scrubs ?modal=create-team while preserving ?focus=team.general, ?focus=team.members, and ?modal=invite in single-tenant mode', async () => {
    const user = userEvent.setup();
    mocks.getSiteMeta.mockResolvedValue({
      capabilities: {
        tenancyMode: TenancyMode.SINGLE,
        authMethods: ['password'],
        features: ['iam.email_change', 'iam.passkey', 'notifications.in_app'],
      },
    });
    mocks.listMyTenants.mockResolvedValue({
      items: [
        {
          tenant: { id: 'tnt_1', slug: 'default', displayName: 'Memoh', status: 'ACTIVE' },
          member: { tenantId: 'tnt_1', userId: 'usr_1', role: 'OWNER' },
        },
      ],
    });
    mocks.getCurrentTenant.mockResolvedValue({
      tenant: { id: 'tnt_1', slug: 'default', displayName: 'Memoh', status: 'ACTIVE' },
      myRole: 'OWNER',
    });

    const { container, router } = renderSectionRouter('/settings/team?modal=create-team&focus=team.general');

    const generalAnchor = await waitFor(() => {
      const el = container.querySelector<HTMLElement>('[data-deeplink-anchor="team.general"]');
      expect(el).toBeTruthy();
      expect(el?.getAttribute('data-deeplink-highlight')).toBe('true');
      return el;
    });
    expect(document.activeElement).toBe(generalAnchor);
    await waitFor(() => {
      expect(router.state.location.searchStr).toBe('');
      expect(screen.queryByRole('dialog')).toBeNull();
    });
    expect(container.querySelector('[data-deeplink-anchor="team.members"]')).toBeTruthy();

    await user.click(await screen.findByRole('button', { name: 'Invite member' }));
    const inviteDialog = await screen.findByRole('dialog');
    expect(within(inviteDialog).getByRole('button', { name: 'Invite member' })).toBeTruthy();
    expect(router.state.location.searchStr).toBe('?modal=invite');

    await user.click(within(inviteDialog).getByRole('button', { name: 'Cancel' }));
    await waitFor(() => {
      expect(screen.queryByRole('dialog')).toBeNull();
      expect(router.state.location.searchStr).toBe('');
    });

    cleanup();

    const membersFocusView = renderSectionRouter('/settings/team?focus=team.members');
    const membersAnchor = await waitFor(() => {
      const el = membersFocusView.container.querySelector<HTMLElement>('[data-deeplink-anchor="team.members"]');
      expect(el).toBeTruthy();
      expect(el?.getAttribute('data-deeplink-highlight')).toBe('true');
      return el;
    });
    expect(document.activeElement).toBe(membersAnchor);
    await waitFor(() => {
      expect(membersFocusView.router.state.location.searchStr).toBe('');
    });
    expect(membersFocusView.container.querySelector('[data-deeplink-anchor="team.general"]')).toBeTruthy();
  });

  it('syncs NotificationsPanel ?tab= and ?filter=, renders clickable safe item.actionPath while ignoring unsafe paths, and marks read on navigation', async () => {
    const user = userEvent.setup();
    mocks.listInboxItems.mockResolvedValue({
      items: [
        {
          id: 'ntf_safe',
          title: 'Tenant role updated',
          body: 'Review tenant members',
          category: 'TENANT',
          severity: Severity.INFO,
          actionPath: '/settings/team?team_id=tnt_1&focus=team.members',
          createdAt: create(TimestampSchema, { seconds: 1735689600n, nanos: 0 }),
        },
        {
          id: 'ntf_evil',
          title: 'Untrusted notice',
          body: 'Should not link out',
          category: 'SECURITY',
          severity: Severity.WARNING,
          actionPath: 'https://evil.example/phish',
          createdAt: create(TimestampSchema, { seconds: 1735689600n, nanos: 0 }),
        },
      ],
      nextPageToken: '',
      prevPageToken: '',
    });

    const { container, router } = renderSectionRouter('/settings/notifications?filter=unread');

    expect(await screen.findByText('Tenant role updated')).toBeTruthy();
    expect(container.querySelector('[data-deeplink-anchor="notifications.inbox"]')).toBeTruthy();
    expect(mocks.listInboxItems).toHaveBeenCalledWith(expect.objectContaining({ readState: 1 }));

    // Only the safe relative actionPath renders an Open button; the untrusted URL renders none.
    const openButtons = screen.getAllByRole('button', { name: 'Open' });
    expect(openButtons).toHaveLength(1);

    // Switch to Preferences tab -> updates URL search to ?tab=preferences and mounts notifications.preferences anchor.
    await user.click(screen.getByRole('tab', { name: 'Preferences' }));
    await waitFor(() => {
      expect(router.state.location.searchStr).toBe('?tab=preferences');
      expect(container.querySelector('[data-deeplink-anchor="notifications.preferences"]')).toBeTruthy();
    });

    // Switch back to Inbox and click Open on the safe notification -> marks read and navigates to actionPath!
    await user.click(screen.getByRole('tab', { name: 'Inbox' }));
    await user.click(await screen.findByRole('button', { name: 'Open' }));

    await waitFor(() => {
      expect(mocks.markInboxItemRead).toHaveBeenCalledWith({ itemId: 'ntf_safe' });
      expect(router.state.location.pathname).toBe('/settings/team');
    });
  });

  it('resets scoped NotificationsPanel pageToken on tab round-trips and syncs filter Select with URL ?filter=', async () => {
    const user = userEvent.setup();
    mocks.listInboxItems.mockResolvedValue({
      items: [
        {
          id: 'ntf_page_item',
          title: 'Paged notification',
          body: 'Page body',
          category: 'SECURITY',
          severity: Severity.INFO,
          createdAt: create(TimestampSchema, { seconds: 1735689600n, nanos: 0 }),
        },
      ],
      nextPageToken: 'tok_unread_2',
      prevPageToken: '',
    });

    const { router } = renderSectionRouter('/settings/notifications?filter=unread');
    expect(await screen.findByText('Paged notification')).toBeTruthy();

    await user.click(screen.getByRole('button', { name: 'Next' }));
    await waitFor(() => {
      expect(mocks.listInboxItems).toHaveBeenLastCalledWith({
        readState: 1,
        pageSize: 25,
        pageToken: 'tok_unread_2',
      });
    });

    // Switch to Preferences (clears ?filter=), then back to Inbox -> must NOT send stale unread pageToken.
    await user.click(screen.getByRole('tab', { name: 'Preferences' }));
    await waitFor(() => {
      expect(router.state.location.searchStr).toBe('?tab=preferences');
    });

    await user.click(screen.getByRole('tab', { name: 'Inbox' }));
    await waitFor(() => {
      expect(router.state.location.searchStr).toBe('');
      expect(mocks.listInboxItems).toHaveBeenLastCalledWith({
        readState: 0,
        pageSize: 25,
        pageToken: '',
      });
    });

    // Use the Select trigger in Router mode to toggle ?filter=unread and back to All.
    const filterSelect = screen.getByRole('combobox', { name: 'Filter by read state' });
    await user.click(filterSelect);
    await user.click(await screen.findByRole('option', { name: 'Unread' }));
    await waitFor(() => {
      expect(router.state.location.searchStr).toBe('?filter=unread');
      expect(mocks.listInboxItems).toHaveBeenLastCalledWith({
        readState: 1,
        pageSize: 25,
        pageToken: '',
      });
    });

    await user.click(screen.getByRole('combobox', { name: 'Filter by read state' }));
    await user.click(await screen.findByRole('option', { name: 'All' }));
    await waitFor(() => {
      expect(router.state.location.searchStr).toBe('');
      expect(mocks.listInboxItems).toHaveBeenLastCalledWith({
        readState: 0,
        pageSize: 25,
        pageToken: '',
      });
    });
  });

  it('mounts appearance.theme and appearance.locale anchors in AppearanceSection', async () => {
    const { container } = renderSectionRouter('/settings/appearance');
    await waitFor(() => {
      expect(container.querySelector('[data-deeplink-anchor="appearance.theme"]')).toBeTruthy();
      expect(container.querySelector('[data-deeplink-anchor="appearance.locale"]')).toBeTruthy();
    });
  });
});
