import { describe, expect, it } from 'vitest';
import { resolveLegacyWorkspaceRedirect, sanitizeActionPath, sanitizeReturnTo } from './safeReturnTo';

describe('sanitizeReturnTo and sanitizeActionPath', () => {
  it('accepts clean same-origin paths preserving pathname, query, and hash', () => {
    expect(sanitizeReturnTo('/settings/account?tab=security#account.security.mfa')).toBe(
      '/settings/account?tab=security#account.security.mfa',
    );
    expect(sanitizeReturnTo('/teams/invites/tok_123')).toBe('/teams/invites/tok_123');
    expect(sanitizeReturnTo('/device?user_code=ABCD-1234')).toBe('/device?user_code=ABCD-1234');
    expect(sanitizeReturnTo('/')).toBe('/');
    expect(sanitizeActionPath('/settings/team?team_id=tnt_1&focus=team.members')).toBe(
      '/settings/team?team_id=tnt_1&focus=team.members',
    );
    expect(sanitizeActionPath('/')).toBe('/');
    expect(sanitizeReturnTo('/workspace')).toBe('/settings/workspaces');
    expect(sanitizeReturnTo('/workspace/')).toBe('/settings/workspaces');
    expect(sanitizeReturnTo('/workspace?team_id=tnt_01abc&foo=bar#hash')).toBe(
      '/settings/workspaces?team_id=tnt_01abc',
    );
    expect(sanitizeReturnTo('/workspace?team_id=bad%20id&foo=bar')).toBe('/settings/workspaces');
    expect(sanitizeReturnTo('/%77orkspace?team_id=tenant_2')).toBe('/settings/workspaces?team_id=tenant_2');
    expect(sanitizeActionPath('/workspace?team_id=tnt_01abc')).toBe('/settings/workspaces?team_id=tnt_01abc');
  });

  it('rejects empty, foreign URLs, protocol-relative paths, backslashes, userinfo authority, control chars, and invalid escapes', () => {
    const invalidInputs = [
      null,
      undefined,
      '',
      '   ',
      'https://evil.example/phish',
      'http://user@memoh.local/settings/account',
      'javascript:alert(1)',
      '//evil.example/path',
      '///evil.example/path',
      '/\\evil.example',
      '/settings\\evil',
      '/%2f%2fevil.example',
      '/%5cevil.example',
      '/settings\nLocation: evil',
      '\r\n/settings/account',
      '/settings/\x7faccount',
      '/%E0%A4%A',
      `/${'a'.repeat(3000)}`,
      `/${'\u00e9'.repeat(800)}`,
      `/${String.fromCodePoint(0x4e2d).repeat(1500)}`,
    ];

    for (const input of invalidInputs) {
      expect(sanitizeReturnTo(input)).toBe('/');
      expect(sanitizeActionPath(input)).toBeNull();
    }
  });

  it('blocks auth-loop prefixes (/login, /logout, /signup, /auth/, /memoh.)', () => {
    const blockedPaths = [
      '/login',
      '/login?next=/',
      '/login/mfa',
      '/logout',
      '/logout/callback',
      '/signup',
      '/signup/complete',
      '/signup/complete?return_to=/notifications',
      '/auth',
      '/AUTH',
      '/%61uth',
      '/auth/v1/oauth/oidc/callback',
      '/memoh.iam.v1.AuthService/Logout',
    ];

    for (const path of blockedPaths) {
      expect(sanitizeReturnTo(path)).toBe('/');
      expect(sanitizeActionPath(path)).toBeNull();
    }
  });

  it('maps legacy /workspace paths via resolveLegacyWorkspaceRedirect and preserves only valid team_id', () => {
    expect(resolveLegacyWorkspaceRedirect('/workspace')).toBe('/settings/workspaces');
    expect(resolveLegacyWorkspaceRedirect('/workspace/')).toBe('/settings/workspaces');
    expect(resolveLegacyWorkspaceRedirect('/workspace', '?team_id=tnt_01abc&foo=bar')).toBe(
      '/settings/workspaces?team_id=tnt_01abc',
    );
    expect(resolveLegacyWorkspaceRedirect('/workspace', 'team_id=tenant_2')).toBe(
      '/settings/workspaces?team_id=tenant_2',
    );
    expect(resolveLegacyWorkspaceRedirect('/workspace', '?team_id=bad%20id&other=1')).toBe('/settings/workspaces');
    expect(resolveLegacyWorkspaceRedirect('/workspace', '?team_id=%20tnt_trim%20')).toBe(
      '/settings/workspaces?team_id=tnt_trim',
    );
    expect(resolveLegacyWorkspaceRedirect('/settings/workspaces', '?team_id=tnt_1')).toBeNull();
    expect(resolveLegacyWorkspaceRedirect('/workspace/sub', '?team_id=tnt_1')).toBeNull();
  });
});
