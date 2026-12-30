import { getMessages, type Messages } from '@/infra/i18n'
import { formatChannelPlatformLabel } from '@/shared/format'
import type { SchemaFieldSpec } from '@/shared/schema-field'

export interface ChannelFieldSpec extends SchemaFieldSpec {
  readonly order?: number
}

export interface ChannelConfigSchema {
  readonly fields?: Readonly<Record<string, ChannelFieldSpec>>
  readonly version?: number
}

export interface ChannelMeta {
  readonly type?: string
  readonly display_name?: string
  readonly configless?: boolean
  readonly owner_only?: boolean
  readonly config_schema?: ChannelConfigSchema
}

export interface ChannelConfig {
  readonly id?: string
  readonly bot_id?: string
  readonly channel_type?: string
  readonly credentials?: Readonly<Record<string, unknown>>
  readonly disabled?: boolean
  readonly external_identity?: string
  readonly routing?: Readonly<Record<string, unknown>>
  readonly self_identity?: Readonly<Record<string, unknown>>
  readonly verified_at?: string
}

export interface BotChannelItem {
  readonly meta: ChannelMeta
  readonly config: ChannelConfig | null
  readonly configured: boolean
}

export interface WebhookTunnelStatus {
  readonly enabled?: boolean
  readonly error?: string
  readonly mode?: string
  readonly public_base_url?: string
  readonly status?: string
}

const PLATFORM_PRIORITY: readonly string[] = [
  'telegram',
  'discord',
  'weixin',
  'qq',
  'feishu',
  'slack',
  'dingtalk',
  'line',
]

const PLATFORM_ORDER = new Map(PLATFORM_PRIORITY.map((type, index) => [type, index]))

export function getChannelPlatformPriority(type?: string | null): number {
  const key = (type ?? '').trim().toLowerCase()
  return PLATFORM_ORDER.get(key) ?? PLATFORM_ORDER.size
}

export function isChannelEnabled(item: BotChannelItem): boolean {
  return !item.config?.disabled
}

export function isChannelHydratingCredentials(item: BotChannelItem, overrideConfig?: ChannelConfig | null): boolean {
  const config = overrideConfig ?? item.config
  return item.configured && config != null && config.credentials === undefined
}

export function mergeAndSortBotChannels(
  catalog: readonly ChannelMeta[] | undefined,
  configs: readonly ChannelConfig[] | undefined,
): BotChannelItem[] {
  if (!catalog) return []
  const configsByType = new Map<string, ChannelConfig>()
  for (const item of configs ?? []) {
    const channelType = item.channel_type?.trim()
    if (channelType) {
      configsByType.set(channelType, item)
    }
  }

  return catalog
    .filter((meta) => !meta.configless)
    .map((meta) => {
      const config = configsByType.get(meta.type ?? '') ?? null
      return {
        meta,
        config,
        configured: config !== null,
      }
    })
    .sort((a, b) => getChannelPlatformPriority(a.meta.type) - getChannelPlatformPriority(b.meta.type))
}

export function sortConfiguredChannels(channels: readonly BotChannelItem[]): BotChannelItem[] {
  return channels
    .filter((item) => item.configured)
    .sort((a, b) => Number(isChannelEnabled(b)) - Number(isChannelEnabled(a)))
}

export function resolveChannelDisplayName(
  channelType?: string | null,
  serverDisplayName?: string | null,
  m: Messages = getMessages(),
): string {
  return formatChannelPlatformLabel(channelType, { serverDisplayName, m })
}

export function orderChannelSchemaFields(
  fields: Readonly<Record<string, ChannelFieldSpec>> | undefined,
): Array<[string, ChannelFieldSpec]> {
  const entries = Object.entries(fields ?? {}).filter(
    ([key]) => key !== 'status' && key !== 'disabled',
  )
  entries.sort(([keyA, a], [keyB, b]) => {
    if (a.required && !b.required) return -1
    if (!a.required && b.required) return 1
    const orderA = a.order ?? Number.MAX_SAFE_INTEGER
    const orderB = b.order ?? Number.MAX_SAFE_INTEGER
    return orderA !== orderB ? orderA - orderB : keyA.localeCompare(keyB)
  })
  return entries
}
