import { Suspense, lazy, type ComponentType } from 'react';
import { Navigate, createBrowserRouter } from 'react-router';
import { useMyTeamsQuery, useSiteMetaQuery } from '#shared/auth/useAuth';
import {
  isExtensionAllowed,
  resolvePortalExtensions,
  type PortalRouteExtension,
  type ResolvedPortalExtensions,
} from '#shared/extensions/types';
import { useActiveTeamId } from '#shared/session/teamStore';
import { Spinner } from '#shared/ui';
import { AppShell } from './AppShell';
import { AuthGuard } from './AuthGuard';

const LazyLoginPage = lazy(() => import('#features/auth/LoginPage').then((mod) => ({ default: mod.LoginPage })));
const LazyMfaPage = lazy(() => import('#features/auth/MfaPage').then((mod) => ({ default: mod.MfaPage })));
const LazySignupCompletePage = lazy(() =>
  import('#features/auth/SignupCompletePage').then((mod) => ({ default: mod.SignupCompletePage })),
);
const LazyInvitePage = lazy(() => import('#features/auth/InvitePage').then((mod) => ({ default: mod.InvitePage })));
const LazyEmailChangeCancelPage = lazy(() =>
  import('#features/auth/EmailChangeCancelPage').then((mod) => ({ default: mod.EmailChangeCancelPage })),
);
const LazyDevicePage = lazy(() => import('#features/auth/DevicePage').then((mod) => ({ default: mod.DevicePage })));
const LazyWorkspaceHomePage = lazy(() =>
  import('#features/home/WorkspaceHomePage').then((mod) => ({ default: mod.WorkspaceHomePage })),
);
const LazyNotificationsPage = lazy(() =>
  import('#features/notifications/NotificationsPage').then((mod) => ({ default: mod.NotificationsPage })),
);

function RouteFallback() {
  return (
    <div className="flex min-h-[240px] w-full items-center justify-center text-ink-3">
      <Spinner />
    </div>
  );
}

function LazyRoute({ Component }: { readonly Component: ComponentType }) {
  return (
    <Suspense fallback={<RouteFallback />}>
      <Component />
    </Suspense>
  );
}

function ProtectedExtensionRoute({ route }: { readonly route: PortalRouteExtension }) {
  const siteMetaQuery = useSiteMetaQuery();
  const teamsQuery = useMyTeamsQuery();
  const activeTeamId = useActiveTeamId();

  if (siteMetaQuery.isPending || teamsQuery.isPending) {
    return <RouteFallback />;
  }

  const teams = teamsQuery.data?.items ?? [];
  const activeMembership = teams.find((item) => item.team?.id === activeTeamId) ?? teams[0];
  const currentRole = activeMembership?.member?.role;
  const allowed = isExtensionAllowed(route, siteMetaQuery.data?.capabilities, currentRole);

  if (!allowed) {
    return <Navigate to="/" replace />;
  }

  const Component = route.Component;
  return (
    <Suspense fallback={<RouteFallback />}>
      <Component />
    </Suspense>
  );
}

export function createPortalRouter(extensions: ResolvedPortalExtensions = resolvePortalExtensions()) {
  return createBrowserRouter([
    {
      path: '/login',
      element: <LazyRoute Component={LazyLoginPage} />,
    },
    {
      path: '/login/mfa',
      element: <LazyRoute Component={LazyMfaPage} />,
    },
    {
      path: '/signup/complete',
      element: <LazyRoute Component={LazySignupCompletePage} />,
    },
    {
      path: '/teams/invites/:token',
      element: <LazyRoute Component={LazyInvitePage} />,
    },
    {
      path: '/settings/email-change',
      element: <LazyRoute Component={LazyEmailChangeCancelPage} />,
    },
    {
      element: <AuthGuard />,
      children: [
        {
          path: '/device',
          element: <LazyRoute Component={LazyDevicePage} />,
        },
        {
          element: <AppShell />,
          children: [
            { path: '/', element: <LazyRoute Component={LazyWorkspaceHomePage} /> },
            { path: '/settings', element: <LazyRoute Component={LazyWorkspaceHomePage} /> },
            { path: '/settings/:section', element: <LazyRoute Component={LazyWorkspaceHomePage} /> },
            { path: '/notifications', element: <LazyRoute Component={LazyNotificationsPage} /> },
            ...extensions.routes.map((route) => ({
              path: route.path,
              element: <ProtectedExtensionRoute route={route} />,
            })),
          ],
        },
      ],
    },
    {
      path: '*',
      element: <Navigate to="/" replace />,
    },
  ]);
}
