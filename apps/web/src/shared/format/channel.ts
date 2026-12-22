import { getMessages, type Messages } from '@/infra/i18n'

export interface ChannelPlatformLabelOptions {
  readonly serverDisplayName?: string | null
  readonly fallback?: string
  readonly m?: Messages
}

export function formatChannelPlatformLabel(
  channelType?: string | null,
  options: ChannelPlatformLabelOptions = {},
): string {
  const m = options.m ?? getMessages()
  const raw = (channelType ?? '').trim().toLowerCase()
  switch (raw) {
    case 'feishu':
    case 'lark':
      return m.bots_channels_types_feishu()
    case 'telegram':
      return m.bots_channels_types_telegram()
    case 'discord':
      return m.bots_channels_types_discord()
    case 'slack':
      return m.bots_channels_types_slack()
    case 'qq':
      return m.bots_channels_types_qq()
    case 'matrix':
      return m.bots_channels_types_matrix()
    case 'misskey':
      return m.bots_channels_types_misskey()
    case 'weixin':
    case 'wechat':
      return m.bots_channels_types_weixin()
    case 'wechatoa':
    case 'wechat_oa':
      return m.bots_channels_types_wechatoa()
    case 'wecom':
      return m.bots_channels_types_wecom()
    case 'dingtalk':
      return m.bots_channels_types_dingtalk()
    case 'line':
      return m.bots_channels_types_line()
    case 'web':
      return m.bots_channels_types_web()
    case 'cli':
      return m.bots_channels_types_cli()
    case 'local':
      return m.bots_channels_types_local()
    default: {
      const serverName = (options.serverDisplayName ?? '').trim()
      if (serverName) return serverName
      if (options.fallback !== undefined) {
        return (channelType ?? '').trim() || options.fallback
      }
      if (!raw) return ''
      return raw.charAt(0).toUpperCase() + raw.slice(1)
    }
  }
}
