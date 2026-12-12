import { Button, CalloutBanner, Spinner } from '@memoh/ui';
import { Navigate, Outlet, useLocation } from '@tanstack/react-router';
import { isUnauthenticatedError } from '#shared/api/errors';
import { sanitizeReturnTo } from '#shared/auth/returnTo';
import { useMeQuery, useMyTeamsQuery, useSiteMetaQuery } from '#shared/auth/useAuth';
import { useMessages } from '#shared/i18n';

export function AuthGuard() {
  const m = useMessages();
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
          <span>{m.common_loading()}</span>
        </div>
      </div>
    );
  }

  if (meQuery.isError) {
    if (isUnauthenticatedError(meQuery.error)) {
      const target = sanitizeReturnTo(location.href);
      if (target && target !== '/') {
        return <Navigate to="/login" search={{ return_to: target }} replace />;
      }
      return <Navigate to="/login" replace />;
    }
    return (
      <div className="flex h-dvh w-full items-center justify-center bg-page p-6">
        <div className="flex w-full max-w-md flex-col gap-3">
          <CalloutBanner tone="danger">{m.common_unknownError()}</CalloutBanner>
          <Button variant="secondary" onClick={() => void meQuery.refetch()}>
            {m.common_retry()}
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
          <span>{m.common_loading()}</span>
        </div>
      </div>
    );
  }

  return <Outlet />;
}
