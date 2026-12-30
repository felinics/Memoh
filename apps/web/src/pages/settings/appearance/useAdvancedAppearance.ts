import {
  MERMAID_THEMES,
  cssCodeFontFamilyValue,
  isMermaidTheme,
  resolveMermaidIsDark,
  useUserPreferences,
  type MermaidTheme,
} from '@/data'
import { type Messages, useMessages } from '@/infra/i18n'
import { useTheme } from '@/shared/theme'
import { SHIKI_DARK_THEMES, SHIKI_LIGHT_THEMES } from './shiki-themes'

function mermaidThemeLabel(theme: MermaidTheme, m: Messages): string {
  switch (theme) {
    case 'auto':
      return m.settings_appearance_mermaidThemeAuto()
    case 'default':
      return 'Default'
    case 'dark':
      return 'Dark'
    case 'forest':
      return 'Forest'
    case 'neutral':
      return 'Neutral'
  }
}

export function useAdvancedAppearance() {
  const m = useMessages()
  const { isDark } = useTheme()
  const {
    shikiThemeLight,
    shikiThemeDark,
    mermaidTheme,
    codeFontFamily,
    showExamplesEntry,
    setShikiThemeLight,
    setShikiThemeDark,
    setMermaidTheme,
    setShowExamplesEntry,
  } = useUserPreferences()

  const lightThemeOptions = SHIKI_LIGHT_THEMES.map((item) => ({
    value: item.id,
    label: item.displayName,
    keywords: [item.id],
  }))

  const darkThemeOptions = SHIKI_DARK_THEMES.map((item) => ({
    value: item.id,
    label: item.displayName,
    keywords: [item.id],
  }))

  const mermaidOptions = MERMAID_THEMES.map((theme) => ({
    value: theme,
    label: mermaidThemeLabel(theme, m),
  }))

  const previewFontFamily = cssCodeFontFamilyValue(codeFontFamily)
  const resolvedMermaidTheme =
    mermaidTheme === 'auto'
      ? (resolveMermaidIsDark('auto', isDark) ? 'dark' : 'default')
      : mermaidTheme
  const mermaidPolarityMismatch = (resolvedMermaidTheme === 'dark') !== isDark

  return {
    examples: {
      label: m.settings_appearance_showExamplesEntry(),
      description: m.settings_appearance_showExamplesEntryDescription(),
      checked: showExamplesEntry,
      onCheckedChange: setShowExamplesEntry,
    },
    light: {
      label: m.settings_appearance_shikiThemeLight(),
      value: shikiThemeLight,
      options: lightThemeOptions,
      onValueChange: setShikiThemeLight,
    },
    dark: {
      label: m.settings_appearance_shikiThemeDark(),
      value: shikiThemeDark,
      options: darkThemeOptions,
      onValueChange: setShikiThemeDark,
    },
    mermaid: {
      label: m.settings_appearance_mermaidTheme(),
      value: mermaidTheme,
      options: mermaidOptions,
      onValueChange(next: string) {
        if (isMermaidTheme(next)) setMermaidTheme(next)
      },
    },
    previewFontFamily,
    resolvedMermaidTheme,
    mermaidPolarityMismatch,
  }
}
