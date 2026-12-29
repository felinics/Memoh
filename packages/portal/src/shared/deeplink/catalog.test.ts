import { describe, expect, it } from 'vitest';
import {
  DEFAULT_SETTINGS_SECTION,
  OSS_ACCOUNT_MODALS,
  OSS_DEEP_LINK_ANCHORS,
  OSS_DEEP_LINK_CATALOG,
  OSS_LOGIN_HELP_TOPICS,
  OSS_NOTIFICATIONS_FILTERS,
  OSS_NOTIFICATIONS_TABS,
  OSS_SETTINGS_SECTIONS,
  OSS_TENANT_MODALS,
  PORTAL_ROUTE_PATHS,
  buildDeepLinkUrl,
  inferNotificationsTabFromSearch,
  isOssSettingsSection,
  ossPortalHref,
  parseAccountSettingsSearch,
  parseAppearanceSettingsSearch,
  parseLoginHelpSearch,
  parseNotificationsSearch,
  parseSettingsPathname,
  parseSettingsRouteSearch,
  parseTenantSettingsSearch,
} from './catalog';

describe('OSS deep-link catalog, parsers, and builders', () => {
  it('keeps route paths, sections, tabs, modals, anchors, and metadata catalog self-consistent', () => {
    expect(OSS_SETTINGS_SECTIONS).toEqual([
      'account',
      'team',
      'providers',
      'mcp',
      'schedules',
      'workspaces',
      'notifications',
      'appearance',
      'about',
    ]);
    expect(OSS_NOTIFICATIONS_TABS).toEqual(['inbox', 'preferences']);
    expect(OSS_NOTIFICATIONS_FILTERS).toEqual(['all', 'unread']);
    expect(OSS_TENANT_MODALS).toEqual(['invite', 'create-team']);
    expect(OSS_ACCOUNT_MODALS).toEqual(['mfa-setup']);
    expect(OSS_LOGIN_HELP_TOPICS).toEqual([
      'otp',
      'mfa',
      'email-change',
      'team-suspended',
      'owner-unreachable',
      'account-access',
    ]);
    expect(PORTAL_ROUTE_PATHS.loginHelp).toBe('/login/help');
    expect(PORTAL_ROUTE_PATHS.loginMagic).toBe('/login/magic');
    expect(PORTAL_ROUTE_PATHS.settingsWorkspaces).toBe('/settings/workspaces');
    expect(OSS_DEEP_LINK_ANCHORS).toHaveLength(18);

    const catalogIds = OSS_DEEP_LINK_CATALOG.map((entry) => entry.id);
    const catalogPaths = OSS_DEEP_LINK_CATALOG.map((entry) => entry.path);
    expect(new Set(catalogIds).size).toBe(catalogIds.length);
    expect(new Set(catalogPaths).size).toBe(catalogPaths.length);

    const catalogPathSet = new Set(catalogPaths);
    expect(catalogPathSet.has('/workspace')).toBe(false);
    for (const routePath of Object.values(PORTAL_ROUTE_PATHS)) {
      expect(catalogPathSet.has(routePath)).toBe(true);
    }

    for (const entry of OSS_DEEP_LINK_CATALOG) {
      expect(entry.path.startsWith('/')).toBe(true);
      expect(entry.path).not.toContain('#');
    }

    const catalogAnchors = new Set(OSS_DEEP_LINK_CATALOG.flatMap((entry) => entry.anchors));
    for (const anchor of OSS_DEEP_LINK_ANCHORS) {
      expect(catalogAnchors.has(anchor)).toBe(true);
    }
    expect(catalogAnchors.size).toBe(OSS_DEEP_LINK_ANCHORS.length);

    const accountEntry = OSS_DEEP_LINK_CATALOG.find((entry) => entry.id === 'settings.account');
    expect(accountEntry?.allowedParams).toEqual(['team_id', 'modal', 'focus', 'error', 'oauth_linked']);
    expect(accountEntry?.allowedParams).not.toContain('tab');

    const catalogModals = new Set(OSS_DEEP_LINK_CATALOG.flatMap((entry) => entry.modals));
    for (const modal of [...OSS_ACCOUNT_MODALS, ...OSS_TENANT_MODALS]) {
      expect(catalogModals.has(modal)).toBe(true);
    }
  });

  it('parses canonical settings pathnames while excluding public /settings/email-change', () => {
    expect(parseSettingsPathname('/settings')).toEqual({ isSettingsRoute: true, section: null });
    expect(parseSettingsPathname('/settings/')).toEqual({ isSettingsRoute: true, section: null });
    expect(parseSettingsPathname('/settings/account')).toEqual({ isSettingsRoute: true, section: 'account' });
    expect(parseSettingsPathname('/settings/team/extra')).toEqual({ isSettingsRoute: true, section: 'team' });
    expect(parseSettingsPathname('/settings/email-change')).toEqual({ isSettingsRoute: false, section: null });
    expect(parseSettingsPathname('/notifications')).toEqual({ isSettingsRoute: false, section: null });
    expect(parseSettingsPathname('/')).toEqual({ isSettingsRoute: false, section: null });

    expect(isOssSettingsSection('account')).toBe(true);
    expect(isOssSettingsSection('custom')).toBe(false);
    expect(DEFAULT_SETTINGS_SECTION).toBe('account');
  });

  it('sanitizes invalid search params safely to undefined without throwing', () => {
    expect(
      parseAccountSettingsSearch({ tab: 'invalid', modal: 'bad', focus: 'team.members', team_id: 'tnt_1' }),
    ).toEqual({ team_id: 'tnt_1' });
    expect(
      parseAccountSettingsSearch({
        tab: 'security',
        modal: 'mfa-setup',
        focus: 'account.security.mfa',
      }),
    ).toEqual({
      modal: 'mfa-setup',
      focus: 'account.security.mfa',
    });

    expect(parseAccountSettingsSearch({ error: 'iam.oauth_already_linked', oauth_linked: 'github' })).toEqual({
      error: 'iam.oauth_already_linked',
      oauth_linked: 'github',
    });
    expect(parseAccountSettingsSearch({ error: '<script>alert(1)</script>', oauth_linked: 'Git Hub!' })).toEqual({});
    expect(parseAccountSettingsSearch({ error: 'access_denied', oauth_linked: '' })).toEqual({
      error: 'access_denied',
    });

    expect(parseAccountSettingsSearch({ focus: 'account.oauth' })).toEqual({ focus: 'account.oauth' });
    expect(parseAccountSettingsSearch({ focus: 'account.danger' })).toEqual({ focus: 'account.danger' });

    expect(parseTenantSettingsSearch({ modal: 'invite', focus: 'team.members' })).toEqual({
      modal: 'invite',
      focus: 'team.members',
    });
    expect(parseTenantSettingsSearch({ focus: 'team.invitations' })).toEqual({ focus: 'team.invitations' });
    expect(parseTenantSettingsSearch({ focus: 'team.api-keys' })).toEqual({ focus: 'team.api-keys' });
    expect(parseTenantSettingsSearch({ focus: 'team.lifecycle' })).toEqual({ focus: 'team.lifecycle' });
    expect(parseTenantSettingsSearch({ modal: 'delete-all', focus: 'account.profile' })).toEqual({});

    expect(
      parseNotificationsSearch({ tab: 'preferences', filter: 'unread', focus: 'notifications.preferences' }),
    ).toEqual({
      tab: 'preferences',
      filter: 'unread',
      focus: 'notifications.preferences',
    });
    expect(parseNotificationsSearch({ tab: 123, filter: 'bogus', focus: null })).toEqual({});

    expect(parseAppearanceSettingsSearch({ focus: 'appearance.locale' })).toEqual({ focus: 'appearance.locale' });
    expect(parseAppearanceSettingsSearch({ focus: 'nope' })).toEqual({});

    expect(parseLoginHelpSearch({ topic: 'MFA', return_to: '/notifications' })).toEqual({
      topic: 'mfa',
      return_to: '/notifications',
    });
    expect(parseLoginHelpSearch({ topic: 'invalid-topic', return_to: '//evil.example/phish' })).toEqual({});
    expect(parseLoginHelpSearch({ topic: 'otp', return_to: '/login/mfa' })).toEqual({ topic: 'otp' });

    // Extensible route-level parser preserves host-defined flat string params while stripping unsafe/empty ones.
    expect(
      parseSettingsRouteSearch({
        tab: ' security ',
        customParam: 'abc',
        empty: '   ',
        badControl: 'ok\nno',
        nonString: 42,
      }),
    ).toEqual({ tab: 'security', customParam: 'abc' });

    expect(inferNotificationsTabFromSearch({ focus: 'notifications.preferences' })).toBe('preferences');
    expect(inferNotificationsTabFromSearch({}, '#notifications.preferences')).toBe('preferences');
    expect(inferNotificationsTabFromSearch({})).toBe('inbox');
  });

  it('builds canonical typed portal URLs without emitting hash-based settings fragments', () => {
    expect(ossPortalHref.settings()).toBe('/settings/account');
    expect(ossPortalHref.settings('mcp', { team_id: 'tnt_1' })).toBe('/settings/mcp?team_id=tnt_1');
    expect(parseSettingsPathname(PORTAL_ROUTE_PATHS.settingsMcp)).toEqual({ isSettingsRoute: true, section: 'mcp' });
    expect(
      ossPortalHref.settings('account', {
        modal: 'mfa-setup',
        focus: 'account.security.mfa',
      }),
    ).toBe('/settings/account?modal=mfa-setup&focus=account.security.mfa');
    expect(ossPortalHref.notifications({ tab: 'inbox', filter: 'unread' })).toBe(
      '/notifications?tab=inbox&filter=unread',
    );
    expect(ossPortalHref.login({ return_to: '/settings/team?modal=invite' })).toBe(
      '/login?return_to=%2Fsettings%2Fteam%3Fmodal%3Dinvite',
    );
    expect(ossPortalHref.login({ return_to: '//evil.example/phish' })).toBe('/login');
    expect(ossPortalHref.loginMfa({ return_to: '/notifications', methods: 'totp,passkey' })).toBe(
      '/login/mfa?return_to=%2Fnotifications&methods=totp%2Cpasskey',
    );
    expect(ossPortalHref.loginMagic()).toBe('/login/magic');
    expect(
      ossPortalHref.loginMagic({
        return_to: '/notifications',
        invite_token: 'tinv_123',
        signup_invite_code: 'INV-1',
      }),
    ).toBe('/login/magic?return_to=%2Fnotifications&invite_token=tinv_123&signup_invite_code=INV-1');
    expect(ossPortalHref.loginMagic({ return_to: '//evil.example/phish' })).toBe('/login/magic');
    expect(ossPortalHref.loginHelp()).toBe('/login/help');
    expect(ossPortalHref.loginHelp({ topic: 'mfa', return_to: '/notifications' })).toBe(
      '/login/help?topic=mfa&return_to=%2Fnotifications',
    );
    expect(ossPortalHref.loginHelp({ topic: 'otp', return_to: '//evil.example/phish' })).toBe('/login/help?topic=otp');
    expect(ossPortalHref.device()).toBe('/device');
    expect(ossPortalHref.device({ user_code: 'ABCD-1234' })).toBe('/device?user_code=ABCD-1234');
    expect(ossPortalHref.tenantInvite('tok_abc')).toBe('/teams/invites/tok_abc');
    expect(ossPortalHref.emailChange('canceled')).toBe('/settings/email-change?status=canceled');
    expect(buildDeepLinkUrl('settings/appearance', { focus: 'appearance.theme', empty: '' }, 'appearance.theme')).toBe(
      '/settings/appearance?focus=appearance.theme#appearance.theme',
    );
  });
});
