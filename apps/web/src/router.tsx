import {
  AuthGuard,
  LazyDevicePage,
  LazyEmailChangeCancelPage,
  LazyHomePage,
  LazyInvitePage,
  LazyLoginHelpPage,
  LazyLoginPage,
  LazyMagicLinkPage,
  LazyMfaPage,
  LazyNotificationsPage,
  LazyRoute,
  LazySignupCompletePage,
  PORTAL_ROUTE_PATHS,
  PortalEmbeddedRouteError,
  PortalNotFound,
  PortalRouteError,
  createChatRoute,
  createSettingsRoutes,
  createWorkspaceRoute,
} from '@memoh/portal';
import { Outlet, createRootRoute, createRoute, createRouter, type RouterHistory } from '@tanstack/react-router';
import { OssAppShell } from './AppShell';

export interface CreateOssRouterOptions {
  readonly history?: RouterHistory;
}

export function createOssRouter(options?: CreateOssRouterOptions) {
  const rootRoute = createRootRoute({
    component: Outlet,
    notFoundComponent: PortalNotFound,
    errorComponent: PortalRouteError,
  });

  const loginRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: PORTAL_ROUTE_PATHS.login,
    component: () => (
      <LazyRoute>
        <LazyLoginPage />
      </LazyRoute>
    ),
  });

  const loginHelpRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: PORTAL_ROUTE_PATHS.loginHelp,
    component: () => (
      <LazyRoute>
        <LazyLoginHelpPage />
      </LazyRoute>
    ),
  });

  const mfaRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: PORTAL_ROUTE_PATHS.loginMfa,
    component: () => (
      <LazyRoute>
        <LazyMfaPage />
      </LazyRoute>
    ),
  });

  const magicLinkRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: PORTAL_ROUTE_PATHS.loginMagic,
    component: () => (
      <LazyRoute>
        <LazyMagicLinkPage />
      </LazyRoute>
    ),
  });

  const signupCompleteRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: PORTAL_ROUTE_PATHS.signupComplete,
    component: () => (
      <LazyRoute>
        <LazySignupCompletePage />
      </LazyRoute>
    ),
  });

  const inviteRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: PORTAL_ROUTE_PATHS.tenantInvite.replace(':token', '$token'),
    component: () => (
      <LazyRoute>
        <LazyInvitePage />
      </LazyRoute>
    ),
  });

  const emailChangeCancelRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: PORTAL_ROUTE_PATHS.settingsEmailChange,
    component: () => (
      <LazyRoute>
        <LazyEmailChangeCancelPage />
      </LazyRoute>
    ),
  });

  const authLayoutRoute = createRoute({
    getParentRoute: () => rootRoute,
    id: '_auth',
    component: AuthGuard,
  });

  const deviceRoute = createRoute({
    getParentRoute: () => authLayoutRoute,
    path: PORTAL_ROUTE_PATHS.device,
    component: () => (
      <LazyRoute>
        <LazyDevicePage />
      </LazyRoute>
    ),
  });

  const shellLayoutRoute = createRoute({
    getParentRoute: () => authLayoutRoute,
    id: '_shell',
    component: OssAppShell,
    errorComponent: PortalEmbeddedRouteError,
  });

  const homeRoute = createRoute({
    getParentRoute: () => shellLayoutRoute,
    path: '/',
    component: () => (
      <LazyRoute>
        <LazyHomePage />
      </LazyRoute>
    ),
  });

  const notificationsRoute = createRoute({
    getParentRoute: () => shellLayoutRoute,
    path: PORTAL_ROUTE_PATHS.notifications,
    component: () => (
      <LazyRoute>
        <LazyNotificationsPage />
      </LazyRoute>
    ),
  });

  const chatRoute = createChatRoute(() => shellLayoutRoute);
  const workspaceRoute = createWorkspaceRoute(() => shellLayoutRoute);
  const settingsRoutes = createSettingsRoutes(() => shellLayoutRoute);

  const routeTree = rootRoute.addChildren([
    loginRoute,
    loginHelpRoute,
    mfaRoute,
    magicLinkRoute,
    signupCompleteRoute,
    inviteRoute,
    emailChangeCancelRoute,
    authLayoutRoute.addChildren([
      deviceRoute,
      shellLayoutRoute.addChildren([homeRoute, chatRoute, workspaceRoute, notificationsRoute, ...settingsRoutes]),
    ]),
  ]);

  return createRouter({
    routeTree,
    defaultPreload: 'intent',
    defaultPreloadStaleTime: 0,
    defaultNotFoundComponent: PortalNotFound,
    defaultErrorComponent: PortalRouteError,
    ...(options?.history ? { history: options.history } : {}),
  });
}
