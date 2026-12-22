export const BOT_ACCENTS = [
  'purple',
  'blue',
  'teal',
  'lime',
  'amber',
  'orange',
  'coral',
  'pink',
  'indigo',
  'sky',
  'brown',
  'slate',
  'neutral',
] as const

export type BotAccent = (typeof BOT_ACCENTS)[number]

/** Legacy Memoh 1.0/1.5 accent IDs mapped to the canonical 12-color palette. */
export const LEGACY_BOT_ACCENT_ALIASES: Readonly<Record<string, BotAccent>> = {
  red: 'coral',
  rose: 'pink',
  green: 'lime',
  cyan: 'sky',
}
