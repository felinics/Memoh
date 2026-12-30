import { Plug } from 'lucide-react'
import type { AppItem } from '@/data'
import { SkillIcon } from './SkillIcon'

interface AppConnectorIconProps {
  readonly app?: Pick<AppItem, 'app_id' | 'registry_id' | 'icon' | 'connectors'>
  readonly type?: string
}

export function AppConnectorIcon({ app, type }: AppConnectorIconProps) {
  // Browsing or reviewing permissions must not contact a connector's website.
  // Only reuse the first-party app artwork for an unambiguous connector match.
  const icon = app?.registry_id === 'memoh'
    && typeof type === 'string'
    && app.app_id === type.replaceAll('_', '-')
    && app.connectors?.length === 1
    && app.connectors[0]?.type === type
    ? app.icon
    : undefined

  return (
    <SkillIcon
      icon={icon}
      fallback={<Plug size={16} strokeWidth={1.65} className="text-ink-3" aria-hidden="true" />}
    />
  )
}
