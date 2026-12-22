import { zodResolver } from '@hookform/resolvers/zod';
import { InvitationDeliveryMode, isInvalidPageTokenError } from '@memoh/api-sdk';
import {
  Button,
  CalloutBanner,
  CopyButton,
  CursorPagination,
  Dialog,
  DialogBody,
  DialogFooter,
  FieldStack,
  Input,
  Select,
  SettingsRow,
  SettingsSection,
  Skeleton,
  cn,
} from '@memoh/ui';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { useId, useMemo, useState } from 'react';
import { Controller, useForm, useWatch } from 'react-hook-form';
import { toast } from 'sonner';
import { z } from 'zod';
import { tenantClient } from '#shared/api/clients';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { formatInvitationStatusLabel, formatTenantRoleLabel } from '#shared/auth/labels';
import { useLocale, useMessages } from '#shared/i18n';
import { formatDateTime } from '#shared/lib/format';
import { useActiveTenantId } from '#shared/session/tenantStore';
import { InlineRefreshErrorBanner } from '#shared/ui/InlineRefreshErrorBanner';
import { QueryErrorState } from '#shared/ui/QueryErrorState';

function createInvitationFormSchema(invalidEmailError: string) {
  return z.object({
    email: z
      .string()
      .trim()
      .pipe(z.email({ error: invalidEmailError })),
    role: z.enum(['MEMBER', 'ADMIN']),
  });
}

type CreateInvitationFormValues = z.infer<ReturnType<typeof createInvitationFormSchema>>;

export interface TenantInvitationsCardProps {
  readonly canManageTenant: boolean;
  readonly inviteOpen: boolean;
  readonly onInviteOpenChange: (open: boolean) => void;
}

