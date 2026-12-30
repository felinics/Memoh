import { createContext, createElement, useContext, useSyncExternalStore, type ReactNode } from 'react'
import type { m as RawMessages } from '@/paraglide/messages'
import { baseLocale, isLocale, locales, type Locale } from '@/paraglide/runtime'
import { handlePotentialChunkError, isChunkLoadError } from './chunk-recovery'
import { safeLocalGet, safeLocalSet, safeSessionGet, safeSessionRemove, safeSessionSet } from './tab-storage'

export type { Locale }
export type Messages = typeof RawMessages
export const SUPPORTED_LOCALES: readonly Locale[] = locales
export const LANGUAGE_STORAGE_KEY = 'language'
export const LOGIN_LOCALE_OVERRIDE_KEY = 'memoh:v15:login-locale-override'

// Endonyms must never go through i18n dictionaries.
export const LOCALE_OPTIONS: ReadonlyArray<{ value: Locale; label: string }> = [
  { value: 'en', label: 'English' },
  { value: 'zh', label: '简体中文' },
  { value: 'ja', label: '日本語' },
]

type RawMessageFn = (inputs?: Record<string, unknown>) => string
type LocaleMessageModule = Record<string, unknown>

const RESERVED_JS_KEYWORDS = new Set([
  'break', 'case', 'catch', 'class', 'const', 'continue', 'debugger', 'default',
  'delete', 'do', 'else', 'export', 'extends', 'false', 'finally', 'for',
  'function', 'if', 'import', 'in', 'instanceof', 'new', 'null', 'return',
  'super', 'switch', 'this', 'throw', 'true', 'try', 'typeof', 'var', 'void',
  'while', 'with', 'let', 'static', 'yield', 'await', 'enum', 'implements',
  'interface', 'package', 'private', 'protected', 'public', 'then',
])

function toSafeModuleId(id: string): string {
  if (/^[a-z_][a-z0-9_]*$/.test(id) && !RESERVED_JS_KEYWORDS.has(id)) {
    return id
  }
  const result = id.toLowerCase().replace(/[^a-z0-9_]/g, '_')
  if (/^[0-9]/.test(result) || RESERVED_JS_KEYWORDS.has(result)) {
    return `_${result}`
  }
  let numUppercase = 0
  for (let i = 0; i < id.length; i += 1) {
    const code = id.charCodeAt(i)
    if (code >= 65 && code <= 90) numUppercase += 1
  }
  return numUppercase > 0 ? `${result}${numUppercase}` : result
}

function escapeIdentifier(text: string): string {
  return `$${text.replace(/[^a-z0-9_]/g, (ch) => `$${ch.charCodeAt(0).toString(16)}$`)}`
}

function resolveLocaleMessageFn(mod: LocaleMessageModule, key: string): RawMessageFn | undefined {
  const direct = mod[key]
  if (typeof direct === 'function') return direct as RawMessageFn
  const escaped = mod[escapeIdentifier(key)]
  if (typeof escaped === 'function') return escaped as RawMessageFn
  const safeId = mod[toSafeModuleId(key)]
  if (typeof safeId === 'function') return safeId as RawMessageFn
  return undefined
}

function importLocaleModule(locale: Locale): Promise<LocaleMessageModule> {
  switch (locale) {
    case 'zh':
      return import('@/paraglide/messages/zh.js')
    case 'ja':
      return import('@/paraglide/messages/ja.js')
    case 'en':
    default:
      return import('@/paraglide/messages/en.js')
  }
}

const I18N_STATE_KEY = Symbol.for('memoh.web.i18nState')

interface I18nState {
  activeLocale: Locale | null
  loadedLocaleModules: Map<Locale, LocaleMessageModule>
  inflightLocaleLoads: Map<Locale, Promise<LocaleMessageModule>>
  messagesByLocale: Map<Locale, Messages>
  listeners: Set<() => void>
}

function getI18nState(): I18nState {
  const globalScope = globalThis as typeof globalThis & { [I18N_STATE_KEY]?: I18nState }
  return (globalScope[I18N_STATE_KEY] ??= {
    activeLocale: null,
    loadedLocaleModules: new Map<Locale, LocaleMessageModule>(),
    inflightLocaleLoads: new Map<Locale, Promise<LocaleMessageModule>>(),
    messagesByLocale: new Map<Locale, Messages>(),
    listeners: new Set<() => void>(),
  })
}

const i18nState = getI18nState()
const {
  loadedLocaleModules,
  inflightLocaleLoads,
  messagesByLocale,
  listeners,
} = i18nState

