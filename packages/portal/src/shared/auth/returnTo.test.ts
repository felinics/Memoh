import { describe, expect, it } from 'vitest';
import { sanitizeReturnTo } from './returnTo';

describe('sanitizeReturnTo', () => {
  it('accepts clean same-origin paths with query and hash', () => {
    expect(sanitizeReturnTo('/settings/account?tab=security#top')).toBe('/settings/account?tab=security#top');
    expect(sanitizeReturnTo('/teams/invites/tok_123')).toBe('/teams/invites/tok_123');
    expect(sanitizeReturnTo('/device?user_code=ABCD-1234')).toBe('/device?user_code=ABCD-1234');
    expect(sanitizeReturnTo('/')).toBe('/');
  });

  it('rejects empty, external URLs, protocol-relative paths, backslashes, control chars, and invalid escapes', () => {
    expect(sanitizeReturnTo(null)).toBe('/');
    expect(sanitizeReturnTo(undefined)).toBe('/');
    expect(sanitizeReturnTo('')).toBe('/');
    expect(sanitizeReturnTo('https://evil.example/phish')).toBe('/');
    expect(sanitizeReturnTo('//evil.example/path')).toBe('/');
    expect(sanitizeReturnTo('/\\evil.example')).toBe('/');
    expect(sanitizeReturnTo('/%2f%2fevil.example')).toBe('/');
    expect(sanitizeReturnTo('/%5cevil.example')).toBe('/');
    expect(sanitizeReturnTo('/settings\nLocation: evil')).toBe('/');
    expect(sanitizeReturnTo('/%E0%A4%A')).toBe('/');
    expect(sanitizeReturnTo(`/${'a'.repeat(3000)}`)).toBe('/');
  });

  it('blocks login, signup, backend auth callbacks, and ConnectRPC service prefixes', () => {
    expect(sanitizeReturnTo('/login')).toBe('/');
    expect(sanitizeReturnTo('/login?next=/')).toBe('/');
    expect(sanitizeReturnTo('/login/mfa')).toBe('/');
    expect(sanitizeReturnTo('/signup')).toBe('/');
    expect(sanitizeReturnTo('/signup/complete')).toBe('/');
    expect(sanitizeReturnTo('/signup/complete?return_to=/notifications')).toBe('/');
    expect(sanitizeReturnTo('/auth/v1/oauth/oidc/callback')).toBe('/');
    expect(sanitizeReturnTo('/memoh.iam.v1.AuthService/Logout')).toBe('/');
  });
});
