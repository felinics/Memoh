/**
 * Per-browser-tab state with an opt-in localStorage cold-start seed, plus
 * quota/privacy-mode safe storage helpers.
 *
 * Mirrors 1.0 `utils/tab-scoped-storage.ts` & `utils/safe-storage.ts`:
 * - `sessionStorage` is physically per-tab and never fires cross-tab `storage`
 *   events, preventing tab A from hijacking tab B's focus/team/layout.
 * - With `{ seed: true }`, a cold tab copies `localStorage[key]` verbatim into
 *   `sessionStorage[key]` once, and subsequent writes mirror the raw value back
 *   to `localStorage[key]` as a best-effort seed for future cold starts.
 */

export interface TabStorageOptions {
  seed?: boolean
}

function isUsableStorage(candidate: unknown): candidate is Storage {
  return (
    typeof candidate === 'object'
    && candidate !== null
    && typeof (candidate as Storage).getItem === 'function'
    && typeof (candidate as Storage).setItem === 'function'
    && typeof (candidate as Storage).removeItem === 'function'
  )
}

function getSessionStorage(): Storage | undefined {
  try {
    if (typeof window !== 'undefined' && isUsableStorage(window.sessionStorage)) {
      return window.sessionStorage
    }
    return typeof sessionStorage !== 'undefined' && isUsableStorage(sessionStorage)
      ? sessionStorage
      : undefined
  } catch {
    return undefined
  }
}

function getLocalStorage(): Storage | undefined {
  try {
    if (typeof window !== 'undefined' && isUsableStorage(window.localStorage)) {
      return window.localStorage
    }
    return typeof localStorage !== 'undefined' && isUsableStorage(localStorage)
      ? localStorage
      : undefined
  } catch {
    return undefined
  }
}

export function safeLocalGet(key: string): string | null {
  try {
    return getLocalStorage()?.getItem(key) ?? null
  } catch {
    return null
  }
}

export function safeLocalSet(key: string, value: string): void {
  try {
    getLocalStorage()?.setItem(key, value)
  } catch {
    // Best effort: ignore quota or private-mode storage errors.
  }
}

export function safeLocalRemove(key: string): void {
  try {
    getLocalStorage()?.removeItem(key)
  } catch {
    // Ignore storage errors.
  }
}

export function clearLocalByPrefix(prefix: string): number {
  const ls = getLocalStorage()
  if (!ls || !prefix) return 0
  let removed = 0
  try {
    const keysToRemove: string[] = []
    for (let i = 0; i < ls.length; i += 1) {
      const k = ls.key(i)
      if (k !== null && k.startsWith(prefix)) {
        keysToRemove.push(k)
      }
    }
    for (const k of keysToRemove) {
      ls.removeItem(k)
      removed += 1
    }
  } catch {
    // Ignore storage errors.
  }
  return removed
}

export function subscribeLocalStorageKey(
  key: string,
  listener: (newValue: string | null) => void,
): () => void {
  if (typeof window === 'undefined' || typeof window.addEventListener !== 'function') {
    return () => {}
  }
  const ls = getLocalStorage()
  const onStorage = (event: StorageEvent) => {
    if (ls && event.storageArea && event.storageArea !== ls) return
    if (event.key !== null && event.key !== key) return
    listener(event.key === null ? safeLocalGet(key) : event.newValue)
  }
  window.addEventListener('storage', onStorage)
  return () => {
    window.removeEventListener('storage', onStorage)
  }
}

export function safeSessionGet(key: string): string | null {
  try {
    return getSessionStorage()?.getItem(key) ?? null
  } catch {
    return null
  }
}

export function safeSessionSet(key: string, value: string): void {
  try {
    getSessionStorage()?.setItem(key, value)
  } catch {
    // Best effort: ignore quota or private-mode storage errors.
  }
}

// Only tab-scoped UI state can fall back to memory. Authentication and reload
// markers need the actual storage result, even when persistence is unavailable.
const volatileTabValues = new Map<string, string>()

export function safeSessionRemove(key: string): void {
  volatileTabValues.delete(key)
  try {
    getSessionStorage()?.removeItem(key)
  } catch {
    // Ignore storage errors.
  }
}

export function readTabScopedRaw(key: string, options: TabStorageOptions = {}): string | null {
  const current = volatileTabValues.get(key) ?? safeSessionGet(key)
  if (current !== null || !options.seed) return current

  const seed = safeLocalGet(key)
  if (seed !== null) writeTabScopedRaw(key, seed)
  return seed
}

export function writeTabScopedRaw(
  key: string,
  value: string | null,
  options: TabStorageOptions = {},
): void {
  if (value === null) {
    safeSessionRemove(key)
    if (options.seed) safeLocalRemove(key)
    return
  }
  safeSessionSet(key, value)
  if (safeSessionGet(key) === value) volatileTabValues.delete(key)
  else volatileTabValues.set(key, value)
  if (options.seed) safeLocalSet(key, value)
}

export function readTabScopedJson<T>(
  key: string,
  fallback: T,
  options: TabStorageOptions = {},
): T {
  const raw = readTabScopedRaw(key, options)
  if (raw === null) return fallback
  try {
    return JSON.parse(raw) as T
  } catch {
    return fallback
  }
}

export function writeTabScopedJson<T>(
  key: string,
  value: T,
  options: TabStorageOptions = {},
): void {
  writeTabScopedRaw(key, JSON.stringify(value), options)
}
