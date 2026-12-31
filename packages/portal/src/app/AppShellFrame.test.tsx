import { MemohApiError, TenancyMode } from '@memoh/api-sdk';
import { MOBILE_VIEWPORT_MEDIA_QUERY, MenuItem } from '@memoh/ui';
import { QueryClient } from '@tanstack/react-query';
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
import { Sparkles } from 'lucide-react';
import { toast } from 'sonner';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { setActiveLocale } from '#shared/i18n';
import {
  hasPendingConditionalPasskeyUpgrade,
  markPendingConditionalPasskeyUpgrade,
} from '#shared/session/conditionalPasskeyUpgrade';
import { PORTAL_LOGOUT_STORAGE_KEY } from '#shared/session/sessionSync';
import { getActiveTenantId, setActiveTenantId } from '#shared/session/tenantStore';
import { AppShellFrame, type AppShellFrameProps } from './AppShellFrame';
import { PortalProviders } from './PortalProviders';
import { createSettingsRoutes } from './RoutePrimitives';

const mocks = vi.hoisted(() => ({
  getSiteMeta: vi.fn<() => Promise<unknown>>(),
  getMe: vi.fn<() => Promise<unknown>>(),
  getMFAStatus: vi.fn<() => Promise<unknown>>(),
  beginPasskeyRegistration: vi.fn<() => Promise<unknown>>(),
  finishPasskeyRegistration: vi.fn<(req: unknown) => Promise<unknown>>(),
  listMyTenants: vi.fn<() => Promise<unknown>>(),
  getUnreadCount: vi.fn<() => Promise<unknown>>(),
  listConversations: vi.fn<() => Promise<unknown>>(),
  logout: vi.fn<() => Promise<unknown>>(),
}));

vi.mock('#shared/api/clients', () => ({
  siteClient: { getSiteMeta: mocks.getSiteMeta },
  accountClient: {
    getMe: mocks.getMe,
    getMFAStatus: mocks.getMFAStatus,
    beginPasskeyRegistration: mocks.beginPasskeyRegistration,
    finishPasskeyRegistration: mocks.finishPasskeyRegistration,
  },
  tenantClient: { listMyTenants: mocks.listMyTenants },
  notificationClient: { getUnreadCount: mocks.getUnreadCount },
  observationClient: { listConversations: mocks.listConversations },
  authClient: { logout: mocks.logout },
}));

function mockMobileViewport(matches: () => boolean) {
  return vi.spyOn(window, 'matchMedia').mockImplementation(
    (query: string) =>
      ({
        matches: query === MOBILE_VIEWPORT_MEDIA_QUERY && matches(),
        media: query,
        onchange: null,
        addListener: () => {},
        removeListener: () => {},
        addEventListener: () => {},
        removeEventListener: () => {},
        dispatchEvent: () => false,
      }) as MediaQueryList,
  );
}

function LocationEcho() {
  const location = useLocation();
  return (
    <div>
      <div data-testid="pathname">{location.pathname}</div>
      <div data-testid="hash">{location.hash}</div>
    </div>
  );
}

function renderAppShellFrame(options?: {
  readonly initialEntry?: string;
  readonly shellProps?: AppShellFrameProps;
  readonly onProviderTenantChanged?: (tenantId: string, qc: QueryClient) => void;
  readonly onProviderLoggedOut?: (qc: QueryClient) => void;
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
    component: () => <div data-testid="login-route">Login</div>,
  });
  const shellRoute = createRoute({
    getParentRoute: () => rootRoute,
    id: '_shell',
    component: () => <AppShellFrame {...options?.shellProps} />,
  });
  const homeRoute = createRoute({
    getParentRoute: () => shellRoute,
    path: '/',
    component: LocationEcho,
  });
  const notificationsRoute = createRoute({
    getParentRoute: () => shellRoute,
    path: '/notifications',
    component: LocationEcho,
  });
  const settingsRoutes = createSettingsRoutes(() => shellRoute, {
    backdropComponent: LocationEcho,
  });

  const router = createRouter({
    routeTree: rootRoute.addChildren([
      loginRoute,
      shellRoute.addChildren([homeRoute, notificationsRoute, ...settingsRoutes]),
    ]),
    history: createMemoryHistory({
      initialEntries: [options?.initialEntry ?? '/notifications'],
    }),
  });

  return {
    router,
    queryClient: qc,
    ...render(
      <PortalProviders
        queryClient={qc}
        onTenantChanged={options?.onProviderTenantChanged}
        onLoggedOut={options?.onProviderLoggedOut}
      >
        <RouterProvider router={router} />
      </PortalProviders>,
    ),
  };
}

