import { getBrowserHost } from '@/infra/browser-host'
import { safeLocalGet, safeLocalSet } from '@/infra/tab-storage'
import { invalidateAccessSessionCache, resetUnauthorizedNotice } from '../sync/auth-session'

const CHANNEL = 'memoh:v15:browser-session'
type Change = 'login' | 'logout'
let localChannel: BroadcastChannel | null = null

function sharesCookie(): boolean {
  const config = getBrowserHost().getRuntimeConfig()
  return config.hostKind === 'browser' && config.requiresTeamScope
}

function openChannel() {
  try {
    return new BroadcastChannel(CHANNEL)
  } catch {
    return null
  }
}

export function publishBrowserSessionChange(change: Change) {
  if (!sharesCookie()) return
  const channel = localChannel ?? openChannel()
  if (channel) {
    try {
      channel.postMessage(change)
      return
    } catch {
      // Fall back to same-origin storage notification.
    } finally {
      if (channel !== localChannel) channel.close()
    }
  }
  safeLocalSet(CHANNEL, `${change}:${Date.now()}`)
}

export function onBrowserSessionChange(listener: (change: Change) => void) {
  if (!sharesCookie()) return () => {}
  function receive(change: Change) {
    resetUnauthorizedNotice()
    void invalidateAccessSessionCache()
    listener(change)
  }
  const channel = openChannel()
  if (channel) {
    localChannel = channel
    channel.onmessage = ({ data }) => {
      if (data === 'login' || data === 'logout') receive(data)
    }
  }
  function onStorage({ key, newValue }: StorageEvent) {
    if (key !== CHANNEL || !newValue || newValue !== safeLocalGet(CHANNEL)) return
    const [, kind] = /^(login|logout):\d+$/.exec(newValue) ?? []
    if (kind === 'login' || kind === 'logout') receive(kind)
  }
  window.addEventListener('storage', onStorage)
  return () => {
    window.removeEventListener('storage', onStorage)
    channel?.close()
    if (localChannel === channel) localChannel = null
  }
}
