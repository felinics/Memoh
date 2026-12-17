import { TenancyMode } from '@memoh/api-sdk';
import { MenuItem } from '@memoh/ui';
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
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { Sparkles } from 'lucide-react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { setActiveLocale } from '#shared/i18n';
import { getActiveTeamId, setActiveTeamId } from '#shared/session/teamStore';
import { AppShellFrame, type AppShellFrameProps } from './AppShellFrame';
import { PortalProviders } from './PortalProviders';

const mocks = vi.hoisted(() => ({
  getSiteMeta: vi.fn<() => Promise<unknown>>(),
  getMe: vi.fn<() => Promise<unknown>>(),
  listMyTeams: vi.fn<() => Promise<unknown>>(),
  getUnreadCount: vi.fn<() => Promise<unknown>>(),
  logout: vi.fn<() => Promise<unknown>>(),
}));

vi.mock('#shared/api/clients', () => ({
  siteClient: { getSiteMeta: mocks.getSiteMeta },
  accountClient: { getMe: mocks.getMe },
  teamClient: { listMyTeams: mocks.listMyTeams },
  notificationClient: { getUnreadCount: mocks.getUnreadCount },
  authClient: { logout: mocks.logout },
}));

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
  readonly onProviderTeamChanged?: (teamId: string) => void;
  readonly onProviderLoggedOut?: () => void;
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

  const router = createRouter({
    routeTree: rootRoute.addChildren([loginRoute, shellRoute.addChildren([homeRoute, notificationsRoute])]),
    history: createMemoryHistory({
      initialEntries: [options?.initialEntry ?? '/notifications'],
    }),
  });

  return render(
    <PortalProviders
      queryClient={qc}
      onTeamChanged={options?.onProviderTeamChanged}
      onLoggedOut={options?.onProviderLoggedOut}
    >
      <RouterProvider router={router} />
    </PortalProviders>,
  );
}

