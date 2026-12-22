import { appDisplayDescription, appDisplayName } from '@/data'
import type { Messages } from '@/infra/i18n'
import { settings } from '@/shared/settings/native-panel'
import type { AppCardProps, SupermarketAppCardItem } from './AppCard'

export function nativeApps(
  apps: readonly SupermarketAppCardItem[],
  locale: string,
  onOpen: AppCardProps['onOpen'],
  category = '',
) {
  return apps.map(pkg => settings.action(
    JSON.stringify([category, pkg.registry_id, pkg.app_id]),
    appDisplayName(pkg, locale),
    () => onOpen(pkg.registry_id, pkg.app_id),
    { description: appDisplayDescription(pkg, locale), tone: 'link' },
  ))
}

export function nativePagination(
  m: Messages, page: number, size: number, total: number, busy: boolean, change: (next: number) => void,
) {
  return settings.group(`${page} / ${Math.max(page, Math.ceil(total / size))}`,
    page > 1 && settings.action('prev', m.supermarket_previousPage(), () => change(page - 1), { disabled: busy }),
    page * size < total && settings.action('next', m.supermarket_nextPage(), () => change(page + 1), { disabled: busy }))
}
