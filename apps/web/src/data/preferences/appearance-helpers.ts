export type ComposerSendKey = 'enter' | 'mod-enter'

export const DEFAULT_COMPOSER_SEND_KEY: ComposerSendKey = 'enter'

export const MERMAID_THEMES = ['auto', 'default', 'dark', 'forest', 'neutral'] as const
export type MermaidTheme = (typeof MERMAID_THEMES)[number]
export const DEFAULT_MERMAID_THEME: MermaidTheme = 'auto'

export const DEFAULT_SHIKI_THEME_LIGHT = 'github-light'
export const DEFAULT_SHIKI_THEME_DARK = 'github-dark'

export const DEFAULT_UI_FONT_FAMILY = 'system-ui, sans-serif'
export const DEFAULT_CODE_FONT_FAMILY = 'ui-monospace, monospace'
export const CODE_FONT_CJK_FALLBACK =
  'MiSans, Memoh CJK Fallback, PingFang SC, Hiragino Sans GB, Microsoft YaHei UI, Noto Sans SC'

const CSS_GENERIC_FONT_FAMILIES = new Set([
  'serif',
  'sans-serif',
  'monospace',
  'cursive',
  'fantasy',
  'system-ui',
  'ui-serif',
  'ui-sans-serif',
  'ui-monospace',
  'ui-rounded',
  'emoji',
  'math',
  'fangsong',
])

const MAX_FONT_FAMILY_INPUT_LENGTH = 256
const INIT_DIRECTIVE_PREFIX = /^\s*%%\{/

export function isComposerSendKey(value: unknown): value is ComposerSendKey {
  return value === 'enter' || value === 'mod-enter'
}

export function isMermaidTheme(value: unknown): value is MermaidTheme {
  return typeof value === 'string' && (MERMAID_THEMES as readonly string[]).includes(value)
}

export function resolveMermaidIsDark(theme: MermaidTheme, fallbackIsDark: boolean): boolean {
  if (theme === 'auto') return fallbackIsDark
  return theme === 'dark'
}

export function applyMermaidThemeToSource(source: string, theme: MermaidTheme): string {
  if (theme === 'auto') return source
  if (INIT_DIRECTIVE_PREFIX.test(source)) return source
  return `%%{init: {"theme":"${theme}"}}%%\n${source}`
}

function truncateFontFamilyInput(value: string): string {
  let truncated = value.slice(0, MAX_FONT_FAMILY_INPUT_LENGTH)
  const lastCode = truncated.charCodeAt(truncated.length - 1)
  if (lastCode >= 0xd800 && lastCode <= 0xdbff) {
    truncated = truncated.slice(0, -1)
  }
  return truncated
}

export function normalizeFontFamilyInput(value: unknown): string {
  if (typeof value !== 'string') return ''
  return truncateFontFamilyInput(value).trim()
}

function splitFontFamilyList(value: string): string[] {
  const families: string[] = []
  let current = ''
  let quote: '"' | '\'' | null = null
  let escaped = false

  for (const char of value) {
    if (escaped) {
      current += char
      escaped = false
      continue
    }
    if (char === '\\') {
      current += char
      escaped = true
      continue
    }
    if ((char === '"' || char === '\'') && !quote) {
      quote = char
      current += char
      continue
    }
    if (char === quote) {
      quote = null
      current += char
      continue
    }
    if ((char === ',' || char === ';') && !quote) {
      const family = current.trim()
      if (family) families.push(family)
      current = ''
      continue
    }
    current += char
  }

  const family = current.trim()
  if (family) families.push(family)
  return families
}

function stripMatchingQuotes(value: string): string {
  if (value.length < 2) return value
  const first = value.at(0)
  const last = value.at(-1)
  return first === last && (first === '"' || first === '\'') ? value.slice(1, -1) : value
}

// Pass the ordered family names to native text renderers without requiring a
// second CSS font-list parser on each platform.
export function fontFamilyNames(value: string): string[] {
  return splitFontFamilyList(value).map(stripMatchingQuotes)
}

function escapeCssString(value: string): string {
  return value
    .replace(/\\/g, '\\\\')
    .replace(/"/g, '\\"')
    .replace(/\n/g, '\\a ')
    .replace(/\r/g, '\\d ')
    .replace(/\f/g, '\\c ')
    .replace(/</g, '\\3c ')
}

function serializeFontFamily(value: string, fallback: string): string {
  const unquoted = stripMatchingQuotes(value.trim())
  if (!unquoted) return fallback
  const normalized = unquoted.toLowerCase()
  if (CSS_GENERIC_FONT_FAMILIES.has(normalized)) return normalized
  return `"${escapeCssString(unquoted)}"`
}

export function cssFontFamilyValue(value: unknown, fallback: string): string {
  const raw = normalizeFontFamilyInput(value)
  if (!raw) return fallback
  const families = splitFontFamilyList(raw).map((family) => serializeFontFamily(family, fallback))
  if (families.length === 0) return fallback
  const last = families.at(-1)?.toLowerCase() ?? ''
  if (!CSS_GENERIC_FONT_FAMILIES.has(last)) {
    families.push(fallback)
  }
  return families.join(', ')
}

export function cssCodeFontFamilyValue(value: unknown): string {
  const baseFamilies = splitFontFamilyList(cssFontFamilyValue(value, DEFAULT_CODE_FONT_FAMILY))
  if (baseFamilies.length > 0 && baseFamilies.at(-1)!.toLowerCase() === 'monospace') {
    baseFamilies.pop()
  }
  const head = baseFamilies.map((family) => serializeFontFamily(family, DEFAULT_CODE_FONT_FAMILY))
  const cjk = splitFontFamilyList(CODE_FONT_CJK_FALLBACK).map((family) =>
    serializeFontFamily(family, 'monospace'),
  )
  return [...head, ...cjk, 'monospace'].join(', ')
}

export function applyFontFamilyVariables(options: {
  uiFontFamily?: string
  codeFontFamily?: string
}): void {
  if (typeof document === 'undefined') return
  const uiFamily = normalizeFontFamilyInput(options.uiFontFamily)
  const codeFamily = normalizeFontFamilyInput(options.codeFontFamily)
  const style = document.documentElement.style

  if (uiFamily) {
    const declaration = cssFontFamilyValue(uiFamily, DEFAULT_UI_FONT_FAMILY)
    style.setProperty('--ui-font-sans', declaration)
    style.setProperty('--memoh-ui-font-family', declaration)
    style.setProperty('--font-sans', declaration)
    style.setProperty('--chat-user-text-font', declaration)
  } else {
    style.removeProperty('--ui-font-sans')
    style.removeProperty('--memoh-ui-font-family')
    style.removeProperty('--font-sans')
    style.removeProperty('--chat-user-text-font')
  }

  if (codeFamily) {
    const declaration = cssCodeFontFamilyValue(codeFamily)
    style.setProperty('--ui-font-mono', declaration)
    style.setProperty('--memoh-code-font-family', declaration)
    style.setProperty('--font-mono', declaration)
  } else {
    style.removeProperty('--ui-font-mono')
    style.removeProperty('--memoh-code-font-family')
    style.removeProperty('--font-mono')
  }
}
