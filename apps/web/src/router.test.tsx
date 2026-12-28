import { create } from '@bufbuild/protobuf';
import {
  EnvironmentAvailability,
  ExecutionPhase,
  ExecutionService,
  GetCurrentTenantResponseSchema,
  GetExecutionResponseSchema,
  GetMFAStatusResponseSchema,
  GetMeResponseSchema,
  GetSiteMetaResponseSchema,
  GetUnreadCountResponseSchema,
  ListConversationsResponseSchema,
  ListExecutionsResponseSchema,
  ListMyTenantsResponseSchema,
  ListOAuthIdentitiesResponseSchema,
  ListWorkspacesResponseSchema,
  SiteCapabilitiesSchema,
  TenantMemberSchema,
  TenantMembershipSchema,
  TenantSchema,
  TenancyMode,
  UserSchema,
  WorkspaceLifecycle,
  WorkspaceService,
} from '@memoh/api-sdk';
import {
  PortalEmbeddedRouteError,
  PortalProviders,
  PortalRouteError,
  accountClient,
  authClient,
  notificationClient,
  observationClient,
  portalTransport,
  setActiveLocale,
  setActiveTenantId,
  siteClient,
  tenantClient,
} from '@memoh/portal';
import { QueryClient } from '@tanstack/react-query';
import { RouterProvider, createMemoryHistory } from '@tanstack/react-router';
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { createOssRouter } from './router';

function createTestQueryClient() {
  return new QueryClient({
    defaultOptions: {
      queries: { retry: false },
      mutations: { retry: false },
    },
  });
}

function mockWorkspaceSession(permissions: string[], currentTenantId = 'tenant_oss_1') {
  const tenant = { id: 'tenant_oss_1', displayName: 'Local team' };
  vi.mocked(siteClient.getSiteMeta).mockResolvedValue(
    create(GetSiteMetaResponseSchema, {
      capabilities: { tenancyMode: TenancyMode.SINGLE, features: ['workspace'] },
    }),
  );
  vi.spyOn(accountClient, 'getMe').mockResolvedValue(create(GetMeResponseSchema, { user: { id: 'usr_oss_1' } }));
  vi.spyOn(tenantClient, 'listMyTenants').mockResolvedValue(
    create(ListMyTenantsResponseSchema, {
      items: [{ tenant, member: { role: 'MEMBER' } }],
    }),
  );
  vi.spyOn(tenantClient, 'getCurrentTenant').mockResolvedValue(
    create(GetCurrentTenantResponseSchema, {
      tenant: { ...tenant, id: currentTenantId },
      myRole: 'MEMBER',
      permissions,
    }),
  );
  vi.spyOn(notificationClient, 'getUnreadCount').mockResolvedValue(create(GetUnreadCountResponseSchema));
  return tenant;
}

function renderWorkspaceHost(path: string) {
  const queryClient = createTestQueryClient();
  const router = createOssRouter({ history: createMemoryHistory({ initialEntries: [path] }) });
  render(
    <PortalProviders queryClient={queryClient}>
      <RouterProvider router={router} />
    </PortalProviders>,
  );
  return { queryClient, router };
}

