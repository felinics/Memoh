import { Spinner } from '@memoh/ui';
import { Navigate, createRoute, useLocation, useNavigate, type AnyRoute } from '@tanstack/react-router';
import { Suspense, useEffect, useRef, type ReactNode } from 'react';
import { hasFeatureRoleAccess, type FeatureRoleGate } from '#shared/auth/capabilities';
import { usePortalAccess, useSiteMetaQuery } from '#shared/auth/useAuth';
import {
  DEFAULT_SETTINGS_SECTION,
  PORTAL_ROUTE_PATHS,
  ossPortalHref,
  parseSettingsRouteSearch,
  searchStrToRecord,
  type PortalSettingsSearch,
} from '#shared/deeplink/catalog';
import { useMessages } from '#shared/i18n';
import { useActiveTenantId } from '#shared/session/tenantStore';
import { lazyPanel } from '#shared/ui/lazyPanel';

export const LazyLoginPage = lazyPanel(() =>
  import('#features/auth/LoginPage').then((mod) => ({ default: mod.LoginPage })),
);
export const LazyLoginHelpPage = lazyPanel(() =>
  import('#features/auth/LoginHelpPage').then((mod) => ({ default: mod.LoginHelpPage })),
);
export const LazyMfaPage = lazyPanel(() => import('#features/auth/MfaPage').then((mod) => ({ default: mod.MfaPage })));
export const LazyMagicLinkPage = lazyPanel(() =>
  import('#features/auth/MagicLinkPage').then((mod) => ({ default: mod.MagicLinkPage })),
);
export const LazySignupCompletePage = lazyPanel(() =>
  import('#features/auth/SignupCompletePage').then((mod) => ({ default: mod.SignupCompletePage })),
);
export const LazyInvitePage = lazyPanel(() =>
  import('#features/auth/InvitePage').then((mod) => ({ default: mod.InvitePage })),
);
export const LazyEmailChangeCancelPage = lazyPanel(() =>
  import('#features/auth/EmailChangeCancelPage').then((mod) => ({ default: mod.EmailChangeCancelPage })),
);
export const LazyDevicePage = lazyPanel(() =>
  import('#features/auth/DevicePage').then((mod) => ({ default: mod.DevicePage })),
);
export const LazyHomePage = lazyPanel(() =>
  import('#features/home/HomePage').then((mod) => ({ default: mod.HomePage })),
);
const LazyChatPage = lazyPanel(() => import('#features/chat/ChatPage').then((mod) => ({ default: mod.ChatPage })));
export const LazyNotificationsPage = lazyPanel(() =>
  import('#features/notifications/NotificationsPage').then((mod) => ({ default: mod.NotificationsPage })),
);
export const LazyNotificationsPanel = lazyPanel(() =>
  import('#features/notifications/NotificationsPanel').then((mod) => ({ default: mod.NotificationsPanel })),
);
export const LazyTenantSection = lazyPanel(() =>
  import('#features/tenant/TenantSection').then((mod) => ({ default: mod.TenantSection })),
);
export const LazyProvidersSection = lazyPanel(() =>
  import('#features/chat/ProviderManager').then((mod) => ({ default: mod.ProviderManager })),
);
export const LazyAccountSection = lazyPanel(() =>
  import('#features/account/AccountSection').then((mod) => ({ default: mod.AccountSection })),
);
export const LazyAppearanceSection = lazyPanel(() =>
  import('#features/preferences/AppearanceSection').then((mod) => ({ default: mod.AppearanceSection })),
);
export const LazyAboutSection = lazyPanel(() =>
  import('#features/preferences/AboutSection').then((mod) => ({ default: mod.AboutSection })),
);

/** Preloads core OSS settings panel chunks ahead of interaction without mounting them. */
export function preloadCoreSettingsSections(): void {
  void LazyAccountSection.preload();
  void LazyTenantSection.preload();
  void LazyProvidersSection.preload();
  void LazyNotificationsPanel.preload();
  void LazyAppearanceSection.preload();
  void LazyAboutSection.preload();
}

