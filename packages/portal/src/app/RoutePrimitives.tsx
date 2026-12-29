import { Button, EmptyState, Spinner } from '@memoh/ui';
import {
  CatchBoundary,
  Navigate,
  createRoute,
  redirect,
  useLocation,
  useMatch,
  useNavigate,
  type AnyRoute,
} from '@tanstack/react-router';
import { Suspense, useContext, useEffect, useRef, useState, type ReactNode } from 'react';
import { ChatSessions } from '#features/chat/ChatSessions';
import { hasFeatureRoleAccess, type FeatureRoleGate } from '#shared/auth/capabilities';
import { usePortalAccess, useSiteMetaQuery, useWorkspaceSession } from '#shared/auth/useAuth';
import {
  DEFAULT_SETTINGS_SECTION,
  LEGACY_WORKSPACE_ROUTE_PATH,
  PORTAL_ROUTE_PATHS,
  ossPortalHref,
  parseSettingsRouteSearch,
  searchStrToRecord,
  type PortalSettingsSearch,
} from '#shared/deeplink/catalog';
import { useOptionalPortalLocation } from '#shared/deeplink/routerLocation';
import { resolveLegacyWorkspaceRedirect } from '#shared/deeplink/safeReturnTo';
import { useMessages } from '#shared/i18n';
import { useActiveTenantUserId, type ScopedTenantRecord } from '#shared/session/tenantStore';
import { QueryErrorState } from '#shared/ui/QueryErrorState';
import { SectionErrorBoundary } from '#shared/ui/SectionErrorBoundary';
import { lazyPanel } from '#shared/ui/lazyPanel';
import { PortalEmbeddedRouteError } from './PortalRouteError';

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
export const LazyWorkspacePage = lazyPanel(() =>
  import('#features/workspace/WorkspacePage').then((mod) => ({ default: mod.WorkspacePage })),
);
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
export const LazyMcpSection = lazyPanel(() =>
  import('#features/chat/McpServerManager').then((mod) => ({ default: mod.McpServerManager })),
);
export const LazySchedulesSection = lazyPanel(() =>
  import('#features/chat/ScheduleManager').then((mod) => ({ default: mod.ScheduleManager })),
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

export function useChatAccess(access: ReturnType<typeof usePortalAccess>) {
  const userId = useActiveTenantUserId();
  const { isPending, activeTenantId, tenants, activeMembership } = access;
  if (isPending) return 'waiting';
  if (!activeTenantId) return tenants.length ? 'waiting' : 'empty';
  const tenant = activeMembership?.tenant;
  if (!userId || tenant?.id !== activeTenantId) return 'waiting';
  if (tenant.suspended) return 'suspended';
  const status = tenant.status?.trim().toUpperCase();
  if (status === 'ACTIVE') return 'active';
  return status === 'PENDING_DELETION' ? 'deleting' : 'unknown';
}

function useChatFallback(page: 'chat' | 'providers' | 'mcp' | 'schedules') {
  const access = useChatAccess(usePortalAccess());
  const { navigateHref } = useOptionalPortalLocation();
  const m = useMessages();
  const settings = page !== 'chat';
  if (access === 'active') return null;
  if (access === 'waiting') return <RouteFallback />;
  if (access === 'empty') return settings ? <p>{m.tenant_noTenantTitle()}</p> : <Navigate to="/" replace />;

  const title = <span data-sentry-unmask="">{m.settings_accessDeniedTitle()}</span>;
  if (access === 'unknown') return <EmptyState title={title} />;
  const [description, label, href] =
    access === 'suspended'
      ? [m.error_code_auth_tenant_suspended(), m.nav_notifications(), PORTAL_ROUTE_PATHS.notifications]
      : [m.tenant_pendingDeletionNotice(), m.nav_tenant(), ossPortalHref.settings('team')];
  return (
    <EmptyState
      title={title}
      description={<span data-sentry-unmask="">{description}</span>}
      action={
        <Button size="sm" data-sentry-unmask="" onClick={() => navigateHref(href, { replace: settings })}>
          {label}
        </Button>
      }
    />
  );
}

export function ProvidersSection() {
  return useChatFallback('providers') ?? <LazyProvidersSection />;
}

export function McpSection() {
  return useChatFallback('mcp') ?? <LazyMcpSection />;
}

export function SchedulesSection() {
  const fallback = useChatFallback('schedules');
  const chats = useContext(ChatSessions);
  if (fallback || !chats) return fallback ?? <RouteFallback />;
  return <LazySchedulesSection key={`${chats.session.userId}:${chats.session.tenantId}`} chats={chats} />;
}

function ChatRouteContent() {
  const fallback = useChatFallback('chat');
  const chats = useContext(ChatSessions);
  const match = useMatch({ strict: false });
  if (fallback || !chats) return fallback;
  const { userId, tenantId } = chats.session;
  return (
    <CatchBoundary
      key={`${userId}:${tenantId}:${chats.editorKey}`}
      getResetKey={() => match}
      errorComponent={PortalEmbeddedRouteError}
    >
      <LazyRoute>
        <LazyChatPage chats={chats} />
      </LazyRoute>
    </CatchBoundary>
  );
}

export function createChatRoute<TParentRoute extends AnyRoute>(getParentRoute: () => TParentRoute) {
  return createRoute({
    getParentRoute,
    path: PORTAL_ROUTE_PATHS.chat,
    component: ChatRouteContent,
    errorComponent: PortalEmbeddedRouteError,
  });
}

export function isLegacyWorkspacePathname(pathname: string): boolean {
  return resolveLegacyWorkspaceRedirect(pathname) !== null;
}

export function WorkspacesSection() {
  const access = usePortalAccess();
  const { activeTenantId: tenantId, isPending } = access;
  const { eligible, allowed, current, userId, error, canPause } = useWorkspaceSession(access);
  const m = useMessages();
  const [screen, setScreen] = useState<ScopedTenantRecord | null>(null);
  if (screen && (screen.tenantId !== tenantId || screen.userId !== userId)) {
    setScreen(null);
  }
  if (isPending || (eligible && current.isPending)) return <RouteFallback />;
  const failure = error && { error, onRetry: () => void current.refetch(), retrying: current.isFetching };
  // Only an already mounted screen can survive a failed access check, never a new visit.
  const paused = canPause && screen?.tenantId === tenantId && screen.userId === userId;
  if (eligible && failure && !paused) return <QueryErrorState compact {...failure} />;
  if ((!allowed && !paused) || !tenantId || !userId) {
    return (
      <EmptyState
        title={<span data-sentry-unmask="">{m.settings_accessDeniedTitle()}</span>}
        description={
          <span data-sentry-unmask="">{tenantId ? m.settings_accessDeniedDesc() : m.tenant_noTenantTitle()}</span>
        }
      />
    );
  }
  const myRole = current.data?.myRole ?? '';
  const canManageTenant = myRole === 'OWNER' || myRole === 'ADMIN';
  return (
    <SectionErrorBoundary featureName="workspace" resetKey={`${userId}:${tenantId}`}>
      <LazyRoute>
        <LazyWorkspacePage
          key={`${userId}:${tenantId}`}
          tenantId={tenantId}
          userId={userId}
          canManageTenant={canManageTenant}
          onScreenChange={setScreen}
          accessError={failure}
        />
      </LazyRoute>
    </SectionErrorBoundary>
  );
}

/**
 * Compatibility redirect from legacy /workspace to /settings/workspaces before route load.
 * Preserves a well-formed team_id for AuthGuard reconciliation and drops all other query params.
 */
export function createWorkspaceRoute<TParentRoute extends AnyRoute>(getParentRoute: () => TParentRoute) {
  return createRoute({
    getParentRoute,
    path: LEGACY_WORKSPACE_ROUTE_PATH,
    beforeLoad: ({ location }) => {
      throw redirect({
        href:
          resolveLegacyWorkspaceRedirect(location.pathname, location.searchStr) ??
          PORTAL_ROUTE_PATHS.settingsWorkspaces,
        replace: true,
      });
    },
    component: () => null,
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
