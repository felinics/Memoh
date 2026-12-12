import { zodResolver } from '@hookform/resolvers/zod';
import { Button, CalloutBanner, FieldStack, Input, InputOTP, SettingsRow, SettingsSection } from '@memoh/ui';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { Controller, useForm, useWatch } from 'react-hook-form';
import { toast } from 'sonner';
import { z } from 'zod';
import { accountClient } from '#shared/api/clients';
import { formatErrorMessage } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { useStepUp } from '#shared/auth/stepUpContext';
import { useMessages } from '#shared/i18n';

const beginEmailChangeSchema = z.object({
  newEmail: z.string().trim().pipe(z.email()),
});

type BeginEmailChangeValues = z.infer<typeof beginEmailChangeSchema>;

const confirmEmailChangeSchema = z.object({
  newCode: z.string().trim().min(6),
  oldCode: z.string().trim(),
});

type ConfirmEmailChangeValues = z.infer<typeof confirmEmailChangeSchema>;

export function EmailChangeCard() {
  const m = useMessages();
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
      toast.error(formatErrorMessage(error, m.common_unknownError()));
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
      toast.error(formatErrorMessage(error, m.common_unknownError()));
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
      toast.error(formatErrorMessage(error, m.common_unknownError()));
    },
  });

  const pending = pendingQuery.data?.pending;

  if (pending?.requestId) {
    const requestId = pending.requestId;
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
                  watchedNewCode.trim().length < 6 ||
                  (pending.requiresOldEmailConfirm && watchedOldCode.trim().length < 6)
                }
              >
                {m.account_confirmEmailChange()}
              </Button>
            </div>
          }
        >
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
        <SettingsRow label={m.account_newEmail()} stack="sm">
          <FieldStack error={beginForm.formState.errors.newEmail?.message} className="w-full sm:w-64">
            <Input
              type="email"
              placeholder={m.auth_emailPlaceholder()}
              aria-label={m.account_newEmail()}
              aria-invalid={Boolean(beginForm.formState.errors.newEmail)}
              {...beginForm.register('newEmail')}
            />
          </FieldStack>
        </SettingsRow>
      </SettingsSection>
    </form>
  );
}
