import { SUPPORTED_LOCALES, normalizeLocale, useI18n } from '#shared/i18n';
import { useThemeMode, type ThemeMode } from '#shared/theme/colorMode';
import { SegmentedTabs, Select, SettingsRow, SettingsSection } from '#shared/ui';

export function AppearanceSection() {
  const { m, locale, setLocale } = useI18n();
  const { mode, setMode } = useThemeMode();

  return (
    <div className="flex flex-col gap-6">
      <SettingsSection title={m.appearance.themeSection}>
        <SettingsRow label={m.appearance.themeLabel} stack="sm">
          <SegmentedTabs<ThemeMode>
            value={mode}
            onValueChange={setMode}
            items={[
              { value: 'system', label: m.appearance.themeSystem },
              { value: 'light', label: m.appearance.themeLight },
              { value: 'dark', label: m.appearance.themeDark },
            ]}
          />
        </SettingsRow>
      </SettingsSection>

      <SettingsSection title={m.appearance.languageSection}>
        <SettingsRow label={m.appearance.languageLabel} stack="sm">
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
