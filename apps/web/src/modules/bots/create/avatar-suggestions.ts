import { AVATAR_EYES, AVATAR_PALETTES, AVATAR_SHAPES, type BotAvatarConfig } from '@memohai/ui'
import type { BotSummary } from '@/data'
import { resolveBotAvatar } from '@/shared/bot-avatar'

function portrait(shape: BotAvatarConfig['shape'], color: BotAvatarConfig['color'], eyes: BotAvatarConfig['eyes']): BotAvatarConfig {
  return { shape, color, eyes, mouth: 'none', face: 'none', hw: 'none' }
}

export const looks = [
  portrait('memoh', 'purple', 'tilt'),
  portrait('star', 'amber', 'happy'),
  portrait('ghost', 'teal', 'oval'),
  portrait('scallop', 'pink', 'wink'),
  portrait('cloud', 'blue', 'dot'),
  portrait('clover', 'lime', 'shiny'),
]

const silhouettes = AVATAR_SHAPES.flatMap(shape => AVATAR_PALETTES.map(({ id }) => ({ shape, color: id })))

function pick<T>(items: readonly T[]): T {
  return items[Math.floor(Math.random() * items.length)]!
}

export function suggestAvatar(bots: readonly BotSummary[], previous?: BotAvatarConfig): BotAvatarConfig {
  const used = bots.filter(bot => !bot.avatarUrl).map(bot => resolveBotAvatar(bot))
  if (previous) used.push(previous)
  // At sidebar size the silhouette and color are easier to distinguish than the eyes.
  const occupied = new Set(used.map(a => a.shape + ':' + a.color))
  const available = silhouettes.filter(a => !occupied.has(a.shape + ':' + a.color))
  if (available.length) {
    const { shape, color } = pick(available)
    return portrait(shape, color, pick(AVATAR_EYES.slice(0, 6)))
  }
  const taken = new Set(used.filter(a => a.mouth === 'none' && a.face === 'none' && a.hw === 'none')
    .map(a => a.shape + ':' + a.color + ':' + a.eyes))
  const remaining = silhouettes.flatMap(({ shape, color }) => AVATAR_EYES
    .filter(eyes => !taken.has(shape + ':' + color + ':' + eyes))
    .map(eyes => portrait(shape, color, eyes)))
  return pick(remaining.length ? remaining : looks.filter(a => a.shape !== previous?.shape))
}
