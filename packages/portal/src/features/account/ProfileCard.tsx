import { zodResolver } from '@hookform/resolvers/zod';
import type { User } from '@memoh/api-sdk';
import { Avatar, Button, FieldError, Input, Select, SettingsRow, SettingsSection, Skeleton } from '@memoh/ui';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { useMemo } from 'react';
import { useForm } from 'react-hook-form';
import { toast } from 'sonner';
import { z } from 'zod';
import { accountClient } from '#shared/api/clients';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { SUPPORTED_LOCALES, normalizeLocale, useLocale, useMessages } from '#shared/i18n';
import { QueryErrorState } from '#shared/ui/QueryErrorState';

function createProfileSchema(messages: { readonly maxLength: string; readonly required: string }) {
  return z.object({
    displayName: z.string().trim().max(120, messages.maxLength),
    locale: z.string().trim().min(1, messages.required),
  });
}

type ProfileFormValues = z.infer<ReturnType<typeof createProfileSchema>>;

export interface ProfileCardProps {
  readonly user: User | undefined;
  readonly showEmailRow?: boolean;
  readonly loading?: boolean;
  readonly error?: unknown;
  readonly retrying?: boolean;
  readonly onRetry?: () => void;
}

export function ProfileCard({
  user,
  showEmailRow = false,
  loading = false,
  error = null,
  retrying = false,
  onRetry,
}: ProfileCardProps) {
  const m = useMessages();
  const { locale, setLocale } = useLocale();
  const { applyFormError } = usePortalErrorFormatter();
  const queryClient = useQueryClient();

  const maxLengthError = m.error_violation_max_length_max({ max: '120' });
  const requiredError = m.error_violation_required();
  const profileSchema = useMemo(
    () => createProfileSchema({ maxLength: maxLengthError, required: requiredError }),
    [maxLengthError, requiredError],
  );

  const {
    register,
    handleSubmit,
    setError,
    formState: { errors },
  } = useForm<ProfileFormValues>({
    resolver: zodResolver(profileSchema),
    defaultValues: {
      displayName: user?.displayName ?? '',
      locale: user?.locale || locale,
    },
  });

  const updateProfileMutation = useMutation({
    mutationFn: (values: ProfileFormValues) => {
      const initialDisplayName = (user?.displayName ?? '').trim();
      const payload: { displayName?: string; locale?: string } = {
        locale: values.locale,
      };
      if (values.displayName !== initialDisplayName) {
        payload.displayName = values.displayName;
      }
      return accountClient.updateMyProfile(payload);
    },
    onSuccess(resp) {
      if (resp.user?.locale) {
        setLocale(normalizeLocale(resp.user.locale));
      }
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.me });
      toast.success(m.common_saved());
    },
    onError(mutationError) {
      const result = applyFormError(mutationError, {
        fields: ['displayName', 'locale'] as const,
        aliases: { display_name: 'displayName' },
        setError,
        fieldLabels: {
          display_name: m.account_displayName(),
          locale: m.account_locale(),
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
        <SettingsRow>
          <div className="flex w-full items-center justify-between py-1">
            <Skeleton className="h-4 w-28" />
            <Skeleton className="h-9 w-40" />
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
    <form noValidate onSubmit={(event) => void handleSubmit((values) => updateProfileMutation.mutate(values))(event)}>
      <SettingsSection
        title={m.account_profileSection()}
        footer={
          <Button
            type="submit"
            variant="primary"
            size="sm"
            data-sentry-unmask=""
            loading={updateProfileMutation.isPending}
          >
            {m.common_save()}
          </Button>
        }
      >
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
              aria-invalid={Boolean(errors.displayName)}
              disabled={updateProfileMutation.isPending}
              placeholder={m.auth_displayNamePlaceholder()}
              {...register('displayName')}
            />
            <FieldError message={errors.displayName?.message} />
          </div>
        </SettingsRow>
        <SettingsRow label={<span data-sentry-unmask="">{m.account_locale()}</span>} stack="sm">
          <div className="w-full sm:w-48">
            <Select
              aria-invalid={Boolean(errors.locale)}
              disabled={updateProfileMutation.isPending}
              options={SUPPORTED_LOCALES.map((item) => ({ value: item.code, label: item.label }))}
              {...register('locale')}
            />
            <FieldError message={errors.locale?.message} />
          </div>
        </SettingsRow>
      </SettingsSection>
    </form>
  );
}
