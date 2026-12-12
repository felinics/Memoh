import { Navigate, Outlet, useLocation } from 'react-router';
import { isUnauthenticatedError } from '#shared/api/errors';
import { sanitizeReturnTo } from '#shared/auth/returnTo';
import { useMeQuery, useMyTeamsQuery, useSiteMetaQuery } from '#shared/auth/useAuth';
import { useI18n } from '#shared/i18n';
import { Button, CalloutBanner, Spinner } from '#shared/ui';

export function AuthGuard() {
  const { m } = useI18n();
  const location = useLocation();
  useSiteMetaQuery();

  const meQuery = useMeQuery();
  const authenticated = Boolean(meQuery.data?.user?.id);
  const teamsQuery = useMyTeamsQuery({ enabled: authenticated });

  if (meQuery.isPending) {
    return (
      <div className="flex h-dvh w-full items-center justify-center bg-page text-ink-3">
        <div className="flex items-center gap-2.5 text-[13.5px]">
          <Spinner />
          <span>{m.common.loading}</span>
        </div>
      </div>
    );
  }

  if (meQuery.isError) {
    if (isUnauthenticatedError(meQuery.error)) {
      const target = sanitizeReturnTo(`${location.pathname}${location.search}${location.hash}`);
      const returnToParam = target && target !== '/' ? `?return_to=${encodeURIComponent(target)}` : '';
      return <Navigate to={`/login${returnToParam}`} replace />;
    }
    return (
      <div className="flex h-dvh w-full items-center justify-center bg-page p-6">
        <div className="flex w-full max-w-md flex-col gap-3">
          <CalloutBanner tone="danger">{m.common.unknownError}</CalloutBanner>
          <Button variant="secondary" onClick={() => void meQuery.refetch()}>
            {m.common.retry}
          </Button>
        </div>
      </div>
    );
  }

  if (teamsQuery.isPending) {
    return (
      <div className="flex h-dvh w-full items-center justify-center bg-page text-ink-3">
        <div className="flex items-center gap-2.5 text-[13.5px]">
          <Spinner />
          <span>{m.common.loading}</span>
        </div>
      </div>
    );
  }

  return <Outlet />;
}