export function RouteFallback() {
  const m = useMessages();
  return (
    <div data-sentry-unmask="" className="flex h-full min-h-[50dvh] w-full items-center justify-center text-ink-3">
      <Spinner label={m.common_loading()} />
    </div>
  );
}

export interface LazyRouteProps {
  readonly children: ReactNode;
  readonly fallback?: ReactNode;
}

export function LazyRoute({ children, fallback }: LazyRouteProps) {
  return <Suspense fallback={fallback ?? <RouteFallback />}>{children}</Suspense>;
}

function ChatRouteContent() {
  const activeTenantId = useActiveTenantId();
  if (!activeTenantId) return <Navigate to="/" replace />;
  return (
    <LazyRoute>
      <LazyChatPage />
    </LazyRoute>
  );
}

export function createChatRoute<TParentRoute extends AnyRoute>(getParentRoute: () => TParentRoute) {
  return createRoute({
    getParentRoute,
    path: PORTAL_ROUTE_PATHS.chat,
    component: ChatRouteContent,
  });
}

export function PortalNotFound() {
  useSiteMetaQuery();
  return <Navigate to="/" replace />;
}

/**
 * Redirects canonical bare /settings to /settings/account while preserving sanitized query params.
 */
export function SettingsIndexRedirect() {
  const location = useLocation();
  const navigate = useNavigate();
  const redirectedRef = useRef(false);

  useEffect(() => {
    if (redirectedRef.current) return;
    redirectedRef.current = true;
    const search = parseSettingsRouteSearch(searchStrToRecord(location.searchStr));
    const targetHref = ossPortalHref.settings(DEFAULT_SETTINGS_SECTION, search);
    const withHash = location.hash ? `${targetHref}#${location.hash}` : targetHref;
    void navigate({ href: withHash, replace: true });
  }, [location.hash, location.searchStr, navigate]);

  return null;
}

/**
 * Renders the calm home backdrop behind SettingsOverlay for canonical /settings/$section routes.
 */
export function SettingsRouteBackdrop() {
  return (
    <LazyRoute>
      <LazyHomePage />
    </LazyRoute>
  );
}

export interface CreateSettingsRoutesOptions {
  /** Optional custom search validator for /settings/$section; defaults to parseSettingsRouteSearch. */
  readonly validateSearch?: (search: Record<string, unknown>) => PortalSettingsSearch;
  /** Optional backdrop component rendered behind SettingsOverlay; defaults to SettingsRouteBackdrop. */
  readonly backdropComponent?: () => ReactNode;
}

/**
 * Creates canonical /settings and /settings/$section TanStack Router routes for host shells.
 */
export function createSettingsRoutes<TParentRoute extends AnyRoute>(
  getParentRoute: () => TParentRoute,
  options?: CreateSettingsRoutesOptions,
) {
  const settingsIndexRoute = createRoute({
    getParentRoute,
    path: '/settings',
    component: SettingsIndexRedirect,
  });

  const settingsSectionRoute = createRoute({
    getParentRoute,
    path: '/settings/$section',
    validateSearch: options?.validateSearch ?? parseSettingsRouteSearch,
    component: options?.backdropComponent ?? SettingsRouteBackdrop,
  });

  return [settingsIndexRoute, settingsSectionRoute] as const;
}

export interface RequireFeatureRoleProps extends FeatureRoleGate {
  readonly children: ReactNode;
  readonly fallbackTo?: string;
}

export function RequireFeatureRole({
  requiredFeatures,
  requiredRoles,
  fallbackTo = '/',
  children,
}: RequireFeatureRoleProps) {
  const { capabilities, currentRole, isPending } = usePortalAccess();

  if (isPending) {
    return <RouteFallback />;
  }

  if (!hasFeatureRoleAccess({ requiredFeatures, requiredRoles }, capabilities, currentRole)) {
    return <Navigate to={fallbackTo} replace />;
  }

  return <>{children}</>;
}
