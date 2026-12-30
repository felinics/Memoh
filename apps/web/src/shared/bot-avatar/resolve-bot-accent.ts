import { BOT_ACCENTS, LEGACY_BOT_ACCENT_ALIASES, type BotAccent } from '@memohai/ui'

export type { BotAccent }

const CHROMATIC_BOT_ACCENTS: readonly BotAccent[] = BOT_ACCENTS.filter(
  (accent) => accent !== 'neutral',
)

const VALID_ACCENT_SET = new Set<string>(BOT_ACCENTS)

const NEUTRAL_ALIASES = new Set(['neutral', 'none', 'default', 'gray', 'grey', 'mono'])

export interface BotAccentInput {
  readonly id?: string | null
  readonly name?: string | null
  readonly display_name?: string | null
  readonly accent?: string | null
  readonly color?: string | null
  readonly metadata?: Record<string, unknown> | null
}

function isPlainRecord(value: unknown): value is Record<string, unknown> {
  return Boolean(value && typeof value === 'object' && !Array.isArray(value))
}

function normalizeExplicitAccent(raw: unknown): BotAccent | null {
  if (typeof raw !== 'string') return null
  const normalized = raw.trim().toLowerCase()
  if (!normalized) return null
  if (NEUTRAL_ALIASES.has(normalized)) return 'neutral'
  if (Object.hasOwn(LEGACY_BOT_ACCENT_ALIASES, normalized)) {
    return LEGACY_BOT_ACCENT_ALIASES[normalized] ?? null
  }
  if (VALID_ACCENT_SET.has(normalized)) return normalized as BotAccent
  return null
}

function hashString(input: string): number {
  let hash = 0x811c9dc5
  for (let i = 0; i < input.length; i += 1) {
    hash ^= input.charCodeAt(i)
    hash = Math.imul(hash, 0x01000193)
  }
  return hash >>> 0
}

function pickChromaticAccent(seed: string): BotAccent {
  if (CHROMATIC_BOT_ACCENTS.length === 0) return 'neutral'
  const index = hashString(seed) % CHROMATIC_BOT_ACCENTS.length
  return CHROMATIC_BOT_ACCENTS[index] ?? 'neutral'
}

/**
 * Deterministically maps a bot config or identifier to a semantic `@memohai/ui`
 * `BotAccent`. Prioritizes explicit accent > `metadata.avatar.color` > legacy color fields >
 * deterministic hash fallback.
 */
export function resolveBotAccent(
  bot: BotAccentInput | string | null | undefined,
  explicitAccent?: string | null,
): BotAccent {
  const direct = normalizeExplicitAccent(explicitAccent)
  if (direct) return direct

  if (!bot) return 'neutral'

  if (typeof bot === 'string') {
    const trimmed = bot.trim()
    if (!trimmed) return 'neutral'
    const explicit = normalizeExplicitAccent(trimmed)
    if (explicit) return explicit
    return pickChromaticAccent(trimmed)
  }

  const avatarRecord = isPlainRecord(bot.metadata?.avatar) ? bot.metadata.avatar : null
  const explicitCandidates: unknown[] = [
    avatarRecord?.color,
    bot.accent,
    bot.color,
    bot.metadata?.accent,
    bot.metadata?.color,
  ]
  for (const candidate of explicitCandidates) {
    const resolved = normalizeExplicitAccent(candidate)
    if (resolved) return resolved
  }

  const seed = (bot.id ?? bot.name ?? bot.display_name ?? '').trim()
  if (!seed) return 'neutral'
  return pickChromaticAccent(seed)
}
