import { SegmentedTabs, Select, SettingsRow, SettingsSection } from '@memoh/ui';
import { SUPPORTED_LOCALES, normalizeLocale, useLocale, useMessages } from '#shared/i18n';
import { useThemeMode, type ThemeMode } from '#shared/theme/colorMode';

export function AppearanceSection() {
  const m = useMessages();
  const { locale, setLocale } = useLocale();
  const { mode, setMode } = useThemeMode();

  return (
    <div className="flex flex-col gap-6">
      <SettingsSection title={m.appearance_themeSection()}>
        <SettingsRow label={m.appearance_themeLabel()} stack="sm">
          <SegmentedTabs<ThemeMode>
            value={mode}
            onValueChange={setMode}
            items={[
              { value: 'system', label: m.appearance_themeSystem() },
              { value: 'light', label: m.appearance_themeLight() },
              { value: 'dark', label: m.appearance_themeDark() },
            ]}
          />
        </SettingsRow>
      </SettingsSection>

      <SettingsSection title={m.appearance_languageSection()}>
        <SettingsRow label={m.appearance_languageLabel()} stack="sm">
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
