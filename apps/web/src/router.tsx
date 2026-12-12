import {
  AuthGuard,
  LazyDevicePage,
  LazyEmailChangeCancelPage,
  LazyInvitePage,
  LazyLoginPage,
  LazyMfaPage,
  LazyNotificationsPage,
  LazyRoute,
  LazySignupCompletePage,
  LazyWorkspaceHomePage,
  PortalEmbeddedRouteError,
  PortalNotFound,
  PortalRouteError,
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
    path: '/login',
    component: () => (
      <LazyRoute>
        <LazyLoginPage />
      </LazyRoute>
    ),
  });

  const mfaRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/login/mfa',
    component: () => (
      <LazyRoute>
        <LazyMfaPage />
      </LazyRoute>
    ),
  });

  const signupCompleteRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/signup/complete',
    component: () => (
      <LazyRoute>
        <LazySignupCompletePage />
      </LazyRoute>
    ),
  });

  const inviteRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/teams/invites/$token',
    component: () => (
      <LazyRoute>
        <LazyInvitePage />
      </LazyRoute>
    ),
  });

  const emailChangeCancelRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/settings/email-change',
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
    path: '/device',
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
        <LazyWorkspaceHomePage />
      </LazyRoute>
    ),
  });

  const notificationsRoute = createRoute({
    getParentRoute: () => shellLayoutRoute,
    path: '/notifications',
    component: () => (
      <LazyRoute>
        <LazyNotificationsPage />
      </LazyRoute>
    ),
  });

  const routeTree = rootRoute.addChildren([
    loginRoute,
    mfaRoute,
    signupCompleteRoute,
    inviteRoute,
    emailChangeCancelRoute,
    authLayoutRoute.addChildren([deviceRoute, shellLayoutRoute.addChildren([homeRoute, notificationsRoute])]),
  ]);

  return createRouter({
    routeTree,
    defaultNotFoundComponent: PortalNotFound,
    defaultErrorComponent: PortalRouteError,
    ...(options?.history ? { history: options.history } : {}),
  });
}
