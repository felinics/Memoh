import { zodResolver } from '@hookform/resolvers/zod';
import type { GetSiteMetaResponse, User } from '@memoh/api-sdk';
import { Avatar, Button, FieldError, Input, SettingsRow, SettingsSection, Skeleton } from '@memoh/ui';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { useMemo } from 'react';
import { useForm, useWatch } from 'react-hook-form';
import { toast } from 'sonner';
import { z } from 'zod';
import { accountClient } from '#shared/api/clients';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { useMessages } from '#shared/i18n';
import { signalCurrentPasskeyUserDetails, userIdToWebAuthnHandle } from '#shared/lib/webauthn';
import { InlineRefreshErrorBanner } from '#shared/ui/InlineRefreshErrorBanner';
import { QueryErrorState } from '#shared/ui/QueryErrorState';

function createProfileSchema(maxLength: string) {
  return z.object({
    displayName: z.string().trim().max(120, maxLength),
  });
}

type ProfileFormValues = z.infer<ReturnType<typeof createProfileSchema>>;

export interface ProfileCardProps {
  readonly user: User | undefined;
  readonly webAuthnRpId?: string;
  readonly showEmailRow?: boolean;
  readonly loading?: boolean;
  readonly error?: unknown;
  /** Background refresh failure while previously loaded data stays on screen. */
  readonly refreshError?: unknown;
  readonly retrying?: boolean;
  readonly onRetry?: () => void;
}

export function ProfileCard({
  user,
  webAuthnRpId,
  showEmailRow = false,
  loading = false,
  error = null,
  refreshError = null,
  retrying = false,
  onRetry,
}: ProfileCardProps) {
  const m = useMessages();
  const { applyFormError } = usePortalErrorFormatter();
  const queryClient = useQueryClient();

  const maxLengthError = m.error_violation_max_length_max({ max: '120' });
  const profileSchema = useMemo(() => createProfileSchema(maxLengthError), [maxLengthError]);

  const {
    control,
    register,
    handleSubmit,
    setError,
    formState: { errors },
  } = useForm<ProfileFormValues>({
    resolver: zodResolver(profileSchema),
    defaultValues: {
      displayName: user?.displayName ?? '',
    },
  });

  const watchedDisplayName = useWatch({ control, name: 'displayName' }) ?? '';
  const initialDisplayName = (user?.displayName ?? '').trim();
  const hasDisplayNameChange = watchedDisplayName.trim() !== initialDisplayName;

  const updateProfileMutation = useMutation({
    mutationFn: (values: ProfileFormValues) => accountClient.updateMyProfile({ displayName: values.displayName }),
    onSuccess(resp, values) {
      const rpId = (
        webAuthnRpId ??
        queryClient.getQueryData<GetSiteMetaResponse>(portalQueryKeys.siteMeta)?.capabilities?.webauthnRpId ??
        ''
      ).trim();
      const updatedUser = resp?.user ?? user;
      const userHandle = userIdToWebAuthnHandle(updatedUser?.id ?? user?.id);
      const email = (updatedUser?.email ?? user?.email ?? '').trim();
      const displayName = (updatedUser?.displayName ?? values.displayName ?? '').trim();
      if (rpId && userHandle && email) {
        void signalCurrentPasskeyUserDetails(rpId, userHandle, email, displayName);
      }
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.me });
      toast.success(m.common_saved());
    },
    onError(mutationError) {
      const result = applyFormError(mutationError, {
        fields: ['displayName'] as const,
        aliases: { display_name: 'displayName' },
        setError,
        fieldLabels: {
          display_name: m.account_displayName(),
        },
        fallback: m.common_unknownError(),
      });
      if (result.summary) {
        toast.error(result.summary);
      }
    },
  });

  const identityName = (user?.displayName || user?.email || '').trim();

  if (loading) {
    return (
      <SettingsSection title={m.account_profileSection()}>
        <SettingsRow className="py-3">
          <div className="flex w-full items-center gap-3.5">
            <Skeleton className="size-11 shrink-0 rounded-full" />
            <div className="flex-1 space-y-1.5">
              <Skeleton className="h-4 w-36" />
              <Skeleton className="h-3 w-48" />
            </div>
          </div>
        </SettingsRow>
        <SettingsRow>
          <div className="flex w-full items-center justify-between py-1">
            <Skeleton className="h-4 w-24" />
            <Skeleton className="h-9 w-56" />
          </div>
        </SettingsRow>
      </SettingsSection>
    );
  }

  if (error) {
    return (
      <SettingsSection title={m.account_profileSection()}>
        <QueryErrorState compact error={error} onRetry={onRetry} retrying={retrying} />
      </SettingsSection>
    );
  }

  return (
    <form
      noValidate
      onSubmit={(event) =>
        void handleSubmit((values) => {
          if (values.displayName === initialDisplayName) return;
          updateProfileMutation.mutate(values);
        })(event)
      }
    >
      <SettingsSection
        title={m.account_profileSection()}
        footer={
          <Button
            type="submit"
            variant="primary"
            size="sm"
            data-sentry-unmask=""
            loading={updateProfileMutation.isPending}
            disabled={!hasDisplayNameChange}
          >
            {m.common_save()}
          </Button>
        }
      >
        {refreshError !== null && refreshError !== undefined && (
          <div className="p-3">
            <InlineRefreshErrorBanner error={refreshError} onRetry={onRetry} retrying={retrying} />
          </div>
        )}
        <SettingsRow className="py-3.5">
          <div className="flex min-w-0 flex-1 items-center gap-3.5">
            <Avatar name={identityName || undefined} size="lg" />
            <div className="min-w-0 flex-1">
              <div className="truncate text-[14.5px] font-medium text-ink">
                {user?.displayName || user?.email || '—'}
              </div>
              {!showEmailRow && user?.displayName && user?.email && (
                <div className="mt-0.5 truncate text-[12.5px] text-ink-3 select-text">{user.email}</div>
              )}
            </div>
          </div>
        </SettingsRow>
        {showEmailRow && (
          <SettingsRow label={<span data-sentry-unmask="">{m.account_email()}</span>} stack="sm">
            <span
              title={user?.email}
              className="block max-w-full truncate text-[13.5px] font-medium text-ink select-text sm:max-w-72 sm:text-right"
            >
              {user?.email || '—'}
            </span>
          </SettingsRow>
        )}
        <SettingsRow label={<span data-sentry-unmask="">{m.account_displayName()}</span>} stack="sm">
          <div className="w-full sm:w-64">
            <Input
              aria-label={m.account_displayName()}
              aria-invalid={Boolean(errors.displayName)}
              disabled={updateProfileMutation.isPending}
              placeholder={m.auth_displayNamePlaceholder()}
              {...register('displayName')}
            />
            <FieldError message={errors.displayName?.message} />
          </div>
        </SettingsRow>
      </SettingsSection>
    </form>
  );
}
