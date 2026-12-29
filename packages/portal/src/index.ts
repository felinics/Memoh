export { default as memohLogoUrl } from '#assets/memoh-logo.svg';

export {
  AppShellFrame,
  type AppShellFrameProps,
  type AppShellSettingsContext,
  type AppShellSettingsSearchContext,
  type AppShellSlotContext,
} from './app/AppShellFrame';
export { AuthGuard } from './app/AuthGuard';
export { OfflineBanner } from './app/OfflineBanner';
export { PortalCaptchaProvider, type PortalCaptchaProviderProps } from './app/PortalCaptchaProvider';
export {
  PortalProviders,
  ensurePortalChunkReloadHandler,
  mountPortalRoot,
  type PortalProvidersProps,
} from './app/PortalProviders';
export { PortalEmbeddedRouteError, PortalRouteError, type PortalRouteErrorProps } from './app/PortalRouteError';
export { PortalRuntimeSync, type PortalRuntimeSyncProps } from './app/PortalRuntimeSync';
export {
  LazyAboutSection,
  LazyAccountSection,
  LazyAppearanceSection,
  LazyDevicePage,
  LazyEmailChangeCancelPage,
  LazyHomePage,
  LazyInvitePage,
  LazyLoginHelpPage,
  LazyLoginPage,
  LazyMagicLinkPage,
  LazyMfaPage,
  LazyNotificationsPage,
  LazyNotificationsPanel,
  LazyRoute,
  LazySignupCompletePage,
  LazyTenantSection,
  LazyWorkspacePage,
  PortalNotFound,
  RequireFeatureRole,
  RouteFallback,
  SettingsIndexRedirect,
  SettingsRouteBackdrop,
  WorkspacesSection,
  createChatRoute,
  createSettingsRoutes,
  createWorkspaceRoute,
  isLegacyWorkspacePathname,
  preloadCoreSettingsSections,
  type CreateSettingsRoutesOptions,
  type LazyRouteProps,
  type RequireFeatureRoleProps,
} from './app/RoutePrimitives';
export {
  CORE_SETTINGS_SECTION_IDS,
  SettingsOverlay,
  buildCoreSettingsGroups,
  useCoreSettingsGroups,
  type CoreSettingsSectionId,
  type SettingsActionNavItem,
  type SettingsNavGroup,
  type SettingsNavItem,
  type SettingsOverlayProps,
  type SettingsSectionNavItem,
} from './app/SettingsOverlay';
export {
  SettingsSearchCombobox,
  SettingsSearchList,
  getSettingsSearchOptionId,
  type SettingsSearchComboboxProps,
  type SettingsSearchListProps,
} from './app/SettingsSearchList';
export {
  buildCoreSettingsSearchEntries,
  computeHighlightRanges,
  isSettingsSearchEntryAvailable,
  normalizeSearchText,
  searchSettingsEntries,
  useCoreSettingsSearchEntries,
  type BuildCoreSettingsSearchEntriesContext,
  type SearchSettingsOptions,
  type SettingsSearchDestination,
  type SettingsSearchEntry,
  type SettingsSearchMatch,
  type TextHighlightRange,
} from './app/settingsSearch';
export { UserAccountMenu, type UserAccountMenuProps } from './app/UserAccountMenu';
export { createPortalQueryClient, isPublicAuthPath, type CreatePortalQueryClientOptions } from './app/queryClient';

export { AccountSection, type AccountSectionProps } from './features/account/AccountSection';
export { AuthBots, type AuthBotsProps } from './features/auth/AuthShell';
export { DevicePage } from './features/auth/DevicePage';
export { EmailChangeCancelPage } from './features/auth/EmailChangeCancelPage';
export { InvitePage } from './features/auth/InvitePage';
export {
  LoginHelpPage,
  type LoginHelpPageProps,
  type LoginHelpSlotContent,
  type LoginHelpSlotContext,
  type LoginHelpTopicSlot,
  type LoginHelpTopicSlots,
} from './features/auth/LoginHelpPage';
export {
  LoginPage,
  type LoginAlternateView,
  type LoginAlternateViewMatch,
  type LoginAlternateViewRenderProps,
  type LoginContextNotice,
  type LoginPageProps,
} from './features/auth/LoginPage';
export { MagicLinkPage } from './features/auth/MagicLinkPage';
export { MfaPage } from './features/auth/MfaPage';
export { SignupCompletePage } from './features/auth/SignupCompletePage';
export { HomePage } from './features/home/HomePage';
export { NotificationsPage, type NotificationsPageProps } from './features/notifications/NotificationsPage';
export { NotificationsPanel, type NotificationsPanelProps } from './features/notifications/NotificationsPanel';
export { AboutSection } from './features/preferences/AboutSection';
export { AppearanceSection } from './features/preferences/AppearanceSection';
export { TenantSection } from './features/tenant/TenantSection';

