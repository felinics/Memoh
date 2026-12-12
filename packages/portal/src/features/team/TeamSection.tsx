import { useQueryClient } from '@tanstack/react-query';
import { useEffect, useRef, useState } from 'react';
import { isTeamAccessRevokedError } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { isMultiTenantDeployment } from '#shared/auth/capabilities';
import { useCurrentTeamQuery, useMeQuery, useSiteMetaQuery } from '#shared/auth/useAuth';
import { useActiveTeamId } from '#shared/session/teamStore';
import { InlineRefreshErrorBanner } from '#shared/ui/InlineRefreshErrorBanner';
import { QueryErrorState } from '#shared/ui/QueryErrorState';
import { TeamApiKeysCard } from './TeamApiKeysCard';
import { TeamInfoCard } from './TeamInfoCard';
import { TeamInvitationsCard } from './TeamInvitationsCard';
import { TeamLifecycleCard } from './TeamLifecycleCard';
import { TeamMembersCard } from './TeamMembersCard';

export function TeamSection() {
  const queryClient = useQueryClient();
  const meQuery = useMeQuery();
  const siteMetaQuery = useSiteMetaQuery();
  const currentTeamQuery = useCurrentTeamQuery();
  const activeTeamId = useActiveTeamId();
  const [inviteOpen, setInviteOpen] = useState(false);
  const invalidatedRevokedTeamRef = useRef<string | null>(null);

  useEffect(() => {
    if (!activeTeamId || !currentTeamQuery.isError) {
      if (invalidatedRevokedTeamRef.current !== null) {
        invalidatedRevokedTeamRef.current = null;
      }
      return;
    }
    if (!isTeamAccessRevokedError(currentTeamQuery.error)) {
      return;
    }
    if (invalidatedRevokedTeamRef.current === activeTeamId) {
      return;
    }
    invalidatedRevokedTeamRef.current = activeTeamId;
    void queryClient.invalidateQueries({ queryKey: portalQueryKeys.myTeams });
  }, [activeTeamId, currentTeamQuery.error, currentTeamQuery.isError, queryClient]);

  if (currentTeamQuery.isError && !currentTeamQuery.data) {
    return (
      <QueryErrorState
        error={currentTeamQuery.error}
        onRetry={() => void currentTeamQuery.refetch()}
        retrying={currentTeamQuery.isFetching}
      />
    );
  }

  const team = currentTeamQuery.data?.team;
  const teamScopeKey = activeTeamId ?? team?.id ?? 'none';
  const myRole = currentTeamQuery.data?.myRole ?? '';
  const myUserId = meQuery.data?.user?.id;
  const canManageTeam = myRole === 'OWNER' || myRole === 'ADMIN';
  const multiTenant = isMultiTenantDeployment(siteMetaQuery.data?.capabilities);
  const teamLoading = Boolean(activeTeamId) && currentTeamQuery.isPending;
  const teamError = currentTeamQuery.isError ? currentTeamQuery.error : null;

  return (
    <div className="flex flex-col gap-6">
      {currentTeamQuery.isError && (
        <InlineRefreshErrorBanner
          error={currentTeamQuery.error}
          onRetry={() => void currentTeamQuery.refetch()}
          retrying={currentTeamQuery.isFetching}
        />
      )}
      <TeamInfoCard
        key={`${team?.id ?? 'none'}:${team?.displayName ?? ''}:${team?.slug ?? ''}`}
        team={team}
        myRole={myRole}
        canManageTeam={canManageTeam}
        multiTenant={multiTenant}
        loading={teamLoading}
        error={teamError}
        retrying={currentTeamQuery.isFetching}
        onRetry={() => void currentTeamQuery.refetch()}
      />
      <TeamMembersCard
        key={`members:${teamScopeKey}`}
        myUserId={myUserId}
        myRole={myRole}
        canManageTeam={canManageTeam}
        onOpenInvite={() => setInviteOpen(true)}
      />
      <TeamInvitationsCard
        key={`invitations:${teamScopeKey}`}
        canManageTeam={canManageTeam}
        inviteOpen={inviteOpen}
        onInviteOpenChange={setInviteOpen}
      />
      <TeamApiKeysCard key={`apikeys:${teamScopeKey}`} canManageTeam={canManageTeam} />
      {multiTenant && (
        <TeamLifecycleCard
          team={team}
          myRole={myRole}
          loading={teamLoading}
          error={teamError}
          retrying={currentTeamQuery.isFetching}
          onRetry={() => void currentTeamQuery.refetch()}
        />
      )}
    </div>
  );
}
