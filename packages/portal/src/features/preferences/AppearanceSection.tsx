import type { GetMeResponse } from '@memoh/api-sdk';
import { SegmentedTabs, Select, SettingsRow, SettingsSection, useIsMobileViewport } from '@memoh/ui';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { Monitor, Moon, Sun } from 'lucide-react';
import { toast } from 'sonner';
import { accountClient } from '#shared/api/clients';
import { usePortalErrorResolver } from '#shared/api/errorContext';
import { formatErrorMessage } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { persistSignedInLocale } from '#shared/auth/loginLocale';
import { DeepLinkAnchor } from '#shared/deeplink/DeepLinkAnchor';
import { SUPPORTED_LOCALES, getMessages, normalizeLocale, useLocale, useMessages, type Locale } from '#shared/i18n';
import { useThemeMode, type ThemeMode } from '#shared/theme/colorMode';

export function AppearanceSection() {
  const m = useMessages();
  const { locale } = useLocale();
  const { mode, setMode } = useThemeMode();
  const isMobile = useIsMobileViewport();
  const queryClient = useQueryClient();
  const resolveErrorCode = usePortalErrorResolver();

  const updateLocaleMutation = useMutation({
    mutationFn: (nextLocale: Locale) => accountClient.updateMyProfile({ locale: nextLocale }),
  });

  function handleLocaleChange(rawValue: string) {
    const next = normalizeLocale(rawValue);
    if (next === locale) {
      return;
    }
    const previous = locale;
    const actingUserId = queryClient.getQueryData<GetMeResponse>(portalQueryKeys.me)?.user?.id ?? '';

    void persistSignedInLocale({
      next,
      previous,
      userId: actingUserId,
      updateProfile: async (targetLocale) => (await updateLocaleMutation.mutateAsync(targetLocale)).user,
      onSaved(user) {
        queryClient.setQueryData<GetMeResponse>(portalQueryKeys.me, (prev) =>
          prev && (!actingUserId || prev.user?.id === actingUserId) ? { ...prev, user } : prev,
        );
      },
      onRollback(error, rollbackLocale) {
        const fallback = getMessages(rollbackLocale).common_unknownError();
        toast.error(formatErrorMessage(error, fallback, { locale: rollbackLocale, resolveErrorCode }));
      },
    });
  }

  return (
    <div className="flex flex-col gap-6">
      <SettingsSection title={m.appearance_interfaceSection()}>
        <DeepLinkAnchor id="appearance.locale" className="rounded-none">
          <SettingsRow first label={<span data-sentry-unmask="">{m.appearance_languageLabel()}</span>}>
            <Select
              variant="quiet"
              aria-label={m.appearance_languageLabel()}
              value={locale}
              onValueChange={handleLocaleChange}
              className="max-md:max-w-[180px]"
              options={SUPPORTED_LOCALES.map((item) => ({ value: item.code, label: item.label }))}
            />
          </SettingsRow>
        </DeepLinkAnchor>

        <DeepLinkAnchor id="appearance.theme" className="rounded-none">
          <SettingsRow
            first={false}
            label={<span data-sentry-unmask="">{m.appearance_themeLabel()}</span>}
            className="max-md:flex-col max-md:items-stretch max-md:gap-2.5"
          >
            <SegmentedTabs<ThemeMode>
              value={mode}
              onValueChange={setMode}
              size="lg"
              fullWidth={isMobile}
              aria-label={m.appearance_themeLabel()}
              items={[
                {
                  value: 'system',
                  label: (
                    <span className="inline-flex items-center gap-1.5">
                      <Monitor size={15} strokeWidth={1.65} aria-hidden="true" />
                      <span data-sentry-unmask="">{m.appearance_themeSystem()}</span>
                    </span>
                  ),
                },
                {
                  value: 'light',
                  label: (
                    <span className="inline-flex items-center gap-1.5">
                      <Sun size={15} strokeWidth={1.65} aria-hidden="true" />
                      <span data-sentry-unmask="">{m.appearance_themeLight()}</span>
                    </span>
                  ),
                },
                {
                  value: 'dark',
                  label: (
                    <span className="inline-flex items-center gap-1.5">
                      <Moon size={15} strokeWidth={1.65} aria-hidden="true" />
                      <span data-sentry-unmask="">{m.appearance_themeDark()}</span>
                    </span>
                  ),
                },
              ]}
            />
          </SettingsRow>
        </DeepLinkAnchor>
      </SettingsSection>
    </div>
  );
}
