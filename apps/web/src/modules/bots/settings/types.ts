export type BotSettingsSectionId =
  | 'model'
  | 'channels'
  | 'mcp'
  | 'agents'
  | 'apps'
  | 'skills'
  | 'memory'
  | 'container'
  | 'access'
  | 'schedules'
  | 'advanced'

export const DEFAULT_BOT_SETTINGS_SECTION: BotSettingsSectionId = 'model'

export type BotSettingsPage = BotSettingsSectionId | 'memory.advanced'
export type BotSettingsTab = 'overview' | BotSettingsPage

export type BotSettingsSectionGroup = 'core' | 'extensions' | 'abilities' | 'admin'

export type BotWorkspaceBackend = 'container' | 'remote'

export interface BotSettingsSectionDescriptor {
  readonly id: BotSettingsSectionId
  readonly group: BotSettingsSectionGroup
  readonly containerWorkspaceOnly?: boolean
}

export interface BotSettingsGroupDescriptor {
  readonly id: BotSettingsSectionGroup
  readonly sections: readonly BotSettingsSectionDescriptor[]
}

export const BOT_SETTINGS_SECTIONS: readonly BotSettingsSectionDescriptor[] = [
  { id: 'model', group: 'core' },
  { id: 'channels', group: 'core' },
  { id: 'mcp', group: 'extensions' },
  { id: 'agents', group: 'extensions' },
  { id: 'skills', group: 'extensions' },
  { id: 'apps', group: 'abilities' },
  { id: 'memory', group: 'abilities' },
  { id: 'container', group: 'abilities' },
  { id: 'access', group: 'admin' },
  { id: 'schedules', group: 'admin' },
  { id: 'advanced', group: 'admin' },
]

export const BOT_SETTINGS_GROUPS: readonly BotSettingsGroupDescriptor[] = [
  {
    id: 'core',
    sections: BOT_SETTINGS_SECTIONS.filter((section) => section.group === 'core'),
  },
  {
    id: 'extensions',
    sections: BOT_SETTINGS_SECTIONS.filter((section) => section.group === 'extensions'),
  },
  {
    id: 'abilities',
    sections: BOT_SETTINGS_SECTIONS.filter((section) => section.group === 'abilities'),
  },
  {
    id: 'admin',
    sections: BOT_SETTINGS_SECTIONS.filter((section) => section.group === 'admin'),
  },
]

export function isBotSettingsPage(value: string): value is BotSettingsPage {
  return value === 'memory.advanced' || isBotSettingsSectionId(value)
}

export function isBotSettingsSectionId(value: string): value is BotSettingsSectionId {
  return BOT_SETTINGS_SECTIONS.some((section) => section.id === value)
}

export {
  BOT_PERMISSION_ORDER,
  canManageBotPermissions,
  expandBotPermissions,
  hasBotPermission,
  type BotPermission,
} from '../shared/permissions'

export function resolveBotWorkspaceBackend(
  workspaceBackend?: string | null,
): BotWorkspaceBackend {
  const normalized = (workspaceBackend ?? '').trim().toLowerCase()
  return normalized === 'remote' ? 'remote' : 'container'
}

export function filterBotSettingsSections(options: {
  readonly canManageBot: boolean
  readonly workspaceBackend: BotWorkspaceBackend
}): readonly BotSettingsSectionDescriptor[] {
  if (!options.canManageBot) return []
  return BOT_SETTINGS_SECTIONS.filter((section) => {
    if (section.containerWorkspaceOnly && options.workspaceBackend === 'remote') {
      return false
    }
    return true
  })
}
