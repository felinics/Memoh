import type { User } from '@memoh/api-sdk';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { useState, type FormEvent } from 'react';
import { toast } from 'sonner';
import { accountClient } from '#shared/api/clients';
import { formatErrorMessage } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { SUPPORTED_LOCALES, normalizeLocale, useI18n } from '#shared/i18n';
import { Button, Input, Select, SettingsRow, SettingsSection } from '#shared/ui';

export function ProfileCard({ user }: { readonly user: User | undefined }) {
  const { m, locale, setLocale } = useI18n();
  const queryClient = useQueryClient();

  const [displayName, setDisplayName] = useState(user?.displayName ?? '');
  const [profileLocale, setProfileLocale] = useState<string>(user?.locale || locale);

  const updateProfileMutation = useMutation({
    mutationFn: () =>
      accountClient.updateMyProfile({
        displayName: displayName.trim(),
        locale: profileLocale,
      }),
    onSuccess(resp) {
      if (resp.user?.locale) {
        setLocale(normalizeLocale(resp.user.locale));
      }
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.me });
      toast.success(m.common.saved);
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common.unknownError));
    },
  });

  function handleSubmit(event: FormEvent) {
    event.preventDefault();
    updateProfileMutation.mutate();
  }

  return (
    <form onSubmit={handleSubmit}>
      <SettingsSection
        title={m.account.profileSection}
        footer={
          <Button type="submit" variant="primary" size="sm" loading={updateProfileMutation.isPending}>
            {m.common.save}
          </Button>
        }
      >
        <SettingsRow label={m.account.email} stack="sm">
          <span className="text-[13px] text-ink-2">{user?.email || '—'}</span>
        </SettingsRow>
        <SettingsRow label={m.account.displayName} stack="sm">
          <Input
            value={displayName}
            onChange={(event) => setDisplayName(event.target.value)}
            className="sm:w-64"
            placeholder={m.auth.displayNamePlaceholder}
          />
        </SettingsRow>
        <SettingsRow label={m.account.locale} stack="sm">
          <Select
            value={profileLocale}
            onChange={(event) => setProfileLocale(event.target.value)}
            wrapperClassName="sm:w-48"
            options={SUPPORTED_LOCALES.map((item) => ({ value: item.code, label: item.label }))}
          />
        </SettingsRow>
      </SettingsSection>
    </form>
  );
}
