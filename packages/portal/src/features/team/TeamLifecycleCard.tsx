import type { Team } from '@memoh/api-sdk';
import { AlertDialog, Button, CalloutBanner, SettingsRow, SettingsSection } from '@memoh/ui';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { useState } from 'react';
import { toast } from 'sonner';
import { teamClient } from '#shared/api/clients';
import { formatErrorMessage } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { useStepUp } from '#shared/auth/stepUpContext';
import { useMessages } from '#shared/i18n';
import { setActiveTeamId, useActiveTeamId } from '#shared/session/teamStore';

export interface TeamLifecycleCardProps {
  readonly team: Team | undefined;
  readonly myRole: string;
}

export function TeamLifecycleCard({ team, myRole }: TeamLifecycleCardProps) {
  const m = useMessages();
  const queryClient = useQueryClient();
  const activeTeamId = useActiveTeamId();
  const { runWithStepUp } = useStepUp();

  const [deleteConfirmOpen, setDeleteConfirmOpen] = useState(false);
  const [leaveConfirmOpen, setLeaveConfirmOpen] = useState(false);

  const isOwner = myRole === 'OWNER';
  const isPendingDeletion = team?.status?.toUpperCase() === 'PENDING_DELETION';

  const scheduleDeletionMutation = useMutation({
    mutationFn: () => runWithStepUp(() => teamClient.scheduleTeamDeletion({})),
    onSuccess() {
      setDeleteConfirmOpen(false);
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.currentTeam(activeTeamId) });
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.myTeams });
      toast.success(m.common_saved());
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common_unknownError()));
    },
  });

  const restoreTeamMutation = useMutation({
    mutationFn: () => runWithStepUp(() => teamClient.restoreTeam({})),
    onSuccess() {
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.currentTeam(activeTeamId) });
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.myTeams });
      toast.success(m.common_saved());
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common_unknownError()));
    },
  });

  const leaveTeamMutation = useMutation({
    mutationFn: () => teamClient.leaveTeam({}),
    onSuccess() {
      setLeaveConfirmOpen(false);
      setActiveTeamId(null);
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.myTeams });
      toast.success(m.common_saved());
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common_unknownError()));
    },
  });

  return (
    <>
      <SettingsSection title={m.team_lifecycleSection()}>
        {isPendingDeletion && (
          <div className="p-3">
            <CalloutBanner tone="warning">{m.team_pendingDeletionNotice()}</CalloutBanner>
          </div>
        )}
        {isOwner ? (
          isPendingDeletion ? (
            <SettingsRow label={m.team_restoreTeam()}>
              <Button
                variant="secondary"
                size="xs"
                loading={restoreTeamMutation.isPending}
                onClick={() => restoreTeamMutation.mutate()}
              >
                {m.team_restoreTeam()}
              </Button>
            </SettingsRow>
          ) : (
            <SettingsRow label={m.team_scheduleDeletion()} description={m.team_scheduleDeletionDesc()} stack="sm">
              <Button variant="dangerGhost" size="xs" onClick={() => setDeleteConfirmOpen(true)}>
                {m.team_scheduleDeletion()}
              </Button>
            </SettingsRow>
          )
        ) : (
          <SettingsRow label={m.team_leaveTeam()} description={m.team_leaveTeamDesc()} stack="sm">
            <Button variant="dangerGhost" size="xs" onClick={() => setLeaveConfirmOpen(true)}>
              {m.team_leaveTeam()}
            </Button>
          </SettingsRow>
        )}
      </SettingsSection>

      <AlertDialog
        open={deleteConfirmOpen}
        onOpenChange={setDeleteConfirmOpen}
        title={m.team_scheduleDeletionTitle()}
        description={m.team_scheduleDeletionDesc()}
        confirmLabel={m.team_scheduleDeletion()}
        cancelLabel={m.common_cancel()}
        tone="danger"
        loading={scheduleDeletionMutation.isPending}
        onConfirm={() => scheduleDeletionMutation.mutate()}
      />

      <AlertDialog
        open={leaveConfirmOpen}
        onOpenChange={setLeaveConfirmOpen}
        title={m.team_leaveTeamTitle()}
        description={m.team_leaveTeamDesc()}
        confirmLabel={m.team_leaveTeam()}
        cancelLabel={m.common_cancel()}
        tone="danger"
        loading={leaveTeamMutation.isPending}
        onConfirm={() => leaveTeamMutation.mutate()}
      />
    </>
  );
}
