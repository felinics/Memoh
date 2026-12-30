// Keep writes for one record ordered across tabs where Web Locks are
// available, with a localStorage TTL lease fallback for non-secure contexts.
const pending = new Map<string, Promise<void>>()

const LEASE_PREFIX = 'memoh:v15:lock:'
const LEASE_TTL_MS = 30_000
const LEASE_RENEW_MS = 10_000
const LEASE_POLL_MS = 120

export interface BrowserWriteLockOptions {
  signal?: AbortSignal
}

function abortError(signal?: AbortSignal): unknown {
  return signal?.reason ?? new DOMException('Aborted', 'AbortError')
}

function sleepWithAbort(ms: number, signal?: AbortSignal): Promise<void> {
  if (signal?.aborted) return Promise.reject(abortError(signal))
  return new Promise((resolve, reject) => {
    const onAbort = () => {
      window.clearTimeout(timer)
      reject(abortError(signal))
    }
    const timer = window.setTimeout(() => {
      signal?.removeEventListener('abort', onAbort)
      resolve()
    }, ms)
    signal?.addEventListener('abort', onAbort, { once: true })
  })
}

function getUsableLocalStorage(): Storage | null {
  try {
    if (typeof window === 'undefined' || !window.localStorage) return null
    return window.localStorage
  } catch {
    return null
  }
}

function readLease(storage: Storage, storageKey: string): { owner: string; expiresAt: number } | null {
  try {
    const raw = storage.getItem(storageKey)
    if (!raw) return null
    const parsed = JSON.parse(raw) as { owner?: unknown; expiresAt?: unknown }
    if (typeof parsed?.owner !== 'string' || typeof parsed?.expiresAt !== 'number') return null
    return { owner: parsed.owner, expiresAt: parsed.expiresAt }
  } catch {
    return null
  }
}

function writeLease(storage: Storage, storageKey: string, owner: string): boolean {
  try {
    storage.setItem(storageKey, JSON.stringify({ owner, expiresAt: Date.now() + LEASE_TTL_MS }))
    return readLease(storage, storageKey)?.owner === owner
  } catch {
    return false
  }
}

function releaseLease(storage: Storage, storageKey: string, owner: string): void {
  try {
    if (readLease(storage, storageKey)?.owner === owner) {
      storage.removeItem(storageKey)
    }
  } catch {
    // Ignore storage cleanup errors.
  }
}

async function withLocalStorageLease<T>(
  key: string,
  write: () => Promise<T>,
  signal?: AbortSignal,
): Promise<T> {
  const storage = getUsableLocalStorage()
  if (!storage) return write()

  const storageKey = `${LEASE_PREFIX}${key}`
  const owner = `${Date.now()}-${Math.random().toString(36).slice(2)}`
  let acquired = false

  while (!acquired) {
    if (signal?.aborted) throw abortError(signal)
    const current = readLease(storage, storageKey)
    if (!current || current.expiresAt <= Date.now()) {
      if (writeLease(storage, storageKey, owner)) {
        acquired = true
        break
      }
      // Storage unavailable (private mode or quota full): fall back to in-tab queue.
      return write()
    }
    await sleepWithAbort(LEASE_POLL_MS, signal)
  }

  const renewTimer = window.setInterval(() => {
    writeLease(storage, storageKey, owner)
  }, LEASE_RENEW_MS)

  try {
    return await write()
  } finally {
    window.clearInterval(renewTimer)
    releaseLease(storage, storageKey, owner)
  }
}

export function withBrowserWriteLock<T>(
  key: string,
  write: () => Promise<T>,
  options?: BrowserWriteLockOptions,
): Promise<T> {
  const signal = options?.signal
  if (signal?.aborted) {
    return Promise.reject(abortError(signal))
  }
  if (typeof navigator !== 'undefined' && navigator.locks) {
    return signal
      ? navigator.locks.request(key, { signal }, write)
      : navigator.locks.request(key, write)
  }
  const next = (pending.get(key) ?? Promise.resolve()).then(() => {
    if (signal?.aborted) throw abortError(signal)
    return withLocalStorageLease(key, write, signal)
  })
  const release = () => {
    if (pending.get(key) === tail) pending.delete(key)
  }
  const tail = next.then(release, release)
  pending.set(key, tail)
  return next
}
