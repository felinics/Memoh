import { create } from '@bufbuild/protobuf';
import { SiteCapabilitiesSchema, TenancyMode } from '@memoh/api-sdk';
import { describe, expect, it } from 'vitest';
import {
  FEATURE_IAM_EMAIL_CHANGE,
  FEATURE_IAM_MULTI_TEAM,
  FEATURE_NOTIFICATIONS_IN_APP,
  hasAllSiteFeatures,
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

    const emptyCaps = create(SiteCapabilitiesSchema, { authMethods: [] });
    const parsedEmpty = parseAuthCapabilities(emptyCaps, true);
    expect(parsedEmpty.hasAnyMethod).toBe(false);
    expect(parsedEmpty.supportsPassword).toBe(false);
    expect(parsedEmpty.supportsEmailOtp).toBe(false);
  });

  it('parses password, email OTP, passkey, and normalized OAuth/OIDC providers accurately', () => {
    const caps = create(SiteCapabilitiesSchema, {
      authMethods: ['password', 'email_otp', 'passkey', 'oauth_Google', 'oauth_oidc', 'oauth_'],
      needsInitialSetup: true,
      openSignup: false,
      waitlistEnabled: true,
      allowTeamInviteSignup: true,
    });

    const withWebAuthn = parseAuthCapabilities(caps, true);
    expect(withWebAuthn.hasAnyMethod).toBe(true);
    expect(withWebAuthn.supportsPassword).toBe(true);
    expect(withWebAuthn.supportsEmailOtp).toBe(true);
    expect(withWebAuthn.supportsPasskey).toBe(true);
    expect(withWebAuthn.oauthProviders).toEqual(['google', 'oidc']);
    expect(withWebAuthn.needsInitialSetup).toBe(true);
    expect(withWebAuthn.openSignup).toBe(false);
    expect(withWebAuthn.waitlistEnabled).toBe(true);
    expect(withWebAuthn.allowTeamInviteSignup).toBe(true);

    const withoutWebAuthn = parseAuthCapabilities(caps, false);
    expect(withoutWebAuthn.supportsPasskey).toBe(false);
  });

  it('evaluates feature gates and tenancy modes', () => {
    const singleCaps = create(SiteCapabilitiesSchema, {
      tenancyMode: TenancyMode.SINGLE,
      features: [FEATURE_NOTIFICATIONS_IN_APP],
    });
    expect(isSingleTenantDeployment(singleCaps)).toBe(true);
    expect(isMultiTenantDeployment(singleCaps)).toBe(false);
    expect(hasSiteFeature(singleCaps, FEATURE_NOTIFICATIONS_IN_APP)).toBe(true);
    expect(hasSiteFeature(singleCaps, FEATURE_IAM_EMAIL_CHANGE)).toBe(false);
    expect(hasAllSiteFeatures(singleCaps, undefined)).toBe(true);
    expect(hasAllSiteFeatures(singleCaps, [FEATURE_NOTIFICATIONS_IN_APP])).toBe(true);
    expect(hasAllSiteFeatures(singleCaps, [FEATURE_NOTIFICATIONS_IN_APP, FEATURE_IAM_EMAIL_CHANGE])).toBe(false);
    expect(hasAllSiteFeatures(undefined, [FEATURE_NOTIFICATIONS_IN_APP])).toBe(false);

    const multiCaps = create(SiteCapabilitiesSchema, {
      tenancyMode: TenancyMode.MULTI,
      features: [FEATURE_IAM_MULTI_TEAM],
    });
    expect(isSingleTenantDeployment(multiCaps)).toBe(false);
    expect(isMultiTenantDeployment(multiCaps)).toBe(true);
  });

  it('matches required team roles case-insensitively', () => {
    expect(matchesRequiredRole(undefined, undefined)).toBe(true);
    expect(matchesRequiredRole('MEMBER', [])).toBe(true);
    expect(matchesRequiredRole('owner', ['OWNER', 'ADMIN'])).toBe(true);
    expect(matchesRequiredRole('ADMIN', ['OWNER', 'ADMIN'])).toBe(true);
    expect(matchesRequiredRole('MEMBER', ['OWNER', 'ADMIN'])).toBe(false);
    expect(matchesRequiredRole(undefined, ['OWNER'])).toBe(false);
  });
});