describe('AppShellFrame shell skeleton, composition slots, and lifecycle hooks', () => {
  beforeEach(() => {
    window.localStorage.clear();
    window.sessionStorage.clear();
    setActiveLocale('en-US');
    setActiveTenantId('tenant_1');
    vi.clearAllMocks();
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'oss',
      cellId: 'local',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US'],
      capabilities: {
        tenancyMode: TenancyMode.SINGLE,
        authMethods: ['password'],
        features: [],
      },
    });
    mocks.getMe.mockResolvedValue({
      user: { id: 'user_1', email: 'alice@example.com', displayName: 'Alice' },
    });
    mocks.listMyTenants.mockResolvedValue({
      items: [{ tenant: { id: 'tenant_1', slug: 'acme', displayName: 'Acme' }, member: { role: 'OWNER' } }],
    });
    mocks.getUnreadCount.mockResolvedValue({ unreadCount: 3n });
    mocks.listConversations.mockResolvedValue({ items: [], nextPageToken: '' });
    mocks.logout.mockResolvedValue({});
  });

  afterEach(() => {
    setActiveTenantId(null);
    cleanup();
  });

  it('keeps notifications available without loading sessions for a suspended team', async () => {
    setActiveTenantId('tenant_1', { userId: 'user_1' });
    mocks.listMyTenants.mockResolvedValue({
      items: [
        {
          tenant: { id: 'tenant_1', slug: 'acme', displayName: 'Acme', status: 'ACTIVE', suspended: true },
          member: { role: 'OWNER' },
        },
      ],
    });
    renderAppShellFrame({ initialEntry: '/notifications' });
    expect((await screen.findByTestId('pathname')).textContent).toBe('/notifications');
    expect(await screen.findByText('Alice')).toBeTruthy();
    expect(document.querySelector('[data-slot="sidebar-sessions-rail"] a')).toBeNull();
    expect(mocks.listConversations).not.toHaveBeenCalled();
  });

  it('keeps main sidebar free of legacy settings tabs and routes settings/notifications via canonical /settings/<section> paths', async () => {
    const user = userEvent.setup();
    renderAppShellFrame({ initialEntry: '/notifications' });

    expect((await screen.findByTestId('pathname')).textContent).toBe('/notifications');
    expect(await screen.findByText('Alice')).toBeTruthy();
    expect(screen.getByTestId('hash').textContent).toBe('');

    // Main sidebar stays a clean sessions rail skeleton with zero legacy settings/admin tabs.
    expect(screen.queryByRole('button', { name: 'Team' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Account' })).toBeNull();
    expect(screen.queryByRole('link', { name: 'Home' })).toBeNull();
    expect(screen.queryByRole('link', { name: 'Notifications' })).toBeNull();

    // UserAccountMenu exposes Notifications (with unread badge) opening canonical /settings/notifications.
    await user.click(screen.getByRole('button', { name: 'Alice' }));
    const notificationsMenuItem = await screen.findByRole('menuitem', { name: /Notifications/ });
    expect(notificationsMenuItem.textContent).toContain('3');
    await user.click(notificationsMenuItem);

    await waitFor(() => {
      expect(screen.getByTestId('pathname').textContent).toBe('/settings/notifications');
      expect(screen.getByTestId('hash').textContent).toBe('');
    });

    // Inside SettingsOverlay, switching to Team updates canonical path to /settings/team.
    const tenantTab = await screen.findByRole('button', { name: 'Team' });
    await user.click(tenantTab);

    await waitFor(() => {
      expect(screen.getByTestId('pathname').textContent).toBe('/settings/team');
      expect(screen.getByTestId('hash').textContent).toBe('');
    });

    // Cmd/Ctrl + , closes the overlay returning to /notifications, then reopens /settings/account.
    fireEvent.keyDown(window, { key: ',', metaKey: true });

    await waitFor(() => {
      expect(screen.getByTestId('pathname').textContent).toBe('/notifications');
      expect(screen.getByTestId('hash').textContent).toBe('');
    });

    fireEvent.keyDown(window, { key: ',', ctrlKey: true });

    await waitFor(() => {
      expect(screen.getByTestId('pathname').textContent).toBe('/settings/account');
      expect(screen.getByTestId('hash').textContent).toBe('');
    });
  });

  it('composes topBanners, userMenuItems, and custom settingsGroups explicitly via props', async () => {
    const user = userEvent.setup();

    renderAppShellFrame({
      initialEntry: '/notifications',
      shellProps: {
        topBanners: <div data-testid="host-banner">Scheduled maintenance notice</div>,
        userMenuItems: ({ openSettings }) => (
          <MenuItem icon={<Sparkles size={15} />} onClick={() => openSettings('custom-module')}>
            Custom Module
          </MenuItem>
        ),
        settingsGroups: ({ coreGroups }) => [
          ...coreGroups,
          {
            id: 'custom',
            label: 'Extension Modules',
            items: [
              {
                kind: 'section',
                id: 'custom-module',
                label: 'Custom Module',
                icon: Sparkles,
                render: () => <div data-testid="custom-module-panel">Custom settings panel content</div>,
              },
            ],
          },
        ],
      },
    });

    expect(await screen.findByTestId('host-banner')).toBeTruthy();

    await user.click(await screen.findByRole('button', { name: 'Alice' }));
    await user.click(await screen.findByRole('menuitem', { name: 'Custom Module' }));

    expect(await screen.findByTestId('custom-module-panel')).toBeTruthy();
    expect(screen.getByTestId('pathname').textContent).toBe('/settings/custom-module');
    expect(screen.getByTestId('hash').textContent).toBe('');
  });

  it('fails closed with a localized access-denied panel inside SettingsOverlay for gated sections instead of redirecting', async () => {
    const user = userEvent.setup();
    mocks.listMyTenants.mockResolvedValue({
      items: [{ tenant: { id: 'tenant_1', slug: 'acme', displayName: 'Acme' }, member: { role: 'MEMBER' } }],
    });

    renderAppShellFrame({
      initialEntry: '/settings/restricted-module',
      shellProps: {
        settingsGroups: ({ coreGroups }) => [
          ...coreGroups,
          {
            id: 'extensions',
            label: 'Extensions',
            items: [
              {
                kind: 'section',
                id: 'restricted-module',
                label: 'Restricted Module',
                icon: Sparkles,
                gate: { requiredRoles: ['OWNER', 'ADMIN'] },
                render: () => <div data-testid="secret-panel">Secret content</div>,
              },
            ],
          },
        ],
      },
    });

    const dialog = await screen.findByRole('dialog');
    // Stays on /settings/restricted-module instead of silently redirecting to /settings/account.
    expect(screen.getByTestId('pathname').textContent).toBe('/settings/restricted-module');
    // Restricted item is hidden from sidebar navigation and content never renders.
    expect(within(dialog).queryByRole('button', { name: 'Restricted Module' })).toBeNull();
    expect(screen.queryByTestId('secret-panel')).toBeNull();
    expect(within(dialog).getByText('Section unavailable')).toBeTruthy();

    // Clicking recovery CTA navigates to /settings/account.
    await user.click(within(dialog).getByRole('button', { name: 'Go to Account' }));
    await waitFor(() => {
      expect(screen.getByTestId('pathname').textContent).toBe('/settings/account');
    });
  });

  it('notifies PortalProviders lifecycle hooks once with the active QueryClient on tenant switch and logout', async () => {
    const user = userEvent.setup();
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'oss',
      cellId: 'local',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US'],
      capabilities: {
        tenancyMode: TenancyMode.MULTI,
        authMethods: ['password'],
        features: ['iam.multi_tenant'],
      },
    });
    mocks.listMyTenants.mockResolvedValue({
      items: [
        { tenant: { id: 'tenant_1', slug: 'acme', displayName: 'Acme' }, member: { role: 'OWNER' } },
        { tenant: { id: 'tenant_2', slug: 'beta', displayName: 'Beta Lab' }, member: { role: 'ADMIN' } },
      ],
    });

    const onProviderTenantChanged = vi.fn<(tenantId: string, qc: QueryClient) => void>();
    const onProviderLoggedOut = vi.fn<(qc: QueryClient) => void>();

    const { router, queryClient } = renderAppShellFrame({
      initialEntry: '/',
      onProviderTenantChanged,
      onProviderLoggedOut,
    });

    const accountTrigger = await screen.findByRole('button', { name: 'Alice' });
    // Sidebar stays free of any redundant top-of-rail tenant dropdown button.
    expect(screen.queryByRole('button', { name: 'Acme' })).toBeNull();

    await user.click(accountTrigger);
    const tenantSubmenuTrigger = await screen.findByRole('menuitem', { name: 'Acme' });
    await user.click(tenantSubmenuTrigger);
    await user.click(await screen.findByRole('menuitem', { name: 'Beta Lab' }));

    await waitFor(() => {
      expect(getActiveTenantId()).toBe('tenant_2');
      expect(onProviderTenantChanged).toHaveBeenCalledTimes(1);
      expect(onProviderTenantChanged).toHaveBeenCalledWith('tenant_2', queryClient);
      expect(screen.queryByRole('menuitem', { name: 'Beta Lab' })).toBeNull();
    });

    // Tenant submenu also offers "+ Create tenant" opening /settings/team?modal=create-team.
    await user.click(screen.getByRole('button', { name: 'Alice' }));
    await user.click(await screen.findByRole('menuitem', { name: 'Beta Lab' }));
    await user.click(await screen.findByRole('menuitem', { name: 'Create team' }));
    await waitFor(() => {
      expect(router.state.location.pathname).toBe('/settings/team');
      expect(router.state.location.searchStr).toBe('?modal=create-team');
    });

    // Dismiss the child route before using the settings shortcut.
    await act(() => router.navigate({ href: '/settings/team', replace: true }));

    // Close settings overlay and verify logout lifecycle hooks.
    fireEvent.keyDown(window, { key: ',', metaKey: true });
    await waitFor(() => {
      expect(router.state.location.pathname).toBe('/');
    });

    await user.click(screen.getByRole('button', { name: 'Alice' }));
    await user.click(await screen.findByRole('menuitem', { name: 'Sign out' }));
    await user.click(await screen.findByRole('button', { name: 'Sign out' }));

    await waitFor(() => {
      expect(onProviderLoggedOut).toHaveBeenCalledTimes(1);
      expect(onProviderLoggedOut).toHaveBeenCalledWith(queryClient);
      expect(screen.getByTestId('login-route')).toBeTruthy();
    });
  });

  it('unmasks static shell chrome and unblocks the brand logo while keeping user identity and tenant names masked', async () => {
    const user = userEvent.setup();
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'oss',
      cellId: 'local',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US'],
      capabilities: {
        tenancyMode: TenancyMode.MULTI,
        authMethods: ['password'],
        features: ['iam.multi_tenant'],
      },
    });
    mocks.listMyTenants.mockResolvedValue({
      items: [
        { tenant: { id: 'tenant_1', slug: 'acme', displayName: 'Acme Secret Tenant' }, member: { role: 'OWNER' } },
        { tenant: { id: 'tenant_2', slug: 'beta', displayName: 'Beta Private Lab' }, member: { role: 'ADMIN' } },
      ],
    });

    const { container } = renderAppShellFrame({ initialEntry: '/notifications' });

    const accountBtn = await screen.findByRole('button', { name: 'Alice' });
    expect(screen.queryByRole('button', { name: 'Acme Secret Tenant' })).toBeNull();
    const logoImgs = Array.from(container.querySelectorAll('img'));
    expect(logoImgs.length).toBeGreaterThan(0);
    for (const img of logoImgs) {
      expect(img.hasAttribute('data-sentry-unblock')).toBe(true);
    }

    const brandLabels = screen.getAllByText('Memoh');
    expect(brandLabels.length).toBeGreaterThan(0);
    for (const label of brandLabels) {
      expect(label.closest('[data-sentry-unmask]')).toBeTruthy();
    }

    // Dynamic user identity remains masked by default.
    expect(screen.getByText('Alice').closest('[data-sentry-unmask]')).toBeNull();

    // Open user menu and verify static navigation items are unmasked while tenant entries stay masked
    // and redundant email header is omitted.
    await user.click(accountBtn);
    const settingsItem = await screen.findByRole('menuitem', { name: /Settings/ });
    const helpItem = screen.getByRole('menuitem', { name: 'Help & support' });
    const logoutItem = screen.getByRole('menuitem', { name: 'Sign out' });
    const tenantSubmenuTrigger = await screen.findByRole('menuitem', { name: 'Acme Secret Tenant' });

    expect(screen.queryByText('alice@example.com')).toBeNull();
    expect(settingsItem.querySelector('[data-sentry-unmask]')).toBeTruthy();
    expect(helpItem.querySelector('[data-sentry-unmask]')).toBeTruthy();
    expect(logoutItem.querySelector('[data-sentry-unmask]')).toBeTruthy();
    expect(logoutItem.className).not.toContain('text-danger');
    expect(tenantSubmenuTrigger.closest('[data-sentry-unmask]')).toBeNull();
    expect(tenantSubmenuTrigger.querySelector('[data-sentry-unmask]')).toBeNull();

    await user.click(tenantSubmenuTrigger);
    const switchTenantLabel = await screen.findByText('Switch team');
    const menuTenantItem = await screen.findByRole('menuitem', { name: 'Beta Private Lab' });
    const createTenantItem = screen.getByRole('menuitem', { name: 'Create team' });

    expect(switchTenantLabel.closest('[data-sentry-unmask]')).toBeTruthy();
    expect(createTenantItem.querySelector('[data-sentry-unmask]')).toBeTruthy();
    expect(menuTenantItem.closest('[data-sentry-unmask]')).toBeNull();
    expect(menuTenantItem.querySelector('[data-sentry-unmask]')).toBeNull();

    // Open SettingsOverlay and verify static sidebar group & item labels are unmasked.
    await user.click(settingsItem);
    const tenantNavBtn = await screen.findByRole('button', { name: 'Team' });
    expect(tenantNavBtn.querySelector('[data-sentry-unmask]')).toBeTruthy();
  });

  it('renders the sidebar account entry as a flat rail row and a round tooltip trigger when collapsed', async () => {
    const user = userEvent.setup();
    renderAppShellFrame({ initialEntry: '/notifications' });

    const trigger = await screen.findByRole('button', { name: 'Alice' });
    expect(trigger.className).toContain('h-[34px]');
    expect(trigger.className).not.toMatch(/rounded-full|capsule/);
    await waitFor(() => expect(trigger.textContent).toContain('3'));
    expect(trigger.querySelector('[data-slot="unread-indicator"]')).toBeTruthy();

    await user.click(screen.getByRole('button', { name: 'Collapse sidebar' }));
    const collapsedTrigger = screen.getByRole('button', { name: 'Alice' });
    expect(collapsedTrigger.className).toContain('size-9');
    expect(collapsedTrigger.className).toContain('rounded-full');
    expect(collapsedTrigger.textContent).not.toContain('Alice');
    expect(screen.queryByText('Alice')).toBeNull();

    // The avatar-only trigger names the account in a side tooltip on hover.
    await user.hover(collapsedTrigger);
    expect(await screen.findByText('Alice', undefined, { timeout: 2000 })).toBeTruthy();

    await user.click(collapsedTrigger);
    expect(await screen.findByRole('menuitem', { name: /Settings/ })).toBeTruthy();
  });

  it('opens the mobile navigation drawer as a focused modal dialog, inerts the page, and restores focus on Escape', async () => {
    using _viewport = mockMobileViewport(() => true);
    const user = userEvent.setup();
    const { container } = renderAppShellFrame({ initialEntry: '/notifications' });

    await screen.findByTestId('pathname');
    const opener = screen.getByRole('button', { name: 'Expand sidebar' });
    const mainColumn = container.querySelector('main')?.parentElement;
    expect(mainColumn?.hasAttribute('inert')).toBe(false);

    await user.click(opener);
    const drawer = await screen.findByRole('dialog', { name: 'Navigation' });
    expect(drawer.getAttribute('aria-modal')).toBe('true');
    expect(drawer.getAttribute('tabindex')).toBe('-1');
    expect(document.activeElement).toBe(drawer);
    expect(mainColumn?.hasAttribute('inert')).toBe(true);

    // The drawer keeps a 44px touch-height account row.
    const drawerTrigger = within(drawer).getByRole('button', { name: 'Settings' });
    expect(drawerTrigger.className).toContain('h-11');
    expect(within(drawerTrigger).getByText('Alice')).toBeTruthy();

    // Escape handled outside the drawer, e.g. by a portal, must not dismiss it.
    fireEvent.keyDown(document.body, { key: 'Escape' });
    expect(screen.getByRole('dialog', { name: 'Navigation' })).toBeTruthy();

    drawer.focus();
    await user.keyboard('{Escape}');
    await waitFor(() => {
      expect(screen.queryByRole('dialog', { name: 'Navigation' })).toBeNull();
      expect(mainColumn?.hasAttribute('inert')).toBe(false);
      expect(document.activeElement).toBe(opener);
    });
  });

  it('restores focus to the opener when the mobile drawer is dismissed with its close button', async () => {
    using _viewport = mockMobileViewport(() => true);
    const user = userEvent.setup();
    renderAppShellFrame({ initialEntry: '/notifications' });

    await screen.findByTestId('pathname');
    const opener = screen.getByRole('button', { name: 'Expand sidebar' });
    await user.click(opener);
    const drawer = await screen.findByRole('dialog', { name: 'Navigation' });

    await user.click(within(drawer).getByRole('button', { name: 'Close' }));
    await waitFor(() => {
      expect(screen.queryByRole('dialog', { name: 'Navigation' })).toBeNull();
      expect(document.activeElement).toBe(opener);
    });
  });

  it('treats 401 logout as confirmed session termination and clears local state', async () => {
    const user = userEvent.setup();
    const toastErrorSpy = vi.spyOn(toast, 'error').mockImplementation(() => 'toast-id');
    const onProviderLoggedOut = vi.fn<(qc: QueryClient) => void>();

    mocks.logout.mockRejectedValueOnce(
      new MemohApiError({
        kind: 'unauthenticated',
        code: 'auth.unauthenticated',
        status: 401,
        message: 'Session already expired',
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
      const { queryClient } = renderAppShellFrame({
        initialEntry: '/notifications',
        onProviderLoggedOut,
      });

      await user.click(await screen.findByRole('button', { name: 'Alice' }));
      const menu = screen.getByRole('menu');
      expect(menu.className).toContain('w-60');
      await user.click(screen.getByRole('menuitem', { name: 'Sign out' }));
      await user.click(await screen.findByRole('button', { name: 'Sign out' }));

      await waitFor(() => {
        expect(onProviderLoggedOut).toHaveBeenCalledTimes(1);
        expect(onProviderLoggedOut).toHaveBeenCalledWith(queryClient);
        expect(getActiveTenantId()).toBeNull();
        expect(screen.getByTestId('login-route')).toBeTruthy();
      });
      expect(toastErrorSpy).not.toHaveBeenCalled();
    } finally {
      toastErrorSpy.mockRestore();
    }
  });

  it('keeps the session intact and emits one retryable error toast when logout fails with 5xx', async () => {
    const user = userEvent.setup();
    const toastErrorSpy = vi.spyOn(toast, 'error').mockImplementation(() => 'toast-id');
    const onProviderLoggedOut = vi.fn<(qc: QueryClient) => void>();

    mocks.logout
      .mockRejectedValueOnce(
        new MemohApiError({
          kind: 'internal',
          code: 'internal_error',
          status: 500,
          message: 'Upstream unavailable',
          retryable: true,
          retryAfterMs: null,
          requestId: 'req_logout_500',
          traceId: null,
          fieldViolations: [],
          metadata: {},
          cause: undefined,
        }),
      )
      .mockResolvedValueOnce({});

    try {
      const { queryClient } = renderAppShellFrame({
        initialEntry: '/notifications',
        onProviderLoggedOut,
      });

      await user.click(await screen.findByRole('button', { name: 'Alice' }));
      await user.click(await screen.findByRole('menuitem', { name: 'Sign out' }));
      await user.click(await screen.findByRole('button', { name: 'Sign out' }));

      await waitFor(() => {
        expect(toastErrorSpy).toHaveBeenCalledTimes(1);
      });
      expect(toastErrorSpy.mock.calls[0]?.[0]).toContain('You may still be signed in. Try signing out again.');
      expect(toastErrorSpy.mock.calls[0]?.[0]).toContain('req_logout_500');
      expect(getActiveTenantId()).toBe('tenant_1');
      expect(onProviderLoggedOut).not.toHaveBeenCalled();
      expect(window.localStorage.getItem(PORTAL_LOGOUT_STORAGE_KEY)).toBeNull();
      expect(screen.queryByTestId('login-route')).toBeNull();
      expect(screen.getByRole('alertdialog')).toBeTruthy();

      // Retrying from the open confirmation dialog succeeds once the server recovers.
      await user.click(screen.getByRole('button', { name: 'Sign out' }));

      await waitFor(() => {
        expect(onProviderLoggedOut).toHaveBeenCalledTimes(1);
        expect(onProviderLoggedOut).toHaveBeenCalledWith(queryClient);
        expect(getActiveTenantId()).toBeNull();
        expect(screen.getByTestId('login-route')).toBeTruthy();
      });
    } finally {
      toastErrorSpy.mockRestore();
    }
  });

  it('does not re-render AppShellFrame when only settings search params (?tab=, ?modal=, ?focus=) change and invokes onPreloadSettings on hover/open', async () => {
    const user = userEvent.setup();
    const onPreloadSettings = vi.fn<() => void>();
    const topBannerRenderSpy = vi.fn<() => void>();

    const { router } = renderAppShellFrame({
      initialEntry: '/notifications?filter=unread',
      shellProps: {
        onPreloadSettings,
        topBanners: () => {
          topBannerRenderSpy();
          return <div data-testid="banner-probe">Banner</div>;
        },
        settingsGroups: () => [
          {
            id: 'system',
            label: 'System',
            items: [
              {
                kind: 'section',
                id: 'account',
                label: 'Account',
                icon: Sparkles,
                render: () => <div data-testid="account-stub">Account Panel</div>,
              },
            ],
          },
        ],
      },
    });

    const trigger = await screen.findByRole('button', { name: 'Alice' });
    await user.hover(trigger);
    expect(onPreloadSettings).toHaveBeenCalledTimes(1);

    await router.navigate({ href: '/settings/account?tab=profile' });
    expect(await screen.findByTestId('account-stub')).toBeTruthy();
    await waitFor(() => {
      expect(onPreloadSettings).toHaveBeenCalledTimes(2);
    });

    const rendersAtSettingsOpen = topBannerRenderSpy.mock.calls.length;

    await router.navigate({ href: '/settings/account?tab=security' });
    await router.navigate({ href: '/settings/account?tab=security&modal=totp' });
    await router.navigate({ href: '/settings/account?tab=security&focus=account.mfa' });

    expect(router.state.location.searchStr).toBe('?tab=security&focus=account.mfa');
    // Narrow router state selector keeps AppShellFrame render count flat across settings search changes.
    expect(topBannerRenderSpy.mock.calls.length).toBe(rendersAtSettingsOpen);

    // Closing Settings still restores the original non-settings href including query string.
    fireEvent.keyDown(window, { key: ',', metaKey: true });
    await waitFor(() => {
      expect(router.state.location.href).toBe('/notifications?filter=unread');
    });
  });

  it('mounts extraOverlays alongside SettingsOverlay and restricts mobileOnly action items to the mobile settings index', async () => {
    const user = userEvent.setup();
    const onLaunchAction = vi.fn<() => void>();
    const onPreloadAction = vi.fn<() => void>();

    let isMobileViewport = false;
    const matchMediaSpy = mockMobileViewport(() => isMobileViewport);

    try {
      const shellProps: AppShellFrameProps = {
        extraOverlays: ({ activeTenantId }) => <div data-testid="host-overlay">overlay:{activeTenantId}</div>,
        settingsGroups: ({ coreGroups }) =>
          coreGroups.map((group) =>
            group.id === 'system'
              ? {
                  ...group,
                  items: [
                    ...group.items,
                    {
                      kind: 'action',
                      id: 'quick-action',
                      label: 'Quick Action',
                      icon: Sparkles,
                      mobileOnly: true,
                      onSelect: onLaunchAction,
                      preload: onPreloadAction,
                    },
                  ],
                }
              : group,
          ),
      };

      // Desktop viewport: extraOverlays renders, mobileOnly item is hidden from desktop sidebar and not preloaded.
      renderAppShellFrame({ initialEntry: '/settings/account', shellProps });
      expect(await screen.findByTestId('host-overlay')).toBeTruthy();
      expect(screen.getByTestId('host-overlay').textContent).toBe('overlay:tenant_1');
      const desktopDialog = await screen.findByRole('dialog');
      expect(within(desktopDialog).queryByRole('button', { name: 'Quick Action' })).toBeNull();
      expect(onPreloadAction).not.toHaveBeenCalled();

      cleanup();

      // Mobile viewport: opening Settings via UserAccountMenu shows mobileOnly item and triggers onSelect without switching sections.
      isMobileViewport = true;
      renderAppShellFrame({ initialEntry: '/notifications', shellProps });
      const mobileAccountBtn = await screen.findByRole('button', { name: 'Settings' });
      await user.click(mobileAccountBtn);

      const mobileDialog = await screen.findByRole('dialog');
      const actionBtn = await within(mobileDialog).findByRole('button', { name: 'Quick Action' });
      expect(onPreloadAction).toHaveBeenCalled();

      await user.click(actionBtn);
      expect(onLaunchAction).toHaveBeenCalledTimes(1);
      expect(screen.getByTestId('pathname').textContent).toBe('/settings/account');
      expect(
        mobileDialog.querySelector('[data-slot="modal-shell-mobile-stack"]')?.getAttribute('data-mobile-view'),
      ).toBe('index');
    } finally {
      matchMediaSpy.mockRestore();
    }
  });

  it('supports SettingsOverlay search across core and host-composed entries, quick-focus shortcuts, and mobile query retention', async () => {
    const user = userEvent.setup();
    const onHostAction = vi.fn<() => void>();
    let isMobileViewport = false;
    const matchMediaSpy = vi.spyOn(window, 'matchMedia').mockImplementation((query: string) => ({
      matches: isMobileViewport,
      media: query,
      onchange: null,
      addListener: () => {},
      removeListener: () => {},
      addEventListener: () => {},
      removeEventListener: () => {},
      dispatchEvent: () => false,
    }));

    try {
      const { router } = renderAppShellFrame({
        initialEntry: '/settings/account',
        shellProps: {
          settingsSearchEntries: ({ coreEntries }) => [
            ...coreEntries,
            {
              id: 'host.route-entry',
              sectionId: 'route',
              label: 'Standalone Inbox Route',
              sectionLabel: 'Workspace',
              keywords: ['standalone inbox'],
              destination: { kind: 'route', href: '/notifications?filter=unread' },
            },
            {
              id: 'host.action-entry',
              sectionId: 'action',
              label: 'Launch Diagnostics',
              sectionLabel: 'Tools',
              keywords: ['diagnostics'],
              destination: { kind: 'action', onSelect: onHostAction },
            },
          ],
        },
      });

      const dialog = await screen.findByRole('dialog');
      const searchInput = within(dialog).getByRole<HTMLInputElement>('combobox', { name: 'Search settings' });
      expect(dialog.querySelector('kbd')).toBeNull();

      // Quick-focus shortcut ignores already defaultPrevented events and never steals focus behind a child modal.
      const preventedSlash = new KeyboardEvent('keydown', { key: '/', bubbles: true, cancelable: true });
      preventedSlash.preventDefault();
      window.dispatchEvent(preventedSlash);
      expect(document.activeElement).not.toBe(searchInput);

      const childModal = document.createElement('div');
      childModal.setAttribute('role', 'dialog');
      document.body.appendChild(childModal);
      try {
        fireEvent.keyDown(window, { key: '/' });
        expect(document.activeElement).not.toBe(searchInput);
      } finally {
        childModal.remove();
      }

      // Quick-focus shortcut '/' focuses the search input when not in an editable field.
      expect(document.activeElement).not.toBe(searchInput);
      fireEvent.keyDown(window, { key: '/' });
      expect(document.activeElement).toBe(searchInput);

      // Search for password and select via Enter -> navigates to /settings/account?focus=account.security.password.
      await user.type(searchInput, 'password');
      const passwordOption = await within(dialog).findByRole('option', { name: /Local password/ });
      expect(passwordOption.getAttribute('aria-selected')).toBe('true');
      await user.keyboard('{Enter}');

      await waitFor(() => {
        expect(router.state.location.pathname).toBe('/settings/account');
        expect(router.state.location.searchStr).toMatch(/^(?:\?focus=account\.security\.password)?$/);
      });
      expect(searchInput.value).toBe('');

      // Cmd/Ctrl+K also focuses the search input from outside editable fields.
      fireEvent.keyDown(window, { key: 'k', ctrlKey: true });
      expect(document.activeElement).toBe(searchInput);

      // Host action search entry invokes onSelect without closing settings.
      await user.type(searchInput, 'diagnostics');
      await user.click(await within(dialog).findByRole('option', { name: /Launch Diagnostics/ }));
      expect(onHostAction).toHaveBeenCalledTimes(1);
      expect(screen.getByRole('dialog')).toBeTruthy();

      // Host route search entry navigates out of settings and closes SettingsOverlay.
      await user.type(searchInput, 'standalone inbox');
      await user.click(await within(dialog).findByRole('option', { name: /Standalone Inbox Route/ }));
      await waitFor(() => {
        expect(router.state.location.pathname).toBe('/notifications');
        expect(router.state.location.searchStr).toBe('?filter=unread');
        expect(screen.queryByRole('dialog')).toBeNull();
      });

      cleanup();

      // Mobile viewport: selecting a search match drills into detail and retains query when returning via Back.
      isMobileViewport = true;
      renderAppShellFrame({ initialEntry: '/notifications' });
      const mobileAccountBtn = await screen.findByRole('button', { name: 'Settings' });
      await user.click(mobileAccountBtn);

      const mobileDialog = await screen.findByRole('dialog');
      const mobileSearchInput = within(mobileDialog).getByRole<HTMLInputElement>('combobox', {
        name: 'Search settings',
      });
      await user.type(mobileSearchInput, 'theme');
      const themeOption = await within(mobileDialog).findByRole('option', { name: /Color mode/ });
      await user.click(themeOption);

      await waitFor(() => {
        expect(
          mobileDialog.querySelector('[data-slot="modal-shell-mobile-stack"]')?.getAttribute('data-mobile-view'),
        ).toBe('detail');
      });

      await user.click(within(mobileDialog).getByRole('button', { name: 'Back' }));
      await waitFor(() => {
        expect(
          mobileDialog.querySelector('[data-slot="modal-shell-mobile-stack"]')?.getAttribute('data-mobile-view'),
        ).toBe('index');
      });
      expect(mobileSearchInput.value).toBe('theme');
      expect(within(mobileDialog).getByRole('option', { name: /Color mode/ })).toBeTruthy();
    } finally {
      matchMediaSpy.mockRestore();
    }
  });

  it('runs deferred Conditional Creation on authenticated shell mount and opens RecoveryCodesDialog when initial recovery codes are issued', async () => {
    class MockConditionalCredential {
      readonly id = 'cred-shell-cc-1';
      readonly rawId = new Uint8Array([1, 2, 3]).buffer;
      readonly type = 'public-key';
      readonly authenticatorAttachment = 'platform';
      readonly response = {
        clientDataJSON: new Uint8Array([4, 5]).buffer,
        attestationObject: new Uint8Array([6, 7]).buffer,
        getTransports: () => ['internal'],
      };
      static getClientCapabilities?: () => Promise<Record<string, boolean>>;
      static isUserVerifyingPlatformAuthenticatorAvailable?: () => Promise<boolean>;
      getClientExtensionResults() {
        return {};
      }
    }
    MockConditionalCredential.getClientCapabilities = () => Promise.resolve({ conditionalCreate: true });
    MockConditionalCredential.isUserVerifyingPlatformAuthenticatorAvailable = () => Promise.resolve(true);

    const originalPKC = window.PublicKeyCredential;
    const originalCreds = navigator.credentials;
    const createMock = vi
      .fn<(opts?: CredentialCreationOptions & { readonly mediation?: string }) => Promise<Credential | null>>()
      .mockResolvedValue(new MockConditionalCredential() as unknown as Credential);

    Object.defineProperty(window, 'PublicKeyCredential', {
      configurable: true,
      writable: true,
      value: MockConditionalCredential,
    });
    Object.defineProperty(navigator, 'credentials', {
      configurable: true,
      writable: true,
      value: { get: vi.fn<() => Promise<Credential | null>>(), create: createMock },
    });

    try {
      mocks.getSiteMeta.mockResolvedValue({
        edition: 'oss',
        cellId: 'local',
        defaultLocale: 'en-US',
        supportedLocales: ['en-US'],
        capabilities: {
          tenancyMode: TenancyMode.SINGLE,
          authMethods: ['password', 'passkey'],
          features: ['iam.passkey'],
        },
      });
      mocks.getMFAStatus.mockResolvedValueOnce({
        hasPassword: true,
        totpEnabled: false,
        passkeyCount: 0,
        recoveryCodesRemaining: 0,
      });
      mocks.beginPasskeyRegistration.mockResolvedValueOnce({
        challengeId: 'chl_shell_cc_1',
        optionsJson: JSON.stringify({
          publicKey: {
            challenge: 'AQID',
            rp: { id: 'memoh.example', name: 'Memoh' },
            user: { id: 'AYkKXayWd0u8zrMCCZqAVw', name: 'alice@example.com', displayName: 'Alice' },
            pubKeyCredParams: [{ type: 'public-key', alg: -7 }],
          },
        }),
      });
      mocks.finishPasskeyRegistration.mockResolvedValueOnce({
        passkey: { id: 'pk_shell_1' },
        recoveryCodes: ['ABCD-EFGH-1111', 'IJKL-MNOP-2222'],
      });

      markPendingConditionalPasskeyUpgrade('user_1');
      renderAppShellFrame({ initialEntry: '/notifications' });

      await waitFor(() => {
        expect(createMock).toHaveBeenCalledWith(expect.objectContaining({ mediation: 'conditional' }));
        expect(mocks.finishPasskeyRegistration).toHaveBeenCalledWith(
          expect.objectContaining({ challengeId: 'chl_shell_cc_1', nickname: '', requireLoginMfa: false }),
        );
      });

      // Recovery codes must be shown in a non-dismissible dialog instead of being silently dropped,
      // and PasskeyEnrollPrompt must remain suppressed while RecoveryCodesDialog is open.
      expect(await screen.findByText('ABCD-EFGH-1111')).toBeTruthy();
      expect(screen.getByText('IJKL-MNOP-2222')).toBeTruthy();
      expect(hasPendingConditionalPasskeyUpgrade('user_1')).toBe(false);
      expect(screen.queryByRole('button', { name: 'Set up passkey' })).toBeNull();
      expect(mocks.getMFAStatus).toHaveBeenCalledTimes(1);

      // Empty/blank userId fails closed as a no-op.
      markPendingConditionalPasskeyUpgrade('');
      markPendingConditionalPasskeyUpgrade(undefined);
      expect(hasPendingConditionalPasskeyUpgrade()).toBe(false);
      expect(hasPendingConditionalPasskeyUpgrade('user_1')).toBe(false);

      // Logout clears any pending Conditional Creation marker so a subsequent OAuth/OTP login cannot consume it.
      cleanup();
      const user = userEvent.setup();
      mocks.getSiteMeta.mockResolvedValue({
        edition: 'oss',
        cellId: 'local',
        defaultLocale: 'en-US',
        supportedLocales: ['en-US'],
        capabilities: {
          tenancyMode: TenancyMode.SINGLE,
          authMethods: ['password'],
          features: [],
        },
      });
      renderAppShellFrame({ initialEntry: '/notifications' });
      const accountBtn = await screen.findByRole('button', { name: 'Alice' });
      markPendingConditionalPasskeyUpgrade('user_1');
      expect(hasPendingConditionalPasskeyUpgrade('user_1')).toBe(true);
      await user.click(accountBtn);
      await user.click(await screen.findByRole('menuitem', { name: 'Sign out' }));
      await user.click(await screen.findByRole('button', { name: 'Sign out' }));
      await waitFor(() => {
        expect(screen.getByTestId('login-route')).toBeTruthy();
      });
      expect(hasPendingConditionalPasskeyUpgrade('user_1')).toBe(false);

      // Cross-tab session_ended clears any pending marker in sibling tabs as well.
      cleanup();
      renderAppShellFrame({ initialEntry: '/notifications' });
      await screen.findByRole('button', { name: 'Alice' });
      markPendingConditionalPasskeyUpgrade('user_1');
      expect(hasPendingConditionalPasskeyUpgrade('user_1')).toBe(true);
      window.dispatchEvent(
        new StorageEvent('storage', {
          key: PORTAL_LOGOUT_STORAGE_KEY,
          newValue: JSON.stringify({
            type: 'session_ended',
            eventId: 'evt-cc-logout-1',
            senderId: 'other-tab',
            reason: 'logout',
            at: Date.now(),
          }),
        }),
      );
      await waitFor(() => {
        expect(hasPendingConditionalPasskeyUpgrade('user_1')).toBe(false);
      });

      // Skips beginPasskeyRegistration when user already has a passkey enrolled.
      cleanup();
      mocks.getSiteMeta.mockResolvedValue({
        edition: 'oss',
        cellId: 'local',
        defaultLocale: 'en-US',
        supportedLocales: ['en-US'],
        capabilities: {
          tenancyMode: TenancyMode.SINGLE,
          authMethods: ['password', 'passkey'],
          features: ['iam.passkey'],
        },
      });
      createMock.mockClear();
      mocks.beginPasskeyRegistration.mockClear();
      mocks.finishPasskeyRegistration.mockClear();
      mocks.getMFAStatus.mockClear();
      mocks.getMFAStatus.mockResolvedValue({
        hasPassword: true,
        totpEnabled: false,
        passkeyCount: 1,
        recoveryCodesRemaining: 10,
      });

      markPendingConditionalPasskeyUpgrade('user_1');
      renderAppShellFrame({ initialEntry: '/notifications' });
      await waitFor(() => {
        expect(mocks.getMFAStatus).toHaveBeenCalled();
        expect(hasPendingConditionalPasskeyUpgrade('user_1')).toBe(false);
      });
      expect(mocks.beginPasskeyRegistration).not.toHaveBeenCalled();
      expect(createMock).not.toHaveBeenCalled();

      // Ignores a pending marker belonging to a different user (never triggers conditional creation).
      cleanup();
      createMock.mockClear();
      mocks.beginPasskeyRegistration.mockClear();
      mocks.getMFAStatus.mockResolvedValue({
        hasPassword: true,
        totpEnabled: false,
        passkeyCount: 1,
        recoveryCodesRemaining: 10,
      });
      markPendingConditionalPasskeyUpgrade('user_other');
      renderAppShellFrame({ initialEntry: '/notifications' });
      expect(await screen.findByText('Alice')).toBeTruthy();
      await waitFor(() => {
        expect(hasPendingConditionalPasskeyUpgrade('user_other')).toBe(false);
      });
      expect(mocks.beginPasskeyRegistration).not.toHaveBeenCalled();
      expect(createMock).not.toHaveBeenCalled();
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

  it('renders user and tenant avatarUrl images in UserAccountMenu and mobile SettingsOverlay switcher without Sentry unblock', async () => {
    const user = userEvent.setup();
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'oss',
      cellId: 'local',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US'],
      capabilities: {
        tenancyMode: TenancyMode.MULTI,
        authMethods: ['password'],
        features: ['iam.multi_tenant'],
      },
    });
    mocks.getMe.mockResolvedValue({
      user: { id: 'user_1', email: 'alice@example.com', displayName: 'Alice', avatarUrl: '/avatars/u/alice.png' },
    });
    mocks.listMyTenants.mockResolvedValue({
      items: [
        {
          tenant: { id: 'tenant_1', slug: 'acme', displayName: 'Acme', avatarUrl: '/avatars/t/acme.png' },
          member: { role: 'OWNER' },
        },
        {
          tenant: { id: 'tenant_2', slug: 'beta', displayName: 'Beta Lab', avatarUrl: '/avatars/t/beta.png' },
          member: { role: 'ADMIN' },
        },
      ],
    });

    const { container } = renderAppShellFrame({ initialEntry: '/notifications' });

    const accountBtn = await screen.findByRole('button', { name: 'Alice' });
    const userAvatarImg = accountBtn.querySelector('img');
    expect(userAvatarImg?.getAttribute('src')).toBe('/avatars/u/alice.png');
    expect(userAvatarImg?.hasAttribute('data-sentry-unblock')).toBe(false);

    await user.click(accountBtn);
    const activeTenantTrigger = await screen.findByRole('menuitem', { name: 'Acme' });
    expect(activeTenantTrigger.querySelector('img')?.getAttribute('src')).toBe('/avatars/t/acme.png');
    expect(activeTenantTrigger.querySelector('[data-slot="avatar"]')?.getAttribute('data-shape')).toBe('square');

    await user.click(activeTenantTrigger);
    const betaMenuItem = await screen.findByRole('menuitem', { name: 'Beta Lab' });
    expect(betaMenuItem.querySelector('img')?.getAttribute('src')).toBe('/avatars/t/beta.png');
    expect(betaMenuItem.querySelector('[data-slot="avatar"]')?.getAttribute('data-shape')).toBe('square');
    expect(container.querySelector('img[src="/avatars/u/alice.png"]')?.hasAttribute('data-sentry-unblock')).toBe(false);

    cleanup();

    // Mobile viewport: SettingsOverlay mobile index tenant switcher renders square tenant avatar images.
    const matchMediaSpy = vi.spyOn(window, 'matchMedia').mockImplementation(
      (query: string) =>
        ({
          matches: query === MOBILE_VIEWPORT_MEDIA_QUERY,
          media: query,
          onchange: null,
          addListener: () => {},
          removeListener: () => {},
          addEventListener: () => {},
          removeEventListener: () => {},
          dispatchEvent: () => false,
        }) as MediaQueryList,
    );
    try {
      renderAppShellFrame({ initialEntry: '/notifications' });
      await user.click(await screen.findByRole('button', { name: 'Settings' }));
      const mobileDialog = await screen.findByRole('dialog');
      const acmeBtn = await within(mobileDialog).findByRole('button', { name: 'Acme' });
      const betaBtn = within(mobileDialog).getByRole('button', { name: 'Beta Lab' });
      expect(acmeBtn.querySelector('img')?.getAttribute('src')).toBe('/avatars/t/acme.png');
      expect(acmeBtn.querySelector('[data-slot="avatar"]')?.getAttribute('data-shape')).toBe('square');
      expect(betaBtn.querySelector('img')?.getAttribute('src')).toBe('/avatars/t/beta.png');
      expect(betaBtn.querySelector('[data-slot="avatar"]')?.getAttribute('data-shape')).toBe('square');
    } finally {
      matchMediaSpy.mockRestore();
    }
  });

  it('shows workspaces settings nav, resets return href on tenant switch, and unmounts workspaces on mobile back', async () => {
    const user = userEvent.setup();
    let isMobileViewport = false;
    const matchMediaSpy = mockMobileViewport(() => isMobileViewport);
    const mountSpy = vi.fn<() => void>();
    const unmountSpy = vi.fn<() => void>();

    function WorkspaceProbe() {
      return (
        <div
          data-testid="workspace-probe"
          ref={(node) => {
            if (node) mountSpy();
            return () => {
              if (node) unmountSpy();
            };
          }}
        >
          Workspaces Probe
        </div>
      );
    }

    try {
      mocks.getSiteMeta.mockResolvedValue({
        edition: 'oss',
        cellId: 'local',
        defaultLocale: 'en-US',
        supportedLocales: ['en-US'],
        capabilities: {
          tenancyMode: TenancyMode.MULTI,
          authMethods: ['password'],
          features: ['iam.multi_tenant', 'workspace'],
        },
      });
      mocks.listMyTenants.mockResolvedValue({
        items: [
          { tenant: { id: 'tenant_1', slug: 'acme', displayName: 'Acme' }, member: { role: 'MEMBER' } },
          { tenant: { id: 'tenant_2', slug: 'beta', displayName: 'Beta' }, member: { role: 'MEMBER' } },
        ],
      });

      isMobileViewport = true;
      const { router } = renderAppShellFrame({
        initialEntry: '/notifications?filter=unread',
        shellProps: {
          settingsGroups: ({ coreGroups }) =>
            coreGroups.map((group) =>
              group.id === 'team'
                ? {
                    ...group,
                    items: group.items.map((item) =>
                      item.id === 'workspaces' ? { ...item, render: () => <WorkspaceProbe /> } : item,
                    ),
                  }
                : group,
            ),
        },
      });

      expect(await screen.findByRole('button', { name: 'Settings' })).toBeTruthy();
      // No top-level terminal link in sidebar.
      expect(screen.queryByRole('link', { name: 'Workspace terminal' })).toBeNull();

      await router.navigate({ href: '/settings/workspaces' });
      expect(await screen.findByTestId('workspace-probe')).toBeTruthy();
      expect(mountSpy).toHaveBeenCalledTimes(1);

      // Mobile back unmounts workspaces immediately instead of waiting for fade-out animations.
      await user.click(screen.getByRole('button', { name: 'Back' }));
      await waitFor(() => {
        expect(screen.queryByTestId('workspace-probe')).toBeNull();
      });
      expect(unmountSpy).toHaveBeenCalledTimes(1);

      // Re-open workspaces, switch tenant, then close settings: return href resets to '/'.
      await user.click(screen.getByRole('button', { name: 'Workspaces' }));
      expect(await screen.findByTestId('workspace-probe')).toBeTruthy();
      act(() => {
        setActiveTenantId('tenant_2', { userId: 'user_1' });
      });
      await user.click(screen.getByRole('button', { name: 'Back' }));
      await user.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Close' }));
      await waitFor(() => {
        expect(router.state.location.href).toBe('/');
      });
    } finally {
      matchMediaSpy.mockRestore();
    }
  });

  it('resets return href and remounts settings section boundary when user changes within the same tenant or session ends', async () => {
    const user = userEvent.setup();
    const mountSpy = vi.fn<() => void>();
    const unmountSpy = vi.fn<() => void>();

    function WorkspaceIdentityProbe() {
      return (
        <div
          data-testid="workspace-identity-probe"
          ref={(node) => {
            if (node) mountSpy();
            return () => {
              if (node) unmountSpy();
            };
          }}
        >
          Workspace Identity Probe
        </div>
      );
    }

    setActiveTenantId('tenant_1', { userId: 'user_1' });
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'oss',
      cellId: 'local',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US'],
      capabilities: {
        tenancyMode: TenancyMode.MULTI,
        authMethods: ['password'],
        features: ['iam.multi_tenant', 'workspace'],
      },
    });
    mocks.listMyTenants.mockResolvedValue({
      items: [{ tenant: { id: 'tenant_1', slug: 'acme', displayName: 'Acme' }, member: { role: 'MEMBER' } }],
    });

    const { router } = renderAppShellFrame({
      initialEntry: '/notifications?filter=unread',
      shellProps: {
        settingsGroups: ({ coreGroups }) =>
          coreGroups.map((group) =>
            group.id === 'team'
              ? {
                  ...group,
                  items: group.items.map((item) =>
                    item.id === 'workspaces' ? { ...item, render: () => <WorkspaceIdentityProbe /> } : item,
                  ),
                }
              : group,
          ),
      },
    });

    expect(await screen.findByText('Alice')).toBeTruthy();
    await router.navigate({ href: '/settings/workspaces' });
    expect(await screen.findByTestId('workspace-identity-probe')).toBeTruthy();
    expect(mountSpy).toHaveBeenCalledTimes(1);

    // Switch user within the exact same tenant: SectionErrorBoundary resets/remounts and return href clears to '/'.
    act(() => {
      setActiveTenantId('tenant_1', { userId: 'user_2' });
    });
    await waitFor(() => {
      expect(mountSpy).toHaveBeenCalledTimes(2);
    });
    expect(unmountSpy).toHaveBeenCalledTimes(1);

    await user.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Close' }));
    await waitFor(() => {
      expect(router.state.location.href).toBe('/');
    });

    // Returning to a non-settings page and ending the session also resets the remembered return href to '/'.
    await router.navigate({ href: '/notifications?filter=unread' });
    await router.navigate({ href: '/settings/workspaces' });
    expect(await screen.findByTestId('workspace-identity-probe')).toBeTruthy();
    act(() => {
      window.dispatchEvent(
        new StorageEvent('storage', {
          key: PORTAL_LOGOUT_STORAGE_KEY,
          newValue: JSON.stringify({
            type: 'session_ended',
            eventId: 'evt-ws-logout-reset-1',
            senderId: 'other-tab',
            reason: 'logout',
            at: Date.now(),
          }),
        }),
      );
    });
    await user.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Close' }));
    await waitFor(() => {
      expect(router.state.location.href).toBe('/');
    });
  });
});
