import { Spinner } from '@memoh/ui';
import { Navigate } from '@tanstack/react-router';
import { Suspense, lazy, type ReactNode } from 'react';
import { hasFeatureRoleAccess, type FeatureRoleGate } from '#shared/auth/capabilities';
import { usePortalAccess, useSiteMetaQuery } from '#shared/auth/useAuth';
import { useMessages } from '#shared/i18n';

export const LazyLoginPage = lazy(() => import('#features/auth/LoginPage').then((mod) => ({ default: mod.LoginPage })));
export const LazyMfaPage = lazy(() => import('#features/auth/MfaPage').then((mod) => ({ default: mod.MfaPage })));
export const LazySignupCompletePage = lazy(() =>
  import('#features/auth/SignupCompletePage').then((mod) => ({ default: mod.SignupCompletePage })),
);
export const LazyInvitePage = lazy(() =>
  import('#features/auth/InvitePage').then((mod) => ({ default: mod.InvitePage })),
);
export const LazyEmailChangeCancelPage = lazy(() =>
  import('#features/auth/EmailChangeCancelPage').then((mod) => ({ default: mod.EmailChangeCancelPage })),
);
export const LazyDevicePage = lazy(() =>
  import('#features/auth/DevicePage').then((mod) => ({ default: mod.DevicePage })),
);
export const LazyWorkspaceHomePage = lazy(() =>
  import('#features/home/WorkspaceHomePage').then((mod) => ({ default: mod.WorkspaceHomePage })),
);
export const LazyNotificationsPage = lazy(() =>
  import('#features/notifications/NotificationsPage').then((mod) => ({ default: mod.NotificationsPage })),
);
export const LazyNotificationsPanel = lazy(() =>
  import('#features/notifications/NotificationsPanel').then((mod) => ({ default: mod.NotificationsPanel })),
);
export const LazyTeamSection = lazy(() =>
  import('#features/team/TeamSection').then((mod) => ({ default: mod.TeamSection })),
);
export const LazyAccountSection = lazy(() =>
  import('#features/account/AccountSection').then((mod) => ({ default: mod.AccountSection })),
);
export const LazyAppearanceSection = lazy(() =>
  import('#features/preferences/AppearanceSection').then((mod) => ({ default: mod.AppearanceSection })),
);
export const LazyAboutSection = lazy(() =>
  import('#features/preferences/AboutSection').then((mod) => ({ default: mod.AboutSection })),
);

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

export function PortalNotFound() {
  useSiteMetaQuery();
  return <Navigate to="/" replace />;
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
