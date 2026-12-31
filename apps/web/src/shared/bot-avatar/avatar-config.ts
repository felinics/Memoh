import {
  resolveDeterministicAvatarConfig,
  validateBotAvatarConfig,
  type BotAvatarConfig,
} from '@memohai/ui'
import { resolveBotAccent, type BotAccentInput } from './resolve-bot-accent'

export type { BotAvatarConfig }

function cloneMetadata(
  metadata: Record<string, unknown> | null | undefined,
): Record<string, unknown> {
  if (!metadata || typeof metadata !== 'object' || Array.isArray(metadata)) {
    return {}
  }
  return { ...metadata }
}

export function readBotAvatarConfig(
  metadata: Record<string, unknown> | null | undefined,
): BotAvatarConfig | null {
  if (!metadata || typeof metadata !== 'object' || Array.isArray(metadata)) {
    return null
  }
  return validateBotAvatarConfig(metadata.avatar)
}

export function withBotAvatarMetadata(
  existingMetadata: Record<string, unknown> | null | undefined,
  nextConfig: BotAvatarConfig,
): Record<string, unknown> {
  const base = cloneMetadata(existingMetadata)
  return {
    ...base,
    avatar: {
      shape: nextConfig.shape,
      color: nextConfig.color,
      eyes: nextConfig.eyes,
      mouth: nextConfig.mouth,
      face: nextConfig.face,
      hw: nextConfig.hw,
    },
  }
}

export function withoutBotAvatarMetadata(
  existingMetadata: Record<string, unknown> | null | undefined,
): Record<string, unknown> {
  const base = cloneMetadata(existingMetadata)
  delete base.avatar
  return base
}

export function resolveBotAvatar(
  bot?: BotAccentInput | null,
  name?: string | null,
): BotAvatarConfig {
  const configured = readBotAvatarConfig(bot?.metadata)
  if (configured) return configured

  const resolvedAccent = resolveBotAccent(bot)
  const preferredColor = resolvedAccent === 'neutral' ? undefined : resolvedAccent
  const seed = (bot?.id ?? bot?.name ?? bot?.display_name ?? name ?? '').trim()
  return resolveDeterministicAvatarConfig(seed, preferredColor)
}
