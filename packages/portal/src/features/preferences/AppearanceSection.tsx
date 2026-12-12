import { SegmentedTabs, Select, SettingsRow, SettingsSection } from '@memoh/ui';
import { Monitor, Moon, Sun } from 'lucide-react';
import { SUPPORTED_LOCALES, normalizeLocale, useLocale, useMessages } from '#shared/i18n';
import { useThemeMode, type ThemeMode } from '#shared/theme/colorMode';

export function AppearanceSection() {
  const m = useMessages();
  const { locale, setLocale } = useLocale();
  const { mode, setMode } = useThemeMode();

  return (
    <div className="flex flex-col gap-6">
      <SettingsSection title={m.appearance_interfaceSection()}>
        <SettingsRow label={<span data-sentry-unmask="">{m.appearance_themeLabel()}</span>} stack="sm">
          <SegmentedTabs<ThemeMode>
            value={mode}
            onValueChange={setMode}
            items={[
              {
                value: 'system',
                label: (
                  <span className="inline-flex items-center gap-1.5">
                    <Monitor size={14} strokeWidth={1.75} aria-hidden="true" />
                    <span data-sentry-unmask="">{m.appearance_themeSystem()}</span>
                  </span>
                ),
              },
              {
                value: 'light',
                label: (
                  <span className="inline-flex items-center gap-1.5">
                    <Sun size={14} strokeWidth={1.75} aria-hidden="true" />
                    <span data-sentry-unmask="">{m.appearance_themeLight()}</span>
                  </span>
                ),
              },
              {
                value: 'dark',
                label: (
                  <span className="inline-flex items-center gap-1.5">
                    <Moon size={14} strokeWidth={1.75} aria-hidden="true" />
                    <span data-sentry-unmask="">{m.appearance_themeDark()}</span>
                  </span>
                ),
              },
            ]}
          />
        </SettingsRow>

        <SettingsRow label={<span data-sentry-unmask="">{m.appearance_languageLabel()}</span>} stack="sm">
          <Select
            value={locale}
            onChange={(event) => setLocale(normalizeLocale(event.target.value))}
            wrapperClassName="sm:w-48"
            options={SUPPORTED_LOCALES.map((item) => ({ value: item.code, label: item.label }))}
          />
        </SettingsRow>
      </SettingsSection>
    </div>
  );
}
