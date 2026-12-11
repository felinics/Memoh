import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { UserPlus } from 'lucide-react';
import { useState } from 'react';
import { toast } from 'sonner';
import { teamClient } from '#shared/api/clients';
import { formatErrorMessage } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { useStepUp } from '#shared/auth/stepUpContext';
import { useI18n } from '#shared/i18n';
import { useActiveTeamId } from '#shared/session/teamStore';
import {
  AlertDialog,
  Badge,
  Button,
  CursorPagination,
  SectionAction,
  Select,
  SettingsRow,
  SettingsSection,
  Spinner,
} from '#shared/ui';

export interface TeamMembersCardProps {
  readonly myUserId: string | undefined;
  readonly myRole: string;
  readonly canManageTeam: boolean;
  readonly onOpenInvite: () => void;
}

export function TeamMembersCard({ myUserId, myRole, canManageTeam, onOpenInvite }: TeamMembersCardProps) {
  const { m } = useI18n();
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

  const membersQuery = useQuery({
    queryKey: portalQueryKeys.teamMembers(activeTeamId, pageToken),
    queryFn: () => teamClient.listTeamMembers({ pageSize: 25, pageToken }),
    enabled: Boolean(activeTeamId),
  });

  const updateMemberRoleMutation = useMutation({
    mutationFn: ({ userId, role }: { readonly userId: string; readonly role: string }) =>
      teamClient.updateTeamMemberRole({ userId, role }),
    onSuccess() {
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.teamMembersRoot(activeTeamId) });
      toast.success(m.common.saved);
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common.unknownError));
    },
  });

  const removeMemberMutation = useMutation({
    mutationFn: (userId: string) => teamClient.removeTeamMember({ userId }),
    onSuccess() {
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.teamMembersRoot(activeTeamId) });
      toast.success(m.common.saved);
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common.unknownError));
    },
  });

  const transferOwnerMutation = useMutation({
    mutationFn: (userId: string) => runWithStepUp(() => teamClient.transferTeamOwnership({ userId })),
    onSuccess() {
      setTransferTargetUserId(null);
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.teamMembersRoot(activeTeamId) });
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.currentTeam(activeTeamId) });
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.myTeams });
      toast.success(m.common.saved);
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common.unknownError));
    },
  });

  const members = membersQuery.data?.items ?? [];
  const nextPageToken = membersQuery.data?.nextPageToken ?? '';
  const prevPageToken = membersQuery.data?.prevPageToken ?? '';
  const isCurrentOwner = myRole === 'OWNER';

  return (
    <>
      <SettingsSection
        title={m.team.membersSection}
        action={
          canManageTeam ? (
            <SectionAction onClick={onOpenInvite}>
              <UserPlus size={13} />
              {m.team.inviteMember}
            </SectionAction>
          ) : undefined
        }
        footer={
          nextPageToken || prevPageToken ? (
            <CursorPagination
              prevPageToken={prevPageToken}
              nextPageToken={nextPageToken}
              loading={membersQuery.isFetching}
              prevLabel={m.common.prev}
              nextLabel={m.common.next}
              onNavigate={setPageToken}
            />
          ) : undefined
        }
      >
        {membersQuery.isPending ? (
          <SettingsRow>
            <Spinner />
          </SettingsRow>
        ) : members.length === 0 ? (
          <SettingsRow>
            <span className="text-[13px] text-ink-3">{m.common.empty}</span>
          </SettingsRow>
        ) : (
          members.map((member) => {
            const isSelf = member.userId === myUserId;
            const isOwner = member.role === 'OWNER';
            return (
              <SettingsRow
                key={member.userId}
                stack="sm"
                label={member.displayName || member.email}
                description={member.email}
              >
                <div className="flex flex-wrap items-center gap-2">
                  {canManageTeam && !isOwner && !isSelf ? (
                    <Select
                      value={member.role}
                      wrapperClassName="w-28"
                      onChange={(event) =>
                        updateMemberRoleMutation.mutate({ userId: member.userId, role: event.target.value })
                      }
                      options={[
                        { value: 'ADMIN', label: 'ADMIN' },
                        { value: 'MEMBER', label: 'MEMBER' },
                      ]}
                    />
                  ) : (
                    <Badge tone={isOwner ? 'accent' : 'neutral'}>{member.role}</Badge>
                  )}
                  {isCurrentOwner && !isOwner && !isSelf && (
                    <Button
                      variant="ghost"
                      size="xs"
                      disabled={transferOwnerMutation.isPending}
                      onClick={() => setTransferTargetUserId(member.userId)}
                    >
                      {m.team.transferOwner}
                    </Button>
                  )}
                  {canManageTeam && !isOwner && !isSelf && (
                    <Button
                      variant="dangerGhost"
                      size="xs"
                      disabled={removeMemberMutation.isPending}
                      onClick={() => removeMemberMutation.mutate(member.userId)}
                    >
                      {m.team.remove}
                    </Button>
                  )}
                </div>
              </SettingsRow>
            );
          })
        )}
      </SettingsSection>

      <AlertDialog
        open={transferTargetUserId !== null}
        onOpenChange={(next) => {
          if (!next) setTransferTargetUserId(null);
        }}
        title={m.team.transferOwnerTitle}
        description={m.team.transferOwnerDesc}
        confirmLabel={m.team.transferOwner}
        cancelLabel={m.common.cancel}
        tone="danger"
        loading={transferOwnerMutation.isPending}
        onConfirm={() => {
          if (transferTargetUserId) {
            transferOwnerMutation.mutate(transferTargetUserId);
          }
        }}
      />
    </>
  );
}
