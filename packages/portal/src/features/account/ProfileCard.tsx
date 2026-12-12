import { zodResolver } from '@hookform/resolvers/zod';
import type { User } from '@memoh/api-sdk';
import { Avatar, Button, FieldError, Input, Select, SettingsRow, SettingsSection } from '@memoh/ui';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { useForm } from 'react-hook-form';
import { toast } from 'sonner';
import { z } from 'zod';
import { accountClient } from '#shared/api/clients';
import { formatErrorMessage } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { SUPPORTED_LOCALES, normalizeLocale, useLocale, useMessages } from '#shared/i18n';

const profileSchema = z.object({
  displayName: z.string().trim().max(120),
  locale: z.string().trim().min(1),
});

type ProfileFormValues = z.infer<typeof profileSchema>;

export function ProfileCard({ user }: { readonly user: User | undefined }) {
  const m = useMessages();
  const { locale, setLocale } = useLocale();
  const queryClient = useQueryClient();

  const {
    register,
    handleSubmit,
    formState: { errors },
  } = useForm<ProfileFormValues>({
    resolver: zodResolver(profileSchema),
    defaultValues: {
      displayName: user?.displayName ?? '',
      locale: user?.locale || locale,
    },
  });

  const updateProfileMutation = useMutation({
    mutationFn: (values: ProfileFormValues) =>
      accountClient.updateMyProfile({
        displayName: values.displayName,
        locale: values.locale,
      }),
    onSuccess(resp) {
      if (resp.user?.locale) {
        setLocale(normalizeLocale(resp.user.locale));
      }
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.me });
      toast.success(m.common_saved());
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common_unknownError()));
    },
  });

  const identityName = (user?.displayName || user?.email || '').trim();

  return (
    <form noValidate onSubmit={(event) => void handleSubmit((values) => updateProfileMutation.mutate(values))(event)}>
      <SettingsSection
        title={m.account_profileSection()}
        footer={
          <Button type="submit" variant="primary" size="sm" loading={updateProfileMutation.isPending}>
            {m.common_save()}
          </Button>
        }
      >
        <SettingsRow className="py-3">
          <div className="flex min-w-0 flex-1 items-center gap-3.5">
            <Avatar name={identityName || undefined} size="lg" />
            <div className="min-w-0 flex-1">
              <div className="truncate text-[14.5px] font-medium text-ink">
                {user?.displayName || user?.email || '—'}
              </div>
              {user?.email && <div className="mt-0.5 truncate text-[12.5px] text-ink-3 select-text">{user.email}</div>}
            </div>
          </div>
        </SettingsRow>
        <SettingsRow label={m.account_displayName()} stack="sm">
          <div className="w-full sm:w-64">
            <Input
              aria-invalid={Boolean(errors.displayName)}
              placeholder={m.auth_displayNamePlaceholder()}
              {...register('displayName')}
            />
            <FieldError message={errors.displayName?.message} />
          </div>
        </SettingsRow>
        <SettingsRow label={m.account_locale()} stack="sm">
          <div className="w-full sm:w-48">
            <Select
              aria-invalid={Boolean(errors.locale)}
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
