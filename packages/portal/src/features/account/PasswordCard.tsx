import { zodResolver } from '@hookform/resolvers/zod';
import { Button, FieldStack, SecretInput, SettingsRow, SettingsSection, Switch } from '@memoh/ui';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { Controller, useForm, useWatch } from 'react-hook-form';
import { toast } from 'sonner';
import { z } from 'zod';
import { accountClient } from '#shared/api/clients';
import { formatErrorMessage } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { useStepUp } from '#shared/auth/stepUpContext';
import { useMessages } from '#shared/i18n';

const passwordSchema = z.object({
  currentPassword: z.string(),
  newPassword: z.string().min(1),
  revokeOthers: z.boolean(),
});

type PasswordFormValues = z.infer<typeof passwordSchema>;

export function PasswordCard({ hasPassword }: { readonly hasPassword: boolean }) {
  const m = useMessages();
  const queryClient = useQueryClient();
  const { runWithStepUp } = useStepUp();

  const {
    control,
    register,
    handleSubmit,
    reset,
    formState: { errors },
  } = useForm<PasswordFormValues>({
    resolver: zodResolver(passwordSchema),
    defaultValues: {
      currentPassword: '',
      newPassword: '',
      revokeOthers: true,
    },
  });

  const watchedNewPassword = useWatch({ control, name: 'newPassword' }) ?? '';

  const changePasswordMutation = useMutation({
    mutationFn: (values: PasswordFormValues) =>
      runWithStepUp(() =>
        accountClient.changePassword({
          currentPassword: values.currentPassword.trim() ? values.currentPassword : undefined,
          newPassword: values.newPassword,
          revokeOtherSessions: values.revokeOthers,
        }),
      ),
    onSuccess() {
      reset({ currentPassword: '', newPassword: '', revokeOthers: true });
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.sessionsRoot });
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.mfaStatus });
      toast.success(m.common_saved());
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common_unknownError()));
    },
  });

  return (
    <form noValidate onSubmit={(event) => void handleSubmit((values) => changePasswordMutation.mutate(values))(event)}>
      <SettingsSection
        title={m.account_passwordSection()}
        footer={
          <Button
            type="submit"
            variant="secondary"
            size="sm"
            loading={changePasswordMutation.isPending}
            disabled={!watchedNewPassword}
          >
            {m.account_updatePassword()}
          </Button>
        }
      >
        {hasPassword && (
          <SettingsRow label={m.account_currentPassword()} stack="sm">
            <FieldStack error={errors.currentPassword?.message} className="w-full sm:w-64">
              <SecretInput
                autoComplete="current-password"
                aria-label={m.account_currentPassword()}
                aria-invalid={Boolean(errors.currentPassword)}
                {...register('currentPassword')}
              />
            </FieldStack>
          </SettingsRow>
        )}
        <SettingsRow label={m.account_newPassword()} stack="sm">
          <FieldStack error={errors.newPassword?.message} className="w-full sm:w-64">
            <SecretInput
              autoComplete="new-password"
              aria-label={m.account_newPassword()}
              aria-invalid={Boolean(errors.newPassword)}
              {...register('newPassword')}
            />
          </FieldStack>
        </SettingsRow>
        <SettingsRow label={m.account_revokeOtherSessions()}>
          <Controller
            control={control}
            name="revokeOthers"
            render={({ field }) => <Switch checked={field.value} onCheckedChange={field.onChange} />}
          />
        </SettingsRow>
      </SettingsSection>
    </form>
  );
}
