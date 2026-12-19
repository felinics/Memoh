import { Button, EmptyState, SettingsSection } from '@memoh/ui';
import { Plus, Users } from 'lucide-react';
import { useCallback, useEffect, useState } from 'react';
import { CreateTeamDialog } from '#shared/auth/CreateTeamDialog';
import { isMultiTenantDeployment } from '#shared/auth/capabilities';
import { useCurrentTeamQuery, useMeQuery, useMyTeamsQuery, useSiteMetaQuery } from '#shared/auth/useAuth';
import { DeepLinkAnchor } from '#shared/deeplink/DeepLinkAnchor';
import { parseTeamSettingsSearch, searchStrToRecord, type OssTeamModal } from '#shared/deeplink/catalog';
import { buildHrefWithUpdatedSearch, useOptionalPortalLocation } from '#shared/deeplink/routerLocation';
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
  const location = useOptionalPortalLocation();
  const meQuery = useMeQuery();
  const siteMetaQuery = useSiteMetaQuery();
  const activeTeamId = useActiveTeamId();
  const myTeamsQuery = useMyTeamsQuery({ enabled: Boolean(activeTeamId) });
  const activeMembership = myTeamsQuery.data?.items.find((entry) => entry.team?.id === activeTeamId);
  const isPendingDeletion = activeMembership?.team?.status?.toUpperCase() === 'PENDING_DELETION';
  const currentTeamQuery = useCurrentTeamQuery({ enabled: !isPendingDeletion });
  const [localModal, setLocalModal] = useState<OssTeamModal | null>(null);

  const parsedSearch = location.hasRouter ? parseTeamSettingsSearch(searchStrToRecord(location.searchStr)) : {};
  const requestedModal: OssTeamModal | null = location.hasRouter ? (parsedSearch.modal ?? null) : localModal;

  const setModal = useCallback(
    (nextModal: OssTeamModal | null) => {
      if (!location.hasRouter) {
        setLocalModal(nextModal);
        return;
      }
      const nextHref = buildHrefWithUpdatedSearch(location.href, { modal: nextModal });
      if (nextHref !== location.href) {
        location.navigateHref(nextHref, { replace: true });
      }
    },
    [location],
  );

  const multiTenant = isMultiTenantDeployment(siteMetaQuery.data?.capabilities);
  const team = currentTeamQuery.data?.team;
  const myRole = currentTeamQuery.data?.myRole ?? '';
  const canManageTeam = myRole === 'OWNER' || myRole === 'ADMIN';

  const canOpenCreateTeam = !siteMetaQuery.isPending && multiTenant;
  const canOpenInvite =
    Boolean(activeTeamId) &&
    !isPendingDeletion &&
    !currentTeamQuery.isPending &&
    !currentTeamQuery.isError &&
    canManageTeam;

  const createTeamOpen = requestedModal === 'create-team' && canOpenCreateTeam;
  const inviteOpen = requestedModal === 'invite' && canOpenInvite;

  useEffect(() => {
    if (!location.hasRouter || !parsedSearch.modal) return;
    const scrubModal = () => {
      const nextHref = buildHrefWithUpdatedSearch(location.href, { modal: null });
      if (nextHref !== location.href) {
        location.navigateHref(nextHref, { replace: true });
      }
    };
    if (parsedSearch.modal === 'create-team' && !siteMetaQuery.isPending && !multiTenant) {
      scrubModal();
      return;
    }
    if (parsedSearch.modal === 'invite') {
      if (!activeTeamId || isPendingDeletion) {
        scrubModal();
        return;
      }
      if (!currentTeamQuery.isPending && (currentTeamQuery.isError || !canManageTeam)) {
        scrubModal();
      }
    }
  }, [
    activeTeamId,
    canManageTeam,
    currentTeamQuery.isError,
    currentTeamQuery.isPending,
    isPendingDeletion,
    location,
    multiTenant,
    parsedSearch.modal,
    siteMetaQuery.isPending,
  ]);

  if (!activeTeamId) {
    return (
      <>
        <DeepLinkAnchor id="team.general">
          <SettingsSection title={m.team_infoSection()} unframed>
            <EmptyState
              icon={<Users size={18} />}
              title={<span data-sentry-unmask="">{m.team_noTeamTitle()}</span>}
              description={<span data-sentry-unmask="">{m.team_noTeamDesc()}</span>}
              action={
                multiTenant ? (
                  <Button variant="primary" size="sm" data-sentry-unmask="" onClick={() => setModal('create-team')}>
                    <Plus size={14} aria-hidden="true" />
                    {m.team_createTeam()}
                  </Button>
                ) : undefined
              }
            />
          </SettingsSection>
        </DeepLinkAnchor>
        {multiTenant && (
          <CreateTeamDialog open={createTeamOpen} onOpenChange={(next) => setModal(next ? 'create-team' : null)} />
        )}
      </>
    );
  }

  // PENDING_DELETION teams are excluded from GetCurrentTeam on the server; render the restore card
  // directly from ListMyTeams so the OWNER can cancel deletion during the grace period.
  if (isPendingDeletion && activeMembership?.team) {
    return (
      <div className="flex flex-col gap-6">
        <DeepLinkAnchor id="team.general">
          <TeamLifecycleCard team={activeMembership.team} myRole={activeMembership.member?.role ?? ''} />
        </DeepLinkAnchor>
        {multiTenant && (
          <CreateTeamDialog open={createTeamOpen} onOpenChange={(next) => setModal(next ? 'create-team' : null)} />
        )}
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

  const teamScopeKey = activeTeamId ?? team?.id ?? 'none';
  const myUserId = meQuery.data?.user?.id;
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
      <DeepLinkAnchor id="team.general">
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
          onOpenCreateTeam={() => setModal('create-team')}
        />
      </DeepLinkAnchor>
      <DeepLinkAnchor id="team.members">
        <TeamMembersCard
          key={`members:${teamScopeKey}`}
          myUserId={myUserId}
          myRole={myRole}
          canManageTeam={canManageTeam}
          onOpenInvite={() => setModal('invite')}
        />
      </DeepLinkAnchor>
      <TeamInvitationsCard
        key={`invitations:${teamScopeKey}`}
        canManageTeam={canManageTeam}
        inviteOpen={inviteOpen}
        onInviteOpenChange={(next) => setModal(next ? 'invite' : null)}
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
      {multiTenant && (
        <CreateTeamDialog open={createTeamOpen} onOpenChange={(next) => setModal(next ? 'create-team' : null)} />
      )}
    </div>
  );
}
