import { AgentIcon } from '@memohai/icon/ui'
import { externalAgentIconKey } from '@/modules/bots/settings/agents/agent-helpers'
import { ProviderIcon } from '@/shared/icons/ProviderIcon'
import type { BotAgentEntry } from './ExternalAgentControlBar'

/** `null` is the built-in Memoh agent. */
export type AgentIdentity = string | null

export function agentIdentity(agent: BotAgentEntry | null): AgentIdentity {
  return agent ? agent.acpAgentId || agent.runtime : null
}

function agentIconKey(identity: AgentIdentity, color: boolean): string | undefined {
  if (identity === null) return color ? 'memoh-color' : 'memoh'
  return externalAgentIconKey(identity, color)
}

export interface AgentIdentityIconProps {
  readonly identity: AgentIdentity
  readonly size: number
  readonly color?: boolean
  readonly className?: string
}

/** Same marks as 1.0's agent picker; an unknown ACP profile falls back to the generic agent glyph. */
export function AgentIdentityIcon({ identity, size, color = false, className }: AgentIdentityIconProps) {
  const key = agentIconKey(identity, color)
  if (!key) return <AgentIcon size={size} className={className} aria-hidden="true" />
  return <ProviderIcon icon={key} size={size} className={className} />
}

/**
 * Menu rows show the brand color only when chosen or highlighted, as in 1.0.
 * The row must carry `group/agent` for the highlight swap.
 */
export function AgentMenuIcon({ identity, checked }: { readonly identity: AgentIdentity; readonly checked: boolean }) {
  if (checked || agentIconKey(identity, false) === agentIconKey(identity, true)) {
    return <AgentIdentityIcon identity={identity} size={16} color={checked} className={checked ? undefined : 'text-ink-2'} />
  }
  return (
    <>
      <AgentIdentityIcon identity={identity} size={16} className="text-ink-2 group-data-[highlighted]/agent:hidden" />
      <AgentIdentityIcon identity={identity} size={16} color className="hidden group-data-[highlighted]/agent:block" />
    </>
  )
}
