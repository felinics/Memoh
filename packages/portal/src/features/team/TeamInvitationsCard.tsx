import { zodResolver } from '@hookform/resolvers/zod';
import { InvitationDeliveryMode } from '@memoh/api-sdk';
import {
  Button,
  CalloutBanner,
  CopyButton,
  CursorPagination,
  Dialog,
  FieldStack,
  Input,
  Select,
  SettingsRow,
  SettingsSection,
} from '@memoh/ui';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { useId, useState } from 'react';
import { useForm, useWatch } from 'react-hook-form';
import { toast } from 'sonner';
import { z } from 'zod';
import { teamClient } from '#shared/api/clients';
import { formatErrorMessage } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { useLocale, useMessages } from '#shared/i18n';
import { formatDateTime } from '#shared/lib/format';
import { useActiveTeamId } from '#shared/session/teamStore';

const createInvitationSchema = z.object({
  email: z.string().trim().pipe(z.email()),
  role: z.enum(['MEMBER', 'ADMIN']),
});

type CreateInvitationFormValues = z.infer<typeof createInvitationSchema>;

export interface TeamInvitationsCardProps {
  readonly canManageTeam: boolean;
  readonly inviteOpen: boolean;
  readonly onInviteOpenChange: (open: boolean) => void;
}

export function TeamInvitationsCard({ canManageTeam, inviteOpen, onInviteOpenChange }: TeamInvitationsCardProps) {
  const m = useMessages();
  const { locale } = useLocale();
  const queryClient = useQueryClient();
  const activeTeamId = useActiveTeamId();
  const inviteEmailId = useId();
  const inviteRoleId = useId();

  const [cursorState, setCursorState] = useState<{ readonly teamId: string | null; readonly token: string }>({
    teamId: activeTeamId,
    token: '',
  });
  const pageToken = cursorState.teamId === activeTeamId ? cursorState.token : '';
  const setPageToken = (token: string) => setCursorState({ teamId: activeTeamId, token });
  const [manualInviteUrl, setManualInviteUrl] = useState<string | null>(null);

  const {
    control,
    register,
    handleSubmit,
    reset,
    formState: { errors },
  } = useForm<CreateInvitationFormValues>({
    resolver: zodResolver(createInvitationSchema),
    defaultValues: { email: '', role: 'MEMBER' },
  });

  const watchedInviteEmail = useWatch({ control, name: 'email' }) ?? '';

  const invitationsQuery = useQuery({
    queryKey: portalQueryKeys.teamInvitations(activeTeamId, pageToken),
    queryFn: () => teamClient.listTeamInvitations({ pageSize: 20, pageToken }),
    enabled: Boolean(activeTeamId),
  });

  const createInvitationMutation = useMutation({
    mutationFn: (values: CreateInvitationFormValues) =>
      teamClient.createTeamInvitation({
        email: values.email,
        role: values.role,
        locale,
      }),
    onSuccess(resp) {
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.teamInvitationsRoot(activeTeamId) });
      reset({ email: '', role: 'MEMBER' });
      if (resp.deliveryMode === InvitationDeliveryMode.MANUAL_LINK && resp.manualInvitePath) {
        const origin = typeof window !== 'undefined' ? window.location.origin : '';
        setManualInviteUrl(`${origin}${resp.manualInvitePath}`);
      } else {
        onInviteOpenChange(false);
        toast.success(m.common_saved());
      }
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common_unknownError()));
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
        toast.success(m.common_saved());
      }
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common_unknownError()));
    },
  });

  const revokeInvitationMutation = useMutation({
    mutationFn: (invitationId: string) => teamClient.revokeTeamInvitation({ invitationId }),
    onSuccess() {
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.teamInvitationsRoot(activeTeamId) });
      toast.success(m.common_saved());
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common_unknownError()));
    },
  });

  const invitations = invitationsQuery.data?.items ?? [];
  const nextPageToken = invitationsQuery.data?.nextPageToken ?? '';
  const prevPageToken = invitationsQuery.data?.prevPageToken ?? '';

  function handleDialogChange(open: boolean) {
    if (!open) {
      setManualInviteUrl(null);
      reset({ email: '', role: 'MEMBER' });
    }
    onInviteOpenChange(open);
  }

  return (
    <>
      <SettingsSection
        title={m.team_invitationsSection()}
        footer={
          nextPageToken || prevPageToken ? (
            <CursorPagination
              prevPageToken={prevPageToken}
              nextPageToken={nextPageToken}
              loading={invitationsQuery.isFetching}
              prevLabel={m.common_prev()}
              nextLabel={m.common_next()}
              onNavigate={setPageToken}
            />
          ) : undefined
        }
      >
        {invitations.length === 0 ? (
          <SettingsRow>
            <span className="text-[13px] text-ink-3">{m.team_noInvitations()}</span>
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
                    {m.team_resend()}
                  </Button>
                  <Button
                    variant="dangerGhost"
                    size="xs"
                    disabled={revokeInvitationMutation.isPending}
                    onClick={() => revokeInvitationMutation.mutate(inv.id)}
                  >
                    {m.team_revoke()}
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
        title={m.team_inviteMember()}
        closeLabel={m.common_close()}
      >
        {manualInviteUrl ? (
          <div className="flex flex-col gap-3">
            <CalloutBanner tone="info">{m.team_manualInviteLinkNotice()}</CalloutBanner>
            <div className="flex items-center gap-2 rounded-[var(--radius-control)] border border-line bg-inset px-3 py-2 font-mono text-[12px]">
              <span className="min-w-0 flex-1 break-all select-text">{manualInviteUrl}</span>
              <CopyButton value={manualInviteUrl} copyLabel={m.common_copy()} copiedLabel={m.common_copied()} />
            </div>
            <div className="flex justify-end">
              <Button variant="primary" size="sm" onClick={() => handleDialogChange(false)}>
                {m.common_close()}
              </Button>
            </div>
          </div>
        ) : (
          <form
            className="flex flex-col gap-3.5"
            noValidate
            onSubmit={(event) => void handleSubmit((values) => createInvitationMutation.mutate(values))(event)}
          >
            <FieldStack label={m.auth_emailLabel()} htmlFor={inviteEmailId} error={errors.email?.message} required>
              <Input
                id={inviteEmailId}
                type="email"
                placeholder={m.team_inviteEmailPlaceholder()}
                aria-invalid={Boolean(errors.email)}
                {...register('email')}
              />
            </FieldStack>
            <FieldStack label={m.team_inviteRoleLabel()} htmlFor={inviteRoleId} error={errors.role?.message}>
              <Select
                id={inviteRoleId}
                aria-invalid={Boolean(errors.role)}
                options={[
                  { value: 'MEMBER', label: 'MEMBER' },
                  { value: 'ADMIN', label: 'ADMIN' },
                ]}
                {...register('role')}
              />
            </FieldStack>
            <div className="flex justify-end gap-2 pt-1">
              <Button variant="secondary" size="sm" onClick={() => handleDialogChange(false)}>
                {m.common_cancel()}
              </Button>
              <Button
                type="submit"
                variant="primary"
                size="sm"
                loading={createInvitationMutation.isPending}
                disabled={!watchedInviteEmail.trim()}
              >
                {m.team_inviteMember()}
              </Button>
            </div>
          </form>
        )}
      </Dialog>
    </>
  );
}
