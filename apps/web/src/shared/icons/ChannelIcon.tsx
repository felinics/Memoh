import {
  Dingtalk,
  Discord,
  Feishu,
  Line,
  Matrix,
  MemohColor,
  Misskey,
  Qq,
  Slack,
  Wechat,
  Wechatoa,
  Wecom,
  X,
} from '@memohai/icon'
import { cn } from '@memohai/ui'
import type { CSSProperties } from 'react'
import { editionRuntime } from '@/infra/edition-runtime'
import type { BrandIconComponent } from './provider-icon-map'

const CHANNEL_ICON_MAP: Readonly<Record<string, BrandIconComponent>> = {
  qq: Qq,
  discord: Discord,
  slack: Slack,
  feishu: Feishu,
  lark: Feishu,
  wechat: Wechat,
  weixin: Wechat,
  wechatoa: Wechatoa,
  wechat_oa: Wechatoa,
  wecom: Wecom,
  matrix: Matrix,
  misskey: Misskey,
  dingtalk: Dingtalk,
  line: Line,
  x: X,
  twitter: X,
  web: MemohColor,
}

const EXPLICIT_CHANNEL_FALLBACKS: Readonly<Record<string, string>> = {
  cli: 'CLI',
  local: 'LC',
  web: 'Web',
}

export function channelIconFallbackText(channel: string): string {
  const normalized = channel.trim().toLowerCase()
  if (!normalized) return ''

  const explicit = EXPLICIT_CHANNEL_FALLBACKS[normalized]
  if (explicit) return explicit

  const parts = normalized.match(/[a-z0-9]+/gi) ?? []
  if (parts.length > 1) {
    return parts
      .slice(0, 2)
      .map((part) => part[0]?.toUpperCase() ?? '')
      .join('')
  }

  return normalized.replace(/[^a-z0-9]/gi, '').slice(0, 2).toUpperCase()
}

export interface ChannelIconProps {
  readonly channel: string
  readonly size?: string | number
  readonly className?: string
  readonly style?: CSSProperties
}

export function ChannelIcon({
  channel,
  size = '1em',
  className,
  style,
}: ChannelIconProps) {
  const normalized = channel.trim().toLowerCase()
  const icons = editionRuntime.channelIcons
  const IconComponent = icons && Object.hasOwn(icons, normalized)
    ? icons[normalized]
    : Object.hasOwn(CHANNEL_ICON_MAP, normalized) ? CHANNEL_ICON_MAP[normalized] : undefined
  const normalizedSize = typeof size === 'number' ? `${size}px` : size

  if (IconComponent) {
    return (
      <IconComponent
        size={size}
        aria-hidden="true"
        className={cn('shrink-0', className)}
        style={{ overflow: 'visible', ...style }}
      />
    )
  }

  return (
    <span
      aria-hidden="true"
      className={cn('inline-flex shrink-0 items-center justify-center leading-none font-medium', className)}
      style={{ fontSize: normalizedSize, ...style }}
    >
      {channelIconFallbackText(channel)}
    </span>
  )
}
