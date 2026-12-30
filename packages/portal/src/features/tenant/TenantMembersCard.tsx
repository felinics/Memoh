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
import { tenantClient } from '#shared/api/clients';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { isStepUpCanceledError } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { TENANT_ID_HEADER } from '#shared/api/transport';
import { formatTenantRoleLabel } from '#shared/auth/labels';
import { useStepUp } from '#shared/auth/stepUpContext';
import { invalidateTenantMetadata } from '#shared/auth/tenantLifecycle';
import { useMessages } from '#shared/i18n';
import { getActiveTenantId, useActiveTenantId } from '#shared/session/tenantStore';
import { InlineRefreshErrorBanner } from '#shared/ui/InlineRefreshErrorBanner';
import { QueryErrorState } from '#shared/ui/QueryErrorState';

export interface TenantMembersCardProps {
  readonly myUserId: string | undefined;
  readonly myRole: string;
  readonly canManageTenant: boolean;
  readonly onOpenInvite: () => void;
}

export function TenantMembersCard({ myUserId, myRole, canManageTenant, onOpenInvite }: TenantMembersCardProps) {
  const m = useMessages();
  const { formatError } = usePortalErrorFormatter();
  const queryClient = useQueryClient();
  const activeTenantId = useActiveTenantId();
  const { runWithStepUp } = useStepUp();

  const [cursorState, setCursorState] = useState<{ readonly tenantId: string | null; readonly token: string }>({
    tenantId: activeTenantId,
    token: '',
  });
  const pageToken = cursorState.tenantId === activeTenantId ? cursorState.token : '';
  const setPageToken = (token: string) => setCursorState({ tenantId: activeTenantId, token });
  const [transferTargetUserId, setTransferTargetUserId] = useState<string | null>(null);
  const [removeTargetUserId, setRemoveTargetUserId] = useState<string | null>(null);
  const [pendingRoleUserId, setPendingRoleUserId] = useState<string | null>(null);

  const membersQuery = useQuery({
    queryKey: portalQueryKeys.tenantMembers(activeTenantId, pageToken),
    queryFn: () => tenantClient.listTenantMembers({ pageSize: 25, pageToken }),
    enabled: Boolean(activeTenantId),
    placeholderData: (previousData, previousQuery) =>
      previousQuery?.queryKey[2] === activeTenantId ? previousData : undefined,
  });

  const updateMemberRoleMutation = useMutation({
    mutationFn: ({ userId, role }: { readonly userId: string; readonly role: string }) =>
      tenantClient.updateTenantMemberRole({ userId, role }),
    onMutate({ userId }) {
      setPendingRoleUserId(userId);
    },
    onSuccess() {
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.tenantMembersRoot(activeTenantId) });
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
    mutationFn: (userId: string) => tenantClient.removeTenantMember({ userId }),
    onSuccess(_data, userId) {
      setRemoveTargetUserId(null);
      // An empty page has no cursor back to the remaining members.
      if (pageToken && members.length === 1 && members[0].userId === userId) {
        setPageToken('');
      }
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.tenantMembersRoot(activeTenantId) });
      toast.success(m.common_saved());
    },
    onError(error) {
      toast.error(formatError(error, m.common_unknownError()));
    },
  });

  const transferOwnerMutation = useMutation({
    mutationFn: ({ tenantId, userId }: { tenantId: string; userId: string }) =>
      runWithStepUp(() =>
        tenantClient.transferTenantOwnership({ userId }, { headers: { [TENANT_ID_HEADER]: tenantId } }),
      ),
    onSuccess(_, { tenantId }) {
      setTransferTargetUserId(null);
      if (!getActiveTenantId()) return;
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.tenantMembersRoot(tenantId) });
      invalidateTenantMetadata(queryClient, tenantId);
      if (getActiveTenantId() === tenantId) toast.success(m.common_saved());
    },
    onError(error, { tenantId }) {
      if (getActiveTenantId() !== tenantId || isStepUpCanceledError(error)) return;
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
        title={membersQuery.isSuccess ? `${m.tenant_membersSection()} (${members.length})` : m.tenant_membersSection()}
        action={
          canManageTenant ? (
            <SectionAction data-sentry-unmask="" onClick={onOpenInvite}>
              <UserPlus size={13} />
              {m.tenant_inviteMember()}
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
        {Boolean(activeTenantId) && membersQuery.isPending ? (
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
                      leading={<Avatar size="sm" src={member.avatarUrl || null} name={displayLabel || undefined} />}
                      label={
                        isSelf ? (
                          <span className="inline-flex min-w-0 items-center gap-1.5">
                            <span className="truncate">{displayLabel}</span>
                            <Badge tone="neutral" data-sentry-unmask="">
                              {m.tenant_memberYou()}
                            </Badge>
                          </span>
                        ) : (
                          displayLabel
                        )
                      }
                      description={member.handle ? `@${member.handle} · ${member.email}` : member.email}
                    >
                      <div className="flex flex-wrap items-center gap-2">
                        {canManageTenant && !isOwner && !isSelf ? (
                          <div className="inline-flex items-center gap-1.5" aria-busy={updatingThisRole || undefined}>
                            {updatingThisRole && <Spinner size="xs" />}
                            <Select
                              variant="field"
                              aria-label={m.tenant_inviteRoleLabel()}
                              value={member.role}
                              className="w-28 max-md:w-auto max-md:min-w-28"
                              disabled={memberMutationBusy}
                              onValueChange={(nextRole) =>
                                updateMemberRoleMutation.mutate({ userId: member.userId, role: nextRole })
                              }
                              options={[
                                { value: 'ADMIN', label: formatTenantRoleLabel('ADMIN', m) },
                                { value: 'MEMBER', label: formatTenantRoleLabel('MEMBER', m) },
                              ]}
                            />
                          </div>
                        ) : (
                          <Badge tone={isOwner ? 'accent' : 'neutral'}>{formatTenantRoleLabel(member.role, m)}</Badge>
                        )}
                        {isCurrentOwner && !isOwner && !isSelf && (
                          <Button
                            variant="ghost"
                            size="sm"
                            data-sentry-unmask=""
                            disabled={memberMutationBusy}
                            onClick={() => setTransferTargetUserId(member.userId)}
                          >
                            {m.tenant_transferOwner()}
                          </Button>
                        )}
                        {canManageTenant && !isOwner && !isSelf && (
                          <Button
                            variant="dangerGhost"
                            size="sm"
                            data-sentry-unmask=""
                            disabled={memberMutationBusy}
                            onClick={() => setRemoveTargetUserId(member.userId)}
                          >
                            {m.tenant_remove()}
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
        title={<span data-sentry-unmask="">{m.tenant_transferOwnerTitle()}</span>}
        description={<span data-sentry-unmask="">{m.tenant_transferOwnerDesc()}</span>}
        confirmLabel={m.tenant_transferOwner()}
        cancelLabel={m.common_cancel()}
        tone="danger"
        loading={transferOwnerMutation.isPending}
        onConfirm={() => {
          if (transferTargetUserId && activeTenantId) {
            transferOwnerMutation.mutate({ userId: transferTargetUserId, tenantId: activeTenantId });
          }
        }}
      />

      <AlertDialog
        open={removeTargetUserId !== null}
        onOpenChange={(next) => {
          if (!next && !removeMemberMutation.isPending) setRemoveTargetUserId(null);
        }}
        title={<span data-sentry-unmask="">{m.tenant_removeMemberConfirmTitle()}</span>}
        description={<span data-sentry-unmask="">{m.tenant_removeMemberConfirmDesc()}</span>}
        confirmLabel={m.tenant_remove()}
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
