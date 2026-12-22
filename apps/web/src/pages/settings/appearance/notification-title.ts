import { getBrowserHost } from '@/infra/browser-host'
import type { Messages } from '@/infra/i18n'

export function notificationTitle(m: Messages) {
  const host = getBrowserHost()
  if (host.kind !== 'browser') return m.notifications_settingsTitle()
  return m.notifications_browserSettingsTitle()
}
