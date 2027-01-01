import { parseSafeHttpUrl } from '@memohai/core/host'

export type BrowserNotificationPermission = NotificationPermission | 'unsupported'

export function isNotificationSupported(): boolean {
  if (typeof window === 'undefined' || typeof Notification === 'undefined') return false
  return window.isSecureContext !== false
}

export function getNotificationPermission(): BrowserNotificationPermission {
  if (!isNotificationSupported()) return 'unsupported'
  return Notification.permission
}

export async function requestNotificationPermission(): Promise<BrowserNotificationPermission> {
  if (!isNotificationSupported()) return 'unsupported'
  try {
    return await Notification.requestPermission()
  } catch {
    return getNotificationPermission()
  }
}

export function getLocationOrigin(): string {
  if (typeof window === 'undefined' || !window.location) return ''
  return (window.location.origin || `${window.location.protocol}//${window.location.host}`).replace(/\/+$/, '')
}

export function getLocationHref(): string {
  if (typeof window === 'undefined' || !window.location) return ''
  return window.location.href
}

export function replaceLocationHash(hash: string): void {
  if (typeof window === 'undefined' || !window.location || !window.history) return
  const normalized = hash ? (hash.startsWith('#') ? hash : `#${hash}`) : ''
  const nextUrl = `${window.location.pathname}${window.location.search}${normalized}`
  window.history.replaceState(window.history.state, '', nextUrl)
}

export function redirectWindowLocation(url: string, options: { requireHttps?: boolean } = {}): void {
  const safeUrl = parseSafeHttpUrl(url)
  if (options.requireHttps && new URL(safeUrl).protocol !== 'https:') {
    throw new Error('Redirect URL must use HTTPS')
  }
  if (typeof window !== 'undefined' && window.location) {
    window.location.assign(safeUrl)
  }
}
