import type { Team } from '@memoh/api-sdk';
import { AlertDialog, Button, CalloutBanner, SettingsRow, SettingsSection, Skeleton } from '@memoh/ui';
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
  readonly loading?: boolean;
  readonly error?: unknown;
  readonly retrying?: boolean;
  readonly onRetry?: () => void;
}

export function TeamLifecycleCard({
  team,
  myRole,
  loading = false,
  error = null,
  retrying = false,
  onRetry,
}: TeamLifecycleCardProps) {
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
    onError(mutationError) {
      toast.error(formatErrorMessage(mutationError, m.common_unknownError()));
    },
  });

  const restoreTeamMutation = useMutation({
    mutationFn: () => runWithStepUp(() => teamClient.restoreTeam({})),
    onSuccess() {
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.currentTeam(activeTeamId) });
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.myTeams });
      toast.success(m.common_saved());
    },
    onError(mutationError) {
      toast.error(formatErrorMessage(mutationError, m.common_unknownError()));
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
    onError(mutationError) {
      toast.error(formatErrorMessage(mutationError, m.common_unknownError()));
    },
  });

  if (loading) {
    return (
      <SettingsSection title={m.team_lifecycleSection()}>
        <SettingsRow>
          <div className="flex w-full items-center justify-between py-1">
            <div className="space-y-1.5">
              <Skeleton className="h-4 w-36" />
              <Skeleton className="h-3 w-56" />
            </div>
            <Skeleton className="h-7 w-24" />
          </div>
        </SettingsRow>
      </SettingsSection>
    );
  }

  if (error) {
    return (
      <SettingsSection title={m.team_lifecycleSection()}>
        <div className="flex flex-col gap-3 p-3.5">
          <CalloutBanner tone="danger">{formatErrorMessage(error, m.common_unknownError())}</CalloutBanner>
          {onRetry && (
            <div className="flex justify-end">
              <Button variant="secondary" size="xs" loading={retrying} onClick={onRetry}>
                {m.common_retry()}
              </Button>
            </div>
          )}
        </div>
      </SettingsSection>
    );
  }

  if (!myRole) {
    return null;
  }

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
              <Button
                variant="dangerGhost"
                size="xs"
                disabled={scheduleDeletionMutation.isPending}
                onClick={() => setDeleteConfirmOpen(true)}
              >
                {m.team_scheduleDeletion()}
              </Button>
            </SettingsRow>
          )
        ) : (
          <SettingsRow label={m.team_leaveTeam()} description={m.team_leaveTeamDesc()} stack="sm">
            <Button
              variant="dangerGhost"
              size="xs"
              disabled={leaveTeamMutation.isPending}
              onClick={() => setLeaveConfirmOpen(true)}
            >
              {m.team_leaveTeam()}
            </Button>
          </SettingsRow>
        )}
      </SettingsSection>

      <AlertDialog
        open={deleteConfirmOpen}
        onOpenChange={(next) => {
          if (!scheduleDeletionMutation.isPending) setDeleteConfirmOpen(next);
        }}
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
        onOpenChange={(next) => {
          if (!leaveTeamMutation.isPending) setLeaveConfirmOpen(next);
        }}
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
