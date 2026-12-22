import {
  Avatar3D,
  cn,
  prefersReducedMotion,
  type AvatarController,
  type BotAccent,
} from '@memohai/ui'
import { useState, type Ref } from 'react'
import { useTheme } from '@/shared/theme'
import { readBotAvatarConfig, resolveBotAvatar } from './avatar-config'
import { resolveBotAccent, type BotAccentInput } from './resolve-bot-accent'

export type BotAvatarSize = number

export interface BotAvatarInput extends BotAccentInput {
  readonly avatar_url?: string | null
  readonly avatarUrl?: string | null
}

export interface BotAvatarProps {
  readonly bot?: BotAvatarInput | null
  readonly name?: string | null
  readonly avatarUrl?: string | null
  readonly accent?: BotAccent
  readonly size?: BotAvatarSize
  readonly shape?: 'circle' | 'rounded'
  readonly follow?: boolean
  readonly gazeScope?: 'zone' | 'window'
  readonly clickToPoke?: boolean
  readonly className?: string
  readonly alt?: string
  readonly ref?: Ref<AvatarController>
}

export function BotAvatar({
  bot,
  name,
  avatarUrl,
  accent,
  size = 28,
  shape = 'circle',
  follow = true,
  gazeScope,
  clickToPoke = false,
  className,
  alt,
  ref,
}: BotAvatarProps) {
  const { isDark } = useTheme()
  const [failedUrl, setFailedUrl] = useState<string | null>(null)

  const resolvedUrl = (avatarUrl ?? bot?.avatar_url ?? bot?.avatarUrl ?? '').trim()
  const resolvedName = (name ?? bot?.display_name ?? bot?.name ?? '').trim()
  const resolvedAccent = resolveBotAccent(bot, accent)
  const showImage = Boolean(resolvedUrl) && failedUrl !== resolvedUrl
  const ariaLabel = alt ?? (resolvedName || undefined)

  if (showImage) {
    const roundedRadius = shape === 'rounded' ? Math.max(3, Math.round(size * 0.25)) : undefined
    return (
      <span
        data-bot-accent={resolvedAccent}
        style={{
          width: size,
          height: size,
          ...(roundedRadius !== undefined ? { borderRadius: roundedRadius } : {}),
        }}
        className={cn(
          'relative inline-flex shrink-0 items-center justify-center overflow-hidden bg-avatar-bg select-none',
          shape === 'circle' && 'rounded-full',
          className,
        )}
      >
        <img
          src={resolvedUrl}
          alt={ariaLabel ?? ''}
          loading="lazy"
          decoding="async"
          draggable={false}
          onError={() => setFailedUrl(resolvedUrl)}
          className="h-full w-full object-cover"
        />
      </span>
    )
  }

  const configured = readBotAvatarConfig(bot?.metadata)
  const baseConfig = resolveBotAvatar(bot, resolvedName)
  const resolvedConfig =
    !configured && accent && accent !== 'neutral'
      ? { ...baseConfig, color: accent }
      : baseConfig
  const seedKey = (bot?.id ?? bot?.name ?? bot?.display_name ?? resolvedName ?? 'memoh').trim() || 'memoh'

  return (
    <span
      data-bot-accent={resolvedAccent}
      role={ariaLabel ? 'img' : undefined}
      aria-label={ariaLabel}
      aria-hidden={ariaLabel ? undefined : true}
      style={{ width: size, height: size }}
      className={cn('inline-flex shrink-0 items-center justify-center select-none', className)}
    >
      <Avatar3D
        ref={ref}
        config={resolvedConfig}
        seedKey={seedKey}
        size={size}
        isDark={isDark}
        reducedMotion={prefersReducedMotion()}
        follow={follow}
        gazeScope={gazeScope}
        clickToPoke={clickToPoke}
      />
    </span>
  )
}
