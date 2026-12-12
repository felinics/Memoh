export { PortalApp, mountPortalApp, type MountPortalAppOptions, type PortalAppProps } from './app/PortalApp';
export { createPortalQueryClient, type CreatePortalQueryClientOptions } from './app/queryClient';
export { createPortalRouter, type CreatePortalRouterOptions } from './app/router';

export {
  accountClient,
  authClient,
  credentialClient,
  notificationClient,
  siteClient,
  teamClient,
} from './shared/api/clients';
export {
  initErrorTracking,
  portalErrorTracker,
  setErrorTrackingPrincipal,
  teardownErrorTracking,
} from './shared/api/errorTracking';
export {
  ADMISSION_DENIED_CODE,
  EMAIL_TAKEN_CODE,
  LEGAL_ACCEPTANCE_REQUIRED_CODE,
  OAUTH_LINK_REQUIRED_CODE,
  SIGNUP_INVITATION_INVALID_CODE,
  SIGNUP_TICKET_INVALID_CODE,
  STEP_UP_REQUIRED_CODE,
  TEAM_INVITATION_NOT_FOUND_CODE,
  TEAM_INVITE_SIGNUP_DISABLED_CODE,
  formatErrorMessage,
  isEmailTakenError,
  isLegalAcceptanceRequiredError,
  isSignupAdmissionError,
  isSignupTicketInvalidError,
  isStepUpRequiredError,
  isTransientLoadError,
  isUnauthenticatedError,
} from './shared/api/errors';
export { portalQueryKeys } from './shared/api/queryKeys';
export { TEAM_ID_HEADER, createPortalTransport, portalTransport } from './shared/api/transport';

export {
  AUTH_METHOD_EMAIL_OTP,
  AUTH_METHOD_OAUTH_PREFIX,
  AUTH_METHOD_PASSKEY,
  AUTH_METHOD_PASSWORD,
  FEATURE_IAM_EMAIL_CHANGE,
  FEATURE_IAM_INVITE_EMAIL,
  FEATURE_IAM_INVITE_LINK,
  FEATURE_IAM_MULTI_TEAM,
  FEATURE_IAM_PASSKEY,
  FEATURE_IAM_TOTP,
  FEATURE_NOTIFICATIONS_IN_APP,
  hasAllSiteFeatures,
  hasSiteFeature,
  isMultiTenantDeployment,
  isSingleTenantDeployment,
  matchesRequiredRole,
  parseAuthCapabilities,
  type ParsedAuthCapabilities,
} from './shared/auth/capabilities';
export { buildOAuthStartUrl, type OAuthStartOptions } from './shared/auth/oauth';
export { sanitizeReturnTo } from './shared/auth/returnTo';
export { StepUpContext, useStepUp, type StepUpContextValue } from './shared/auth/stepUpContext';
export {
  authQueryKeys,
  useCurrentTeamQuery,
  useLogoutMutation,
  useMeQuery,
  useMyTeamsQuery,
  useSiteMetaQuery,
  useSwitchTeam,
  useUnreadCountQuery,
} from './shared/auth/useAuth';

export {
  PortalExtensionsProvider,
  isExtensionAllowed,
  resolvePortalExtensions,
  usePortalExtensions,
  type ExtensionGate,
  type PortalAuthExtension,
  type PortalAuthViewProps,
  type PortalBannerExtension,
  type PortalPlugin,
  type PortalRouteExtension,
  type PortalSettingsSectionExtension,
  type ResolvedPortalExtensions,
} from './shared/extensions/types';

export {
  SUPPORTED_LOCALES,
  getActiveLocale,
  getMessages,
  initLocale,
  normalizeLocale,
  setActiveLocale,
  useLocale,
  useMessages,
  type Locale,
  type LocaleDescriptor,
  type PortalMessages,
} from './shared/i18n';

export {
  currencyExponent,
  formatBadgeCount,
  formatCount,
  formatDate,
  formatDateTime,
  formatDisplayBalance,
  formatMinorAmount,
  timestampToDate,
} from './shared/lib/format';
export { createIdempotencyKey } from './shared/lib/idempotency';
export {
  DEFAULT_SETTINGS_SECTION,
  SETTINGS_HASH_PREFIX,
  buildSettingsHash,
  buildSettingsHref,
  parseSettingsHash,
  type ParsedSettingsHash,
} from './shared/lib/settingsHash';

export { getActiveTeamId, setActiveTeamId, useActiveTeamId, useTeamStore } from './shared/session/teamStore';

export { initThemeMode, setThemeMode, useThemeMode, useThemeStore, type ThemeMode } from './shared/theme/colorMode';
