import { TenancyMode } from '@memoh/api-sdk';
import { TooltipProvider, UiLabelsProvider } from '@memoh/ui';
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
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { PortalExtensionsProvider, resolvePortalExtensions } from '#shared/extensions/types';
import { setActiveLocale } from '#shared/i18n';
import { setActiveTeamId } from '#shared/session/teamStore';
import { AppShell } from './AppShell';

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

function renderAppShell(initialEntry = '/notifications') {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  const extensions = resolvePortalExtensions();

  const rootRoute = createRootRoute({
    component: () => <Outlet />,
  });
  const shellRoute = createRoute({
    getParentRoute: () => rootRoute,
    id: '_shell',
    component: AppShell,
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
    routeTree: rootRoute.addChildren([shellRoute.addChildren([homeRoute, notificationsRoute])]),
    history: createMemoryHistory({
      initialEntries: [initialEntry],
    }),
  });

  return render(
    <QueryClientProvider client={qc}>
      <UiLabelsProvider labels={{ close: 'Close', settings: 'Settings' }}>
        <TooltipProvider>
          <PortalExtensionsProvider extensions={extensions}>
            <RouterProvider router={router} />
          </PortalExtensionsProvider>
        </TooltipProvider>
      </UiLabelsProvider>
    </QueryClientProvider>,
  );
}

describe('AppShell workspace skeleton and hash settings overlay', () => {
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
  });

  afterEach(() => {
    setActiveTeamId(null);
    cleanup();
  });

  it('keeps main sidebar free of legacy settings tabs and routes settings/notifications via UserAccountMenu & hash overlay', async () => {
    const user = userEvent.setup();
    renderAppShell('/notifications');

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
});
