import { getBrowserHost } from '@/infra/browser-host'
import { safeLocalGet, safeLocalRemove, safeLocalSet } from '@/infra/tab-storage'

const key = 'token'
const serverKey = 'memoh:token-server'

export function usesTokenAuth() {
  return getBrowserHost().edition === 'oss'
}

function serverScope() {
  return getBrowserHost().serverConnection?.storageScope
}

export function readToken(): string {
  if (!usesTokenAuth()) return ''
  const server = serverScope()
  if (server && server !== safeLocalGet(serverKey)) return ''
  return safeLocalGet(key)?.trim() ?? ''
}

export function saveToken(value: unknown) {
  if (!usesTokenAuth()) return
  if (typeof value !== 'string' || !value.trim()) throw new Error('Missing access token')
  const server = serverScope()
  if (server) {
    safeLocalRemove(key)
    safeLocalSet(serverKey, server)
    if (server !== safeLocalGet(serverKey)) throw new Error('Session storage unavailable')
  }
  safeLocalSet(key, value.trim())
  if (readToken() !== value.trim()) throw new Error('Session storage unavailable')
}

export function clearToken() {
  if (!usesTokenAuth()) return
  safeLocalRemove(key)
  safeLocalRemove(serverKey)
}

export function observeTokenChanges() {
  if (!usesTokenAuth()) return () => {}
  function onStorage(event: StorageEvent) {
    if (event.storageArea === window.localStorage && (event.key === key || event.key === null)) {
      window.location.reload()
    }
  }
  window.addEventListener('storage', onStorage)
  return () => window.removeEventListener('storage', onStorage)
}