describe('AppShellFrame workspace skeleton, composition slots, and lifecycle hooks', () => {
  beforeEach(() => {
    window.localStorage.clear();
    setActiveLocale('en-US');
    setActiveTeamId('team_1');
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
    mocks.listMyTeams.mockResolvedValue({
      items: [{ team: { id: 'team_1', slug: 'acme', displayName: 'Acme' }, member: { role: 'OWNER' } }],
    });
    mocks.getUnreadCount.mockResolvedValue({ unreadCount: 3n });
    mocks.logout.mockResolvedValue({});
  });

  afterEach(() => {
    setActiveTeamId(null);
    cleanup();
  });

  it('keeps main sidebar free of legacy settings tabs and routes settings/notifications via UserAccountMenu & hash overlay', async () => {
    const user = userEvent.setup();
    renderAppShellFrame({ initialEntry: '/notifications' });

    expect((await screen.findByTestId('pathname')).textContent).toBe('/notifications');
    expect(await screen.findByText('Alice')).toBeTruthy();
    expect(screen.getByTestId('hash').textContent).toBe('');

    // Main sidebar stays a clean workspace rail skeleton with zero legacy settings/admin tabs.
    expect(screen.queryByRole('button', { name: 'Team & Members' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Account & Security' })).toBeNull();
    expect(screen.queryByRole('link', { name: 'Workspace' })).toBeNull();
    expect(screen.queryByRole('link', { name: 'Notifications' })).toBeNull();

    // UserAccountMenu exposes Notifications (with unread badge) opening #settings/notifications.
    await user.click(screen.getByRole('button', { name: 'Alice' }));
    const notificationsMenuItem = await screen.findByRole('menuitem', { name: /Notifications/ });
    expect(notificationsMenuItem.textContent).toContain('3');
    await user.click(notificationsMenuItem);

    await waitFor(() => {
      expect(screen.getByTestId('pathname').textContent).toBe('/notifications');
      expect(screen.getByTestId('hash').textContent).toBe('settings/notifications');
    });

    // Inside SettingsOverlay, switching to Team & Members updates hash while preserving pathname.
    const teamTab = await screen.findByRole('button', { name: 'Team & Members' });
    await user.click(teamTab);

    await waitFor(() => {
      expect(screen.getByTestId('pathname').textContent).toBe('/notifications');
      expect(screen.getByTestId('hash').textContent).toBe('settings/team');
    });

    // Cmd/Ctrl + , closes the overlay while preserving /notifications, then reopens #settings/account.
    fireEvent.keyDown(window, { key: ',', metaKey: true });

    await waitFor(() => {
      expect(screen.getByTestId('pathname').textContent).toBe('/notifications');
      expect(screen.getByTestId('hash').textContent).toBe('');
    });

    fireEvent.keyDown(window, { key: ',', ctrlKey: true });

    await waitFor(() => {
      expect(screen.getByTestId('pathname').textContent).toBe('/notifications');
      expect(screen.getByTestId('hash').textContent).toBe('settings/account');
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
            label: 'Workspace Modules',
            items: [
              {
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
    expect(screen.getByTestId('pathname').textContent).toBe('/notifications');
    expect(screen.getByTestId('hash').textContent).toBe('settings/custom-module');
  });

  it('notifies both PortalProviders and AppShellFrame lifecycle hooks on team switch and logout', async () => {
    const user = userEvent.setup();
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'oss',
      cellId: 'local',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US'],
      capabilities: {
        tenancyMode: TenancyMode.MULTI,
        authMethods: ['password'],
        features: ['iam.multi_team'],
      },
    });
    mocks.listMyTeams.mockResolvedValue({
      items: [
        { team: { id: 'team_1', slug: 'acme', displayName: 'Acme' }, member: { role: 'OWNER' } },
        { team: { id: 'team_2', slug: 'beta', displayName: 'Beta Lab' }, member: { role: 'ADMIN' } },
      ],
    });

    const onProviderTeamChanged = vi.fn<(teamId: string) => void>();
    const onShellTeamChanged = vi.fn<(teamId: string) => void>();
    const onProviderLoggedOut = vi.fn<() => void>();
    const onShellLoggedOut = vi.fn<() => void>();

    renderAppShellFrame({
      initialEntry: '/',
      onProviderTeamChanged,
      onProviderLoggedOut,
      shellProps: {
        onTeamChanged: onShellTeamChanged,
        onLoggedOut: onShellLoggedOut,
      },
    });

    const switcher = await screen.findByRole('button', { name: 'Acme' });
    await user.click(switcher);
    await user.click(await screen.findByRole('menuitem', { name: 'Beta Lab' }));

    await waitFor(() => {
      expect(getActiveTeamId()).toBe('team_2');
      expect(onProviderTeamChanged).toHaveBeenCalledWith('team_2');
      expect(onShellTeamChanged).toHaveBeenCalledWith('team_2');
    });

    await user.click(screen.getByRole('button', { name: 'Alice' }));
    await user.click(await screen.findByRole('menuitem', { name: 'Sign out' }));
    await user.click(await screen.findByRole('button', { name: 'Sign out' }));

    await waitFor(() => {
      expect(onProviderLoggedOut).toHaveBeenCalledTimes(1);
      expect(onShellLoggedOut).toHaveBeenCalledTimes(1);
      expect(screen.getByTestId('login-route')).toBeTruthy();
    });
  });

  it('unmasks static shell chrome and unblocks the brand logo while keeping user identity and team names masked', async () => {
    const user = userEvent.setup();
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'oss',
      cellId: 'local',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US'],
      capabilities: {
        tenancyMode: TenancyMode.MULTI,
        authMethods: ['password'],
        features: ['iam.multi_team'],
      },
    });
    mocks.listMyTeams.mockResolvedValue({
      items: [
        { team: { id: 'team_1', slug: 'acme', displayName: 'Acme Secret Team' }, member: { role: 'OWNER' } },
        { team: { id: 'team_2', slug: 'beta', displayName: 'Beta Private Lab' }, member: { role: 'ADMIN' } },
      ],
    });

    const { container } = renderAppShellFrame({ initialEntry: '/notifications' });

    const teamTrigger = await screen.findByRole('button', { name: 'Acme Secret Team' });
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

    // Dynamic team name and user identity remain masked by default.
    expect(teamTrigger.closest('[data-sentry-unmask]')).toBeNull();
    expect(screen.getByText('Alice').closest('[data-sentry-unmask]')).toBeNull();

    // Open user menu and verify static navigation items are unmasked while email/team entries stay masked.
    await user.click(screen.getByRole('button', { name: 'Alice' }));
    const settingsItem = await screen.findByRole('menuitem', { name: /Settings/ });
    const logoutItem = screen.getByRole('menuitem', { name: 'Sign out' });
    const switchTeamLabel = screen.getByText('Switch team');
    const emailEl = screen.getByText('alice@example.com');
    const menuTeamItem = screen.getByRole('menuitem', { name: 'Beta Private Lab' });

    expect(settingsItem.querySelector('[data-sentry-unmask]')).toBeTruthy();
    expect(logoutItem.querySelector('[data-sentry-unmask]')).toBeTruthy();
    expect(switchTeamLabel.closest('[data-sentry-unmask]')).toBeTruthy();
    expect(emailEl.closest('[data-sentry-unmask]')).toBeNull();
    expect(menuTeamItem.closest('[data-sentry-unmask]')).toBeNull();
    expect(menuTeamItem.querySelector('[data-sentry-unmask]')).toBeNull();

    // Open SettingsOverlay and verify static sidebar group & item labels are unmasked.
    await user.click(settingsItem);
    const teamNavBtn = await screen.findByRole('button', { name: 'Team & Members' });
    expect(teamNavBtn.querySelector('[data-sentry-unmask]')).toBeTruthy();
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
    const drawerTrigger = within(drawer).getByRole('button', { name: 'Alice' });
    expect(drawerTrigger.className).toContain('h-11');

    // Escape inside a portaled account menu only dismisses that menu, not the drawer behind it.
    await user.click(drawerTrigger);
    await screen.findByRole('menuitem', { name: /Settings/ });
    await user.keyboard('{Escape}');
    await waitFor(() => expect(screen.queryByRole('menuitem', { name: /Settings/ })).toBeNull());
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
});
