import { InvitationDeliveryMode } from '@memoh/api-sdk';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { useState } from 'react';
import { toast } from 'sonner';
import { teamClient } from '#shared/api/clients';
import { formatErrorMessage } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { useI18n } from '#shared/i18n';
import { formatDateTime } from '#shared/lib/format';
import { useActiveTeamId } from '#shared/session/teamStore';
import {
  Button,
  CalloutBanner,
  CopyButton,
  CursorPagination,
  Dialog,
  Input,
  Select,
  SettingsRow,
  SettingsSection,
} from '#shared/ui';

export interface TeamInvitationsCardProps {
  readonly canManageTeam: boolean;
  readonly inviteOpen: boolean;
  readonly onInviteOpenChange: (open: boolean) => void;
}

export function TeamInvitationsCard({ canManageTeam, inviteOpen, onInviteOpenChange }: TeamInvitationsCardProps) {
  const { m, locale } = useI18n();
  const queryClient = useQueryClient();
  const activeTeamId = useActiveTeamId();

  const [cursorState, setCursorState] = useState<{ readonly teamId: string | null; readonly token: string }>({
    teamId: activeTeamId,
    token: '',
  });
  const pageToken = cursorState.teamId === activeTeamId ? cursorState.token : '';
  const setPageToken = (token: string) => setCursorState({ teamId: activeTeamId, token });
  const [inviteEmail, setInviteEmail] = useState('');
  const [inviteRole, setInviteRole] = useState('MEMBER');
  const [manualInviteUrl, setManualInviteUrl] = useState<string | null>(null);

  const invitationsQuery = useQuery({
    queryKey: portalQueryKeys.teamInvitations(activeTeamId, pageToken),
    queryFn: () => teamClient.listTeamInvitations({ pageSize: 20, pageToken }),
    enabled: Boolean(activeTeamId),
  });

  const createInvitationMutation = useMutation({
    mutationFn: () =>
      teamClient.createTeamInvitation({
        email: inviteEmail.trim(),
        role: inviteRole,
        locale,
      }),
    onSuccess(resp) {
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.teamInvitationsRoot(activeTeamId) });
      setInviteEmail('');
      if (resp.deliveryMode === InvitationDeliveryMode.MANUAL_LINK && resp.manualInvitePath) {
        const origin = typeof window !== 'undefined' ? window.location.origin : '';
        setManualInviteUrl(`${origin}${resp.manualInvitePath}`);
      } else {
        onInviteOpenChange(false);
        toast.success(m.common.saved);
      }
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common.unknownError));
    },
  });

  const resendInvitationMutation = useMutation({
    mutationFn: (invitationId: string) => teamClient.resendTeamInvitation({ invitationId, locale }),
    onSuccess(resp) {
      if (resp.deliveryMode === InvitationDeliveryMode.MANUAL_LINK && resp.manualInvitePath) {
        const origin = typeof window !== 'undefined' ? window.location.origin : '';
        setManualInviteUrl(`${origin}${resp.manualInvitePath}`);
        onInviteOpenChange(true);
      } else {
        toast.success(m.common.saved);
      }
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common.unknownError));
    },
  });

  const revokeInvitationMutation = useMutation({
    mutationFn: (invitationId: string) => teamClient.revokeTeamInvitation({ invitationId }),
    onSuccess() {
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.teamInvitationsRoot(activeTeamId) });
      toast.success(m.common.saved);
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common.unknownError));
    },
  });

  const invitations = invitationsQuery.data?.items ?? [];
  const nextPageToken = invitationsQuery.data?.nextPageToken ?? '';
  const prevPageToken = invitationsQuery.data?.prevPageToken ?? '';

  function handleDialogChange(open: boolean) {
    if (!open) {
      setManualInviteUrl(null);
      setInviteEmail('');
    }
    onInviteOpenChange(open);
  }

  return (
    <>
      <SettingsSection
        title={m.team.invitationsSection}
        footer={
          nextPageToken || prevPageToken ? (
            <CursorPagination
              prevPageToken={prevPageToken}
              nextPageToken={nextPageToken}
              loading={invitationsQuery.isFetching}
              prevLabel={m.common.prev}
              nextLabel={m.common.next}
              onNavigate={setPageToken}
            />
          ) : undefined
        }
      >
        {invitations.length === 0 ? (
          <SettingsRow>
            <span className="text-[13px] text-ink-3">{m.team.noInvitations}</span>
          </SettingsRow>
        ) : (
          invitations.map((inv) => (
            <SettingsRow
              key={inv.id}
              stack="sm"
              label={inv.email}
              description={`${inv.role} · ${inv.status} · ${formatDateTime(inv.expiresAt, locale)}`}
            >
              {canManageTeam && inv.status.toUpperCase() === 'PENDING' && (
                <div className="flex items-center gap-1.5">
                  <Button
                    variant="ghost"
                    size="xs"
                    disabled={resendInvitationMutation.isPending}
                    onClick={() => resendInvitationMutation.mutate(inv.id)}
                  >
                    {m.team.resend}
                  </Button>
                  <Button
                    variant="dangerGhost"
                    size="xs"
                    disabled={revokeInvitationMutation.isPending}
                    onClick={() => revokeInvitationMutation.mutate(inv.id)}
                  >
                    {m.team.revoke}
                  </Button>
                </div>
              )}
            </SettingsRow>
          ))
        )}
      </SettingsSection>

      <Dialog
        open={inviteOpen}
        onOpenChange={handleDialogChange}
        title={m.team.inviteMember}
        closeLabel={m.common.close}
      >
        {manualInviteUrl ? (
          <div className="flex flex-col gap-3">
            <CalloutBanner tone="info">{m.team.manualInviteLinkNotice}</CalloutBanner>
            <div className="flex items-center gap-2 rounded-[var(--radius-control)] border border-line bg-inset px-3 py-2 font-mono text-[12px]">
              <span className="min-w-0 flex-1 break-all">{manualInviteUrl}</span>
              <CopyButton value={manualInviteUrl} copyLabel={m.common.copy} copiedLabel={m.common.copied} />
            </div>
            <div className="flex justify-end">
              <Button variant="primary" size="sm" onClick={() => handleDialogChange(false)}>
                {m.common.close}
              </Button>
            </div>
          </div>
        ) : (
          <form
            className="flex flex-col gap-3"
            onSubmit={(event) => {
              event.preventDefault();
              createInvitationMutation.mutate();
            }}
          >
            <Input
              type="email"
              value={inviteEmail}
              onChange={(event) => setInviteEmail(event.target.value)}
              placeholder={m.team.inviteEmailPlaceholder}
              required
            />
            <Select
              value={inviteRole}
              onChange={(event) => setInviteRole(event.target.value)}
              aria-label={m.team.inviteRoleLabel}
              options={[
                { value: 'MEMBER', label: 'MEMBER' },
                { value: 'ADMIN', label: 'ADMIN' },
              ]}
            />
            <div className="flex justify-end gap-2 pt-1">
              <Button variant="secondary" size="sm" onClick={() => handleDialogChange(false)}>
                {m.common.cancel}
              </Button>
              <Button
                type="submit"
                variant="primary"
                size="sm"
                loading={createInvitationMutation.isPending}
                disabled={!inviteEmail.trim()}
              >
                {m.team.inviteMember}
              </Button>
            </div>
          </form>
        )}
      </Dialog>
    </>
  );
}
