import {
  DEFAULT_CODE_FONT_FAMILY,
  DEFAULT_UI_FONT_FAMILY,
  normalizeFontFamilyInput,
  useNotificationSettings,
  useUserPreferences,
} from '@/data'
import { activeEdition } from '@/editions'
import { useMessages } from '@/infra/i18n'
import type { toastApiError } from '@/shared/feedback/toast-error'
import { useLanguageSelection } from '@/shared/i18n/LanguageSelect'
import { useTheme } from '@/shared/theme'
import { notificationTitle } from './notification-title'

export function useAppearance(reportError?: typeof toastApiError) {
  const m = useMessages()
  const language = useLanguageSelection(activeEdition.authProvider.supportsPlatformAccount, reportError)
  const { preference, setPreference } = useTheme()
  const notifications = useNotificationSettings()
  const { uiFontFamily, codeFontFamily, setUiFontFamily, setCodeFontFamily } = useUserPreferences()

  const notificationDescription = !notifications.supported
    ? m.notifications_unsupported()
    : !notifications.desktop && notifications.permission === 'denied'
      ? m.notifications_denied()
      : m.notifications_settingsDescription()

  return {
    language,
    theme: {
      label: m.settings_theme(),
      value: preference,
      options: [
        { value: 'system', label: m.v15_userMenu_themeSystem() },
        { value: 'light', label: m.settings_themeLight() },
        { value: 'dark', label: m.settings_themeDark() },
      ] as const,
      onValueChange: setPreference,
    },
    notifications: {
      label: notificationTitle(m),
      description: notificationDescription,
      checked: notifications.active,
      disabled: !notifications.supported || notifications.pending,
      onCheckedChange: notifications.setEnabled,
    },
    uiFont: {
      label: m.settings_appearance_uiFontFamily(),
      value: uiFontFamily,
      placeholder: DEFAULT_UI_FONT_FAMILY,
      commit: (value: string) => setUiFontFamily(normalizeFontFamilyInput(value)),
    },
    codeFont: {
      label: m.settings_appearance_codeFontFamily(),
      value: codeFontFamily,
      placeholder: DEFAULT_CODE_FONT_FAMILY,
      commit: (value: string) => setCodeFontFamily(normalizeFontFamilyInput(value)),
    },
  }
}
