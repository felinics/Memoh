import { create } from '@bufbuild/protobuf';
import {
  GetMFAStatusResponseSchema,
  GetMeResponseSchema,
  GetSiteMetaResponseSchema,
  GetUnreadCountResponseSchema,
  ListConversationsResponseSchema,
  ListMyTenantsResponseSchema,
  ListOAuthIdentitiesResponseSchema,
  SiteCapabilitiesSchema,
  TenantMemberSchema,
  TenantMembershipSchema,
  TenantSchema,
  TenancyMode,
  UserSchema,
} from '@memoh/api-sdk';
import {
  PortalEmbeddedRouteError,
  PortalProviders,
  PortalRouteError,
  accountClient,
  authClient,
  notificationClient,
  observationClient,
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
