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

// A full navigation can discard React without running component cleanups.
export function onPageHide(handler: () => void): () => void {
  if (typeof window === 'undefined') return () => {}
  window.addEventListener('pagehide', handler)
  return () => window.removeEventListener('pagehide', handler)
}

export interface OpenPopupWindowOptions {
  readonly url?: string
  readonly name?: string
  readonly width?: number
  readonly height?: number
  readonly features?: string
  readonly loadingTitle?: string
  readonly loadingMessage?: string
}

export function openPopupWindow(options: OpenPopupWindowOptions = {}): Window | null {
  if (typeof window === 'undefined') return null
  const width = options.width ?? 600
  const height = options.height ?? 700
  const features = options.features ?? `width=${width},height=${height}`
  const targetUrl = options.url ? parseSafeHttpUrl(options.url) : ''
  const popup = window.open(targetUrl, options.name ?? 'memoh-oauth', features)
  if (!popup) return null

  if (!targetUrl && (options.loadingTitle || options.loadingMessage)) {
    try {
      if (options.loadingTitle) popup.document.title = options.loadingTitle
      popup.document.body.style.cssText = [
        'margin:0',
        'min-height:100vh',
        'display:flex',
        'align-items:center',
        'justify-content:center',
        'font-family:system-ui,sans-serif',
        'color-scheme:light dark',
        'color:CanvasText',
        'background:Canvas',
      ].join(';')
      if (options.loadingMessage) {
        const message = popup.document.createElement('p')
        message.textContent = options.loadingMessage
        popup.document.body.replaceChildren(message)
      }
    } catch {
      // Ignore cross-origin or popup document restrictions.
    }
  }
  return popup
}

export function navigatePopupWindow(popup: Window | null, url: string): boolean {
  const safeUrl = parseSafeHttpUrl(url)
  if (!popup || popup.closed) return false
  popup.location.href = safeUrl
  return true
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

export function clearLocationHash(): void {
  replaceLocationHash('')
}

export function replaceLocationUrl(url: string): void {
  if (typeof window === 'undefined' || !window.history) return
  window.history.replaceState(window.history.state, '', url)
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

export function navigateSameOriginLocation(path: string): void {
  if (typeof window === 'undefined' || !window.location) return
  if (!path.startsWith('/') || path.startsWith('//')) {
    throw new Error('INVALID_SAME_ORIGIN_PATH')
  }
  const target = new URL(path, window.location.origin)
  if (target.origin !== window.location.origin) {
    throw new Error('INVALID_SAME_ORIGIN_PATH')
  }
  window.location.assign(`${target.pathname}${target.search}${target.hash}`)
}

export function downloadBlob(filename: string, blob: Blob): void {
  if (typeof document === 'undefined' || typeof URL === 'undefined') return
  const objectUrl = URL.createObjectURL(blob)
  const link = document.createElement('a')
  link.href = objectUrl
  link.download = filename
  link.rel = 'noopener'
  document.body.appendChild(link)
  link.click()
  link.remove()
  setTimeout(() => {
    URL.revokeObjectURL(objectUrl)
  }, 1_000)
}

export function downloadTextFile(
  filename: string,
  content: string,
  mimeType = 'text/plain;charset=utf-8',
): void {
  downloadBlob(filename, new Blob([content], { type: mimeType }))
}

export interface PrintPageOptions {
  readonly title?: string
  readonly pageStyleCss?: string
}

export function printPage(options: PrintPageOptions = {}): void {
  if (typeof window === 'undefined' || typeof document === 'undefined') return
  const previousTitle = document.title
  let styleElement: HTMLStyleElement | null = null

  if (options.title) {
    document.title = options.title
  }
  if (options.pageStyleCss) {
    styleElement = document.createElement('style')
    styleElement.setAttribute('data-memoh-print-style', 'true')
    styleElement.textContent = options.pageStyleCss
    document.head.appendChild(styleElement)
  }

  let cleanedUp = false
  const cleanup = () => {
    if (cleanedUp) return
    cleanedUp = true
    window.removeEventListener('afterprint', cleanup)
    if (options.title) {
      document.title = previousTitle
    }
    styleElement?.remove()
  }

  window.addEventListener('afterprint', cleanup)
  try {
    window.print()
  } finally {
    setTimeout(cleanup, 1_000)
  }
}
