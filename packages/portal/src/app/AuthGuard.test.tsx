import { create } from '@bufbuild/protobuf';
import {
  MemohApiError,
  SiteCapabilitiesSchema,
  TenantMembershipSchema,
  TenantSchema,
  TenancyMode,
  UserSchema,
} from '@memoh/api-sdk';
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
import { toast } from 'sonner';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  PENDING_OAUTH_METHOD_STORAGE_KEY,
  readLastAuthMethod,
  setPendingOAuthMethod,
} from '#shared/auth/lastAuthMethod';
import { getMessages, setActiveLocale } from '#shared/i18n';
import { PORTAL_LOGIN_STORAGE_KEY } from '#shared/session/sessionSync';
import {
  getActiveTenantId,
  readUserLastTenantId,
  setActiveTenantId,
  writeUserLastTenantId,
} from '#shared/session/tenantStore';
import { AuthGuard } from './AuthGuard';
import { RouteFallback } from './RoutePrimitives';
import { UserAccountMenu } from './UserAccountMenu';

const mocks = vi.hoisted(() => ({
  getSiteMeta: vi.fn<() => Promise<unknown>>(),
  getMe: vi.fn<() => Promise<unknown>>(),
  listMyTenants: vi.fn<() => Promise<unknown>>(),
}));

