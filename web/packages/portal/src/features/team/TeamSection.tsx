import { useState } from 'react';
import { isMultiTenantDeployment } from '#shared/auth/capabilities';
import { useCurrentTeamQuery, useMeQuery, useSiteMetaQuery } from '#shared/auth/useAuth';
import { useActiveTeamId } from '#shared/session/teamStore';
import { TeamApiKeysCard } from './TeamApiKeysCard';
import { TeamInfoCard } from './TeamInfoCard';
import { TeamInvitationsCard } from './TeamInvitationsCard';
import { TeamLifecycleCard } from './TeamLifecycleCard';
import { TeamMembersCard } from './TeamMembersCard';

export function TeamSection() {
  const meQuery = useMeQuery();
  const siteMetaQuery = useSiteMetaQuery();
  const currentTeamQuery = useCurrentTeamQuery();
  const activeTeamId = useActiveTeamId();
  const [inviteOpen, setInviteOpen] = useState(false);

  const team = currentTeamQuery.data?.team;
  const teamScopeKey = activeTeamId ?? team?.id ?? 'none';
  const myRole = currentTeamQuery.data?.myRole ?? '';
  const myUserId = meQuery.data?.user?.id;
  const canManageTeam = myRole === 'OWNER' || myRole === 'ADMIN';
  const multiTenant = isMultiTenantDeployment(siteMetaQuery.data?.capabilities);

  return (
    <div className="flex flex-col gap-6">
      <TeamInfoCard
        key={`${team?.id ?? 'none'}:${team?.displayName ?? ''}`}
        team={team}
        myRole={myRole}
        canManageTeam={canManageTeam}
        multiTenant={multiTenant}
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
      {multiTenant && <TeamLifecycleCard team={team} myRole={myRole} />}
    </div>
  );
}
