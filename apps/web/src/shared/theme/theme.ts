import { useSyncExternalStore } from 'react'
import {
  safeLocalGet,
  safeLocalSet,
  subscribeLocalStorageKey,
} from '@/infra/tab-storage'

export type ThemePreference = 'system' | 'light' | 'dark'
export type ResolvedTheme = 'light' | 'dark'

export const THEME_STORAGE_KEY = 'theme'

const DARK_MEDIA_QUERY = '(prefers-color-scheme: dark)'

interface NativeThemeWindow extends Window {
  Capacitor?: {
    readonly Plugins?: {
      readonly AppCanvas?: {
        readonly setColor: (options: { readonly color: string }) => Promise<void>
      }
      readonly SystemBars?: {
        readonly setStyle?: (options: { readonly style: 'DARK' | 'LIGHT' }) => Promise<void>
      }
    }
  }
}

export interface ThemeSnapshot {
  readonly preference: ThemePreference
  readonly resolved: ResolvedTheme
}

export interface UseThemeResult extends ThemeSnapshot {
  readonly isDark: boolean
  readonly setPreference: (next: ThemePreference) => void
}

let unsavedPreference: ThemePreference | null = null
const listeners = new Set<() => void>()
let cachedSnapshot: ThemeSnapshot | null = null
let cleanupExternalListeners: (() => void) | null = null

// The page token uses color-mix. Its computed background is serialized as
// color(srgb ...) in current WebViews, or rgb(...) in older engines.
function pageColor(): string {
  const raw = getComputedStyle(document.body).backgroundColor
  const srgb = /^color\(srgb ([.\d]+) ([.\d]+) ([.\d]+)\)$/.exec(raw)
  const channels = srgb ?? /^rgb\((\d+),\s*(\d+),\s*(\d+)\)$/.exec(raw)
  if (!channels) return raw
  const scale = srgb ? 255 : 1
  return '#' + channels.slice(1).map(value => Math.round(Number(value) * scale).toString(16).padStart(2, '0')).join('')
}

async function syncSystemBars(host: NativeThemeWindow, resolved: ResolvedTheme, color: string) {
  const plugins = host.Capacitor?.Plugins
  try {
    await Promise.all([
      plugins?.SystemBars?.setStyle?.({ style: resolved === 'dark' ? 'DARK' : 'LIGHT' }),
      plugins?.AppCanvas?.setColor({ color }),
    ])
  } catch (error) {
    console.warn('Could not update system bars', error)
  }
}

export function isThemePreference(value: unknown): value is ThemePreference {
  return value === 'system' || value === 'light' || value === 'dark'
}

export function getSystemPrefersDark(): boolean {
  if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') {
    return false
  }
  return window.matchMedia(DARK_MEDIA_QUERY).matches
}

export function getThemePreference(): ThemePreference {
  if (unsavedPreference) return unsavedPreference
  const stored = safeLocalGet(THEME_STORAGE_KEY) ?? safeLocalGet('memoh:theme-mode')
  if (stored === 'light' || stored === 'dark' || stored === 'system') {
    return stored
  }
  return 'system'
}

export function resolveTheme(preference: ThemePreference = getThemePreference()): ResolvedTheme {
  if (preference === 'dark') return 'dark'
  if (preference === 'light') return 'light'
  return getSystemPrefersDark() ? 'dark' : 'light'
}

function syncThemeChrome(resolved: ResolvedTheme): void {
  if (typeof document === 'undefined') return
  document.documentElement.classList.toggle('dark', resolved === 'dark')
  if (!document.body) return

  const themeColors = Array.from(document.querySelectorAll<HTMLMetaElement>('meta[name="theme-color"]'))
  if (!themeColors.length) {
    const meta = document.createElement('meta')
    meta.name = 'theme-color'
    document.head.appendChild(meta)
    themeColors.push(meta)
  }
  const color = pageColor()
  for (const meta of themeColors) {
    if (color && meta.content !== color) meta.content = color
  }

  const host = window as NativeThemeWindow
  if (host.Capacitor) void syncSystemBars(host, resolved, color)
}

export function applyThemeToDocument(preference: ThemePreference = getThemePreference()): ResolvedTheme {
  const resolved = resolveTheme(preference)
  syncThemeChrome(resolved)
  return resolved
}

function readSnapshot(): ThemeSnapshot {
  const preference = getThemePreference()
  const resolved = resolveTheme(preference)
  if (
    cachedSnapshot &&
    cachedSnapshot.preference === preference &&
    cachedSnapshot.resolved === resolved
  ) {
    return cachedSnapshot
  }
  cachedSnapshot = { preference, resolved }
  return cachedSnapshot
}

function emitThemeChange(): void {
  const next = readSnapshot()
  // Switching between System and its current color only changes the selected
  // preference. Avoid a forced style read and native bar update in that case.
  if (typeof document !== 'undefined' && document.documentElement.classList.contains('dark') !== (next.resolved === 'dark')) {
    syncThemeChrome(next.resolved)
  }
  for (const listener of listeners) {
    listener()
  }
}

function ensureExternalListeners(): void {
  if (cleanupExternalListeners || typeof window === 'undefined') return

  const unsubscribeStorage = subscribeLocalStorageKey(THEME_STORAGE_KEY, () => {
    unsavedPreference = null
    emitThemeChange()
  })

  const mediaQuery =
    typeof window.matchMedia === 'function' ? window.matchMedia(DARK_MEDIA_QUERY) : null
  const onMediaChange = () => {
    if (getThemePreference() === 'system') {
      emitThemeChange()
    }
  }
  mediaQuery?.addEventListener('change', onMediaChange)

  cleanupExternalListeners = () => {
    unsubscribeStorage()
    mediaQuery?.removeEventListener('change', onMediaChange)
    cleanupExternalListeners = null
  }
}

function subscribeTheme(listener: () => void): () => void {
  ensureExternalListeners()
  listeners.add(listener)
  return () => {
    listeners.delete(listener)
    if (listeners.size === 0 && cleanupExternalListeners) {
      cleanupExternalListeners()
    }
  }
}

const SERVER_SNAPSHOT: ThemeSnapshot = {
  preference: 'system',
  resolved: 'light',
}

function getServerSnapshot(): ThemeSnapshot {
  return SERVER_SNAPSHOT
}

export function initTheme(): ResolvedTheme {
  ensureExternalListeners()
  return applyThemeToDocument(getThemePreference())
}

export function setThemePreference(next: ThemePreference): void {
  if (!isThemePreference(next)) return
  safeLocalSet(THEME_STORAGE_KEY, next)
  // Keep the selection usable in this tab when storage is full or unavailable.
  unsavedPreference = safeLocalGet(THEME_STORAGE_KEY) === next ? null : next
  emitThemeChange()
}

export function useTheme(): UseThemeResult {
  const snapshot = useSyncExternalStore(subscribeTheme, readSnapshot, getServerSnapshot)
  return {
    preference: snapshot.preference,
    resolved: snapshot.resolved,
    isDark: snapshot.resolved === 'dark',
    setPreference: setThemePreference,
  }
}