vi.mock('#shared/api/clients', () => ({
  siteClient: { getSiteMeta: mocks.getSiteMeta },
  accountClient: { getMe: mocks.getMe },
  tenantClient: { listMyTenants: mocks.listMyTenants },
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
    setActiveTenantId(null);
    setActiveLocale('en-US');
    vi.clearAllMocks();
  });

  afterEach(() => {
    setActiveTenantId(null);
    cleanup();
  });

  it('awaits siteMetaQuery before rendering protected outlet and handles tenantsQuery errors with Retry', async () => {
    const user = userEvent.setup();
    let resolveSiteMeta!: (val: unknown) => void;
    mocks.getSiteMeta.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolveSiteMeta = resolve;
        }),
    );
    mocks.getMe.mockResolvedValue({ user: { id: 'usr_1', email: 'alice@example.com' } });
    mocks.listMyTenants.mockRejectedValueOnce(new Error('tenants down')).mockResolvedValueOnce({
      items: [{ tenant: { id: 'tenant_1', slug: 'acme', displayName: 'Acme' }, member: { role: 'OWNER' } }],
    });

    renderGuardedRoute();

    // Wait while siteMetaQuery is pending: outlet must NOT render prematurely.
    expect(await screen.findByText('Loading…')).toBeTruthy();
    expect(screen.queryByTestId('protected-content')).toBeNull();

    resolveSiteMeta({
      capabilities: { tenancyMode: TenancyMode.SINGLE, authMethods: ['password'], features: [] },
    });

    // Tenants query error displays Retry instead of falling through to outlet.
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
          tenants={[]}
          activeTenantId="tenant_1"
          capabilities={undefined}
          onSwitchTenant={() => undefined}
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

  it('keeps logout AlertDialog open and retryable when confirmed logout rejects', async () => {
    const user = userEvent.setup();
    const onLogout = vi
      .fn<() => Promise<void>>()
      .mockRejectedValueOnce(new Error('network down'))
      .mockResolvedValueOnce(undefined);

    render(
      <UiLabelsProvider labels={{ close: 'Close', copy: 'Copy', copied: 'Copied' }}>
        <UserAccountMenu
          user={create(UserSchema, { id: 'usr_1', email: 'alice@example.com', displayName: 'Alice' })}
          tenants={[]}
          activeTenantId="tenant_1"
          capabilities={undefined}
          onSwitchTenant={() => undefined}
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
      expect(confirmBtn.getAttribute('data-loading')).toBeNull();
      expect(screen.getByRole('alertdialog')).toBeTruthy();
    });

    await user.click(confirmBtn);
    await waitFor(() => {
      expect(onLogout).toHaveBeenCalledTimes(2);
      expect(screen.queryByRole('alertdialog')).toBeNull();
    });
  });

  it('renders a scrollable tenant submenu with active-tenant trigger, tenant switch, and create-tenant action in multi-tenant mode', async () => {
    const user = userEvent.setup();
    const onSwitchTenant = vi.fn<(tenantId: string) => void>();
    const onOpenSettings = vi.fn<(section?: string, query?: unknown) => void>();
    const tenants = Array.from({ length: 12 }, (_, idx) =>
      create(TenantMembershipSchema, {
        tenant: create(TenantSchema, {
          id: `tenant_${idx + 1}`,
          slug: `tenant-${idx + 1}`,
          displayName: `Tenant ${idx + 1}`,
        }),
      }),
    );

    render(
      <UiLabelsProvider labels={{ close: 'Close', copy: 'Copy', copied: 'Copied' }}>
        <UserAccountMenu
          user={create(UserSchema, { id: 'usr_1', email: 'alice@example.com', displayName: 'Alice' })}
          tenants={tenants}
          activeTenantId="tenant_1"
          capabilities={create(SiteCapabilitiesSchema, {
            tenancyMode: TenancyMode.MULTI,
            features: ['iam.multi_tenant'],
          })}
          onSwitchTenant={onSwitchTenant}
          onOpenSettings={onOpenSettings}
          onLogout={() => undefined}
        />
      </UiLabelsProvider>,
    );

    await user.click(screen.getByRole('button', { name: 'Alice' }));
    // Flat inline tenant items must not crowd the main user menu.
    expect(screen.queryByRole('menuitem', { name: 'Tenant 2' })).toBeNull();

    const submenuTrigger = await screen.findByRole('menuitem', { name: 'Tenant 1' });
    await user.click(submenuTrigger);

    const tenant2Item = await screen.findByRole('menuitem', { name: 'Tenant 2' });
    const submenuPopup = tenant2Item.closest('[role="menu"]');
    expect(submenuPopup?.className).toContain('w-64');
    expect(submenuPopup?.className).toContain('max-h-72');
    expect(submenuPopup?.className).toContain('overflow-y-auto');

    await user.click(tenant2Item);
    expect(onSwitchTenant).toHaveBeenCalledWith('tenant_2');
    await waitFor(() => {
      expect(screen.queryByRole('menuitem', { name: 'Tenant 2' })).toBeNull();
    });

    await user.click(screen.getByRole('button', { name: 'Alice' }));
    await user.click(await screen.findByRole('menuitem', { name: 'Tenant 1' }));
    await user.click(await screen.findByRole('menuitem', { name: 'Create team' }));
    expect(onOpenSettings).toHaveBeenCalledWith('team', { modal: 'create-team' });
  });

  it('reconciles explicit ?team_id= before rendering outlet and strips the one-shot query parameter via router', async () => {
    const observedTenants: (string | null)[] = [];
    const qc = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    });

    writeUserLastTenantId('usr_1', 'tenant_2');
    mocks.getSiteMeta.mockResolvedValue({
      capabilities: { tenancyMode: TenancyMode.MULTI, authMethods: ['password'], features: [] },
    });
    mocks.getMe.mockResolvedValue({
      user: { id: 'usr_1', email: 'alice@example.com' },
    });
    mocks.listMyTenants.mockResolvedValue({
      items: [
        { tenant: { id: 'tenant_1', slug: 'one', displayName: 'One', status: 'ACTIVE' }, member: { role: 'OWNER' } },
        { tenant: { id: 'tenant_2', slug: 'two', displayName: 'Two', status: 'ACTIVE' }, member: { role: 'ADMIN' } },
        {
          tenant: { id: 'tenant_3', slug: 'three', displayName: 'Three', status: 'ACTIVE' },
          member: { role: 'MEMBER' },
        },
      ],
    });

    function ChildProbe() {
      observedTenants.push(getActiveTenantId());
      return <div data-testid="tenant-probe">{getActiveTenantId()}</div>;
    }

    const rootRoute = createRootRoute({ component: () => <Outlet /> });
    const authRoute = createRoute({ getParentRoute: () => rootRoute, id: '_auth', component: AuthGuard });
    const homeRoute = createRoute({ getParentRoute: () => authRoute, path: '/', component: ChildProbe });
    const router = createRouter({
      routeTree: rootRoute.addChildren([authRoute.addChildren([homeRoute])]),
      history: createMemoryHistory({ initialEntries: ['/?team_id=tenant_3&tab=overview'] }),
    });

    render(
      <QueryClientProvider client={qc}>
        <RouterProvider router={router} />
      </QueryClientProvider>,
    );

    expect((await screen.findByTestId('tenant-probe')).textContent).toBe('tenant_3');
    // Child component must NEVER have mounted with null or stale tenant ID.
    expect(observedTenants).toEqual(['tenant_3']);
    // One-shot ?team_id= is stripped from router location while preserving other query params and usr_1's local preference.
    expect(router.state.location.searchStr).toBe('?tab=overview');
    expect(readUserLastTenantId('usr_1')).toBe('tenant_2');
  });

  it('recalls same-browser localStorage preference for matching user and clears activeTenantId on zero tenants', async () => {
    const qc = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    });

    writeUserLastTenantId('usr_1', 'tenant_2');
    mocks.getSiteMeta.mockResolvedValue({
      capabilities: { tenancyMode: TenancyMode.MULTI, authMethods: ['password'], features: [] },
    });
    mocks.getMe.mockResolvedValue({
      user: { id: 'usr_1', email: 'alice@example.com' },
    });
    mocks.listMyTenants.mockResolvedValueOnce({
      items: [
        { tenant: { id: 'tenant_1', slug: 'one', displayName: 'One', status: 'ACTIVE' }, member: { role: 'OWNER' } },
        { tenant: { id: 'tenant_2', slug: 'two', displayName: 'Two', status: 'ACTIVE' }, member: { role: 'ADMIN' } },
      ],
    });

    renderGuardedRoute();
    expect(await screen.findByTestId('protected-content')).toBeTruthy();
    expect(getActiveTenantId()).toBe('tenant_2');

    // When a user has zero tenants, AuthGuard clears activeTenantId to null and still renders the protected route.
    cleanup();
    setActiveTenantId('tenant_2', { userId: 'usr_1' });
    mocks.listMyTenants.mockResolvedValueOnce({ items: [] });

    renderGuardedRoute();
    expect(await screen.findByTestId('protected-content')).toBeTruthy();
    expect(getActiveTenantId()).toBeNull();
    qc.clear();
  });

  it('recovers without spinner deadlock when activeTenantId is mutated to null or unknown post-mount', async () => {
    mocks.getSiteMeta.mockResolvedValue({
      capabilities: { tenancyMode: TenancyMode.MULTI, authMethods: ['password'], features: [] },
    });
    mocks.getMe.mockResolvedValue({
      user: { id: 'usr_1', email: 'alice@example.com' },
    });
    mocks.listMyTenants.mockResolvedValue({
      items: [
        { tenant: { id: 'tenant_1', slug: 'one', displayName: 'One', status: 'ACTIVE' }, member: { role: 'OWNER' } },
      ],
    });

    renderGuardedRoute();
    expect(await screen.findByTestId('protected-content')).toBeTruthy();
    expect(getActiveTenantId()).toBe('tenant_1');

    act(() => {
      setActiveTenantId(null);
    });
    expect(await screen.findByTestId('protected-content')).toBeTruthy();
    expect(getActiveTenantId()).toBe('tenant_1');

    act(() => {
      setActiveTenantId('tenant_removed', { userId: 'usr_1' });
    });
    expect(await screen.findByTestId('protected-content')).toBeTruthy();
    expect(getActiveTenantId()).toBe('tenant_1');
  });

  it('fails closed on inaccessible ?team_id=, keeps current valid tenant, scrubs query param, and emits localized warning toast', async () => {
    const toastWarningSpy = vi.spyOn(toast, 'warning').mockImplementation(() => 'toast-id');
    const qc = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    });

    setActiveTenantId('tenant_1', { userId: 'usr_1' });
    mocks.getSiteMeta.mockResolvedValue({
      capabilities: { tenancyMode: TenancyMode.MULTI, authMethods: ['password'], features: [] },
    });
    mocks.getMe.mockResolvedValue({
      user: { id: 'usr_1', email: 'alice@example.com' },
    });
    mocks.listMyTenants.mockResolvedValue({
      items: [
        { tenant: { id: 'tenant_1', slug: 'one', displayName: 'One', status: 'ACTIVE' }, member: { role: 'OWNER' } },
        { tenant: { id: 'tenant_2', slug: 'two', displayName: 'Two', status: 'ACTIVE' }, member: { role: 'ADMIN' } },
      ],
    });

    const rootRoute = createRootRoute({ component: () => <Outlet /> });
    const authRoute = createRoute({ getParentRoute: () => rootRoute, id: '_auth', component: AuthGuard });
    const homeRoute = createRoute({
      getParentRoute: () => authRoute,
      path: '/',
      component: () => <div data-testid="tenant-probe">{getActiveTenantId()}</div>,
    });
    const router = createRouter({
      routeTree: rootRoute.addChildren([authRoute.addChildren([homeRoute])]),
      history: createMemoryHistory({ initialEntries: ['/?team_id=tenant_foreign_999&tab=security'] }),
    });

    try {
      render(
        <QueryClientProvider client={qc}>
          <RouterProvider router={router} />
        </QueryClientProvider>,
      );

      expect((await screen.findByTestId('tenant-probe')).textContent).toBe('tenant_1');
      expect(getActiveTenantId()).toBe('tenant_1');
      expect(router.state.location.searchStr).toBe('?tab=security');
      expect(toastWarningSpy).toHaveBeenCalledTimes(1);
      expect(toastWarningSpy).toHaveBeenCalledWith(getMessages('en-US').tenant_deepLinkAccessDenied());
    } finally {
      toastWarningSpy.mockRestore();
      qc.clear();
    }
  });

  it('starts ListMyTenants in parallel with GetMe before GetMe resolves', async () => {
    let resolveMe!: (val: unknown) => void;
    let resolveTenants!: (val: unknown) => void;
    mocks.getSiteMeta.mockResolvedValue({
      capabilities: { tenancyMode: TenancyMode.SINGLE, authMethods: ['password'], features: [] },
    });
    mocks.getMe.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolveMe = resolve;
        }),
    );
    mocks.listMyTenants.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolveTenants = resolve;
        }),
    );

    renderGuardedRoute();

    // Both GetMe and ListMyTenants must be in flight concurrently without waiting on GetMe.
    await waitFor(() => {
      expect(mocks.getMe).toHaveBeenCalledTimes(1);
      expect(mocks.listMyTenants).toHaveBeenCalledTimes(1);
    });
    expect(screen.queryByTestId('protected-content')).toBeNull();

    resolveTenants({
      items: [{ tenant: { id: 'tenant_parallel', slug: 'acme', displayName: 'Acme' }, member: { role: 'OWNER' } }],
    });
    resolveMe({ user: { id: 'usr_parallel', email: 'alice@example.com' } });

    expect(await screen.findByTestId('protected-content')).toBeTruthy();
    expect(getActiveTenantId()).toBe('tenant_parallel');
  });

  it('redirects cleanly to /login when parallel GetMe and ListMyTenants both return 401', async () => {
    const unauthError = new MemohApiError({
      kind: 'unauthenticated',
      code: 'iam.unauthenticated',
      status: 401,
      message: 'Session required',
      retryable: false,
      retryAfterMs: null,
      requestId: null,
      traceId: null,
      fieldViolations: [],
      metadata: {},
      cause: undefined,
    });
    mocks.getSiteMeta.mockResolvedValue({
      capabilities: { tenancyMode: TenancyMode.SINGLE, authMethods: ['password'], features: [] },
    });
    mocks.getMe.mockRejectedValueOnce(unauthError);
    mocks.listMyTenants.mockRejectedValueOnce(unauthError);

    renderGuardedRoute();

    expect(await screen.findByTestId('login-route')).toBeTruthy();
    expect(screen.queryByTestId('protected-content')).toBeNull();
  });

  it('consumes pending OAuth method, persists lastAuthMethod, and broadcasts session start on OAuth landing', async () => {
    setPendingOAuthMethod('github');
    mocks.getSiteMeta.mockResolvedValue({
      capabilities: { tenancyMode: TenancyMode.SINGLE, authMethods: ['oauth_github'], features: [] },
    });
    mocks.getMe.mockResolvedValue({
      user: { id: 'usr_oauth_landing', email: 'oauth@example.com' },
    });
    mocks.listMyTenants.mockResolvedValue({
      items: [{ tenant: { id: 'tenant_1', slug: 'acme', displayName: 'Acme' }, member: { role: 'OWNER' } }],
    });

    renderGuardedRoute();

    expect(await screen.findByTestId('protected-content')).toBeTruthy();
    expect(readLastAuthMethod()).toBe('oauth_github');
    expect(window.sessionStorage.getItem(PENDING_OAUTH_METHOD_STORAGE_KEY)).toBeNull();
    expect(window.localStorage.getItem(PORTAL_LOGIN_STORAGE_KEY)).toContain('"userId":"usr_oauth_landing"');

    // Ordinary reloads without a pending OAuth marker do not emit redundant login broadcasts.
    cleanup();
    window.localStorage.removeItem(PORTAL_LOGIN_STORAGE_KEY);
    renderGuardedRoute();
    expect(await screen.findByTestId('protected-content')).toBeTruthy();
    expect(window.localStorage.getItem(PORTAL_LOGIN_STORAGE_KEY)).toBeNull();
  });
});