export {
  accountClient,
  authClient,
  credentialClient,
  notificationClient,
  observationClient,
  siteClient,
  tenantClient,
} from './shared/api/clients';
export {
  PortalErrorContext,
  PortalErrorProvider,
  usePortalErrorFormatter,
  usePortalErrorResolver,
  type PortalErrorContextValue,
  type PortalErrorFormatter,
  type PortalErrorProviderProps,
} from './shared/api/errorContext';
export {
  initErrorTracking,
  portalErrorTracker,
  setErrorTrackingPrincipal,
  teardownErrorTracking,
} from './shared/api/errorTracking';
export {
  ADMISSION_DENIED_CODE,
  CAPTCHA_CHALLENGE_INVALID_CODE,
  CAPTCHA_CHALLENGE_REQUIRED_CODE,
  CAPTCHA_PROVIDER_UNAVAILABLE_CODE,
  CaptchaCanceledError,
  EMAIL_TAKEN_CODE,
  HANDLE_RESERVED_CODE,
  HANDLE_TAKEN_CODE,
  LEGAL_ACCEPTANCE_REQUIRED_CODE,
  OAUTH_LINK_REQUIRED_CODE,
  PASSKEY_NOT_FOUND_CODE,
  SIGNUP_INVITATION_INVALID_CODE,
  SIGNUP_TICKET_INVALID_CODE,
  STEP_UP_REQUIRED_CODE,
  StepUpCanceledError,
  TENANT_INVITATION_NOT_FOUND_CODE,
  TENANT_INVITE_SIGNUP_DISABLED_CODE,
  TENANT_SLUG_TAKEN_CODE,
  WebAuthnCanceledError,
  applyFormApiError,
  describePortalError,
  formatErrorCodeMessage,
  formatErrorMessage,
  formatViolationReason,
  isCaptchaCanceledError,
  isCaptchaProviderUnavailableError,
  isEmailTakenError,
  isHandleReservedError,
  isHandleTakenError,
  isLegalAcceptanceRequiredError,
  isSignupAdmissionError,
  isSignupTicketInvalidError,
  isStepUpCanceledError,
  isStepUpRequiredError,
  isTenantSlugTakenError,
  isTransientLoadError,
  isUnauthenticatedError,
  isUserCanceledError,
  isWebAuthnCanceledError,
  resolveFieldLabel,
  type ApplyFormApiErrorOptions,
  type ApplyFormApiErrorResult,
  type DescribedFieldViolation,
  type DescribedPortalError,
  type FormSetError,
  type PortalErrorCodeResolver,
  type PortalErrorFormatOptions,
} from './shared/api/errors';
export {
  PortalNotificationContext,
  PortalNotificationProvider,
  useNotificationLabels,
  usePortalNotificationResolvers,
  type NotificationLabelFormatter,
  type PortalNotificationContextValue,
  type PortalNotificationProviderProps,
} from './shared/api/notificationContext';
export {
  OSS_NOTIFICATION_CATEGORIES,
  OSS_NOTIFICATION_CHANNELS,
  formatNotificationCategoryLabel,
  formatNotificationChannelLabel,
  type FormatNotificationCategoryOptions,
  type FormatNotificationChannelOptions,
  type NotificationCategoryLabelResolver,
  type NotificationChannelLabelResolver,
  type NotificationLabelResolvers,
  type OssNotificationCategory,
  type OssNotificationChannel,
} from './shared/api/notifications';
export { portalQueryKeys } from './shared/api/queryKeys';
export {
  PortalScopeContext,
  PortalScopeProvider,
  usePortalScopeResolvers,
  useScopeLabels,
  type PortalScopeContextValue,
  type PortalScopeProviderProps,
  type ScopeLabelFormatter,
} from './shared/api/scopeContext';
export {
  OSS_GRANTABLE_SCOPES,
  OSS_SCOPE_DOMAINS,
  formatScopeDomainLabel,
  formatScopeLabel,
  lookupScopeDomainLabel,
  lookupScopeLabel,
  type FormatScopeDomainOptions,
  type FormatScopeLabelOptions,
  type OssGrantableScope,
  type OssScopeDomain,
  type ScopeDomainLabelResolver,
  type ScopeLabelResolver,
  type ScopeLabelResolvers,
} from './shared/api/scopes';
export {
  ACCEPT_LANGUAGE_HEADER,
  TENANT_ID_HEADER,
  createCaptchaInterceptor,
  createPortalTransport,
  localeHeaderInterceptor,
  portalTransport,
} from './shared/api/transport';

