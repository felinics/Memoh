import { create } from '@bufbuild/protobuf';
import {
  GetMeResponseSchema,
  GetSiteMetaResponseSchema,
  GetUnreadCountResponseSchema,
  ListMyTeamsResponseSchema,
  SiteCapabilitiesSchema,
  TeamMemberSchema,
  TeamMembershipSchema,
  TeamSchema,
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
  setActiveLocale,
  setActiveTeamId,
  siteClient,
  teamClient,
} from '@memoh/portal';
import { QueryClient } from '@tanstack/react-query';
import { RouterProvider, createMemoryHistory } from '@tanstack/react-router';
import { cleanup, render, screen, waitFor } from '@testing-library/react';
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
    setActiveLocale('en-US');
    setActiveTeamId(null);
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
    setActiveTeamId(null);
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

  it('renders clean blank workspace rail on / and opens core SettingsOverlay on #settings/appearance', async () => {
    vi.spyOn(accountClient, 'getMe').mockResolvedValue(
      create(GetMeResponseSchema, {
        user: create(UserSchema, {
          id: 'usr_oss_1',
          email: 'owner@selfhosted.test',
          displayName: 'Self Hosted Owner',
        }),
      }),
    );
    vi.spyOn(teamClient, 'listMyTeams').mockResolvedValue(
      create(ListMyTeamsResponseSchema, {
        items: [
          create(TeamMembershipSchema, {
            member: create(TeamMemberSchema, { role: 'OWNER' }),
            team: create(TeamSchema, {
              id: 'team_oss_1',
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
      history: createMemoryHistory({ initialEntries: ['/#settings/appearance'] }),
    });

    const { container } = render(
      <PortalProviders queryClient={queryClient}>
        <RouterProvider router={router} />
      </PortalProviders>,
    );

    await waitFor(() => {
      expect(container.querySelector('[data-slot="sidebar-workspace-rail"]')).toBeTruthy();
      expect(container.querySelector('main h1')?.textContent).toBeTruthy();
    });

    const workspaceRail = container.querySelector('[data-slot="sidebar-workspace-rail"]');
    expect(workspaceRail?.childElementCount).toBe(0);

    const dialog = await screen.findByRole('dialog');
    expect(dialog.textContent).toContain('Appearance');
    expect(dialog.textContent).toContain('Account');
    expect(dialog.textContent).toContain('Team');
    expect(dialog.textContent).toContain('Notifications');
    expect(dialog.textContent).toContain('About');
    expect(router.state.location.pathname).toBe('/');

    queryClient.clear();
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
    vi.spyOn(teamClient, 'listMyTeams').mockResolvedValue(
      create(ListMyTeamsResponseSchema, {
        items: [
          create(TeamMembershipSchema, {
            member: create(TeamMemberSchema, { role: 'OWNER' }),
            team: create(TeamSchema, {
              id: 'team_oss_err',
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

  it.each(['/login/mfa', '/signup/complete', '/teams/invites/tok_pub', '/settings/email-change', '/unknown-public'])(
    'triggers GetSiteMeta once when landing directly on public route %s',
    async (entryPath) => {
      vi.spyOn(authClient, 'getPendingSignup').mockRejectedValue(new Error('expired'));
      vi.spyOn(teamClient, 'inspectTeamInvitation').mockRejectedValue(new Error('invalid'));
      vi.spyOn(accountClient, 'getMe').mockRejectedValue(new Error('unauthenticated'));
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
    },
  );
});
