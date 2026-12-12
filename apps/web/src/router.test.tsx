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
  PortalProviders,
  accountClient,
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
});
