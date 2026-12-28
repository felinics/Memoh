import { MemohApiError, TenancyMode } from '@memoh/api-sdk';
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
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { setActiveTenantId } from '#shared/session/tenantStore';
import { PortalRouteError } from './PortalRouteError';
import {
  PortalNotFound,
  RequireFeatureRole,
  RouteFallback,
  createSettingsRoutes,
  createWorkspaceRoute,
  isLegacyWorkspacePathname,
} from './RoutePrimitives';

const mocks = vi.hoisted(() => ({
  getSiteMeta: vi.fn<() => Promise<unknown>>(),
  listMyTenants: vi.fn<() => Promise<unknown>>(),
}));

vi.mock('#shared/api/clients', () => ({
  siteClient: { getSiteMeta: mocks.getSiteMeta },
  tenantClient: { listMyTenants: mocks.listMyTenants },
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
    setActiveTenantId('tenant_1');
    vi.clearAllMocks();
  });

  afterEach(() => {
    setActiveTenantId(null);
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
    mocks.listMyTenants.mockResolvedValue({
      items: [{ tenant: { id: 'tenant_1' }, member: { role: 'ADMIN' } }],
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
    mocks.listMyTenants.mockResolvedValue({
      items: [{ tenant: { id: 'tenant_1' }, member: { role: 'MEMBER' } }],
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

  it('unmasks static copy in RouteFallback and PortalRouteError while keeping request IDs masked', () => {
    const { container, unmount } = render(<RouteFallback />);
    expect(container.querySelector('[data-sentry-unmask]')).toBeTruthy();
    unmount();

    const apiError = new MemohApiError({
      code: 'internal_error',
      kind: 'internal',
      status: 500,
      message: 'raw backend secret details',
      retryable: false,
      retryAfterMs: null,
      requestId: 'req_trace_sensitive_01',
      traceId: null,
      fieldViolations: [],
      metadata: {},
      cause: undefined,
    });

    render(<PortalRouteError error={apiError} reset={() => {}} onGoHome={() => {}} onReload={() => {}} />);

    const heading = screen.getByRole('heading', { level: 1 });
    const retryButton = screen.getByRole('button', { name: 'Retry' });
    const refIdCode = screen.getByText('req_trace_sensitive_01');

    expect(heading.closest('[data-sentry-unmask]')).toBeTruthy();
    expect(retryButton.closest('[data-sentry-unmask]')).toBeTruthy();
    expect(refIdCode.closest('[data-sentry-unmask]')).toBeNull();
  });

  it.each([
    { input: '/workspace', expected: '/settings/workspaces' },
    { input: '/workspace?team_id=tnt_01abc&foo=bar', expected: '/settings/workspaces?team_id=tnt_01abc' },
    { input: '/workspace?team_id=bad%20id&other=1', expected: '/settings/workspaces' },
  ])('redirects legacy $input to $expected before load using replace', async ({ input, expected }) => {
    const rootRoute = createRootRoute({ component: () => <Outlet /> });
    const legacyRoute = createWorkspaceRoute(() => rootRoute);
    const settingsRoutes = createSettingsRoutes(() => rootRoute, {
      backdropComponent: () => <div data-testid="settings-backdrop">Settings</div>,
    });
    const history = createMemoryHistory({ initialEntries: [input] });
    const router = createRouter({
      routeTree: rootRoute.addChildren([legacyRoute, ...settingsRoutes]),
      history,
    });

    render(<RouterProvider router={router} />);
    expect(await screen.findByTestId('settings-backdrop')).toBeTruthy();
    await waitFor(() => {
      expect(router.state.location.href).toBe(expected);
    });
    expect(history.length).toBe(1);
    expect(isLegacyWorkspacePathname('/workspace')).toBe(true);
    expect(isLegacyWorkspacePathname('/workspace/')).toBe(true);
    expect(isLegacyWorkspacePathname('/settings/workspaces')).toBe(false);
  });
});