describe('OSS host router composition', () => {
  beforeEach(() => {
    vi.spyOn(observationClient, 'listConversations').mockResolvedValue(create(ListConversationsResponseSchema));
    setActiveLocale('en-US');
    setActiveTenantId(null);
    vi.spyOn(siteClient, 'getSiteMeta').mockResolvedValue(
      create(GetSiteMetaResponseSchema, {
        capabilities: create(SiteCapabilitiesSchema, {
          tenancyMode: TenancyMode.SINGLE,
          authMethods: ['password'],
          openSignup: false,
          features: ['notifications.in_app'],
        }),
      }),
    );
  });

  afterEach(() => {
    cleanup();
    setActiveTenantId(null);
    vi.restoreAllMocks();
  });

  it('renders LoginPage on /login', async () => {
    const queryClient = createTestQueryClient();
    const router = createOssRouter({
      history: createMemoryHistory({ initialEntries: ['/login'] }),
    });

    render(
      <PortalProviders queryClient={queryClient}>
        <RouterProvider router={router} />
      </PortalProviders>,
    );

    expect(await screen.findByRole('heading', { name: 'Sign in to Memoh' })).toBeTruthy();
    expect(await screen.findByLabelText(/email/i)).toBeTruthy();
    expect(await screen.findByRole('button', { name: /continue|sign in/i })).toBeTruthy();

    queryClient.clear();
  });

  it('renders LoginHelpPage publicly on /login/help with ?topic=mfa expanded and OSS CLI hint', async () => {
    vi.spyOn(accountClient, 'getMe').mockRejectedValue(new Error('unauthenticated'));
    const queryClient = createTestQueryClient();
    const router = createOssRouter({
      history: createMemoryHistory({ initialEntries: ['/login/help?topic=mfa&return_to=%2Fnotifications'] }),
    });

    render(
      <PortalProviders queryClient={queryClient}>
        <RouterProvider router={router} />
      </PortalProviders>,
    );

    expect(await screen.findByRole('heading', { name: 'Sign-in help' })).toBeTruthy();
    const mfaRegion = screen.getByRole('region', {
      name: 'Lost authenticator app, passkey, or recovery codes',
    });
    expect(mfaRegion.textContent).toContain('memoh-oss reset-mfa --email <email>');
    const backLink = screen.getByRole('link', { name: 'Back to sign in' });
    expect(backLink.getAttribute('href')).toBe('/login?return_to=%2Fnotifications');
    expect(router.state.location.pathname).toBe('/login/help');

    queryClient.clear();
  });

  it('opens workspaces inside settings without a top-level rail entry or starting a process', async () => {
    const tenant = mockWorkspaceSession(['workspace:use']);
    const rpc = vi.spyOn(portalTransport, 'unary').mockResolvedValue({
      stream: false,
      service: WorkspaceService,
      method: WorkspaceService.method.listWorkspaces,
      header: new Headers(),
      trailer: new Headers(),
      message: create(ListWorkspacesResponseSchema, { items: [{ id: 'ws_1', name: 'Team machine' }] }),
    });
    const { queryClient, router } = renderWorkspaceHost('/settings/workspaces');
    expect(await screen.findByText('Team machine')).toBeTruthy();
    expect(router.state.location.pathname).toBe('/settings/workspaces');
    expect(screen.queryByRole('link', { name: 'Workspace terminal' })).toBeNull();
    expect(rpc.mock.calls.map(([method]) => method.name)).toEqual(['ListWorkspaces']);
    expect(new Headers(rpc.mock.calls[0][3]).get('X-Memoh-Tenant-ID')).toBe(tenant.id);
    fireEvent.click(screen.getByRole('button', { name: 'Close' }));
    await waitFor(() => expect(router.state.location.pathname).toBe('/'));
    queryClient.clear();
  });

  it.each([WorkspaceLifecycle.REGISTERED, WorkspaceLifecycle.DISABLED])(
    'opens shared history without attaching to a process (lifecycle %s)',
    async (lifecycle) => {
      const tenant = mockWorkspaceSession(['workspace:use']);
      const workspace = {
        id: 'ws_1',
        name: 'Team machine',
        lifecycle,
        environment: {
          availability: EnvironmentAvailability.ONLINE,
          process: true,
          processInspection: true,
          pty: true,
        },
      };
      const execution = {
        workspaceId: workspace.id,
        executionId: 'exec_01h455vb4pex5vsknk084sn02q',
        initiatorId: 'usr_initiator',
        phase: ExecutionPhase.RUNNING,
      };
      const response = { stream: false, header: new Headers(), trailer: new Headers() } as const;
      const rpc = vi
        .spyOn(portalTransport, 'unary')
        .mockRejectedValue(new Error('Unexpected request'))
        .mockResolvedValueOnce({
          ...response,
          service: WorkspaceService,
          method: WorkspaceService.method.listWorkspaces,
          message: create(ListWorkspacesResponseSchema, { items: [workspace] }),
        })
        .mockResolvedValueOnce({
          ...response,
          service: ExecutionService,
          method: ExecutionService.method.listExecutions,
          message: create(ListExecutionsResponseSchema, { items: [execution] }),
        })
        .mockResolvedValueOnce({
          ...response,
          service: ExecutionService,
          method: ExecutionService.method.getExecution,
          message: create(GetExecutionResponseSchema, { execution }),
        });
      const stream = vi.spyOn(portalTransport, 'stream').mockRejectedValue(new Error('Unexpected stream'));
      const { queryClient, router } = renderWorkspaceHost('/settings/workspaces');

      expect(await screen.findByText(workspace.name)).toBeTruthy();
      expect(router.state.location.pathname).toBe('/settings/workspaces');
      const registered = lifecycle === WorkspaceLifecycle.REGISTERED;
      expect(Boolean(screen.queryByRole('button', { name: 'Open terminal' }))).toBe(registered);
      fireEvent.click(screen.getByRole('button', { name: 'Execution history' }));
      expect(await screen.findByText(execution.executionId)).toBeTruthy();
      expect(screen.getByText('Start confirmed, no result yet')).toBeTruthy();
      fireEvent.click(screen.getByRole('button', { name: 'Execution details' }));
      expect(await screen.findByText(/usr_initiator/)).toBeTruthy();
      expect(screen.getByText(execution.executionId)).toBeTruthy();
      for (const name of ['Resume terminal', 'Request stop']) {
        expect(Boolean(screen.queryByRole('button', { name }))).toBe(registered);
      }
      expect(screen.queryByRole('button', { name: 'View only' })).toBeNull();
      expect(rpc.mock.calls.map(([method]) => method.name)).toEqual([
        'ListWorkspaces',
        'ListExecutions',
        'GetExecution',
      ]);
      for (const [, , , headers] of rpc.mock.calls) {
        expect(new Headers(headers).get('X-Memoh-Tenant-ID')).toBe(tenant.id);
      }
      expect(rpc.mock.calls[1][4]).toMatchObject({ workspaceId: workspace.id });
      expect(rpc.mock.calls[2][4]).toMatchObject({ workspaceId: workspace.id, executionId: execution.executionId });
      expect(stream).not.toHaveBeenCalled();
      cleanup();
      queryClient.clear();
    },
  );

  it.each([
    { tenant: 'tenant_oss_1', permissions: [] },
    { tenant: 'tenant_oss_2', permissions: ['workspace:use'] },
  ])(
    'rejects direct workspace access without the shared scope or for another tenant: $tenant',
    async ({ tenant, permissions }) => {
      mockWorkspaceSession(permissions, tenant);
      const rpc = vi.spyOn(portalTransport, 'unary').mockRejectedValue(new Error('Unexpected request'));
      const stream = vi.spyOn(portalTransport, 'stream').mockRejectedValue(new Error('Unexpected stream'));
      const { queryClient, router } = renderWorkspaceHost('/workspace');
      await waitFor(() => expect(router.state.location.pathname).toBe('/settings/workspaces'));
      expect(await screen.findByText('Section unavailable')).toBeTruthy();
      expect(tenantClient.getCurrentTenant).toHaveBeenCalled();
      expect(screen.queryByRole('link', { name: 'Workspace terminal' })).toBeNull();
      expect(rpc).not.toHaveBeenCalled();
      expect(stream).not.toHaveBeenCalled();
      fireEvent.click(screen.getByRole('button', { name: 'Close' }));
      await waitFor(() => expect(router.state.location.pathname).toBe('/'));
      queryClient.clear();
    },
  );

  it('redirects legacy /workspace with valid team_id to /settings/workspaces and closes to / without looping', async () => {
    mockWorkspaceSession(['workspace:use']);
    vi.spyOn(portalTransport, 'unary').mockResolvedValue({
      stream: false,
      service: WorkspaceService,
      method: WorkspaceService.method.listWorkspaces,
      header: new Headers(),
      trailer: new Headers(),
      message: create(ListWorkspacesResponseSchema, { items: [{ id: 'ws_1', name: 'Team machine' }] }),
    });
    const { queryClient, router } = renderWorkspaceHost('/workspace?team_id=tenant_oss_1&extra=1');
    expect(await screen.findByText('Team machine')).toBeTruthy();
    await waitFor(() => expect(router.state.location.href).toBe('/settings/workspaces'));
    fireEvent.click(screen.getByRole('button', { name: 'Close' }));
    await waitFor(() => expect(router.state.location.pathname).toBe('/'));
    queryClient.clear();
  });

  it('exposes the session rail after closing the settings overlay at /settings/appearance', async () => {
    vi.spyOn(accountClient, 'getMe').mockResolvedValue(
      create(GetMeResponseSchema, {
        user: create(UserSchema, {
          id: 'usr_oss_1',
          email: 'owner@selfhosted.test',
          displayName: 'Self Hosted Owner',
        }),
      }),
    );
    vi.spyOn(tenantClient, 'listMyTenants').mockResolvedValue(
      create(ListMyTenantsResponseSchema, {
        items: [
          create(TenantMembershipSchema, {
            member: create(TenantMemberSchema, { role: 'OWNER' }),
            tenant: create(TenantSchema, {
              id: 'tenant_oss_1',
              status: 'ACTIVE',
              slug: 'default',
              displayName: 'Self Hosted Team',
            }),
          }),
        ],
      }),
    );
    vi.spyOn(notificationClient, 'getUnreadCount').mockResolvedValue(
      create(GetUnreadCountResponseSchema, { unreadCount: 0n }),
    );

    const queryClient = createTestQueryClient();
    const router = createOssRouter({
      history: createMemoryHistory({ initialEntries: ['/settings/appearance'] }),
    });

    const { container } = render(
      <PortalProviders queryClient={queryClient}>
        <RouterProvider router={router} />
      </PortalProviders>,
    );

    await waitFor(() => {
      expect(container.querySelector('[data-slot="sidebar-sessions-rail"]')).toBeTruthy();
      expect(container.querySelector('main h1')?.textContent).toBeTruthy();
    });

    const dialog = await screen.findByRole('dialog');
    expect(dialog.textContent).toContain('Appearance');
    expect(dialog.textContent).toContain('Account');
    expect(dialog.textContent).toContain('Team');
    expect(dialog.textContent).toContain('Model providers');
    expect(dialog.textContent).toContain('Notifications');
    expect(dialog.textContent).toContain('About');
    expect(router.state.location.pathname).toBe('/settings/appearance');

    fireEvent.click(screen.getByRole('button', { name: 'Close' }));
    const chatLink = await screen.findByRole('link', { name: 'Session' });
    expect(chatLink.getAttribute('href')).toBe('/chat');
    expect(chatLink.closest('[data-slot="sidebar-sessions-rail"]')).toBeTruthy();

    queryClient.clear();
  });

  it('redirects bare /settings to /settings/account and keeps /settings/email-change publicly reachable', async () => {
    vi.spyOn(accountClient, 'getMe').mockResolvedValue(
      create(GetMeResponseSchema, {
        user: create(UserSchema, {
          id: 'usr_oss_2',
          email: 'owner@selfhosted.test',
          displayName: 'Self Hosted Owner',
        }),
      }),
    );
    vi.spyOn(accountClient, 'getMFAStatus').mockResolvedValue(
      create(GetMFAStatusResponseSchema, {
        hasPassword: true,
        totpEnabled: false,
        passkeyCount: 0,
        recoveryCodesRemaining: 0,
      }),
    );
    vi.spyOn(accountClient, 'listOAuthIdentities').mockResolvedValue(
      create(ListOAuthIdentitiesResponseSchema, {
        items: [],
      }),
    );
    vi.spyOn(tenantClient, 'listMyTenants').mockResolvedValue(
      create(ListMyTenantsResponseSchema, {
        items: [
          create(TenantMembershipSchema, {
            member: create(TenantMemberSchema, { role: 'OWNER' }),
            tenant: create(TenantSchema, {
              id: 'tenant_oss_2',
              slug: 'workspace',
              displayName: 'Self Hosted Workspace',
            }),
          }),
        ],
      }),
    );
    vi.spyOn(notificationClient, 'getUnreadCount').mockResolvedValue(
      create(GetUnreadCountResponseSchema, { unreadCount: 0n }),
    );

    const queryClient = createTestQueryClient();
    const router = createOssRouter({
      history: createMemoryHistory({ initialEntries: ['/settings'] }),
    });

    render(
      <PortalProviders queryClient={queryClient}>
        <RouterProvider router={router} />
      </PortalProviders>,
    );

    await waitFor(() => {
      expect(router.state.location.pathname).toBe('/settings/account');
    });
    expect(await screen.findByRole('dialog')).toBeTruthy();
    queryClient.clear();
    cleanup();

    // Unauthenticated access to /settings/email-change?status=canceled must hit the public cancellation page.
    vi.spyOn(accountClient, 'getMe').mockRejectedValue(new Error('unauthenticated'));
    const publicQueryClient = createTestQueryClient();
    const publicRouter = createOssRouter({
      history: createMemoryHistory({ initialEntries: ['/settings/email-change?status=canceled'] }),
    });

    render(
      <PortalProviders queryClient={publicQueryClient}>
        <RouterProvider router={publicRouter} />
      </PortalProviders>,
    );

    expect(await screen.findByRole('heading', { name: 'Cancel email change' })).toBeTruthy();
    expect(screen.queryByRole('dialog')).toBeNull();
    expect(publicRouter.state.location.pathname).toBe('/settings/email-change');
    publicQueryClient.clear();
  });

  it('wires PortalRouteError on root/default router and renders safe error fallback without leaking raw JS error.message', async () => {
    const consoleErrorSpy = vi.spyOn(console, 'error').mockImplementation(() => {});
    const queryClient = createTestQueryClient();
    const router = createOssRouter({
      history: createMemoryHistory({ initialEntries: ['/login'] }),
    });

    expect(router.options.defaultErrorComponent).toBe(PortalRouteError);
    expect(router.routesById.__root__.options.errorComponent).toBe(PortalRouteError);
    expect(router.routesById['/_auth/_shell'].options.errorComponent).toBe(PortalEmbeddedRouteError);

    function ThrowingLoginRoute() {
      throw new Error('RAW_INTERNAL_JS_CRASH_SECRET');
    }
    router.routesById['/login'].update({ component: ThrowingLoginRoute });

    render(
      <PortalProviders queryClient={queryClient}>
        <RouterProvider router={router} />
      </PortalProviders>,
    );

    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toContain('Something went wrong');
    expect(alert.textContent).not.toContain('RAW_INTERNAL_JS_CRASH_SECRET');
    expect(screen.getByRole('button', { name: 'Retry' })).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Go to home' })).toBeTruthy();
    expect(consoleErrorSpy).toHaveBeenCalled();

    queryClient.clear();
  });

  it('renders PortalEmbeddedRouteError inside AppShellFrame when an authenticated shell route throws', async () => {
    const consoleErrorSpy = vi.spyOn(console, 'error').mockImplementation(() => {});
    vi.spyOn(accountClient, 'getMe').mockResolvedValue(
      create(GetMeResponseSchema, {
        user: create(UserSchema, {
          id: 'usr_oss_err',
          email: 'owner@selfhosted.test',
          displayName: 'Self Hosted Owner',
        }),
      }),
    );
    vi.spyOn(tenantClient, 'listMyTenants').mockResolvedValue(
      create(ListMyTenantsResponseSchema, {
        items: [
          create(TenantMembershipSchema, {
            member: create(TenantMemberSchema, { role: 'OWNER' }),
            tenant: create(TenantSchema, {
              id: 'tenant_oss_err',
              slug: 'default',
              displayName: 'Self Hosted Team',
            }),
          }),
        ],
      }),
    );
    vi.spyOn(notificationClient, 'getUnreadCount').mockResolvedValue(
      create(GetUnreadCountResponseSchema, { unreadCount: 0n }),
    );

    const queryClient = createTestQueryClient();
    const router = createOssRouter({
      history: createMemoryHistory({ initialEntries: ['/'] }),
    });

    function ThrowingHomeRoute() {
      throw new Error('SENSITIVE_SHELL_RENDER_MESSAGE');
    }
    router.routesById['/_auth/_shell/'].update({ component: ThrowingHomeRoute });

    render(
      <PortalProviders queryClient={queryClient}>
        <RouterProvider router={router} />
      </PortalProviders>,
    );

    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toContain('Something went wrong');
    expect(alert.textContent).not.toContain('SENSITIVE_SHELL_RENDER_MESSAGE');
    expect(consoleErrorSpy).toHaveBeenCalled();

    queryClient.clear();
  });

  it.each([
    '/login/help',
    '/login/mfa',
    '/login/magic',
    '/signup/complete',
    '/teams/invites/tok_pub',
    '/settings/email-change',
    '/unknown-public',
  ])('triggers GetSiteMeta once when landing directly on public route %s', async (entryPath) => {
    vi.spyOn(authClient, 'getPendingSignup').mockRejectedValue(new Error('expired'));
    vi.spyOn(tenantClient, 'inspectTenantInvitation').mockRejectedValue(new Error('invalid'));
    vi.spyOn(accountClient, 'getMe').mockRejectedValue(new Error('unauthenticated'));
    vi.spyOn(tenantClient, 'listMyTenants').mockRejectedValue(new Error('unauthenticated'));
    const getSiteMetaSpy = vi.mocked(siteClient.getSiteMeta);
    getSiteMetaSpy.mockClear();

    const queryClient = createTestQueryClient();
    const router = createOssRouter({
      history: createMemoryHistory({ initialEntries: [entryPath] }),
    });

    render(
      <PortalProviders queryClient={queryClient}>
        <RouterProvider router={router} />
      </PortalProviders>,
    );

    await waitFor(() => {
      expect(getSiteMetaSpy).toHaveBeenCalledTimes(1);
    });

    queryClient.clear();
  });
});
