import { Spinner } from '@memoh/ui';
import { useQueryClient } from '@tanstack/react-query';
import { Outlet, useLocation, useNavigate } from '@tanstack/react-router';
import { useEffect, useRef } from 'react';
import { toast } from 'sonner';
import { isUnauthenticatedError } from '#shared/api/errors';
import { isMultiTenantDeployment } from '#shared/auth/capabilities';
import { usePortalLifecycle } from '#shared/auth/lifecycleContext';
import { resetPortalTeamQueries } from '#shared/auth/teamLifecycle';
import { useMeQuery, useMyTeamsQuery, useSiteMetaQuery } from '#shared/auth/useAuth';
import { PORTAL_ROUTE_PATHS } from '#shared/deeplink/catalog';
import { sanitizeReturnTo } from '#shared/deeplink/safeReturnTo';
import { useMessages } from '#shared/i18n';
import {
  buildHrefWithoutTeamId,
  getActiveTeamId,
  getActiveTeamUserId,
  readExplicitTeamIdFromSearch,
  readUserLastTeamId,
  resolveTargetTeam,
  setActiveTeamId,
  useActiveTeamId,
  useActiveTeamUserId,
} from '#shared/session/teamStore';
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
  // Start ListMyTeams in parallel with GetMe to eliminate the sequential auth-to-teams waterfall.
  // An expected 401 on the parallel probe while logged out is deduplicated by createPortalQueryClient.
  const teamsQuery = useMyTeamsQuery();

  const activeTeamId = useActiveTeamId();
  const activeTeamUserId = useActiveTeamUserId();
  const lastDeniedTeamKeyRef = useRef<string | null>(null);
  const loginRedirectStartedRef = useRef(false);

  const unauthenticated =
    (meQuery.isError && isUnauthenticatedError(meQuery.error)) ||
    (!meQuery.isPending && !meQuery.isError && teamsQuery.isError && isUnauthenticatedError(teamsQuery.error));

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

  const explicitTeamParam = readExplicitTeamIdFromSearch(location.searchStr);
  const strippedHref = buildHrefWithoutTeamId(location.href);

  const readyToReconcile =
    authenticated &&
    !meQuery.isPending &&
    !meQuery.isError &&
    !teamsQuery.isPending &&
    !teamsQuery.isError &&
    !siteMetaQuery.isPending &&
    !siteMetaQuery.isError &&
    Boolean(teamsQuery.data);

  const multiTenant = isMultiTenantDeployment(siteMetaQuery.data?.capabilities);
  const teamItems = teamsQuery.data?.items;

  const resolvedTarget =
    readyToReconcile && teamItems
      ? resolveTargetTeam({
          userId,
          teams: teamItems,
          multiTenant,
          currentActiveTeamId: activeTeamId,
          currentOwnerUserId: activeTeamUserId,
          explicitTeamId: explicitTeamParam,
          localLastTeamId: readUserLastTeamId(userId),
        })
      : { teamId: activeTeamId, explicitTeamDenied: false };

  const resolvedTeamId = resolvedTarget.teamId;
  const teamChanged = readyToReconcile && activeTeamId !== resolvedTeamId;
  const ownerNeedsBind = readyToReconcile && resolvedTeamId !== null && Boolean(userId) && activeTeamUserId !== userId;
  const needsTeamReconcile = teamChanged || ownerNeedsBind || (readyToReconcile && strippedHref !== null);

  useEffect(() => {
    if (!explicitTeamParam) {
      lastDeniedTeamKeyRef.current = null;
    }
    if (!readyToReconcile || !teamItems) return;

    const liveTeamId = getActiveTeamId();
    const liveOwnerId = getActiveTeamUserId();

    const { teamId: liveResolved, explicitTeamDenied } = resolveTargetTeam({
      userId,
      teams: teamItems,
      multiTenant,
      currentActiveTeamId: liveTeamId,
      currentOwnerUserId: liveOwnerId,
      explicitTeamId: explicitTeamParam,
      localLastTeamId: readUserLastTeamId(userId),
    });

    const liveTeamChanged = liveTeamId !== liveResolved;
    const liveOwnerNeedsBind = liveResolved !== null && Boolean(userId) && liveOwnerId !== userId;

    if (liveTeamChanged || liveOwnerNeedsBind) {
      const appliedExplicit = Boolean(explicitTeamParam && !explicitTeamDenied && liveResolved === explicitTeamParam);
      setActiveTeamId(liveResolved, {
        userId,
        persistPreference: Boolean(liveResolved && multiTenant && !appliedExplicit),
      });

      if (liveTeamChanged && liveTeamId !== null) {
        resetPortalTeamQueries(queryClient);
        lifecycle.onTeamChanged?.(liveResolved ?? '');
      }
    }

    if (explicitTeamDenied && explicitTeamParam) {
      const dedupeKey = `${location.href}:${explicitTeamParam}`;
      if (lastDeniedTeamKeyRef.current !== dedupeKey) {
        lastDeniedTeamKeyRef.current = dedupeKey;
        toast.warning(liveResolved ? m.team_deepLinkAccessDenied() : m.team_deepLinkAccessDeniedNoTeam());
      }
    }

    if (strippedHref !== null) {
      void navigate({ href: strippedHref, replace: true });
    }
  }, [
    activeTeamId,
    activeTeamUserId,
    explicitTeamParam,
    lifecycle,
    location.href,
    m,
    multiTenant,
    navigate,
    queryClient,
    readyToReconcile,
    strippedHref,
    teamItems,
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

  if (teamsQuery.isPending || siteMetaQuery.isPending || needsTeamReconcile) {
    return (
      <div className="flex h-dvh w-full items-center justify-center bg-page text-ink-3">
        <output className="flex items-center gap-2.5 text-[13.5px]">
          <Spinner />
          <span data-sentry-unmask="">{m.common_loading()}</span>
        </output>
      </div>
    );
  }

  if (teamsQuery.isError || siteMetaQuery.isError) {
    const retrying = teamsQuery.isFetching || siteMetaQuery.isFetching;
    return (
      <div className="flex h-dvh w-full items-center justify-center bg-page p-6">
        <QueryErrorState
          error={siteMetaQuery.isError ? siteMetaQuery.error : teamsQuery.error}
          fallback={siteMetaQuery.isError ? m.auth_siteMetaLoadError() : m.common_unknownError()}
          onRetry={() => {
            if (siteMetaQuery.isError) void siteMetaQuery.refetch();
            if (teamsQuery.isError) void teamsQuery.refetch();
          }}
          retrying={retrying}
          className="w-full max-w-md"
        />
      </div>
    );
  }

  return <Outlet />;
}
