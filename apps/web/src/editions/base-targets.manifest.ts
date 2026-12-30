import type { TargetDomainEntry } from '@memohai/core/targets'

const botSettings = {
  hostRoute: '/@{$handle}',
  params: ['handle', 'bot'],
  gate: 'bot',
  kind: 'navigate',
  safety: 'readonly',
} as const

export const baseTargetDomains: readonly TargetDomainEntry[] = [
  {
    prefix: 'chat',
    hostRoute: '/@{$handle}',
    params: ['handle', 'session'],
    gate: 'bot',
    kind: 'focus',
    safety: 'readonly',
    description: 'Active conversation view',
  },
  {
    prefix: 'workspace',
    hostRoute: '/@{$handle}',
    params: ['handle'],
    gate: 'bot',
    kind: 'navigate',
    safety: 'readonly',
    description: 'Bot workspace surface',
  },
  {
    prefix: 'bot',
    ...botSettings,
    description: 'Bot settings root',
  },
  {
    prefix: 'bot.model',
    ...botSettings,
    description: 'Bot model and web provider settings',
  },
  {
    prefix: 'bot.agents',
    ...botSettings,
    description: 'Bot agent bindings and credentials',
  },
  {
    prefix: 'bot.skills',
    ...botSettings,
    description: 'Bot workspace skills',
  },
  {
    prefix: 'bot.channels',
    ...botSettings,
    description: 'Bot channel bindings',
  },
  {
    prefix: 'bot.access',
    ...botSettings,
    description: 'Bot access control and workspace member permissions',
  },
  {
    prefix: 'bot.mcp',
    ...botSettings,
    description: 'Bot MCP server integrations',
  },
  {
    prefix: 'bot.apps',
    ...botSettings,
    description: 'Bot installed applications and connectors',
  },
  {
    prefix: 'bot.memory',
    ...botSettings,
    description: 'Bot memory graph, search, compaction, and configuration',
  },
  {
    prefix: 'bot.schedules',
    ...botSettings,
    description: 'Bot schedules and lifecycle hooks',
  },
  {
    prefix: 'bot.container',
    ...botSettings,
    description: 'Bot container runtime, snapshots, remote computers, and workdirs',
  },
  {
    prefix: 'bot.advanced',
    ...botSettings,
    description: 'Bot profile, tool approval, compaction logs, desktop, backups, and deletion',
  },
  {
    prefix: 'settings',
    hostHash: '#settings',
    gate: 'auth',
    kind: 'open',
    safety: 'readonly',
    description: 'Global settings overlay',
  },
  {
    prefix: 'settings.general',
    hostHash: '#settings/general',
    gate: 'auth',
    kind: 'focus',
    safety: 'readonly',
    description: 'General preferences',
  },
  {
    prefix: 'settings.account',
    hostHash: '#settings/account',
    gate: 'auth',
    kind: 'navigate',
    safety: 'readonly',
    description: 'Account profile, connected accounts, security, and sessions',
  },
  {
    prefix: 'settings.about',
    hostHash: '#settings/about',
    gate: 'auth',
    kind: 'focus',
    safety: 'readonly',
    description: 'About Memoh, version info, desktop updates, and server connection',
  },
  {
    prefix: 'auth.login',
    hostRoute: '/login',
    gate: 'public',
    kind: 'navigate',
    safety: 'readonly',
    description: 'Sign in screen',
  },
  {
    prefix: 'onboarding',
    hostRoute: '/onboarding',
    gate: 'auth',
    kind: 'navigate',
    safety: 'readonly',
    description: 'Workspace onboarding wizard',
  },
]

export const baseTargetMoved: Readonly<Record<string, string>> = {
  'settings.memory': 'workspace.memory',
  'workspace.memory': 'bot.memory',
  'bot.general': 'bot.advanced',
  'bot.overview-model': 'bot.model.chat-model',
  'bot.overview-channels': 'bot.channels',
  'bot.model.prompt': 'bot.advanced.prompt',
  'bot.acp': 'bot.agents',
  'bot.hooks': 'bot.schedules',
}
