// Provider links carry a bearer secret in the fragment. Only an opaque
// reference may travel through return_to, storage, or an OAuth round trip.
// Another document cannot recover this tab's import, even with the reference.
const lifetimeMs = 10 * 60_000
const prefix = '/connect/provider#resume='
let pending: { id: string; payload: string; expires: number; timer: ReturnType<typeof setTimeout> } | undefined

export function clearProviderReturn() {
  if (pending) clearTimeout(pending.timer)
  pending = undefined
}

export function isProviderReturn(value: string) {
  return value.startsWith(prefix) && /^[0-9a-f]{32}$/.test(value.slice(prefix.length))
}

export function isProviderLink(path: string) {
  return path === '/connect/provider' || path === '/providers/connect'
}

export function captureProviderReturn(path: string, hash: string) {
  if (!isProviderLink(path)) return
  const payload = new URLSearchParams(hash.replace(/^#/, '')).get('payload')
  if (!payload) return
  // The access gate and an expired-session redirect can inspect the same link.
  if (!pending || pending.payload !== payload || pending.expires <= Date.now()) {
    clearProviderReturn()
    const id = Array.from(crypto.getRandomValues(new Uint8Array(16)), byte => byte.toString(16).padStart(2, '0')).join('')
    pending = { id, payload, expires: Date.now() + lifetimeMs, timer: setTimeout(clearProviderReturn, lifetimeMs) }
  }
  return prefix + pending.id
}

// Read during render, discard on mount. React can render twice before commit.
export function providerLinkPayload(hash: string | undefined | null): string | null {
  const params = new URLSearchParams((hash ?? '').replace(/^#/, ''))
  if (params.has('payload')) return params.get('payload')
  return pending && params.get('resume') === pending.id && pending.expires > Date.now()
    ? pending.payload
    : null
}
