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

// A tab must publish and listen on the same channel instance. A second
// instance would receive this tab's own login and cancel its navigation.
const listeners = new Set<(change: Change) => void>()

function receive(change: Change) {
  resetUnauthorizedNotice()
  void invalidateAccessSessionCache()
  for (const listener of listeners) listener(change)
}

function onStorage({ key, newValue }: StorageEvent) {
  if (key !== CHANNEL || !newValue || newValue !== safeLocalGet(CHANNEL)) return
  const [, kind] = /^(login|logout):\d+$/.exec(newValue) ?? []
  if (kind === 'login' || kind === 'logout') receive(kind)
}

export function onBrowserSessionChange(listener: (change: Change) => void) {
  if (!sharesCookie()) return () => {}
  if (!listeners.size) {
    localChannel = openChannel()
    if (localChannel) {
      localChannel.onmessage = ({ data }) => {
        if (data === 'login' || data === 'logout') receive(data)
      }
    }
    window.addEventListener('storage', onStorage)
  }
  listeners.add(listener)
  return () => {
    listeners.delete(listener)
    if (listeners.size) return
    window.removeEventListener('storage', onStorage)
    localChannel?.close()
    localChannel = null
  }
}
