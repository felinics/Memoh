import { create } from '@bufbuild/protobuf';
import { TenancyMode, UserSchema } from '@memoh/api-sdk';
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
import { act, cleanup, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { setActiveLocale } from '#shared/i18n';
import { getActiveTeamId, readUserLastTeamId, setActiveTeamId, writeUserLastTeamId } from '#shared/session/teamStore';
import { AuthGuard } from './AuthGuard';
import { RouteFallback } from './RoutePrimitives';
import { UserAccountMenu } from './UserAccountMenu';

const mocks = vi.hoisted(() => ({
  getSiteMeta: vi.fn<() => Promise<unknown>>(),
  getMe: vi.fn<() => Promise<unknown>>(),
  listMyTeams: vi.fn<() => Promise<unknown>>(),
}));

vi.mock('#shared/api/clients', () => ({
  siteClient: { getSiteMeta: mocks.getSiteMeta },
  accountClient: { getMe: mocks.getMe },
  teamClient: { listMyTeams: mocks.listMyTeams },
}));

function renderGuardedRoute() {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });

  const rootRoute = createRootRoute({ component: () => <Outlet /> });
  const loginRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/login',
    component: () => <div data-testid="login-route">Login</div>,
  });
  const authRoute = createRoute({
    getParentRoute: () => rootRoute,
    id: '_auth',
    component: AuthGuard,
  });
  const homeRoute = createRoute({
    getParentRoute: () => authRoute,
    path: '/',
    component: () => <div data-testid="protected-content">Dashboard</div>,
  });

  const router = createRouter({
    routeTree: rootRoute.addChildren([loginRoute, authRoute.addChildren([homeRoute])]),
    history: createMemoryHistory({ initialEntries: ['/'] }),
  });

  return render(
    <QueryClientProvider client={qc}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  );
}

