import type { GetMeResponse, Team } from '@memoh/api-sdk';
import { AlertDialog, Button, CalloutBanner, SettingsRow, SettingsSection, Skeleton } from '@memoh/ui';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { useRouter } from '@tanstack/react-router';
import { useState } from 'react';
import { toast } from 'sonner';
import { teamClient } from '#shared/api/clients';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { isStepUpCanceledError } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { usePortalLifecycle } from '#shared/auth/lifecycleContext';
import { useStepUp } from '#shared/auth/stepUpContext';
import {
  removeTeamFromMyTeamsCache,
  resetPortalTeamQueries,
  updateTeamInMyTeamsCache,
} from '#shared/auth/teamLifecycle';
import { useSwitchTeam } from '#shared/auth/useAuth';
import { useMessages } from '#shared/i18n';
import {
  readUserLastTeamId,
  selectDefaultTeamId,
  setActiveTeamId,
  stripExplicitTeamIdFromLocation,
  useActiveTeamId,
  writeUserLastTeamId,
} from '#shared/session/teamStore';
import { QueryErrorState } from '#shared/ui/QueryErrorState';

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
  const { formatError } = usePortalErrorFormatter();
  const queryClient = useQueryClient();
  const activeTeamId = useActiveTeamId();
  const lifecycle = usePortalLifecycle();
  const switchTeam = useSwitchTeam();
  const router = useRouter({ warn: false }) as
    | { navigate?: (opts: { href: string; replace?: boolean }) => Promise<void> }
    | undefined;
  const { runWithStepUp } = useStepUp();

  const [deleteConfirmOpen, setDeleteConfirmOpen] = useState(false);
  const [leaveConfirmOpen, setLeaveConfirmOpen] = useState(false);

  const isOwner = myRole === 'OWNER';
  const isPendingDeletion = team?.status?.toUpperCase() === 'PENDING_DELETION';

  const scheduleDeletionMutation = useMutation({
    mutationFn: () => runWithStepUp(() => teamClient.scheduleTeamDeletion({})),
    onSuccess(resp) {
      setDeleteConfirmOpen(false);
      if (resp.team) {
        updateTeamInMyTeamsCache(queryClient, resp.team);
      }
      resetPortalTeamQueries(queryClient);
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.myTeams });
      toast.success(m.common_saved());
    },
    onError(mutationError) {
      if (isStepUpCanceledError(mutationError)) return;
      toast.error(formatError(mutationError, m.common_unknownError()));
    },
  });

  const restoreTeamMutation = useMutation({
    mutationFn: () => runWithStepUp(() => teamClient.restoreTeam({})),
    onSuccess(resp) {
      if (resp.team) {
        updateTeamInMyTeamsCache(queryClient, resp.team);
      }
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.currentTeam(activeTeamId) });
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.myTeams });
      toast.success(m.common_saved());
    },
    onError(mutationError) {
      if (isStepUpCanceledError(mutationError)) return;
      toast.error(formatError(mutationError, m.common_unknownError()));
    },
  });

  const leaveTeamMutation = useMutation({
    mutationFn: (leavingTeamId: string | null) => teamClient.leaveTeam({}).then(() => leavingTeamId),
    async onSuccess(leavingTeamId) {
      setLeaveConfirmOpen(false);
      const targetId = leavingTeamId ?? activeTeamId;
      const userId = queryClient.getQueryData<GetMeResponse>(portalQueryKeys.me)?.user?.id;
      await queryClient.cancelQueries({ queryKey: portalQueryKeys.myTeams });
      const remaining = removeTeamFromMyTeamsCache(queryClient, targetId);
      const nextTeamId = selectDefaultTeamId(remaining);
      if (userId && targetId && readUserLastTeamId(userId) === targetId) {
        writeUserLastTeamId(userId, nextTeamId);
      }
      if (nextTeamId) {
        switchTeam(nextTeamId);
      } else {
        setActiveTeamId(null);
        stripExplicitTeamIdFromLocation(
          router?.navigate
            ? (nextHref) => {
                void router.navigate?.({ href: nextHref, replace: true });
              }
            : undefined,
        );
        resetPortalTeamQueries(queryClient);
        lifecycle.onTeamChanged?.('');
      }
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.myTeams });
      toast.success(m.common_saved());
    },
    onError(mutationError) {
      toast.error(formatError(mutationError, m.common_unknownError()));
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
        <QueryErrorState compact error={error} onRetry={onRetry} retrying={retrying} />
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
            <CalloutBanner tone="warning">
              <span data-sentry-unmask="">{m.team_pendingDeletionNotice()}</span>
            </CalloutBanner>
          </div>
        )}
        {isOwner ? (
          isPendingDeletion ? (
            <SettingsRow label={<span data-sentry-unmask="">{m.team_restoreTeam()}</span>}>
              <Button
                variant="secondary"
                size="sm"
                data-sentry-unmask=""
                loading={restoreTeamMutation.isPending}
                onClick={() => restoreTeamMutation.mutate()}
              >
                {m.team_restoreTeam()}
              </Button>
            </SettingsRow>
          ) : (
            <SettingsRow
              label={
                <span data-sentry-unmask="" className="font-medium text-danger">
                  {m.team_scheduleDeletion()}
                </span>
              }
              description={<span data-sentry-unmask="">{m.team_scheduleDeletionDesc()}</span>}
              stack="sm"
            >
              <Button
                variant="dangerGhost"
                size="sm"
                data-sentry-unmask=""
                disabled={scheduleDeletionMutation.isPending}
                onClick={() => setDeleteConfirmOpen(true)}
              >
                {m.team_scheduleDeletion()}
              </Button>
            </SettingsRow>
          )
        ) : (
          <SettingsRow
            label={
              <span data-sentry-unmask="" className="font-medium text-danger">
                {m.team_leaveTeam()}
              </span>
            }
            description={<span data-sentry-unmask="">{m.team_leaveTeamDesc()}</span>}
            stack="sm"
          >
            <Button
              variant="dangerGhost"
              size="sm"
              data-sentry-unmask=""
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
        title={<span data-sentry-unmask="">{m.team_scheduleDeletionTitle()}</span>}
        description={<span data-sentry-unmask="">{m.team_scheduleDeletionDesc()}</span>}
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
        title={<span data-sentry-unmask="">{m.team_leaveTeamTitle()}</span>}
        description={<span data-sentry-unmask="">{m.team_leaveTeamDesc()}</span>}
        confirmLabel={m.team_leaveTeam()}
        cancelLabel={m.common_cancel()}
        tone="danger"
        loading={leaveTeamMutation.isPending}
        onConfirm={() => leaveTeamMutation.mutate(activeTeamId)}
      />
    </>
  );
}
