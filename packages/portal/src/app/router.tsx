import { Spinner } from '@memoh/ui';
import {
  Navigate,
  Outlet,
  createRootRoute,
  createRoute,
  createRouter,
  type RouterHistory,
} from '@tanstack/react-router';
import { Suspense, lazy, type ComponentType } from 'react';
import { useMyTeamsQuery, useSiteMetaQuery } from '#shared/auth/useAuth';
import {
  isExtensionAllowed,
  resolvePortalExtensions,
  type PortalRouteExtension,
  type ResolvedPortalExtensions,
} from '#shared/extensions/types';
import { useActiveTeamId } from '#shared/session/teamStore';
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

function createLazyRouteComponent(Component: ComponentType) {
  return function LazyRouteView() {
    return (
      <Suspense fallback={<RouteFallback />}>
        <Component />
      </Suspense>
    );
  };
}

function RootLayout() {
  return <Outlet />;
}

function RedirectHome() {
  return <Navigate to="/" replace />;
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

export interface CreatePortalRouterOptions {
  readonly history?: RouterHistory;
}

export function createPortalRouter(
  extensions: ResolvedPortalExtensions = resolvePortalExtensions(),
  options: CreatePortalRouterOptions = {},
) {
  const rootRoute = createRootRoute({
    component: RootLayout,
    notFoundComponent: RedirectHome,
  });

  const loginRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/login',
    component: createLazyRouteComponent(LazyLoginPage),
  });

  const mfaRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/login/mfa',
    component: createLazyRouteComponent(LazyMfaPage),
  });

  const signupCompleteRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/signup/complete',
    component: createLazyRouteComponent(LazySignupCompletePage),
  });

  const inviteRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/teams/invites/$token',
    component: createLazyRouteComponent(LazyInvitePage),
  });

  const emailChangeCancelRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/settings/email-change',
    component: createLazyRouteComponent(LazyEmailChangeCancelPage),
  });

  const authLayoutRoute = createRoute({
    getParentRoute: () => rootRoute,
    id: '_auth',
    component: AuthGuard,
  });

  const deviceRoute = createRoute({
    getParentRoute: () => authLayoutRoute,
    path: '/device',
    component: createLazyRouteComponent(LazyDevicePage),
  });

  const shellLayoutRoute = createRoute({
    getParentRoute: () => authLayoutRoute,
    id: '_shell',
    component: AppShell,
  });

  const homeRoute = createRoute({
    getParentRoute: () => shellLayoutRoute,
    path: '/',
    component: createLazyRouteComponent(LazyWorkspaceHomePage),
  });

  const notificationsRoute = createRoute({
    getParentRoute: () => shellLayoutRoute,
    path: '/notifications',
    component: createLazyRouteComponent(LazyNotificationsPage),
  });

  const extensionRoutes = extensions.routes.map((route) =>
    createRoute({
      getParentRoute: () => shellLayoutRoute,
      path: route.path,
      component: function ExtensionRouteView() {
        return <ProtectedExtensionRoute route={route} />;
      },
    }),
  );

  const routeTree = rootRoute.addChildren([
    loginRoute,
    mfaRoute,
    signupCompleteRoute,
    inviteRoute,
    emailChangeCancelRoute,
    authLayoutRoute.addChildren([
      deviceRoute,
      shellLayoutRoute.addChildren([homeRoute, notificationsRoute, ...extensionRoutes]),
    ]),
  ]);

  return createRouter({
    routeTree,
    history: options.history,
    defaultNotFoundComponent: RedirectHome,
  });
}
