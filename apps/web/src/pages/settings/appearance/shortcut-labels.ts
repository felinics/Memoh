import type { Messages } from '@/infra/i18n'

export function getCommandLabel(i18nKey: string, m: Messages): string {
  switch (i18nKey) {
    case 'toggleSidebar':
      return m.settings_keyboard_commands_toggleSidebar_label()
    case 'openSettings':
      return m.settings_keyboard_commands_openSettings_label()
    case 'newChatSession':
      return m.settings_keyboard_commands_newChatSession_label()
    case 'focusChatInput':
      return m.settings_keyboard_commands_focusChatInput_label()
    case 'showSessions':
      return m.settings_keyboard_commands_showSessions_label()
    case 'closeMediaLightbox':
      return m.settings_keyboard_commands_closeMediaLightbox_label()
    case 'mediaLightboxPrev':
      return m.settings_keyboard_commands_mediaLightboxPrev_label()
    case 'mediaLightboxNext':
      return m.settings_keyboard_commands_mediaLightboxNext_label()
    default:
      return i18nKey
  }
}

export function shortcutTarget(key: string) {
  return 'settings.general.chat-shortcuts.' + key.replace(/[A-Z]/g, (c) => '-' + c.toLowerCase())
}