export function TenantInvitationsCard({ canManageTenant, inviteOpen, onInviteOpenChange }: TenantInvitationsCardProps) {
  const m = useMessages();
  const { locale } = useLocale();
  const { formatError, applyFormError } = usePortalErrorFormatter();
  const queryClient = useQueryClient();
  const activeTenantId = useActiveTenantId();
  const inviteEmailId = useId();
  const inviteRoleId = useId();

  const [cursorState, setCursorState] = useState<{ readonly tenantId: string | null; readonly token: string }>({
    tenantId: activeTenantId,
    token: '',
  });
  const pageToken = cursorState.tenantId === activeTenantId ? cursorState.token : '';
  const setPageToken = (token: string) => setCursorState({ tenantId: activeTenantId, token });
  const [manualInviteUrl, setManualInviteUrl] = useState<string | null>(null);
  const [pendingRowAction, setPendingRowAction] = useState<{
    readonly id: string;
    readonly kind: 'resend' | 'revoke';
  } | null>(null);

  const invalidEmailError = m.auth_validationInvalidEmail();
  const createInvitationSchema = useMemo(() => createInvitationFormSchema(invalidEmailError), [invalidEmailError]);

  const {
    control,
    register,
    handleSubmit,
    reset,
    setError,
    formState: { errors },
  } = useForm<CreateInvitationFormValues>({
    resolver: zodResolver(createInvitationSchema),
    defaultValues: { email: '', role: 'MEMBER' },
  });

  const watchedInviteEmail = useWatch({ control, name: 'email' }) ?? '';

  const invitationsQuery = useQuery({
    queryKey: portalQueryKeys.tenantInvitations(activeTenantId, pageToken),
    queryFn: () => tenantClient.listTenantInvitations({ pageSize: 20, pageToken }),
    enabled: Boolean(activeTenantId),
    placeholderData: (previousData, previousQuery) =>
      previousQuery?.queryKey[2] === activeTenantId ? previousData : undefined,
  });

  const createInvitationMutation = useMutation({
    mutationFn: (values: CreateInvitationFormValues) =>
      tenantClient.createTenantInvitation({
        email: values.email,
        role: values.role,
        locale,
      }),
    onSuccess(resp) {
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.tenantInvitationsRoot(activeTenantId) });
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
      const result = applyFormError(error, {
        fields: ['email', 'role'] as const,
        setError,
        fieldLabels: {
          email: m.auth_emailLabel(),
          role: m.tenant_inviteRoleLabel(),
        },
        fallback: m.common_unknownError(),
      });
      if (result.summary) {
        toast.error(result.summary);
      }
    },
  });

  const resendInvitationMutation = useMutation({
    mutationFn: (invitationId: string) => tenantClient.resendTenantInvitation({ invitationId, locale }),
    onMutate(invitationId) {
      setPendingRowAction({ id: invitationId, kind: 'resend' });
    },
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
      toast.error(formatError(error, m.common_unknownError()));
    },
    onSettled() {
      setPendingRowAction(null);
    },
  });

  const revokeInvitationMutation = useMutation({
    mutationFn: (invitationId: string) => tenantClient.revokeTenantInvitation({ invitationId }),
    onMutate(invitationId) {
      setPendingRowAction({ id: invitationId, kind: 'revoke' });
    },
    onSuccess() {
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.tenantInvitationsRoot(activeTenantId) });
      toast.success(m.common_saved());
    },
    onError(error) {
      toast.error(formatError(error, m.common_unknownError()));
    },
    onSettled() {
      setPendingRowAction(null);
    },
  });

  const invitations = invitationsQuery.data?.items ?? [];
  const nextPageToken = invitationsQuery.data?.nextPageToken ?? '';
  const prevPageToken = invitationsQuery.data?.prevPageToken ?? '';
  const rowBusy = resendInvitationMutation.isPending || revokeInvitationMutation.isPending;

  function handleDialogChange(open: boolean) {
    if (!open && createInvitationMutation.isPending) {
      return;
    }
    if (!open) {
      setManualInviteUrl(null);
      reset({ email: '', role: 'MEMBER' });
    }
    onInviteOpenChange(open);
  }

  return (
    <>
      <SettingsSection
        title={m.tenant_invitationsSection()}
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
        {Boolean(activeTenantId) && invitationsQuery.isPending ? (
          <SettingsRow>
            <div className="flex w-full items-center justify-between py-1">
              <div className="space-y-1.5">
                <Skeleton className="h-4 w-44" />
                <Skeleton className="h-3 w-52" />
              </div>
              <Skeleton className="h-6 w-20" />
            </div>
          </SettingsRow>
        ) : invitationsQuery.isError && (!invitationsQuery.data || isInvalidPageTokenError(invitationsQuery.error)) ? (
          <QueryErrorState
            compact
            error={invitationsQuery.error}
            onRetry={() => void invitationsQuery.refetch()}
            retrying={invitationsQuery.isFetching}
            onResetPage={() => setPageToken('')}
          />
        ) : (
          <>
            {invitationsQuery.isError && (
              <div className="p-3">
                <InlineRefreshErrorBanner
                  error={invitationsQuery.error}
                  onRetry={() => void invitationsQuery.refetch()}
                  retrying={invitationsQuery.isFetching}
                />
              </div>
            )}
            {invitations.length === 0 ? (
              <SettingsRow>
                <span data-sentry-unmask="" className="text-[13px] text-ink-3">
                  {m.tenant_noInvitations()}
                </span>
              </SettingsRow>
            ) : (
              <div
                aria-busy={invitationsQuery.isFetching || undefined}
                className={cn('transition-opacity', invitationsQuery.isPlaceholderData && 'opacity-60')}
              >
                {invitations.map((inv) => {
                  const resendingThis =
                    resendInvitationMutation.isPending &&
                    pendingRowAction?.id === inv.id &&
                    pendingRowAction.kind === 'resend';
                  const revokingThis =
                    revokeInvitationMutation.isPending &&
                    pendingRowAction?.id === inv.id &&
                    pendingRowAction.kind === 'revoke';
                  return (
                    <SettingsRow
                      key={inv.id}
                      stack="sm"
                      label={inv.email}
                      description={
                        <span className="inline-flex flex-wrap items-center gap-x-2.5 gap-y-0.5">
                          <span>{formatTenantRoleLabel(inv.role, m)}</span>
                          <span>{formatInvitationStatusLabel(inv.status, m)}</span>
                          <span>{formatDateTime(inv.expiresAt, locale)}</span>
                        </span>
                      }
                    >
                      {canManageTenant && inv.status.toUpperCase() === 'PENDING' && (
                        <div className="flex items-center gap-1.5">
                          <Button
                            variant="ghost"
                            size="sm"
                            data-sentry-unmask=""
                            loading={resendingThis}
                            disabled={rowBusy}
                            onClick={() => resendInvitationMutation.mutate(inv.id)}
                          >
                            {m.tenant_resend()}
                          </Button>
                          <Button
                            variant="dangerGhost"
                            size="sm"
                            data-sentry-unmask=""
                            loading={revokingThis}
                            disabled={rowBusy}
                            onClick={() => revokeInvitationMutation.mutate(inv.id)}
                          >
                            {m.tenant_revoke()}
                          </Button>
                        </div>
                      )}
                    </SettingsRow>
                  );
                })}
              </div>
            )}
          </>
        )}
      </SettingsSection>

      <Dialog
        open={inviteOpen}
        onOpenChange={handleDialogChange}
        title={<span data-sentry-unmask="">{m.tenant_inviteMember()}</span>}
        closeLabel={m.common_close()}
        mobilePresentation="sheet"
        loading={createInvitationMutation.isPending}
      >
        {manualInviteUrl ? (
          <>
            <DialogBody className="flex flex-col gap-3">
              <CalloutBanner tone="info">
                <span data-sentry-unmask="">{m.tenant_manualInviteLinkNotice()}</span>
              </CalloutBanner>
              <div
                data-sentry-block=""
                className="flex items-center gap-2 rounded-[var(--radius-control)] border border-line bg-inset px-3 py-2 font-mono text-[12px]"
              >
                <span className="min-w-0 flex-1 break-all select-text">{manualInviteUrl}</span>
                <CopyButton value={manualInviteUrl} copyLabel={m.common_copy()} copiedLabel={m.common_copied()} />
              </div>
            </DialogBody>
            <DialogFooter>
              <Button variant="primary" size="sm" data-sentry-unmask="" onClick={() => handleDialogChange(false)}>
                {m.common_close()}
              </Button>
            </DialogFooter>
          </>
        ) : (
          <form
            className="flex min-h-0 flex-1 flex-col"
            noValidate
            onSubmit={(event) => void handleSubmit((values) => createInvitationMutation.mutate(values))(event)}
          >
            <DialogBody className="flex flex-col gap-3.5">
              <FieldStack
                label={<span data-sentry-unmask="">{m.auth_emailLabel()}</span>}
                htmlFor={inviteEmailId}
                error={errors.email?.message}
                required
              >
                <Input
                  id={inviteEmailId}
                  type="email"
                  placeholder={m.tenant_inviteEmailPlaceholder()}
                  disabled={createInvitationMutation.isPending}
                  aria-invalid={Boolean(errors.email)}
                  {...register('email')}
                />
              </FieldStack>
              <FieldStack
                label={<span data-sentry-unmask="">{m.tenant_inviteRoleLabel()}</span>}
                htmlFor={inviteRoleId}
                error={errors.role?.message}
              >
                <Controller
                  control={control}
                  name="role"
                  render={({ field }) => (
                    <Select
                      variant="field"
                      id={inviteRoleId}
                      name={field.name}
                      aria-label={m.tenant_inviteRoleLabel()}
                      value={field.value}
                      onValueChange={field.onChange}
                      disabled={createInvitationMutation.isPending}
                      aria-invalid={Boolean(errors.role)}
                      options={[
                        { value: 'MEMBER', label: formatTenantRoleLabel('MEMBER', m) },
                        { value: 'ADMIN', label: formatTenantRoleLabel('ADMIN', m) },
                      ]}
                    />
                  )}
                />
              </FieldStack>
            </DialogBody>
            <DialogFooter>
              <Button
                variant="secondary"
                size="sm"
                data-sentry-unmask=""
                disabled={createInvitationMutation.isPending}
                onClick={() => handleDialogChange(false)}
              >
                {m.common_cancel()}
              </Button>
              <Button
                type="submit"
                variant="primary"
                size="sm"
                data-sentry-unmask=""
                loading={createInvitationMutation.isPending}
                disabled={!watchedInviteEmail.trim()}
              >
                {m.tenant_inviteMember()}
              </Button>
            </DialogFooter>
          </form>
        )}
      </Dialog>
    </>
  );
}
