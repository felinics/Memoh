import { isInvalidPageTokenError } from '@memoh/api-sdk';
import {
  AlertDialog,
  Avatar,
  Badge,
  Button,
  CursorPagination,
  SectionAction,
  Select,
  SettingsRow,
  SettingsSection,
  Skeleton,
  Spinner,
  cn,
} from '@memoh/ui';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { UserPlus } from 'lucide-react';
import { useState } from 'react';
import { toast } from 'sonner';
import { teamClient } from '#shared/api/clients';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { isStepUpCanceledError } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { formatTeamRoleLabel } from '#shared/auth/labels';
import { useStepUp } from '#shared/auth/stepUpContext';
import { useMessages } from '#shared/i18n';
import { useActiveTeamId } from '#shared/session/teamStore';
import { InlineRefreshErrorBanner } from '#shared/ui/InlineRefreshErrorBanner';
import { QueryErrorState } from '#shared/ui/QueryErrorState';

export interface TeamMembersCardProps {
  readonly myUserId: string | undefined;
  readonly myRole: string;
  readonly canManageTeam: boolean;
  readonly onOpenInvite: () => void;
}

export function TeamMembersCard({ myUserId, myRole, canManageTeam, onOpenInvite }: TeamMembersCardProps) {
  const m = useMessages();
  const { formatError } = usePortalErrorFormatter();
  const queryClient = useQueryClient();
  const activeTeamId = useActiveTeamId();
  const { runWithStepUp } = useStepUp();

  const [cursorState, setCursorState] = useState<{ readonly teamId: string | null; readonly token: string }>({
    teamId: activeTeamId,
    token: '',
  });
  const pageToken = cursorState.teamId === activeTeamId ? cursorState.token : '';
  const setPageToken = (token: string) => setCursorState({ teamId: activeTeamId, token });
  const [transferTargetUserId, setTransferTargetUserId] = useState<string | null>(null);
  const [removeTargetUserId, setRemoveTargetUserId] = useState<string | null>(null);
  const [pendingRoleUserId, setPendingRoleUserId] = useState<string | null>(null);

  const membersQuery = useQuery({
    queryKey: portalQueryKeys.teamMembers(activeTeamId, pageToken),
    queryFn: () => teamClient.listTeamMembers({ pageSize: 25, pageToken }),
    enabled: Boolean(activeTeamId),
    placeholderData: (previousData, previousQuery) =>
      previousQuery?.queryKey[2] === activeTeamId ? previousData : undefined,
  });

  const updateMemberRoleMutation = useMutation({
    mutationFn: ({ userId, role }: { readonly userId: string; readonly role: string }) =>
      teamClient.updateTeamMemberRole({ userId, role }),
    onMutate({ userId }) {
      setPendingRoleUserId(userId);
    },
    onSuccess() {
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.teamMembersRoot(activeTeamId) });
      toast.success(m.common_saved());
    },
    onError(error) {
      toast.error(formatError(error, m.common_unknownError()));
    },
    onSettled() {
      setPendingRoleUserId(null);
    },
  });

  const removeMemberMutation = useMutation({
    mutationFn: (userId: string) => teamClient.removeTeamMember({ userId }),
    onSuccess() {
      setRemoveTargetUserId(null);
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.teamMembersRoot(activeTeamId) });
      toast.success(m.common_saved());
    },
    onError(error) {
      toast.error(formatError(error, m.common_unknownError()));
    },
  });

  const transferOwnerMutation = useMutation({
    mutationFn: (userId: string) => runWithStepUp(() => teamClient.transferTeamOwnership({ userId })),
    onSuccess() {
      setTransferTargetUserId(null);
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.teamMembersRoot(activeTeamId) });
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.currentTeam(activeTeamId) });
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.myTeams });
      toast.success(m.common_saved());
    },
    onError(error) {
      if (isStepUpCanceledError(error)) return;
      toast.error(formatError(error, m.common_unknownError()));
    },
  });

  const members = membersQuery.data?.items ?? [];
  const nextPageToken = membersQuery.data?.nextPageToken ?? '';
  const prevPageToken = membersQuery.data?.prevPageToken ?? '';
  const isCurrentOwner = myRole === 'OWNER';
  const memberMutationBusy =
    updateMemberRoleMutation.isPending || removeMemberMutation.isPending || transferOwnerMutation.isPending;

  return (
    <>
      <SettingsSection
        title={membersQuery.isSuccess ? `${m.team_membersSection()} (${members.length})` : m.team_membersSection()}
        action={
          canManageTeam ? (
            <SectionAction data-sentry-unmask="" onClick={onOpenInvite}>
              <UserPlus size={13} />
              {m.team_inviteMember()}
            </SectionAction>
          ) : undefined
        }
        footer={
          nextPageToken || prevPageToken ? (
            <CursorPagination
              prevPageToken={prevPageToken}
              nextPageToken={nextPageToken}
              loading={membersQuery.isFetching}
              prevLabel={m.common_prev()}
              nextLabel={m.common_next()}
              onNavigate={setPageToken}
            />
          ) : undefined
        }
      >
        {Boolean(activeTeamId) && membersQuery.isPending ? (
          <>
            {[0, 1].map((idx) => (
              <SettingsRow key={idx}>
                <div className="flex w-full items-center justify-between py-1">
                  <div className="flex items-center gap-3">
                    <Skeleton className="size-8 rounded-full" />
                    <div className="space-y-1.5">
                      <Skeleton className="h-4 w-32" />
                      <Skeleton className="h-3 w-44" />
                    </div>
                  </div>
                  <Skeleton className="h-6 w-16" />
                </div>
              </SettingsRow>
            ))}
          </>
        ) : membersQuery.isError && (!membersQuery.data || isInvalidPageTokenError(membersQuery.error)) ? (
          <QueryErrorState
            compact
            error={membersQuery.error}
            onRetry={() => void membersQuery.refetch()}
            retrying={membersQuery.isFetching}
            onResetPage={() => setPageToken('')}
          />
        ) : (
          <>
            {membersQuery.isError && (
              <div className="p-3">
                <InlineRefreshErrorBanner
                  error={membersQuery.error}
                  onRetry={() => void membersQuery.refetch()}
                  retrying={membersQuery.isFetching}
                />
              </div>
            )}
            {members.length === 0 ? (
              <SettingsRow>
                <span data-sentry-unmask="" className="text-[13px] text-ink-3">
                  {m.common_empty()}
                </span>
              </SettingsRow>
            ) : (
              <div
                aria-busy={membersQuery.isFetching || undefined}
                className={cn('transition-opacity', membersQuery.isPlaceholderData && 'opacity-60')}
              >
                {members.map((member) => {
                  const isSelf = member.userId === myUserId;
                  const isOwner = member.role === 'OWNER';
                  const displayLabel = member.displayName || member.email;
                  const updatingThisRole = updateMemberRoleMutation.isPending && pendingRoleUserId === member.userId;
                  return (
                    <SettingsRow
                      key={member.userId}
                      stack="sm"
                      leading={<Avatar size="sm" name={displayLabel || undefined} />}
                      label={
                        isSelf ? (
                          <span className="inline-flex min-w-0 items-center gap-1.5">
                            <span className="truncate">{displayLabel}</span>
                            <Badge tone="neutral" data-sentry-unmask="">
                              {m.team_memberYou()}
                            </Badge>
                          </span>
                        ) : (
                          displayLabel
                        )
                      }
                      description={member.email}
                    >
                      <div className="flex flex-wrap items-center gap-2">
                        {canManageTeam && !isOwner && !isSelf ? (
                          <div className="inline-flex items-center gap-1.5" aria-busy={updatingThisRole || undefined}>
                            {updatingThisRole && <Spinner size="xs" />}
                            <Select
                              aria-label={m.team_inviteRoleLabel()}
                              value={member.role}
                              className="w-28"
                              disabled={memberMutationBusy}
                              onValueChange={(nextRole) =>
                                updateMemberRoleMutation.mutate({ userId: member.userId, role: nextRole })
                              }
                              options={[
                                { value: 'ADMIN', label: formatTeamRoleLabel('ADMIN', m) },
                                { value: 'MEMBER', label: formatTeamRoleLabel('MEMBER', m) },
                              ]}
                            />
                          </div>
                        ) : (
                          <Badge tone={isOwner ? 'accent' : 'neutral'}>{formatTeamRoleLabel(member.role, m)}</Badge>
                        )}
                        {isCurrentOwner && !isOwner && !isSelf && (
                          <Button
                            variant="ghost"
                            size="sm"
                            data-sentry-unmask=""
                            disabled={memberMutationBusy}
                            onClick={() => setTransferTargetUserId(member.userId)}
                          >
                            {m.team_transferOwner()}
                          </Button>
                        )}
                        {canManageTeam && !isOwner && !isSelf && (
                          <Button
                            variant="dangerGhost"
                            size="sm"
                            data-sentry-unmask=""
                            disabled={memberMutationBusy}
                            onClick={() => setRemoveTargetUserId(member.userId)}
                          >
                            {m.team_remove()}
                          </Button>
                        )}
                      </div>
                    </SettingsRow>
                  );
                })}
              </div>
            )}
          </>
        )}
      </SettingsSection>

      <AlertDialog
        open={transferTargetUserId !== null}
        onOpenChange={(next) => {
          if (!next && !transferOwnerMutation.isPending) setTransferTargetUserId(null);
        }}
        title={<span data-sentry-unmask="">{m.team_transferOwnerTitle()}</span>}
        description={<span data-sentry-unmask="">{m.team_transferOwnerDesc()}</span>}
        confirmLabel={m.team_transferOwner()}
        cancelLabel={m.common_cancel()}
        tone="danger"
        loading={transferOwnerMutation.isPending}
        onConfirm={() => {
          if (transferTargetUserId) {
            transferOwnerMutation.mutate(transferTargetUserId);
          }
        }}
      />

      <AlertDialog
        open={removeTargetUserId !== null}
        onOpenChange={(next) => {
          if (!next && !removeMemberMutation.isPending) setRemoveTargetUserId(null);
        }}
        title={<span data-sentry-unmask="">{m.team_removeMemberConfirmTitle()}</span>}
        description={<span data-sentry-unmask="">{m.team_removeMemberConfirmDesc()}</span>}
        confirmLabel={m.team_remove()}
        cancelLabel={m.common_cancel()}
        tone="danger"
        loading={removeMemberMutation.isPending}
        onConfirm={() => {
          if (removeTargetUserId) {
            removeMemberMutation.mutate(removeTargetUserId);
          }
        }}
      />
    </>
  );
}