export function loadLocaleMessages(locale: Locale): Promise<LocaleMessageModule> {
  const loaded = loadedLocaleModules.get(locale)
  if (loaded) return Promise.resolve(loaded)
  const inflight = inflightLocaleLoads.get(locale)
  if (inflight) return inflight
  const pending = importLocaleModule(locale)
    .then((mod) => {
      loadedLocaleModules.set(locale, mod)
      messagesByLocale.delete(locale)
      return mod
    })
    .finally(() => {
      inflightLocaleLoads.delete(locale)
    })
  inflightLocaleLoads.set(locale, pending)
  return pending
}

export async function preloadLocale(locale: Locale = getActiveLocale()): Promise<void> {
  await loadLocaleMessages(locale)
}

function emitLocaleChange(): void {
  for (const listener of listeners) {
    listener()
  }
}

function subscribeLocale(listener: () => void): () => void {
  listeners.add(listener)
  return () => {
    listeners.delete(listener)
  }
}

export function detectLocale(language?: string): Locale {
  const raw = language ?? (typeof navigator !== 'undefined' ? navigator.language : '')
  const normalized = (raw || '').trim().toLowerCase()
  if (normalized.startsWith('zh')) return 'zh'
  if (normalized.startsWith('ja')) return 'ja'
  return 'en'
}

export function syncDocumentLang(locale: Locale): void {
  if (typeof document !== 'undefined' && document.documentElement) {
    document.documentElement.lang = locale
  }
}

export function normalizeLocaleTag(locale: string | null | undefined): Locale | null {
  if (!locale) return null
  const trimmed = locale.trim()
  if (isLocale(trimmed)) return trimmed
  const lower = trimmed.toLowerCase()
  if (lower.startsWith('zh')) return 'zh'
  if (lower.startsWith('ja')) return 'ja'
  if (lower.startsWith('en')) return 'en'
  return null
}

export function toApiLocale(locale: Locale): string {
  if (locale === 'zh') return 'zh-CN'
  if (locale === 'ja') return 'ja-JP'
  return 'en-US'
}

export function markPreLoginLocaleOverride(locale: Locale): void {
  if (!isLocale(locale)) return
  safeSessionSet(LOGIN_LOCALE_OVERRIDE_KEY, locale)
}

export function peekPreLoginLocaleOverride(): Locale | null {
  const stored = safeSessionGet(LOGIN_LOCALE_OVERRIDE_KEY)
  return isLocale(stored) ? stored : null
}

export function consumePreLoginLocaleOverride(): Locale | null {
  const stored = safeSessionGet(LOGIN_LOCALE_OVERRIDE_KEY)
  safeSessionRemove(LOGIN_LOCALE_OVERRIDE_KEY)
  return isLocale(stored) ? stored : null
}

export function clearPreLoginLocaleOverride(): void {
  safeSessionRemove(LOGIN_LOCALE_OVERRIDE_KEY)
}

export function initLocale(): Locale {
  const stored = safeLocalGet(LANGUAGE_STORAGE_KEY)
  let initial: Locale
  if (isLocale(stored)) {
    initial = stored
  } else {
    initial = detectLocale()
    safeLocalSet(LANGUAGE_STORAGE_KEY, initial)
  }
  i18nState.activeLocale = initial
  syncDocumentLang(initial)
  return initial
}

let localeSwitchToken = 0

function applyActiveLocale(next: Locale): void {
  i18nState.activeLocale = next
  safeLocalSet(LANGUAGE_STORAGE_KEY, next)
  syncDocumentLang(next)
  emitLocaleChange()
}

export async function changeLocale(next: Locale): Promise<boolean> {
  if (!isLocale(next)) return false
  const token = ++localeSwitchToken
  if (loadedLocaleModules.has(next)) {
    applyActiveLocale(next)
    return true
  }
  try {
    await loadLocaleMessages(next)
  } catch (error) {
    if (token === localeSwitchToken && isChunkLoadError(error)) {
      handlePotentialChunkError(error, { showBootFailureOnRepeat: false })
    }
    return false
  }
  if (token !== localeSwitchToken) return false
  applyActiveLocale(next)
  return true
}

export async function syncUserLocale(locale: string | null | undefined): Promise<Locale | null> {
  const normalized = normalizeLocaleTag(locale)
  if (!normalized) return null
  if (normalized !== getActiveLocale()) {
    const applied = await changeLocale(normalized)
    return applied ? normalized : null
  }
  safeLocalSet(LANGUAGE_STORAGE_KEY, normalized)
  syncDocumentLang(normalized)
  return normalized
}

