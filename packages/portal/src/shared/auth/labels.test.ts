import { describe, expect, it } from 'vitest';
import { getMessages, type Locale } from '#shared/i18n';
import { FEATURE_IAM_AVATAR_UPLOAD } from './capabilities';
import { formatAuthMethodLabel, formatOAuthProviderName, formatSiteFeatureLabel } from './labels';

const LOCALES: readonly Locale[] = ['en-US', 'zh-CN', 'ja-JP'];

describe('OAuth provider and auth method labels', () => {
  it.each(LOCALES)('formats default OIDC as "OIDC" across locale %s', (locale) => {
    const m = getMessages(locale);
    expect(formatOAuthProviderName('oidc', m)).toBe('OIDC');
    expect(formatOAuthProviderName(' OIDC ', m)).toBe('OIDC');
    expect(formatAuthMethodLabel('oauth_oidc', m)).toBe('OIDC');
  });

  it.each(LOCALES)('prefers server-configured displayNames over default labels in locale %s', (locale) => {
    const m = getMessages(locale);
    const displayNames = new Map<string, string>([
      ['oidc', 'Authelia'],
      ['google', 'Acme Workspace'],
      ['corp_sso', 'Acme Corp'],
    ]);

    expect(formatOAuthProviderName('oidc', m, displayNames)).toBe('Authelia');
    expect(formatOAuthProviderName(' OIDC ', m, displayNames)).toBe('Authelia');
    expect(formatAuthMethodLabel('oauth_oidc', m, displayNames)).toBe('Authelia');
    expect(formatAuthMethodLabel('OAUTH_OIDC', m, displayNames)).toBe('Authelia');

    expect(formatOAuthProviderName('google', m, displayNames)).toBe('Acme Workspace');
    expect(formatAuthMethodLabel('oauth_google', m, displayNames)).toBe('Acme Workspace');

    expect(formatOAuthProviderName('corp_sso', m, displayNames)).toBe('Acme Corp');
    expect(formatAuthMethodLabel('oauth_corp_sso', m, displayNames)).toBe('Acme Corp');
  });

  it('ignores blank displayNames entries and falls back to built-in or humanized labels', () => {
    const m = getMessages('en-US');
    const blankDisplayNames = new Map<string, string>([
      ['oidc', '   '],
      ['corp_sso', ''],
    ]);

    expect(formatOAuthProviderName('oidc', m, blankDisplayNames)).toBe('OIDC');
    expect(formatOAuthProviderName('corp_sso', m, blankDisplayNames)).toBe('Corp Sso');
    expect(formatAuthMethodLabel('oauth_oidc', m, blankDisplayNames)).toBe('OIDC');
    expect(formatAuthMethodLabel('oauth_corp_sso', m, blankDisplayNames)).toBe('Corp Sso');
  });

  it.each(LOCALES)('formats built-in and custom SPI OAuth providers consistently in locale %s', (locale) => {
    const m = getMessages(locale);

    expect(formatOAuthProviderName('google', m)).toBe('Google');
    expect(formatOAuthProviderName('github', m)).toBe('GitHub');
    expect(formatOAuthProviderName('microsoft', m)).toBe('Microsoft');
    expect(formatOAuthProviderName('apple', m)).toBe('Apple');
    expect(formatOAuthProviderName('corp_sso', m)).toBe('Corp Sso');

    expect(formatAuthMethodLabel('oauth_google', m)).toBe('Google');
    expect(formatAuthMethodLabel('oauth_github', m)).toBe('GitHub');
    expect(formatAuthMethodLabel('oauth_microsoft', m)).toBe('Microsoft');
    expect(formatAuthMethodLabel('oauth_apple', m)).toBe('Apple');
    expect(formatAuthMethodLabel('oauth_corp_sso', m)).toBe('Corp Sso');
    expect(formatAuthMethodLabel('password', m)).toBe(m.about_authMethodPassword());
    expect(formatAuthMethodLabel('email_otp', m)).toBe(m.about_authMethodEmailOtp());
    expect(formatAuthMethodLabel('passkey', m)).toBe(m.about_authMethodPasskey());
  });

  it('renders unified auth_continueWithProvider copy across en-US, zh-CN, and ja-JP', () => {
    const en = getMessages('en-US');
    const zh = getMessages('zh-CN');
    const ja = getMessages('ja-JP');

    expect(en.auth_continueWithProvider({ provider: formatOAuthProviderName('oidc', en) })).toBe('Continue with OIDC');
    expect(zh.auth_continueWithProvider({ provider: formatOAuthProviderName('oidc', zh) })).toBe(
      '\u4f7f\u7528 OIDC \u7ee7\u7eed',
    );
    expect(ja.auth_continueWithProvider({ provider: formatOAuthProviderName('oidc', ja) })).toBe(
      'OIDC \u3067\u7d9a\u3051\u308b',
    );

    const customNames = new Map<string, string>([['oidc', 'Authelia']]);
    expect(en.auth_continueWithProvider({ provider: formatOAuthProviderName('oidc', en, customNames) })).toBe(
      'Continue with Authelia',
    );
    expect(zh.auth_continueWithProvider({ provider: formatOAuthProviderName('oidc', zh, customNames) })).toBe(
      '\u4f7f\u7528 Authelia \u7ee7\u7eed',
    );
    expect(ja.auth_continueWithProvider({ provider: formatOAuthProviderName('oidc', ja, customNames) })).toBe(
      'Authelia \u3067\u7d9a\u3051\u308b',
    );
  });

  it('localizes FEATURE_IAM_AVATAR_UPLOAD across en-US, zh-CN, and ja-JP', () => {
    const en = formatSiteFeatureLabel(FEATURE_IAM_AVATAR_UPLOAD, getMessages('en-US'));
    const zh = formatSiteFeatureLabel(FEATURE_IAM_AVATAR_UPLOAD, getMessages('zh-CN'));
    const ja = formatSiteFeatureLabel(FEATURE_IAM_AVATAR_UPLOAD, getMessages('ja-JP'));

    expect(en).toBe('Avatar uploads');
    expect(zh).not.toBe(en);
    expect(/[\u4e00-\u9fff]/.test(zh)).toBe(true);
    expect(ja).not.toBe(en);
    expect(/[\u3040-\u30ff]/.test(ja)).toBe(true);
  });
});
