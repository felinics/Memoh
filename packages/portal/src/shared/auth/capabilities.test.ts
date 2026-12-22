import { create } from '@bufbuild/protobuf';
import { SiteCapabilitiesSchema, SiteLegalDocumentSchema, TenancyMode } from '@memoh/api-sdk';
import { describe, expect, it } from 'vitest';
import {
  FEATURE_IAM_AVATAR_UPLOAD,
  FEATURE_IAM_EMAIL_CHANGE,
  FEATURE_IAM_GOOGLE_ONE_TAP,
  FEATURE_IAM_MULTI_TENANT,
  FEATURE_NOTIFICATIONS_IN_APP,
  hasAllSiteFeatures,
  hasFeatureRoleAccess,
  hasSiteFeature,
  isMultiTenantDeployment,
  isSingleTenantDeployment,
  matchesRequiredRole,
  parseAuthCapabilities,
} from './capabilities';

describe('site capabilities helpers', () => {
  it('never fabricates fallback auth methods when capabilities or authMethods are empty', () => {
    const fromUndefined = parseAuthCapabilities(undefined, true);
    expect(fromUndefined.hasAnyMethod).toBe(false);
    expect(fromUndefined.supportsPassword).toBe(false);
    expect(fromUndefined.supportsEmailOtp).toBe(false);
    expect(fromUndefined.supportsPasskey).toBe(false);
    expect(fromUndefined.oauthProviders).toEqual([]);
    expect(fromUndefined.oauthProviderDisplayNames.size).toBe(0);
    expect(fromUndefined.primaryAuthMethod).toBeNull();
    expect(fromUndefined.webAuthnRpId).toBe('');
    expect(fromUndefined.supportsGoogleOneTap).toBe(false);
    expect(fromUndefined.requireSignupConfirmation).toBe(false);
    expect(fromUndefined.requiredLegalDocuments).toEqual([]);

    const emptyCaps = create(SiteCapabilitiesSchema, { authMethods: [] });
    const parsedEmpty = parseAuthCapabilities(emptyCaps, true);
    expect(parsedEmpty.hasAnyMethod).toBe(false);
    expect(parsedEmpty.supportsPassword).toBe(false);
    expect(parsedEmpty.supportsEmailOtp).toBe(false);
    expect(parsedEmpty.oauthProviderDisplayNames.size).toBe(0);
    expect(parsedEmpty.requireSignupConfirmation).toBe(false);
    expect(parsedEmpty.requiredLegalDocuments).toEqual([]);
  });

  it('parses password, email OTP, passkey, legal consent requirements, and normalized OAuth/OIDC providers accurately', () => {
    const termsDoc = create(SiteLegalDocumentSchema, {
      type: 'terms_of_service',
      version: '2026-12-01',
      url: 'https://example.com/legal/terms',
    });
    const caps = create(SiteCapabilitiesSchema, {
      authMethods: ['password', 'email_otp', 'passkey', 'oauth_Google', 'oauth_oidc', 'oauth_'],
      needsInitialSetup: true,
      openSignup: false,
      waitlistEnabled: true,
      allowTenantInviteSignup: true,
      requireSignupConfirmation: true,
      requiredLegalDocuments: [termsDoc],
    });

    const withWebAuthn = parseAuthCapabilities(caps, true);
    expect(withWebAuthn.hasAnyMethod).toBe(true);
    expect(withWebAuthn.supportsPassword).toBe(true);
    expect(withWebAuthn.supportsEmailOtp).toBe(true);
    expect(withWebAuthn.supportsPasskey).toBe(true);
    expect(withWebAuthn.serverSupportsPasskey).toBe(true);
    expect(withWebAuthn.oauthProviders).toEqual(['google', 'oidc']);
    expect(withWebAuthn.needsInitialSetup).toBe(true);
    expect(withWebAuthn.openSignup).toBe(false);
    expect(withWebAuthn.waitlistEnabled).toBe(true);
    expect(withWebAuthn.allowTenantInviteSignup).toBe(true);
    expect(withWebAuthn.requireSignupConfirmation).toBe(true);
    expect(withWebAuthn.requiredLegalDocuments).toHaveLength(1);
    expect(withWebAuthn.requiredLegalDocuments[0]?.type).toBe('terms_of_service');

    const withoutWebAuthn = parseAuthCapabilities(caps, false);
    expect(withoutWebAuthn.supportsPasskey).toBe(false);
    expect(withoutWebAuthn.serverSupportsPasskey).toBe(true);
  });

  it('parses and normalizes oauthProviderDisplayNames into a prototype-safe Map', () => {
    const caps = create(SiteCapabilitiesSchema, {
      authMethods: ['oauth_oidc', 'oauth_github', 'oauth_corp_sso'],
      oauthProviderDisplayNames: {
        ' OIDC ': '  Authelia  ',
        GitHub: 'Corporate GitHub',
        corp_sso: 'Acme Corp',
        empty_value: '   ',
        '   ': 'Ignored Key',
      },
    });

    const parsed = parseAuthCapabilities(caps, false);
    expect(parsed.oauthProviderDisplayNames.size).toBe(3);
    expect(parsed.oauthProviderDisplayNames.get('oidc')).toBe('Authelia');
    expect(parsed.oauthProviderDisplayNames.get('github')).toBe('Corporate GitHub');
    expect(parsed.oauthProviderDisplayNames.get('corp_sso')).toBe('Acme Corp');
    expect(parsed.oauthProviderDisplayNames.has('empty_value')).toBe(false);
    expect(parsed.oauthProviderDisplayNames.has('')).toBe(false);
    expect(parsed.oauthProviderDisplayNames.get('toString')).toBeUndefined();
    expect(parsed.oauthProviderDisplayNames.get('constructor')).toBeUndefined();
  });

  it('evaluates feature gates and tenancy modes', () => {
    const singleCaps = create(SiteCapabilitiesSchema, {
      tenancyMode: TenancyMode.SINGLE,
      features: [FEATURE_NOTIFICATIONS_IN_APP],
    });
    expect(isSingleTenantDeployment(singleCaps)).toBe(true);
    expect(isMultiTenantDeployment(singleCaps)).toBe(false);
    expect(hasSiteFeature(singleCaps, FEATURE_NOTIFICATIONS_IN_APP)).toBe(true);
    expect(hasSiteFeature(singleCaps, FEATURE_IAM_AVATAR_UPLOAD)).toBe(false);
    expect(hasSiteFeature(singleCaps, FEATURE_IAM_EMAIL_CHANGE)).toBe(false);
    expect(hasAllSiteFeatures(singleCaps, undefined)).toBe(true);
    expect(hasAllSiteFeatures(singleCaps, [FEATURE_NOTIFICATIONS_IN_APP])).toBe(true);
    expect(hasAllSiteFeatures(singleCaps, [FEATURE_NOTIFICATIONS_IN_APP, FEATURE_IAM_EMAIL_CHANGE])).toBe(false);
    expect(hasAllSiteFeatures(undefined, [FEATURE_NOTIFICATIONS_IN_APP])).toBe(false);

    const multiCaps = create(SiteCapabilitiesSchema, {
      tenancyMode: TenancyMode.MULTI,
      features: [FEATURE_IAM_MULTI_TENANT],
    });
    expect(isSingleTenantDeployment(multiCaps)).toBe(false);
    expect(isMultiTenantDeployment(multiCaps)).toBe(true);
  });

  it('matches required tenant roles case-insensitively', () => {
    expect(matchesRequiredRole(undefined, undefined)).toBe(true);
    expect(matchesRequiredRole('MEMBER', [])).toBe(true);
    expect(matchesRequiredRole('owner', ['OWNER', 'ADMIN'])).toBe(true);
    expect(matchesRequiredRole('ADMIN', ['OWNER', 'ADMIN'])).toBe(true);
    expect(matchesRequiredRole('MEMBER', ['OWNER', 'ADMIN'])).toBe(false);
    expect(matchesRequiredRole(undefined, ['OWNER'])).toBe(false);
  });

  it('evaluates combined feature and role gates via hasFeatureRoleAccess', () => {
    const caps = create(SiteCapabilitiesSchema, {
      features: [FEATURE_NOTIFICATIONS_IN_APP, FEATURE_IAM_MULTI_TENANT],
    });
    expect(hasFeatureRoleAccess({}, caps, undefined)).toBe(true);
    expect(
      hasFeatureRoleAccess(
        { requiredFeatures: [FEATURE_NOTIFICATIONS_IN_APP], requiredRoles: ['OWNER'] },
        caps,
        'owner',
      ),
    ).toBe(true);
    expect(
      hasFeatureRoleAccess(
        { requiredFeatures: [FEATURE_NOTIFICATIONS_IN_APP], requiredRoles: ['OWNER'] },
        caps,
        'MEMBER',
      ),
    ).toBe(false);
    expect(
      hasFeatureRoleAccess({ requiredFeatures: [FEATURE_IAM_EMAIL_CHANGE], requiredRoles: ['OWNER'] }, caps, 'OWNER'),
    ).toBe(false);
  });

  it('parses primaryAuthMethod, webAuthnRpId, supportsGoogleOneTap, and preserves exact server OAuth order', () => {
    const caps = create(SiteCapabilitiesSchema, {
      authMethods: ['oauth_github', 'oauth_oidc', 'oauth_google', 'email_otp', 'passkey'],
      features: [FEATURE_IAM_GOOGLE_ONE_TAP],
      primaryAuthMethod: ' OAuth_GitHub ',
      webauthnRpId: '  memoh.example  ',
    });

    const parsed = parseAuthCapabilities(caps, true);
    expect(parsed.oauthProviders).toEqual(['github', 'oidc', 'google']);
    expect(parsed.primaryAuthMethod).toBe('oauth_github');
    expect(parsed.webAuthnRpId).toBe('memoh.example');
    expect(parsed.supportsGoogleOneTap).toBe(true);

    const invalidPrimary = create(SiteCapabilitiesSchema, {
      authMethods: ['oauth_google'],
      primaryAuthMethod: 'unsupported_method',
      features: [],
    });
    const parsedInvalid = parseAuthCapabilities(invalidPrimary, false);
    expect(parsedInvalid.primaryAuthMethod).toBeNull();
    expect(parsedInvalid.webAuthnRpId).toBe('');
    expect(parsedInvalid.supportsGoogleOneTap).toBe(false);
  });
});
