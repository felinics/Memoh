import { TenancyMode } from '@memoh/api-sdk';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import {
  Outlet,
  RouterProvider,
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
} from '@tanstack/react-router';
import { cleanup, render, screen } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { setActiveTeamId } from '#shared/session/teamStore';
import { PortalNotFound, RequireFeatureRole } from './RoutePrimitives';

const mocks = vi.hoisted(() => ({
  getSiteMeta: vi.fn<() => Promise<unknown>>(),
  listMyTeams: vi.fn<() => Promise<unknown>>(),
}));

vi.mock('#shared/api/clients', () => ({
  siteClient: { getSiteMeta: mocks.getSiteMeta },
  teamClient: { listMyTeams: mocks.listMyTeams },
}));

function renderRouteTree(initialEntry: string) {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });

  const rootRoute = createRootRoute({
    component: () => <Outlet />,
    notFoundComponent: PortalNotFound,
  });
  const homeRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/',
    component: () => <div data-testid="home-route">Home</div>,
  });
  const gatedRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/protected',
    component: () => (
      <RequireFeatureRole requiredFeatures={['custom.module']} requiredRoles={['OWNER', 'ADMIN']}>
        <div data-testid="protected-route">Protected Content</div>
      </RequireFeatureRole>
    ),
  });

  const router = createRouter({
    routeTree: rootRoute.addChildren([homeRoute, gatedRoute]),
    history: createMemoryHistory({ initialEntries: [initialEntry] }),
    defaultNotFoundComponent: PortalNotFound,
  });

  return render(
    <QueryClientProvider client={qc}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  );
}

describe('RoutePrimitives', () => {
  beforeEach(() => {
    window.localStorage.clear();
    setActiveTeamId('team_1');
    vi.clearAllMocks();
  });

  afterEach(() => {
    setActiveTeamId(null);
    cleanup();
  });

  it('renders protected children when required feature and role match', async () => {
    mocks.getSiteMeta.mockResolvedValue({
      capabilities: {
        tenancyMode: TenancyMode.MULTI,
        authMethods: ['password'],
        features: ['custom.module'],
      },
    });
    mocks.listMyTeams.mockResolvedValue({
      items: [{ team: { id: 'team_1' }, member: { role: 'ADMIN' } }],
    });

    renderRouteTree('/protected');
    expect(await screen.findByTestId('protected-route')).toBeTruthy();
  });

  it('redirects to / when required role is missing', async () => {
    mocks.getSiteMeta.mockResolvedValue({
      capabilities: {
        tenancyMode: TenancyMode.MULTI,
        authMethods: ['password'],
        features: ['custom.module'],
      },
    });
    mocks.listMyTeams.mockResolvedValue({
      items: [{ team: { id: 'team_1' }, member: { role: 'MEMBER' } }],
    });

    renderRouteTree('/protected');
    expect(await screen.findByTestId('home-route')).toBeTruthy();
    expect(screen.queryByTestId('protected-route')).toBeNull();
  });

  it('redirects unknown routes to / via PortalNotFound and triggers GetSiteMeta', async () => {
    mocks.getSiteMeta.mockResolvedValue({ edition: 'oss' });

    renderRouteTree('/does-not-exist');
    expect(await screen.findByTestId('home-route')).toBeTruthy();
    expect(mocks.getSiteMeta).toHaveBeenCalledTimes(1);
  });
});
