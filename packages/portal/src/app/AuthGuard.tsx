import { Spinner } from '@memoh/ui';
import { useQueryClient } from '@tanstack/react-query';
import { Outlet, useLocation, useNavigate } from '@tanstack/react-router';
import { useEffect, useRef, useState } from 'react';
import { toast } from 'sonner';
import { isUnauthenticatedError } from '#shared/api/errors';
import { isMultiTenantDeployment } from '#shared/auth/capabilities';
import { consumePendingOAuthMethod, recordLastAuthMethod } from '#shared/auth/lastAuthMethod';
import { usePortalLifecycle } from '#shared/auth/lifecycleContext';
import { resetPortalTenantQueries } from '#shared/auth/tenantLifecycle';
import { useMeQuery, useMyTenantsQuery, useSiteMetaQuery } from '#shared/auth/useAuth';
import { PORTAL_ROUTE_PATHS } from '#shared/deeplink/catalog';
import { sanitizeReturnTo } from '#shared/deeplink/safeReturnTo';
import { useMessages } from '#shared/i18n';
import { broadcastPortalSessionStarted } from '#shared/session/sessionSync';
import {
  buildHrefWithoutTenantId,
  readExplicitTenantIdFromSearch,
  readUserLastTenantId,
  resolveTargetTenant,
  useTenantStore,
} from '#shared/session/tenantStore';
import { InlineRefreshErrorBanner } from '#shared/ui/InlineRefreshErrorBanner';
import { QueryErrorState } from '#shared/ui/QueryErrorState';

export function AuthGuard() {
  const m = useMessages();
  const location = useLocation();
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const lifecycle = usePortalLifecycle();
  const siteMetaQuery = useSiteMetaQuery();

  const meQuery = useMeQuery();
  const userId = meQuery.data?.user?.id ?? null;
  // Start ListMyTenants in parallel with GetMe to eliminate the sequential auth-to-tenants waterfall.
  // An expected 401 on the parallel probe while logged out is deduplicated by createPortalQueryClient.
  const tenantsQuery = useMyTenantsQuery();

  const session = useTenantStore();
  const { activeTenantId, activeTenantUserId } = session;
  const lastDeniedTenantKeyRef = useRef<string | null>(null);
  const loginRedirectStartedRef = useRef(false);

  const queries = [meQuery, siteMetaQuery, tenantsQuery];
  const failed = queries.filter((query) => query.isError);
  const failure = failed[0];
  const unauthenticated = failed.some((query) => isUnauthenticatedError(query.error));
  const pending = queries.some((query) => query.isPending);
  const readyToReconcile = !!userId && !pending && !failure;

  useEffect(() => {
    if (!readyToReconcile || !userId) return;
    const pendingOAuth = consumePendingOAuthMethod();
    if (pendingOAuth) {
      recordLastAuthMethod(pendingOAuth);
      broadcastPortalSessionStarted(userId);
    }
  }, [readyToReconcile, userId]);

  useEffect(() => {
    if (!unauthenticated) {
      loginRedirectStartedRef.current = false;
      return;
    }
    if (loginRedirectStartedRef.current) return;
    loginRedirectStartedRef.current = true;
    const target = sanitizeReturnTo(location.href);
    if (target && target !== '/') {
      void navigate({ to: PORTAL_ROUTE_PATHS.login, search: { return_to: target }, replace: true });
    } else {
      void navigate({ to: PORTAL_ROUTE_PATHS.login, replace: true });
    }
  }, [location.href, navigate, unauthenticated]);

  const explicitTenantParam = readExplicitTenantIdFromSearch(location.searchStr);
  const strippedHref = buildHrefWithoutTenantId(location.href);

  const multiTenant = isMultiTenantDeployment(siteMetaQuery.data?.capabilities);
  const tenantItems = tenantsQuery.data?.items;

  const target =
    userId && tenantItems && siteMetaQuery.data
      ? resolveTargetTenant({
          userId,
          tenants: tenantItems,
          multiTenant,
          currentActiveTenantId: activeTenantId,
          currentOwnerUserId: activeTenantUserId,
          explicitTenantId: explicitTenantParam,
          localLastTenantId: readUserLastTenantId(userId),
        })
      : null;

  const tenantId = target?.tenantId;
  const denied = target?.explicitTenantDenied;
  const bound = tenantId === activeTenantId && (!activeTenantId || activeTenantUserId === userId);
  // A failed cache entry may keep an existing outlet, but must never admit a new principal or deep link.
  const [admitted, setAdmitted] = useState<{ userId: string; tenantId: string | null } | null>(null);
  const sameScope = admitted?.userId === userId && admitted?.tenantId === activeTenantId;
  const showOutlet =
    bound &&
    strippedHref === null &&
    !pending &&
    !unauthenticated &&
    (!failure || (sameScope && !tenantItems?.some(({ member }) => member?.userId && member.userId !== userId)));
  if (showOutlet && !sameScope && userId) setAdmitted({ userId, tenantId: activeTenantId });
  if (!showOutlet && admitted) setAdmitted(null);

  useEffect(() => {
    if (!explicitTenantParam) {
      lastDeniedTenantKeyRef.current = null;
    }
    // A newer store snapshot will reconcile on its own render.
    if (!readyToReconcile || tenantId === undefined || session !== useTenantStore.getState()) return;

    if (!bound) {
      const appliedExplicit = explicitTenantParam && !denied && tenantId === explicitTenantParam;
      session.setActiveTenantId(tenantId, {
        userId,
        persistPreference: Boolean(tenantId && multiTenant && !appliedExplicit),
      });

      if (activeTenantId !== null && activeTenantId !== tenantId) {
        resetPortalTenantQueries(queryClient);
        lifecycle.onTenantChanged?.(tenantId ?? '');
      }
    }

    if (denied && explicitTenantParam) {
      const dedupeKey = `${location.href}:${explicitTenantParam}`;
      if (lastDeniedTenantKeyRef.current !== dedupeKey) {
        lastDeniedTenantKeyRef.current = dedupeKey;
        toast.warning(tenantId ? m.tenant_deepLinkAccessDenied() : m.tenant_deepLinkAccessDeniedNoTenant());
      }
    }

    if (strippedHref !== null) {
      void navigate({ href: strippedHref, replace: true });
    }
  }, [
    activeTenantId,
    bound,
    denied,
    explicitTenantParam,
    lifecycle,
    location.href,
    m,
    multiTenant,
    navigate,
    queryClient,
    readyToReconcile,
    session,
    strippedHref,
    tenantId,
    userId,
  ]);

  if (unauthenticated) {
    return null;
  }

  const errorProps = {
    error: failure?.error,
    retrying: failed.some((query) => query.isFetching),
    onRetry() {
      for (const query of failed) void query.refetch();
    },
  };
  if (showOutlet) {
    return (
      <>
        {failure && <InlineRefreshErrorBanner {...errorProps} />}
        <Outlet />
      </>
    );
  }
  if (failure) {
    return (
      <div className="flex h-dvh w-full items-center justify-center bg-page p-6">
        <QueryErrorState
          {...errorProps}
          fallback={siteMetaQuery.isError ? m.auth_siteMetaLoadError() : m.common_unknownError()}
          className="w-full max-w-md"
        />
      </div>
    );
  }

  return (
    <div className="flex h-dvh w-full items-center justify-center bg-page text-ink-3">
      <output className="flex items-center gap-2.5 text-[13.5px]">
        <Spinner />
        <span data-sentry-unmask="">{m.common_loading()}</span>
      </output>
    </div>
  );
}