export function getActiveLocale(): Locale {
  if (i18nState.activeLocale) return i18nState.activeLocale
  const stored = safeLocalGet(LANGUAGE_STORAGE_KEY)
  if (isLocale(stored)) {
    i18nState.activeLocale = stored
    return stored
  }
  return baseLocale
}

const emptyFallbackFn = () => ''

const emptyMessagesProxy = new Proxy({} as Messages, {
  get(_target, prop) {
    if (typeof prop === 'symbol' || prop === 'then') return undefined
    return emptyFallbackFn
  },
})

/**
 * Returns a cached per-locale proxy over the dynamically loaded Paraglide locale module so
 * React Compiler tracks `m` as a reactive dependency and re-evaluates all static message calls
 * immediately on language switch.
 */
export function getMessages(locale: Locale = getActiveLocale()): Messages {
  const loaded = loadedLocaleModules.get(locale)
  if (!loaded) {
    if (isLocale(locale) && !inflightLocaleLoads.has(locale)) {
      void loadLocaleMessages(locale).then(
        () => {
          emitLocaleChange()
        },
        () => {},
      )
    }
    const active = i18nState.activeLocale
    if (active && active !== locale && loadedLocaleModules.has(active)) {
      return getMessages(active)
    }
    if (loadedLocaleModules.has('en')) {
      return getMessages('en')
    }
    const firstLoadedLocale = loadedLocaleModules.keys().next().value
    if (firstLoadedLocale) {
      return getMessages(firstLoadedLocale)
    }
    return emptyMessagesProxy
  }
  const cached = messagesByLocale.get(locale)
  if (cached) return cached
  const boundCache = new Map<PropertyKey, unknown>()
  const proxy = new Proxy({} as Messages, {
    get(_target, prop) {
      if (typeof prop === 'symbol' || prop === 'then') return undefined
      if (boundCache.has(prop)) {
        return boundCache.get(prop)
      }
      const fallbackEn = locale !== 'en' ? loadedLocaleModules.get('en') : undefined
      const fn = resolveLocaleMessageFn(loaded, prop)
        ?? (fallbackEn ? resolveLocaleMessageFn(fallbackEn, prop) : undefined)
      if (!fn) {
        return emptyFallbackFn
      }
      const bound = (inputs?: Record<string, unknown>) => fn(inputs ?? {})
      boundCache.set(prop, bound)
      return bound
    },
  })
  messagesByLocale.set(locale, proxy)
  return proxy
}

/**
 * Reactive Paraglide messages hook. Calling `const m = useMessages()` subscribes the component
 * to locale changes AND gives React Compiler a reactive local binding whose identity flips
 * exclusively when the active locale changes.
 */
export function useMessages(): Messages {
  const { locale } = useLocale()
  return getMessages(locale)
}

export function formatNumber(
  value: number,
  options?: Intl.NumberFormatOptions,
  locale: Locale = getActiveLocale(),
): string {
  return new Intl.NumberFormat(locale, options).format(value)
}

export function formatRelativeTime(
  value: number,
  unit: Intl.RelativeTimeFormatUnit,
  options: Intl.RelativeTimeFormatOptions = { numeric: 'auto' },
  locale: Locale = getActiveLocale(),
): string {
  return new Intl.RelativeTimeFormat(locale, options).format(value, unit)
}

export function formatDateTime(
  value: Date | number | string,
  options?: Intl.DateTimeFormatOptions,
  locale: Locale = getActiveLocale(),
): string {
  const date = value instanceof Date ? value : new Date(value)
  if (Number.isNaN(date.getTime())) return ''
  return new Intl.DateTimeFormat(locale, options).format(date)
}

export interface LocaleContextValue {
  locale: Locale
  locales: readonly Locale[]
  options: ReadonlyArray<{ value: Locale; label: string }>
  setLocale: (next: Locale) => Promise<boolean>
}

const LocaleContext = createContext<LocaleContextValue | null>(null)

export function LocaleProvider(props: { children: ReactNode }) {
  const locale = useSyncExternalStore(subscribeLocale, getActiveLocale, getActiveLocale)
  const value: LocaleContextValue = {
    locale,
    locales: SUPPORTED_LOCALES,
    options: LOCALE_OPTIONS,
    setLocale: changeLocale,
  }
  return createElement(LocaleContext.Provider, { value }, props.children)
}

export function useLocale(): LocaleContextValue {
  const ctx = useContext(LocaleContext)
  const fallbackLocale = useSyncExternalStore(subscribeLocale, getActiveLocale, getActiveLocale)
  if (!ctx) {
    return {
      locale: fallbackLocale,
      locales: SUPPORTED_LOCALES,
      options: LOCALE_OPTIONS,
      setLocale: changeLocale,
    }
  }
  return ctx
}
