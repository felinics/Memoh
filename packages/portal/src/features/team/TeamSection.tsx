import { Button, EmptyState, SettingsSection } from '@memoh/ui';
import { Plus, Users } from 'lucide-react';
import { useState } from 'react';
import { CreateTeamDialog } from '#shared/auth/CreateTeamDialog';
import { isMultiTenantDeployment } from '#shared/auth/capabilities';
import { useCurrentTeamQuery, useMeQuery, useMyTeamsQuery, useSiteMetaQuery } from '#shared/auth/useAuth';
import { useMessages } from '#shared/i18n';
import { useActiveTeamId } from '#shared/session/teamStore';
import { InlineRefreshErrorBanner } from '#shared/ui/InlineRefreshErrorBanner';
import { QueryErrorState } from '#shared/ui/QueryErrorState';
import { TeamApiKeysCard } from './TeamApiKeysCard';
import { TeamInfoCard } from './TeamInfoCard';
import { TeamInvitationsCard } from './TeamInvitationsCard';
import { TeamLifecycleCard } from './TeamLifecycleCard';
import { TeamMembersCard } from './TeamMembersCard';

export function TeamSection() {
  const m = useMessages();
  const meQuery = useMeQuery();
  const siteMetaQuery = useSiteMetaQuery();
  const activeTeamId = useActiveTeamId();
  const myTeamsQuery = useMyTeamsQuery({ enabled: Boolean(activeTeamId) });
  const activeMembership = myTeamsQuery.data?.items.find((entry) => entry.team?.id === activeTeamId);
  const isPendingDeletion = activeMembership?.team?.status?.toUpperCase() === 'PENDING_DELETION';
  const currentTeamQuery = useCurrentTeamQuery({ enabled: !isPendingDeletion });
  const [inviteOpen, setInviteOpen] = useState(false);
  const [createTeamOpen, setCreateTeamOpen] = useState(false);

  const multiTenant = isMultiTenantDeployment(siteMetaQuery.data?.capabilities);

  if (!activeTeamId) {
    return (
      <>
        <SettingsSection title={m.team_infoSection()} unframed>
          <EmptyState
            icon={<Users size={18} />}
            title={<span data-sentry-unmask="">{m.team_noTeamTitle()}</span>}
            description={<span data-sentry-unmask="">{m.team_noTeamDesc()}</span>}
            action={
              multiTenant ? (
                <Button variant="primary" size="sm" data-sentry-unmask="" onClick={() => setCreateTeamOpen(true)}>
                  <Plus size={14} aria-hidden="true" />
                  {m.team_createTeam()}
                </Button>
              ) : undefined
            }
          />
        </SettingsSection>
        {multiTenant && <CreateTeamDialog open={createTeamOpen} onOpenChange={setCreateTeamOpen} />}
      </>
    );
  }

  // PENDING_DELETION teams are excluded from GetCurrentTeam on the server; render the restore card
  // directly from ListMyTeams so the OWNER can cancel deletion during the grace period.
  if (isPendingDeletion && activeMembership?.team) {
    return (
      <div className="flex flex-col gap-6">
        <TeamLifecycleCard team={activeMembership.team} myRole={activeMembership.member?.role ?? ''} />
      </div>
    );
  }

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
