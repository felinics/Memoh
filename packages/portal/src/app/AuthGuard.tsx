import { Spinner } from '@memoh/ui';
import { useQueryClient } from '@tanstack/react-query';
import { Outlet, useLocation, useNavigate } from '@tanstack/react-router';
import { useEffect, useRef } from 'react';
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
  getActiveTenantId,
  getActiveTenantUserId,
  readExplicitTenantIdFromSearch,
  readUserLastTenantId,
  resolveTargetTenant,
  setActiveTenantId,
  useActiveTenantId,
  useActiveTenantUserId,
} from '#shared/session/tenantStore';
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
  const authenticated = Boolean(userId);
  // Start ListMyTenants in parallel with GetMe to eliminate the sequential auth-to-tenants waterfall.
  // An expected 401 on the parallel probe while logged out is deduplicated by createPortalQueryClient.
  const tenantsQuery = useMyTenantsQuery();

  const activeTenantId = useActiveTenantId();
  const activeTenantUserId = useActiveTenantUserId();
  const lastDeniedTenantKeyRef = useRef<string | null>(null);
  const loginRedirectStartedRef = useRef(false);

  const unauthenticated =
    (meQuery.isError && isUnauthenticatedError(meQuery.error)) ||
    (!meQuery.isPending && !meQuery.isError && tenantsQuery.isError && isUnauthenticatedError(tenantsQuery.error));

  useEffect(() => {
    if (!authenticated || !userId) return;
    const pendingOAuth = consumePendingOAuthMethod();
    if (pendingOAuth) {
      recordLastAuthMethod(pendingOAuth);
      broadcastPortalSessionStarted(userId);
    }
  }, [authenticated, userId]);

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

  const readyToReconcile =
    authenticated &&
    !meQuery.isPending &&
    !meQuery.isError &&
    !tenantsQuery.isPending &&
    !tenantsQuery.isError &&
    !siteMetaQuery.isPending &&
    !siteMetaQuery.isError &&
    Boolean(tenantsQuery.data);

  const multiTenant = isMultiTenantDeployment(siteMetaQuery.data?.capabilities);
  const tenantItems = tenantsQuery.data?.items;

  const resolvedTarget =
    readyToReconcile && tenantItems
      ? resolveTargetTenant({
          userId,
          tenants: tenantItems,
          multiTenant,
          currentActiveTenantId: activeTenantId,
          currentOwnerUserId: activeTenantUserId,
          explicitTenantId: explicitTenantParam,
          localLastTenantId: readUserLastTenantId(userId),
        })
      : { tenantId: activeTenantId, explicitTenantDenied: false };

  const resolvedTenantId = resolvedTarget.tenantId;
  const tenantChanged = readyToReconcile && activeTenantId !== resolvedTenantId;
  const ownerNeedsBind =
    readyToReconcile && resolvedTenantId !== null && Boolean(userId) && activeTenantUserId !== userId;
  const needsTenantReconcile = tenantChanged || ownerNeedsBind || (readyToReconcile && strippedHref !== null);

  useEffect(() => {
    if (!explicitTenantParam) {
      lastDeniedTenantKeyRef.current = null;
    }
    if (!readyToReconcile || !tenantItems) return;

    const liveTenantId = getActiveTenantId();
    const liveOwnerId = getActiveTenantUserId();

    const { tenantId: liveResolved, explicitTenantDenied } = resolveTargetTenant({
      userId,
      tenants: tenantItems,
      multiTenant,
      currentActiveTenantId: liveTenantId,
      currentOwnerUserId: liveOwnerId,
      explicitTenantId: explicitTenantParam,
      localLastTenantId: readUserLastTenantId(userId),
    });

    const liveTenantChanged = liveTenantId !== liveResolved;
    const liveOwnerNeedsBind = liveResolved !== null && Boolean(userId) && liveOwnerId !== userId;

    if (liveTenantChanged || liveOwnerNeedsBind) {
      const appliedExplicit = Boolean(
        explicitTenantParam && !explicitTenantDenied && liveResolved === explicitTenantParam,
      );
      setActiveTenantId(liveResolved, {
        userId,
        persistPreference: Boolean(liveResolved && multiTenant && !appliedExplicit),
      });

      if (liveTenantChanged && liveTenantId !== null) {
        resetPortalTenantQueries(queryClient);
        lifecycle.onTenantChanged?.(liveResolved ?? '');
      }
    }

    if (explicitTenantDenied && explicitTenantParam) {
      const dedupeKey = `${location.href}:${explicitTenantParam}`;
      if (lastDeniedTenantKeyRef.current !== dedupeKey) {
        lastDeniedTenantKeyRef.current = dedupeKey;
        toast.warning(liveResolved ? m.tenant_deepLinkAccessDenied() : m.tenant_deepLinkAccessDeniedNoTenant());
      }
    }

    if (strippedHref !== null) {
      void navigate({ href: strippedHref, replace: true });
    }
  }, [
    activeTenantId,
    activeTenantUserId,
    explicitTenantParam,
    lifecycle,
    location.href,
    m,
    multiTenant,
    navigate,
    queryClient,
    readyToReconcile,
    strippedHref,
    tenantItems,
    userId,
  ]);

  if (unauthenticated) {
    return null;
  }

  if (meQuery.isPending) {
    return (
      <div className="flex h-dvh w-full items-center justify-center bg-page text-ink-3">
        <output className="flex items-center gap-2.5 text-[13.5px]">
          <Spinner />
          <span data-sentry-unmask="">{m.common_loading()}</span>
        </output>
      </div>
    );
  }

  if (meQuery.isError) {
    return (
      <div className="flex h-dvh w-full items-center justify-center bg-page p-6">
        <QueryErrorState
          error={meQuery.error}
          onRetry={() => void meQuery.refetch()}
          retrying={meQuery.isFetching}
          className="w-full max-w-md"
        />
      </div>
    );
  }

  if (tenantsQuery.isPending || siteMetaQuery.isPending || needsTenantReconcile) {
    return (
      <div className="flex h-dvh w-full items-center justify-center bg-page text-ink-3">
        <output className="flex items-center gap-2.5 text-[13.5px]">
          <Spinner />
          <span data-sentry-unmask="">{m.common_loading()}</span>
        </output>
      </div>
    );
  }

  if (tenantsQuery.isError || siteMetaQuery.isError) {
    const retrying = tenantsQuery.isFetching || siteMetaQuery.isFetching;
    return (
      <div className="flex h-dvh w-full items-center justify-center bg-page p-6">
        <QueryErrorState
          error={siteMetaQuery.isError ? siteMetaQuery.error : tenantsQuery.error}
          fallback={siteMetaQuery.isError ? m.auth_siteMetaLoadError() : m.common_unknownError()}
          onRetry={() => {
            if (siteMetaQuery.isError) void siteMetaQuery.refetch();
            if (tenantsQuery.isError) void tenantsQuery.refetch();
          }}
          retrying={retrying}
          className="w-full max-w-md"
        />
      </div>
    );
  }

  return <Outlet />;
}
