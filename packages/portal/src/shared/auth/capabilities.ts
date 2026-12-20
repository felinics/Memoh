import { TenancyMode, type SiteCapabilities, type SiteLegalDocument } from '@memoh/api-sdk';

export const AUTH_METHOD_PASSWORD = 'password';
export const AUTH_METHOD_EMAIL_OTP = 'email_otp';
export const AUTH_METHOD_PASSKEY = 'passkey';
export const AUTH_METHOD_OAUTH_PREFIX = 'oauth_';

export const FEATURE_IAM_EMAIL_CHANGE = 'iam.email_change';
export const FEATURE_IAM_INVITE_EMAIL = 'iam.invite_email';
export const FEATURE_IAM_INVITE_LINK = 'iam.invite_link';
export const FEATURE_IAM_MULTI_TENANT = 'iam.multi_tenant';
export const FEATURE_IAM_PASSKEY = 'iam.passkey';
export const FEATURE_IAM_TOTP = 'iam.totp';
export const FEATURE_NOTIFICATIONS_IN_APP = 'notifications.in_app';

export interface ParsedAuthCapabilities {
  readonly supportsPassword: boolean;
  readonly supportsEmailOtp: boolean;
  readonly supportsPasskey: boolean;
  /** True whenever the server advertises passkey sign-in, even if the current browser lacks WebAuthn. */
  readonly serverSupportsPasskey: boolean;
  readonly oauthProviders: readonly string[];
  readonly oauthProviderDisplayNames: ReadonlyMap<string, string>;
  readonly hasAnyMethod: boolean;
  readonly needsInitialSetup: boolean;
  readonly openSignup: boolean;
  readonly waitlistEnabled: boolean;
  readonly allowTenantInviteSignup: boolean;
  readonly requireSignupConfirmation: boolean;
  readonly requiredLegalDocuments: readonly SiteLegalDocument[];
}

function parseOAuthProviderDisplayNames(
  raw: Readonly<Record<string, string>> | undefined,
): ReadonlyMap<string, string> {
  const displayNames = new Map<string, string>();
  if (!raw) return displayNames;
  for (const [key, value] of Object.entries(raw)) {
    const normalizedKey = key.trim().toLowerCase();
    const normalizedValue = value.trim();
    if (normalizedKey.length > 0 && normalizedValue.length > 0) {
      displayNames.set(normalizedKey, normalizedValue);
    }
  }
  return displayNames;
}

/**
 * Strictly parses server-advertised SiteCapabilities without fabricating fallback auth methods.
 */
export function parseAuthCapabilities(
  capabilities: SiteCapabilities | undefined,
  browserSupportsWebAuthn: boolean,
): ParsedAuthCapabilities {
  const methods = capabilities?.authMethods ?? [];
  const supportsPassword = methods.includes(AUTH_METHOD_PASSWORD);
  const supportsEmailOtp = methods.includes(AUTH_METHOD_EMAIL_OTP);
  const serverSupportsPasskey = methods.includes(AUTH_METHOD_PASSKEY);
  const supportsPasskey = browserSupportsWebAuthn && serverSupportsPasskey;
  const oauthProviders = methods
    .filter((method) => method.startsWith(AUTH_METHOD_OAUTH_PREFIX))
    .map((method) => method.slice(AUTH_METHOD_OAUTH_PREFIX.length).trim().toLowerCase())
    .filter((name) => name.length > 0);
  const oauthProviderDisplayNames = parseOAuthProviderDisplayNames(capabilities?.oauthProviderDisplayNames);

  return {
    supportsPassword,
    supportsEmailOtp,
    supportsPasskey,
    serverSupportsPasskey,
    oauthProviders,
    oauthProviderDisplayNames,
    hasAnyMethod: supportsPassword || supportsEmailOtp || supportsPasskey || oauthProviders.length > 0,
    needsInitialSetup: Boolean(capabilities?.needsInitialSetup),
    openSignup: Boolean(capabilities?.openSignup),
    waitlistEnabled: Boolean(capabilities?.waitlistEnabled),
    allowTenantInviteSignup: Boolean(capabilities?.allowTenantInviteSignup),
    requireSignupConfirmation: Boolean(capabilities?.requireSignupConfirmation),
    requiredLegalDocuments: capabilities?.requiredLegalDocuments ?? [],
  };
}

export function hasSiteFeature(capabilities: SiteCapabilities | undefined, feature: string): boolean {
  return Boolean(capabilities?.features.includes(feature));
}

export function hasAllSiteFeatures(
  capabilities: SiteCapabilities | undefined,
  requiredFeatures: readonly string[] | undefined,
): boolean {
  if (!requiredFeatures || requiredFeatures.length === 0) return true;
  if (!capabilities) return false;
  return requiredFeatures.every((feat) => capabilities.features.includes(feat));
}

export function isSingleTenantDeployment(capabilities: SiteCapabilities | undefined): boolean {
  return capabilities?.tenancyMode === TenancyMode.SINGLE;
}

export function isMultiTenantDeployment(capabilities: SiteCapabilities | undefined): boolean {
  if (!capabilities) return false;
  return capabilities.tenancyMode === TenancyMode.MULTI || hasSiteFeature(capabilities, FEATURE_IAM_MULTI_TENANT);
}

export function matchesRequiredRole(
  currentRole: string | undefined,
  requiredRoles: readonly string[] | undefined,
): boolean {
  if (!requiredRoles || requiredRoles.length === 0) return true;
  if (!currentRole) return false;
  const normalized = currentRole.trim().toUpperCase();
  return requiredRoles.some((role) => role.trim().toUpperCase() === normalized);
}

export interface FeatureRoleGate {
  readonly requiredFeatures?: readonly string[];
  readonly requiredRoles?: readonly string[];
}

export function hasFeatureRoleAccess(
  gate: FeatureRoleGate,
  capabilities: SiteCapabilities | undefined,
  currentRole: string | undefined,
): boolean {
  return (
    hasAllSiteFeatures(capabilities, gate.requiredFeatures) && matchesRequiredRole(currentRole, gate.requiredRoles)
  );
}
