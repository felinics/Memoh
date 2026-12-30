import { createContext, useContext } from 'react'
import { getMessages } from '@/infra/i18n'
import { settings, type NativePanelProps } from '@/shared/settings/native-panel'
import type { MobileProviderListItem } from './MobileProviderList'

export const NativeProviderContext = createContext<NativePanelProps | null>(null)
export function useNativeProvider() {
  return useContext(NativeProviderContext)
}

export function providerGroup(
  section: string, title: string | undefined, items: readonly Omit<MobileProviderListItem, 'leading'>[], description?: string,
) {
  const m = getMessages()
  return {
    ...settings.group(title,
      description ? settings.info(description) : null,
      ...items.map(item => {
        const status = item.enabled === undefined ? undefined : item.enabled ? m.common_enabled() : m.common_disabled()
        const count = item.modelCount ? `${item.modelCount} ${m.models_title()}` : undefined
        return settings.action(`${section}:${item.key}`, item.name, item.onClick, {
          description: item.subtitle, value: [status, count].filter(Boolean).join(', '), tone: 'link',
        })
      }),
      !items.length && settings.info(m.provider_searchNoResults())),
    target: `settings.providers.capabilities.${section}`,
  }
}
