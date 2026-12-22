import { AgentIcon } from '@memohai/icon/ui'
import { ProviderIcon } from '@/shared/icons/ProviderIcon'
import { externalAgentIconKey } from './agent-helpers'

export interface AgentBrandIconProps {
  readonly provider: string
  readonly size?: number
  readonly color?: boolean
  readonly className?: string
}

export function AgentBrandIcon({
  provider,
  size = 18,
  color = true,
  className,
}: AgentBrandIconProps) {
  const iconKey = externalAgentIconKey(provider, color)
  return (
    <ProviderIcon icon={iconKey} size={size} className={className}>
      <AgentIcon size={size} className="text-ink-2" aria-hidden="true" />
    </ProviderIcon>
  )
}
