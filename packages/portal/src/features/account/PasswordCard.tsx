import { zodResolver } from '@hookform/resolvers/zod';
import { parseApiError } from '@memoh/api-sdk';
import { Button, FieldStack, SecretInput, SettingsRow, SettingsSection, Skeleton, Switch } from '@memoh/ui';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { useMemo } from 'react';
import { Controller, useForm, useWatch } from 'react-hook-form';
import { toast } from 'sonner';
import { z } from 'zod';
import { accountClient } from '#shared/api/clients';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { isStepUpCanceledError } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { useStepUp } from '#shared/auth/stepUpContext';
import { useMessages } from '#shared/i18n';
import { InlineRefreshErrorBanner } from '#shared/ui/InlineRefreshErrorBanner';
import { QueryErrorState } from '#shared/ui/QueryErrorState';

const INVALID_CREDENTIALS_CODE = 'iam.invalid_credentials';

function createPasswordSchema(passwordRequiredError: string) {
  return z.object({
    currentPassword: z.string(),
    newPassword: z.string().min(1, passwordRequiredError),
    revokeOthers: z.boolean(),
  });
}

type PasswordFormValues = z.infer<ReturnType<typeof createPasswordSchema>>;

export interface PasswordCardProps {
  readonly hasPassword: boolean;
  readonly loading?: boolean;
  readonly error?: unknown;
  /** Background refresh failure while previously loaded data stays on screen. */
  readonly refreshError?: unknown;
  readonly retrying?: boolean;
  readonly onRetry?: () => void;
}

export function PasswordCard({
  hasPassword,
  loading = false,
  error = null,
  refreshError = null,
  retrying = false,
  onRetry,
}: PasswordCardProps) {
  const m = useMessages();
  const { applyFormError } = usePortalErrorFormatter();
  const queryClient = useQueryClient();
  const { runWithStepUp } = useStepUp();

  const passwordRequiredError = m.auth_validationPasswordRequired();
  const passwordSchema = useMemo(() => createPasswordSchema(passwordRequiredError), [passwordRequiredError]);

  const {
    control,
    register,
    handleSubmit,
    reset,
    setError,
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
      if (isStepUpCanceledError(mutationError)) return;
      if (parseApiError(mutationError).code === INVALID_CREDENTIALS_CODE) {
        setError(
          'currentPassword',
          { type: 'server', message: m.account_currentPasswordIncorrect() },
          { shouldFocus: true },
        );
        return;
      }
      const result = applyFormError(mutationError, {
        fields: ['currentPassword', 'newPassword', 'revokeOthers'] as const,
        aliases: {
          current_password: 'currentPassword',
          new_password: 'newPassword',
          password: 'newPassword',
          revoke_other_sessions: 'revokeOthers',
        },
        setError,
        fieldLabels: {
          current_password: m.account_currentPassword(),
          new_password: m.account_newPassword(),
          password: m.account_newPassword(),
        },
        fallback: m.common_unknownError(),
      });
      if (result.summary) {
        toast.error(result.summary);
      }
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
        <QueryErrorState compact error={error} onRetry={onRetry} retrying={retrying} />
      </SettingsSection>
    );
  }

  return (
    <form
      data-sentry-block=""
      noValidate
      onSubmit={(event) => void handleSubmit((values) => changePasswordMutation.mutate(values))(event)}
    >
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
            {hasPassword ? m.account_updatePassword() : m.account_setPassword()}
          </Button>
        }
      >
        {refreshError !== null && refreshError !== undefined && (
          <div className="p-3">
            <InlineRefreshErrorBanner error={refreshError} onRetry={onRetry} retrying={retrying} />
          </div>
        )}
        {hasPassword && (
          <SettingsRow
            label={m.account_currentPassword()}
            description={<span data-sentry-unmask="">{m.account_currentPasswordHint()}</span>}
            stack="sm"
          >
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
