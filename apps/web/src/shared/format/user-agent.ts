import { getMessages, type Messages } from '@/infra/i18n'

export interface ParsedUserAgent {
  readonly browser: string
  readonly os: string
  readonly label: string
}

function detectBrowser(ua: string, m: Messages): string {
  if (/MemohCloudDesktop|MemohDesktop/i.test(ua)) return m.runtimes_thisComputer_fallbackName()
  if (/\bEdgA\/|\bEdgiOS\/|\bEdg\//i.test(ua)) return 'Edge'
  if (/\bOPR\/|\bOpera\b/i.test(ua)) return 'Opera'
  if (/\bSamsungBrowser\//i.test(ua)) return 'Samsung Internet'
  if (/\bVivaldi\//i.test(ua)) return 'Vivaldi'
  if (/\bBrave\b/i.test(ua)) return 'Brave'
  if (/\bArc\//i.test(ua)) return 'Arc'
  if (/\bFirefox\/|\bFxiOS\//i.test(ua)) return 'Firefox'
  if (/\bChrome\/|\bCriOS\/|\bChromium\//i.test(ua)) return 'Chrome'
  if (/\bSafari\//i.test(ua) && !/\bChrome\/|\bCriOS\/|\bChromium\//i.test(ua)) return 'Safari'
  if (/\bElectron\//i.test(ua)) return m.bots_desktop_desktop()
  if (/\bcurl\//i.test(ua)) return 'curl'
  if (/\bWget\//i.test(ua)) return 'Wget'
  if (/\bHTTPie\//i.test(ua)) return 'HTTPie'
  return ''
}

function detectOs(ua: string): string {
  if (/\biPad\b/i.test(ua)) return 'iPadOS'
  if (/\biPhone\b|\biPod\b/i.test(ua)) return 'iOS'
  if (/\bAndroid\b/i.test(ua)) return 'Android'
  if (/\bCrOS\b/i.test(ua)) return 'ChromeOS'
  if (/\bWindows\b|\bWin64\b|\bWin32\b/i.test(ua)) return 'Windows'
  if (/\bMacintosh\b|\bMac OS X\b|\bMac OS\b|\bDarwin\b/i.test(ua)) return 'macOS'
  if (/\bLinux\b|\bX11\b/i.test(ua)) return 'Linux'
  return ''
}

export function parseUserAgent(
  rawUserAgent: string | null | undefined,
  m: Messages = getMessages(),
): ParsedUserAgent {
  const ua = rawUserAgent?.trim() ?? ''
  if (!ua) {
    return { browser: '', os: '', label: '' }
  }

  const browser = detectBrowser(ua, m)
  const os = detectOs(ua)

  let label = ''
  if (browser && os) {
    label = `${browser}, ${os}`
  } else if (browser) {
    label = browser
  } else if (os) {
    label = os
  } else {
    label = ua.length > 64 ? `${ua.slice(0, 61)}...` : ua
  }

  return { browser, os, label }
}

export function formatUserAgent(
  rawUserAgent: string | null | undefined,
  fallback = '',
  m: Messages = getMessages(),
): string {
  const parsed = parseUserAgent(rawUserAgent, m)
  return parsed.label || fallback
}