export {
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
  formatOAuthAuthMethod,
  hasAllSiteFeatures,
  hasFeatureRoleAccess,
  hasSiteFeature,
  isMultiTenantDeployment,
  isSingleTenantDeployment,
  matchesRequiredRole,
  normalizeAuthMethod,
  parseAuthCapabilities,
  type CanonicalAuthMethod,
  type FeatureRoleGate,
  type ParsedAuthCapabilities,
} from './shared/auth/capabilities';
export {
  PortalLifecycleContext,
  usePortalLifecycle,
  type PortalLifecycleHandlers,
} from './shared/auth/lifecycleContext';
export {
  clearSessionLocaleGuard,
  hasPendingPreLoginLocaleOverride,
  hasSessionLocaleGuardForUser,
  persistSignedInLocale,
  reconcileSignInLocale,
  resetLoginLocaleState,
  type PersistSignedInLocaleOptions,
  type ReconcileSignInLocaleOptions,
} from './shared/auth/loginLocale';
export {
  PortalSiteFeatureProvider,
  useSiteFeatureFormatter,
  type PortalSiteFeatureProviderProps,
  type SiteFeatureLabelResolver,
} from './shared/auth/siteFeatureContext';
export { buildOAuthStartUrl, type OAuthStartOptions } from './shared/auth/oauth';
export {
  CredentialScopePicker,
  resolveExpiryOptionLabel,
  type CredentialScopePickerProps,
} from './shared/auth/scopePicker';
export { StepUpContext, useStepUp, type StepUpContextValue } from './shared/auth/stepUpContext';
export {
  authQueryKeys,
  useCurrentTenantQuery,
  useLogoutMutation,
  useMeQuery,
  useMyTenantsQuery,
  usePortalAccess,
  useSiteMetaQuery,
  useSwitchTenant,
  useUnreadCountQuery,
  type UseLogoutMutationOptions,
} from './shared/auth/useAuth';

export {
  CAPTCHA_PROVIDER_HEADER,
  CAPTCHA_TOKEN_HEADER,
  CaptchaExecutionError,
  CaptchaLoadError,
  createAbortError,
  createCaptchaRuntime,
  isAbortLikeError,
  portalCaptchaRuntime,
  type CaptchaAcquireProofOptions,
  type CaptchaAdapter,
  type CaptchaAdapterRegistry,
  type CaptchaChallengeHost,
  type CaptchaConfigView,
  type CaptchaExecuteOptions,
  type CaptchaProof,
  type CaptchaProviderDescriptor,
  type CaptchaRuntime,
  type CaptchaTheme,
} from './shared/captcha';

