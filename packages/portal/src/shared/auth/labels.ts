import type { PortalMessages } from '#shared/i18n';
import {
  AUTH_METHOD_EMAIL_OTP,
  AUTH_METHOD_OAUTH_PREFIX,
  AUTH_METHOD_PASSKEY,
  AUTH_METHOD_PASSWORD,
  FEATURE_IAM_AVATAR_UPLOAD,
  FEATURE_IAM_EMAIL_CHANGE,
  FEATURE_IAM_GOOGLE_ONE_TAP,
  FEATURE_IAM_INVITE_EMAIL,
  FEATURE_IAM_INVITE_LINK,
  FEATURE_IAM_MULTI_TENANT,
  FEATURE_IAM_PASSKEY,
  FEATURE_IAM_TOTP,
  FEATURE_NOTIFICATIONS_IN_APP,
  FEATURE_WORKSPACE,
} from './capabilities';

function humanizeWireToken(raw: string): string {
  const cleaned = raw.trim().replaceAll(/[._-]+/g, ' ');
  if (!cleaned) return '';
  return cleaned.replaceAll(/\b[a-z]/g, (ch) => ch.toUpperCase());
}

export function formatOAuthProviderName(
  provider: string,
  m: PortalMessages,
  displayNames?: ReadonlyMap<string, string>,
): string {
  const normalized = provider.trim().toLowerCase();
  const customDisplayName = displayNames?.get(normalized)?.trim();
  if (customDisplayName) {
    return customDisplayName;
  }
  switch (normalized) {
    case 'google':
      return 'Google';
    case 'github':
      return 'GitHub';
    case 'microsoft':
      return 'Microsoft';
    case 'apple':
      return 'Apple';
    case 'oidc':
      return m.account_oauthProviderOidc();
    default:
      return humanizeWireToken(provider) || provider;
  }
}

export function formatTenantRoleLabel(role: string, m: PortalMessages): string {
  switch (role.trim().toUpperCase()) {
    case 'OWNER':
      return m.tenant_role_owner();
    case 'ADMIN':
      return m.tenant_role_admin();
    case 'MEMBER':
      return m.tenant_role_member();
    default:
      return humanizeWireToken(role.toLowerCase()) || role;
  }
}

export function formatInvitationStatusLabel(status: string, m: PortalMessages): string {
  switch (status.trim().toUpperCase()) {
    case 'PENDING':
      return m.tenant_invitationStatus_pending();
    case 'ACCEPTED':
      return m.tenant_invitationStatus_accepted();
    case 'DECLINED':
      return m.tenant_invitationStatus_declined();
    case 'EXPIRED':
      return m.tenant_invitationStatus_expired();
    case 'REVOKED':
      return m.tenant_invitationStatus_revoked();
    default:
      return humanizeWireToken(status.toLowerCase()) || status;
  }
}

export function formatEditionLabel(edition: string, m: PortalMessages): string {
  const normalized = edition.trim().toLowerCase();
  if (!normalized) return '—';
  if (normalized === 'oss') return m.about_editionOss();
  return humanizeWireToken(normalized);
}

export function formatAuthMethodLabel(
  method: string,
  m: PortalMessages,
  displayNames?: ReadonlyMap<string, string>,
): string {
  const normalized = method.trim().toLowerCase();
  if (normalized === AUTH_METHOD_PASSWORD) return m.about_authMethodPassword();
  if (normalized === AUTH_METHOD_EMAIL_OTP) return m.about_authMethodEmailOtp();
  if (normalized === AUTH_METHOD_PASSKEY) return m.about_authMethodPasskey();
  if (normalized.startsWith(AUTH_METHOD_OAUTH_PREFIX)) {
    return formatOAuthProviderName(normalized.slice(AUTH_METHOD_OAUTH_PREFIX.length), m, displayNames);
  }
  return humanizeWireToken(normalized) || method;
}

export function formatSiteFeatureLabel(feature: string, m: PortalMessages): string {
  switch (feature.trim().toLowerCase()) {
    case FEATURE_IAM_AVATAR_UPLOAD:
      return m.about_feature_iam_avatar_upload();
    case FEATURE_IAM_EMAIL_CHANGE:
      return m.about_feature_iam_email_change();
    case FEATURE_IAM_GOOGLE_ONE_TAP:
      return m.about_feature_iam_google_one_tap();
    case FEATURE_IAM_INVITE_EMAIL:
      return m.about_feature_iam_invite_email();
    case FEATURE_IAM_INVITE_LINK:
      return m.about_feature_iam_invite_link();
    case FEATURE_IAM_MULTI_TENANT:
      return m.about_feature_iam_multi_tenant();
    case FEATURE_IAM_PASSKEY:
      return m.about_feature_iam_passkey();
    case FEATURE_IAM_TOTP:
      return m.about_feature_iam_totp();
    case FEATURE_NOTIFICATIONS_IN_APP:
      return m.about_feature_notifications_in_app();
    case FEATURE_WORKSPACE:
      return m.credential_scopeGroup_workspace();
    default:
      return humanizeWireToken(feature) || feature;
  }
}