describe('AuthGuard, RouteFallback, and UserAccountMenu loading states', () => {
  beforeEach(() => {
    window.sessionStorage.clear();
    window.localStorage.clear();
    setActiveTeamId(null);
    setActiveLocale('en-US');
    vi.clearAllMocks();
  });

  afterEach(() => {
    setActiveTeamId(null);
    cleanup();
  });

  it('awaits siteMetaQuery before rendering protected outlet and handles teamsQuery errors with Retry', async () => {
    const user = userEvent.setup();
    let resolveSiteMeta!: (val: unknown) => void;
    mocks.getSiteMeta.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolveSiteMeta = resolve;
        }),
    );
    mocks.getMe.mockResolvedValue({ user: { id: 'usr_1', email: 'alice@example.com' } });
    mocks.listMyTeams.mockRejectedValueOnce(new Error('teams down')).mockResolvedValueOnce({
      items: [{ team: { id: 'team_1', slug: 'acme', displayName: 'Acme' }, member: { role: 'OWNER' } }],
    });

    renderGuardedRoute();

    // Wait while siteMetaQuery is pending: outlet must NOT render prematurely.
    expect(await screen.findByText('Loading…')).toBeTruthy();
    expect(screen.queryByTestId('protected-content')).toBeNull();

    resolveSiteMeta({
      capabilities: { tenancyMode: TenancyMode.SINGLE, authMethods: ['password'], features: [] },
    });

    // Teams query error displays Retry instead of falling through to outlet.
    const retryBtn = await screen.findByRole('button', { name: 'Retry' });
    expect(screen.queryByTestId('protected-content')).toBeNull();

    await user.click(retryBtn);
    expect(await screen.findByTestId('protected-content')).toBeTruthy();
  });

  it('renders accessible loading status in RouteFallback', () => {
    render(<RouteFallback />);
    const status = screen.getByRole('status');
    expect(status.textContent).toContain('Loading…');
  });

  it('keeps logout AlertDialog open with loading state until async onLogout settles and disables logout menu item', async () => {
    const user = userEvent.setup();
    let resolveLogout!: () => void;
    const onLogout = vi.fn<() => Promise<void>>(
      () =>
        new Promise<void>((resolve) => {
          resolveLogout = resolve;
        }),
    );

    render(
      <UiLabelsProvider labels={{ close: 'Close', copy: 'Copy', copied: 'Copied' }}>
        <UserAccountMenu
          user={create(UserSchema, { id: 'usr_1', email: 'alice@example.com', displayName: 'Alice' })}
          teams={[]}
          activeTeamId="team_1"
          capabilities={undefined}
          onSwitchTeam={() => undefined}
          onOpenSettings={() => undefined}
          onLogout={onLogout}
        />
      </UiLabelsProvider>,
    );

    await user.click(screen.getByRole('button', { name: 'Alice' }));
    await user.click(await screen.findByRole('menuitem', { name: 'Sign out' }));

    const confirmBtn = await screen.findByRole<HTMLButtonElement>('button', { name: 'Sign out' });
    await user.click(confirmBtn);

    await waitFor(() => {
      expect(onLogout).toHaveBeenCalledTimes(1);
      expect(confirmBtn.getAttribute('data-loading')).toBe('true');
      expect(screen.getByRole('alertdialog')).toBeTruthy();
    });

    // Attempting Escape while logging out must keep the dialog open.
    await user.keyboard('{Escape}');
    expect(screen.getByRole('alertdialog')).toBeTruthy();

    resolveLogout();
    await waitFor(() => {
      expect(screen.queryByRole('alertdialog')).toBeNull();
    });
  });

  it('reconciles explicit ?team_id= before rendering outlet and strips the one-shot query parameter via router', async () => {
    const observedTeams: (string | null)[] = [];
    const qc = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    });

    writeUserLastTeamId('usr_1', 'team_2');
    mocks.getSiteMeta.mockResolvedValue({
      capabilities: { tenancyMode: TenancyMode.MULTI, authMethods: ['password'], features: [] },
    });
    mocks.getMe.mockResolvedValue({
      user: { id: 'usr_1', email: 'alice@example.com' },
    });
    mocks.listMyTeams.mockResolvedValue({
      items: [
        { team: { id: 'team_1', slug: 'one', displayName: 'One', status: 'ACTIVE' }, member: { role: 'OWNER' } },
        { team: { id: 'team_2', slug: 'two', displayName: 'Two', status: 'ACTIVE' }, member: { role: 'ADMIN' } },
        { team: { id: 'team_3', slug: 'three', displayName: 'Three', status: 'ACTIVE' }, member: { role: 'MEMBER' } },
      ],
    });

    function ChildProbe() {
      observedTeams.push(getActiveTeamId());
      return <div data-testid="team-probe">{getActiveTeamId()}</div>;
    }

    const rootRoute = createRootRoute({ component: () => <Outlet /> });
    const authRoute = createRoute({ getParentRoute: () => rootRoute, id: '_auth', component: AuthGuard });
    const homeRoute = createRoute({ getParentRoute: () => authRoute, path: '/', component: ChildProbe });
    const router = createRouter({
      routeTree: rootRoute.addChildren([authRoute.addChildren([homeRoute])]),
      history: createMemoryHistory({ initialEntries: ['/?team_id=team_3&tab=overview'] }),
    });

    render(
      <QueryClientProvider client={qc}>
        <RouterProvider router={router} />
      </QueryClientProvider>,
    );

    expect((await screen.findByTestId('team-probe')).textContent).toBe('team_3');
    // Child component must NEVER have mounted with null or stale team ID.
    expect(observedTeams).toEqual(['team_3']);
    // One-shot ?team_id= is stripped from router location while preserving other query params and usr_1's local preference.
    expect(router.state.location.searchStr).toBe('?tab=overview');
    expect(readUserLastTeamId('usr_1')).toBe('team_2');
  });

  it('recalls same-browser localStorage preference for matching user and clears activeTeamId on zero teams', async () => {
    const qc = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    });

    writeUserLastTeamId('usr_1', 'team_2');
    mocks.getSiteMeta.mockResolvedValue({
      capabilities: { tenancyMode: TenancyMode.MULTI, authMethods: ['password'], features: [] },
    });
    mocks.getMe.mockResolvedValue({
      user: { id: 'usr_1', email: 'alice@example.com' },
    });
    mocks.listMyTeams.mockResolvedValueOnce({
      items: [
        { team: { id: 'team_1', slug: 'one', displayName: 'One', status: 'ACTIVE' }, member: { role: 'OWNER' } },
        { team: { id: 'team_2', slug: 'two', displayName: 'Two', status: 'ACTIVE' }, member: { role: 'ADMIN' } },
      ],
    });

    renderGuardedRoute();
    expect(await screen.findByTestId('protected-content')).toBeTruthy();
    expect(getActiveTeamId()).toBe('team_2');

    // When a user has zero teams, AuthGuard clears activeTeamId to null and still renders the protected route.
    cleanup();
    setActiveTeamId('team_2', { userId: 'usr_1' });
    mocks.listMyTeams.mockResolvedValueOnce({ items: [] });

    renderGuardedRoute();
    expect(await screen.findByTestId('protected-content')).toBeTruthy();
    expect(getActiveTeamId()).toBeNull();
    qc.clear();
  });

  it('recovers without spinner deadlock when activeTeamId is mutated to null or unknown post-mount', async () => {
    mocks.getSiteMeta.mockResolvedValue({
      capabilities: { tenancyMode: TenancyMode.MULTI, authMethods: ['password'], features: [] },
    });
    mocks.getMe.mockResolvedValue({
      user: { id: 'usr_1', email: 'alice@example.com' },
    });
    mocks.listMyTeams.mockResolvedValue({
      items: [{ team: { id: 'team_1', slug: 'one', displayName: 'One', status: 'ACTIVE' }, member: { role: 'OWNER' } }],
    });

    renderGuardedRoute();
    expect(await screen.findByTestId('protected-content')).toBeTruthy();
    expect(getActiveTeamId()).toBe('team_1');

    act(() => {
      setActiveTeamId(null);
    });
    expect(await screen.findByTestId('protected-content')).toBeTruthy();
    expect(getActiveTeamId()).toBe('team_1');

    act(() => {
      setActiveTeamId('team_removed', { userId: 'usr_1' });
    });
    expect(await screen.findByTestId('protected-content')).toBeTruthy();
    expect(getActiveTeamId()).toBe('team_1');
  });
});