export {
  DEFAULT_SETTINGS_SECTION,
  DeepLinkAnchor,
  LEGACY_WORKSPACE_ROUTE_PATH,
  OSS_ACCOUNT_MODALS,
  OSS_DEEP_LINK_ANCHORS,
  OSS_DEEP_LINK_CATALOG,
  OSS_LOGIN_HELP_TOPICS,
  OSS_NOTIFICATIONS_FILTERS,
  OSS_NOTIFICATIONS_TABS,
  OSS_SETTINGS_SECTIONS,
  OSS_TENANT_MODALS,
  PORTAL_ROUTE_PATHS,
  PUBLIC_SETTINGS_PATHS,
  SETTINGS_PATH_PREFIX,
  buildDeepLinkUrl,
  buildHrefWithUpdatedSearch,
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
  readSearchString,
  sanitizeActionPath,
  sanitizeEnumParam,
  sanitizeReturnTo,
  searchStrToRecord,
  useDeepLinkFocus,
  useOptionalPortalLocation,
  type AccountSettingsSearch,
  type AppearanceSettingsSearch,
  type DeepLinkAnchorProps,
  type DeepLinkCatalogEntry,
  type DeepLinkQuery,
  type DeepLinkQueryValue,
  type DeviceHrefQuery,
  type LoginHelpHrefQuery,
  type LoginHelpSearch,
  type LoginHelpTopic,
  type LoginHrefQuery,
  type LoginMagicHrefQuery,
  type LoginMfaHrefQuery,
  type NotificationsHrefQuery,
  type NotificationsSearch,
  type OptionalPortalLocation,
  type OssAccountModal,
  type OssDeepLinkAnchor,
  type OssNotificationsFilter,
  type OssNotificationsTab,
  type OssSettingsSection,
  type OssTenantModal,
  type ParsedSettingsPathname,
  type PortalRoutePath,
  type PortalSettingsSearch,
  type SettingsHrefQuery,
  type TenantSettingsSearch,
  type UseDeepLinkFocusOptions,
} from './shared/deeplink';

export {
  LOGIN_LOCALE_OVERRIDE_KEY,
  SUPPORTED_LOCALES,
  clearPreLoginLocaleOverride,
  consumePreLoginLocaleOverride,
  ensurePortalLocaleLoaded,
  getActiveLocale,
  getMessages,
  initLocale,
  isPortalLocaleLoaded,
  m,
  markPreLoginLocaleOverride,
  normalizeLocale,
  normalizeLocaleTag,
  preloadPortalLocale,
  readPreLoginLocaleOverride,
  registerPortalLocaleLoader,
  setActiveLocale,
  setPortalLocale,
  syncPortalLocale,
  useLocale,
  useMessages,
  type Locale,
  type LocaleDescriptor,
  type PortalLocaleLoader,
  type PortalMessages,
  type SupportedLocale,
} from './shared/i18n';

export { isRecord, prefersReducedMotion } from './shared/lib/browser';
export { formatBadgeCount, formatCount, formatDate, formatDateTime, timestampToDate } from './shared/lib/format';
export { createIdempotencyKey } from './shared/lib/idempotency';

export {
  PORTAL_LOGIN_STORAGE_KEY,
  PORTAL_LOGOUT_STORAGE_KEY,
  PORTAL_SESSION_CHANNEL,
  broadcastPortalSessionEnded,
  broadcastPortalSessionStarted,
  subscribePortalSessionEnded,
  subscribePortalSessionStarted,
  type PortalSessionEndedEvent,
  type PortalSessionEndedReason,
  type PortalSessionStartedEvent,
} from './shared/session/sessionSync';
export {
  LAST_TENANT_STORAGE_KEY,
  TAB_TENANT_STORAGE_KEY,
  TENANT_ID_QUERY_PARAM,
  getActiveTenantId,
  getActiveTenantUserId,
  setActiveTenantId,
  useActiveTenantId,
  useActiveTenantUserId,
  useTenantStore,
  type SetActiveTenantOptions,
} from './shared/session/tenantStore';

export { initThemeMode, setThemeMode, useThemeMode, useThemeStore, type ThemeMode } from './shared/theme/colorMode';

export { MemohToaster } from './shared/feedback/MemohToaster';

export {
  AVATAR_ALLOWED_TYPES,
  AVATAR_MAX_BYTES,
  AvatarEditor,
  type AvatarEditorProps,
  type AvatarUploadPayload,
} from './shared/ui/AvatarEditor';
export { InlineRefreshErrorBanner, type InlineRefreshErrorBannerProps } from './shared/ui/InlineRefreshErrorBanner';
export { QueryErrorState, type QueryErrorStateProps } from './shared/ui/QueryErrorState';
export { SectionErrorBoundary, type SectionErrorBoundaryProps } from './shared/ui/SectionErrorBoundary';
export {
  lazyPanel,
  resetFailedLazyPanels,
  type LazyPanelComponent,
  type LazyPanelOptions,
} from './shared/ui/lazyPanel';
