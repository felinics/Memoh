import { useEffect } from 'react';
import { initErrorTracking, setErrorTrackingPrincipal } from '#shared/api/errorTracking';
import { useMeQuery, useMyTeamsQuery, useSiteMetaQuery } from '#shared/auth/useAuth';
import { initLocale } from '#shared/i18n';
import { setActiveTeamId, useActiveTeamId } from '#shared/session/teamStore';
import { initThemeMode } from '#shared/theme/colorMode';

/**
 * Single mounted runtime coordinator inside PortalProviders.
 * Synchronizes theme/locale bootstrapping, lazy error tracking setup, principal identity,
 * and active-team reconciliation without duplicating side-effects across query hooks.
 */
export function PortalRuntimeSync() {
  const siteMetaQuery = useSiteMetaQuery({ enabled: false });
  const meQuery = useMeQuery({ enabled: false });
  const myTeamsQuery = useMyTeamsQuery({ enabled: false });
  const activeTeamId = useActiveTeamId();

  useEffect(() => {
    initThemeMode();
    initLocale();
  }, []);

  useEffect(() => {
    if (siteMetaQuery.data) {
      void initErrorTracking(siteMetaQuery.data);
    }
  }, [siteMetaQuery.data]);

  const userId = meQuery.data?.user?.id;
  useEffect(() => {
    if (userId) {
      setErrorTrackingPrincipal({ actorId: userId, plane: 'customer' });
    }
  }, [userId]);

  const teamItems = myTeamsQuery.data?.items;
  useEffect(() => {
    if (!teamItems || teamItems.length === 0) return;
    const valid = activeTeamId && teamItems.some((entry) => entry.team?.id === activeTeamId);
    if (!valid) {
      const firstId = teamItems[0]?.team?.id;
      if (firstId) {
        setActiveTeamId(firstId);
      }
    }
  }, [activeTeamId, teamItems]);

  return null;
}
