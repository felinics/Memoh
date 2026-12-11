import type { Team } from '@memoh/api-sdk';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { useState } from 'react';
import { toast } from 'sonner';
import { teamClient } from '#shared/api/clients';
import { formatErrorMessage } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { useStepUp } from '#shared/auth/stepUpContext';
import { useI18n } from '#shared/i18n';
import { setActiveTeamId, useActiveTeamId } from '#shared/session/teamStore';
import { AlertDialog, Button, CalloutBanner, SettingsRow, SettingsSection } from '#shared/ui';

export interface TeamLifecycleCardProps {
  readonly team: Team | undefined;
  readonly myRole: string;
}

export function TeamLifecycleCard({ team, myRole }: TeamLifecycleCardProps) {
  const { m } = useI18n();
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
      toast.success(m.common.saved);
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common.unknownError));
    },
  });

  const restoreTeamMutation = useMutation({
    mutationFn: () => runWithStepUp(() => teamClient.restoreTeam({})),
    onSuccess() {
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.currentTeam(activeTeamId) });
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.myTeams });
      toast.success(m.common.saved);
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common.unknownError));
    },
  });

  const leaveTeamMutation = useMutation({
    mutationFn: () => teamClient.leaveTeam({}),
    onSuccess() {
      setLeaveConfirmOpen(false);
      setActiveTeamId(null);
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.myTeams });
      toast.success(m.common.saved);
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common.unknownError));
    },
  });

  return (
    <>
      <SettingsSection title={m.team.lifecycleSection}>
        {isPendingDeletion && (
          <div className="p-3">
            <CalloutBanner tone="warning">{m.team.pendingDeletionNotice}</CalloutBanner>
          </div>
        )}
        {isOwner ? (
          isPendingDeletion ? (
            <SettingsRow label={m.team.restoreTeam}>
              <Button
                variant="secondary"
                size="xs"
                loading={restoreTeamMutation.isPending}
                onClick={() => restoreTeamMutation.mutate()}
              >
                {m.team.restoreTeam}
              </Button>
            </SettingsRow>
          ) : (
            <SettingsRow label={m.team.scheduleDeletion} description={m.team.scheduleDeletionDesc} stack="sm">
              <Button variant="dangerGhost" size="xs" onClick={() => setDeleteConfirmOpen(true)}>
                {m.team.scheduleDeletion}
              </Button>
            </SettingsRow>
          )
        ) : (
          <SettingsRow label={m.team.leaveTeam} description={m.team.leaveTeamDesc} stack="sm">
            <Button variant="dangerGhost" size="xs" onClick={() => setLeaveConfirmOpen(true)}>
              {m.team.leaveTeam}
            </Button>
          </SettingsRow>
        )}
      </SettingsSection>

      <AlertDialog
        open={deleteConfirmOpen}
        onOpenChange={setDeleteConfirmOpen}
        title={m.team.scheduleDeletionTitle}
        description={m.team.scheduleDeletionDesc}
        confirmLabel={m.team.scheduleDeletion}
        cancelLabel={m.common.cancel}
        tone="danger"
        loading={scheduleDeletionMutation.isPending}
        onConfirm={() => scheduleDeletionMutation.mutate()}
      />

      <AlertDialog
        open={leaveConfirmOpen}
        onOpenChange={setLeaveConfirmOpen}
        title={m.team.leaveTeamTitle}
        description={m.team.leaveTeamDesc}
        confirmLabel={m.team.leaveTeam}
        cancelLabel={m.common.cancel}
        tone="danger"
        loading={leaveTeamMutation.isPending}
        onConfirm={() => leaveTeamMutation.mutate()}
      />
    </>
  );
}
