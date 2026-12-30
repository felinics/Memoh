import {
  AccessIcon,
  AdjustmentsIcon,
  AgentIcon,
  AppsIcon,
  BotComputerIcon,
  ChannelsIcon,
  McpIcon,
  MemoryIcon,
  ModelIcon,
  ScheduleIcon,
  SkillsIcon,
  type LucideProps,
} from '@memohai/icon/ui'
import { ModalShellTitleAction, useIsMobileViewport } from '@memohai/ui'
import type { ComponentType, ReactNode } from 'react'
import type { BotSettingsSectionId } from './types'

export const sectionIcons: Record<BotSettingsSectionId, ComponentType<LucideProps>> = {
  model: ModelIcon,
  channels: ChannelsIcon,
  mcp: McpIcon,
  agents: AgentIcon,
  apps: AppsIcon,
  skills: SkillsIcon,
  memory: MemoryIcon,
  container: BotComputerIcon,
  access: AccessIcon,
  schedules: ScheduleIcon,
  advanced: AdjustmentsIcon,
}

export function SectionIcon({ id, size = 16 }: { id: BotSettingsSectionId; size?: number }) {
  const Icon = sectionIcons[id]
  return <Icon size={size} strokeWidth={1.75} aria-hidden="true" />
}

export function SectionToolbar({ children }: { readonly children: ReactNode }) {
  const mobile = useIsMobileViewport()
  const actions = <div className="flex shrink-0 items-center gap-0.5">{children}</div>
  if (mobile) return <div className="flex min-w-0 items-center justify-end">{actions}</div>
  return <ModalShellTitleAction>{actions}</ModalShellTitleAction>
}
