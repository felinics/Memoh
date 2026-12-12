import { zodResolver } from '@hookform/resolvers/zod';
import { Button, CalloutBanner, FieldStack, Input, InputOTP, SettingsRow, SettingsSection, Skeleton } from '@memoh/ui';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { Controller, useForm, useWatch } from 'react-hook-form';
import { toast } from 'sonner';
import { z } from 'zod';
import { accountClient } from '#shared/api/clients';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { isStepUpCanceledError } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { useStepUp } from '#shared/auth/stepUpContext';
import { useMessages } from '#shared/i18n';
import { QueryErrorState } from '#shared/ui/QueryErrorState';

const beginEmailChangeSchema = z.object({
  newEmail: z.string().trim().pipe(z.email()),
});

type BeginEmailChangeValues = z.infer<typeof beginEmailChangeSchema>;

const confirmEmailChangeSchema = z.object({
  newCode: z.string().trim().min(6),
  oldCode: z.string().trim(),
});

type ConfirmEmailChangeValues = z.infer<typeof confirmEmailChangeSchema>;

export interface EmailChangeCardProps {
  readonly currentEmail: string | undefined;
}

export function EmailChangeCard({ currentEmail }: EmailChangeCardProps) {
  const m = useMessages();
  const { formatError, applyFormError } = usePortalErrorFormatter();
  const queryClient = useQueryClient();
  const { runWithStepUp } = useStepUp();

  const beginForm = useForm<BeginEmailChangeValues>({
    resolver: zodResolver(beginEmailChangeSchema),
    defaultValues: { newEmail: '' },
  });

  const confirmForm = useForm<ConfirmEmailChangeValues>({
    resolver: zodResolver(confirmEmailChangeSchema),
    defaultValues: { newCode: '', oldCode: '' },
  });

  const watchedNewEmail = useWatch({ control: beginForm.control, name: 'newEmail' }) ?? '';
  const watchedNewCode = useWatch({ control: confirmForm.control, name: 'newCode' }) ?? '';
  const watchedOldCode = useWatch({ control: confirmForm.control, name: 'oldCode' }) ?? '';

  const pendingQuery = useQuery({
    queryKey: portalQueryKeys.pendingEmailChange,
    queryFn: () => accountClient.getPendingEmailChange({}),
  });

  const beginMutation = useMutation({
    mutationFn: (values: BeginEmailChangeValues) =>
      runWithStepUp(() => accountClient.beginEmailChange({ newEmail: values.newEmail })),
    onSuccess() {
      beginForm.reset({ newEmail: '' });
      confirmForm.reset({ newCode: '', oldCode: '' });
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.pendingEmailChange });
      toast.success(m.auth_otpSent());
    },
    onError(error) {
      if (isStepUpCanceledError(error)) return;
      const result = applyFormError(error, {
        fields: ['newEmail'] as const,
        aliases: { new_email: 'newEmail', email: 'newEmail' },
        setError: beginForm.setError,
        fieldLabels: { new_email: m.account_newEmail(), email: m.account_newEmail() },
        fallback: m.common_unknownError(),
      });
      if (result.summary) {
        toast.error(result.summary);
      }
    },
  });

  const confirmMutation = useMutation({
    mutationFn: ({ requestId, values }: { readonly requestId: string; readonly values: ConfirmEmailChangeValues }) =>
      accountClient.confirmEmailChange({
        requestId,
        newEmailCode: values.newCode,
        oldEmailCode: values.oldCode ? values.oldCode : undefined,
      }),
    onSuccess() {
      confirmForm.reset({ newCode: '', oldCode: '' });
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.pendingEmailChange });
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.me });
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.sessionsRoot });
      toast.success(m.common_saved());
    },
    onError(error) {
      const result = applyFormError(error, {
        fields: ['newCode', 'oldCode'] as const,
        aliases: {
          new_email_code: 'newCode',
          old_email_code: 'oldCode',
          code: 'newCode',
        },
        setError: confirmForm.setError,
        fieldLabels: {
          new_email_code: m.account_newEmailCode(),
          old_email_code: m.account_oldEmailCode(),
        },
        fallback: m.common_unknownError(),
      });
      if (result.summary) {
        toast.error(result.summary);
      }
    },
  });

  const abortMutation = useMutation({
    mutationFn: () => accountClient.abortPendingEmailChange({}),
    onSuccess() {
      confirmForm.reset({ newCode: '', oldCode: '' });
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.pendingEmailChange });
      toast.success(m.common_saved());
    },
    onError(error) {
      toast.error(formatError(error, m.common_unknownError()));
    },
  });

  const currentEmailRow = (
    <SettingsRow label={m.account_currentEmail()} stack="sm">
      <span
        title={currentEmail}
        className="block max-w-full truncate text-[13.5px] font-medium text-ink select-text sm:max-w-72 sm:text-right"
      >
        {currentEmail || '—'}
      </span>
    </SettingsRow>
  );

  if (pendingQuery.isPending) {
    return (
      <SettingsSection title={m.account_emailChangeSection()}>
        {currentEmailRow}
        <SettingsRow>
          <div className="flex w-full items-center justify-between py-1">
            <Skeleton className="h-4 w-32" />
            <Skeleton className="h-9 w-56" />
          </div>
        </SettingsRow>
      </SettingsSection>
    );
  }

  if (pendingQuery.isError && !pendingQuery.data) {
    return (
      <SettingsSection title={m.account_emailChangeSection()}>
        {currentEmailRow}
        <div aria-hidden="true" className="mx-3.5 h-px bg-line" />
        <QueryErrorState
          compact
          error={pendingQuery.error}
          onRetry={() => void pendingQuery.refetch()}
          retrying={pendingQuery.isFetching}
        />
      </SettingsSection>
    );
  }

  const pending = pendingQuery.data?.pending;

  if (pending?.requestId) {
    const requestId = pending.requestId;
    const pendingBusy = confirmMutation.isPending || abortMutation.isPending;
    return (
      <form
        noValidate
        onSubmit={(event) =>
          void confirmForm.handleSubmit((values) => {
            if (pending.requiresOldEmailConfirm && values.oldCode.length < 6) {
              confirmForm.setError('oldCode', { message: m.account_oldEmailCode() });
              return;
            }
            confirmMutation.mutate({ requestId, values });
          })(event)
        }
      >
        <SettingsSection
          title={m.account_emailChangeSection()}
          footer={
            <div className="flex items-center gap-2">
              <Button
                type="button"
                variant="secondary"
                size="sm"
                loading={abortMutation.isPending}
                disabled={confirmMutation.isPending}
                onClick={() => abortMutation.mutate()}
              >
                {m.account_abortEmailChange()}
              </Button>
              <Button
                type="submit"
                variant="primary"
                size="sm"
                loading={confirmMutation.isPending}
                disabled={
                  abortMutation.isPending ||
                  watchedNewCode.trim().length < 6 ||
                  (pending.requiresOldEmailConfirm && watchedOldCode.trim().length < 6)
                }
              >
                {m.account_confirmEmailChange()}
              </Button>
            </div>
          }
        >
          {currentEmailRow}
          <div aria-hidden="true" className="mx-3.5 h-px bg-line" />
          <div className="p-3">
            <CalloutBanner tone="info">
              {m.account_pendingEmailNotice()} {pending.newEmail}
            </CalloutBanner>
          </div>
          <SettingsRow label={m.account_newEmailCode()} stack="sm">
            <FieldStack error={confirmForm.formState.errors.newCode?.message}>
              <Controller
                control={confirmForm.control}
                name="newCode"
                render={({ field }) => (
                  <InputOTP
                    maxLength={6}
                    separatorAfter={3}
                    value={field.value}
                    onValueChange={field.onChange}
                    aria-label={m.account_newEmailCode()}
                    aria-invalid={Boolean(confirmForm.formState.errors.newCode)}
                    disabled={pendingBusy}
                  />
                )}
              />
            </FieldStack>
          </SettingsRow>
          {pending.requiresOldEmailConfirm && (
            <SettingsRow label={m.account_oldEmailCode()} stack="sm">
              <FieldStack error={confirmForm.formState.errors.oldCode?.message}>
                <Controller
                  control={confirmForm.control}
                  name="oldCode"
                  render={({ field }) => (
                    <InputOTP
                      maxLength={6}
                      separatorAfter={3}
                      value={field.value}
                      onValueChange={field.onChange}
                      aria-label={m.account_oldEmailCode()}
                      aria-invalid={Boolean(confirmForm.formState.errors.oldCode)}
                      disabled={pendingBusy}
                    />
                  )}
                />
              </FieldStack>
            </SettingsRow>
          )}
        </SettingsSection>
      </form>
    );
  }

  return (
    <form noValidate onSubmit={(event) => void beginForm.handleSubmit((values) => beginMutation.mutate(values))(event)}>
      <SettingsSection
        title={m.account_emailChangeSection()}
        footer={
          <Button
            type="submit"
            variant="secondary"
            size="sm"
            loading={beginMutation.isPending}
            disabled={!watchedNewEmail.trim()}
          >
            {m.account_beginEmailChange()}
          </Button>
        }
      >
        {currentEmailRow}
        <SettingsRow label={m.account_newEmail()} stack="sm">
          <FieldStack error={beginForm.formState.errors.newEmail?.message} className="w-full sm:w-64">
            <Input
              type="email"
              placeholder={m.auth_emailPlaceholder()}
              aria-label={m.account_newEmail()}
              aria-invalid={Boolean(beginForm.formState.errors.newEmail)}
              disabled={beginMutation.isPending}
              {...beginForm.register('newEmail')}
            />
          </FieldStack>
        </SettingsRow>
      </SettingsSection>
    </form>
  );
}
