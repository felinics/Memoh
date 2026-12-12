import { zodResolver } from '@hookform/resolvers/zod';
import {
  Button,
  CalloutBanner,
  FieldStack,
  SecretInput,
  SettingsRow,
  SettingsSection,
  Skeleton,
  Switch,
} from '@memoh/ui';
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

export interface PasswordCardProps {
  readonly hasPassword: boolean;
  readonly loading?: boolean;
  readonly error?: unknown;
  readonly retrying?: boolean;
  readonly onRetry?: () => void;
}

export function PasswordCard({
  hasPassword,
  loading = false,
  error = null,
  retrying = false,
  onRetry,
}: PasswordCardProps) {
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
    onError(mutationError) {
      toast.error(formatErrorMessage(mutationError, m.common_unknownError()));
    },
  });

  if (loading) {
    return (
      <SettingsSection title={m.account_passwordSection()}>
        {[0, 1].map((idx) => (
          <SettingsRow key={idx}>
            <div className="flex w-full items-center justify-between py-1">
              <Skeleton className="h-4 w-28" />
              <Skeleton className="h-9 w-56" />
            </div>
          </SettingsRow>
        ))}
      </SettingsSection>
    );
  }

  if (error) {
    return (
      <SettingsSection title={m.account_passwordSection()}>
        <div className="flex flex-col gap-3 p-3.5">
          <CalloutBanner tone="danger">{formatErrorMessage(error, m.common_unknownError())}</CalloutBanner>
          {onRetry && (
            <div className="flex justify-end">
              <Button variant="secondary" size="xs" loading={retrying} onClick={onRetry}>
                {m.common_retry()}
              </Button>
            </div>
          )}
        </div>
      </SettingsSection>
    );
  }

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
                disabled={changePasswordMutation.isPending}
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
              disabled={changePasswordMutation.isPending}
              {...register('newPassword')}
            />
          </FieldStack>
        </SettingsRow>
        <SettingsRow label={m.account_revokeOtherSessions()}>
          <Controller
            control={control}
            name="revokeOthers"
            render={({ field }) => (
              <Switch
                checked={field.value}
                disabled={changePasswordMutation.isPending}
                onCheckedChange={field.onChange}
              />
            )}
          />
        </SettingsRow>
      </SettingsSection>
    </form>
  );
}
