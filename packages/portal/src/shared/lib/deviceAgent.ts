export type DeviceKind = 'mobile' | 'tablet' | 'desktop' | 'unknown';

export interface ParsedDeviceAgent {
  readonly browser: string | null;
  readonly os: string | null;
  readonly deviceKind: DeviceKind;
  readonly label: string;
}

function detectBrowser(raw: string): string | null {
  if (/\b(?:Edg(?:A|iOS)?|Edge)\/|\bMicrosoft Edge\b/i.test(raw)) {
    return 'Edge';
  }
  if (/\b(?:OPR|OPiOS|Opera)\/|\bOpera\b/i.test(raw)) {
    return 'Opera';
  }
  if (/\bArc\//i.test(raw)) {
    return 'Arc';
  }
  if (/\bBrave\b/i.test(raw)) {
    return 'Brave';
  }
  if (/\b(?:Firefox|FxiOS)\/|\bFirefox\b/i.test(raw)) {
    return 'Firefox';
  }
  if (/\b(?:Chrome|CriOS|Chromium)\/|\bChrome\b/i.test(raw)) {
    return 'Chrome';
  }
  if (/\bSafari\/|\bSafari\b/i.test(raw)) {
    return 'Safari';
  }
  return null;
}

function detectPlatform(raw: string): { readonly os: string | null; readonly deviceKind: DeviceKind } {
  if (/\biPad\b/i.test(raw)) {
    return { os: 'iOS', deviceKind: 'tablet' };
  }
  if (/\b(?:iPhone|iPod)\b|\b(?:iPhone OS|CPU OS|iOS)\b/i.test(raw)) {
    return { os: 'iOS', deviceKind: 'mobile' };
  }
  if (/\bAndroid\b/i.test(raw)) {
    return { os: 'Android', deviceKind: /\bMobile\b/i.test(raw) ? 'mobile' : 'tablet' };
  }
  if (/\b(?:CrOS|ChromeOS|Chrome OS)\b/i.test(raw)) {
    return { os: 'ChromeOS', deviceKind: 'desktop' };
  }
  if (/\b(?:Windows|Win64|Win32|WOW64)\b/i.test(raw)) {
    return { os: 'Windows', deviceKind: /\b(?:Windows Phone|Mobile)\b/i.test(raw) ? 'mobile' : 'desktop' };
  }
  if (/\b(?:Macintosh|Mac OS X|macOS|Mac_PowerPC)\b/i.test(raw)) {
    return { os: 'macOS', deviceKind: 'desktop' };
  }
  if (/\b(?:Linux|X11|Ubuntu|Fedora|Debian)\b/i.test(raw)) {
    return { os: 'Linux', deviceKind: 'desktop' };
  }
  if (/\bTablet\b/i.test(raw)) {
    return { os: null, deviceKind: 'tablet' };
  }
  if (/\bMobile\b/i.test(raw)) {
    return { os: null, deviceKind: 'mobile' };
  }
  return { os: null, deviceKind: 'unknown' };
}

/**
 * Parses a raw session User-Agent summary into structured browser, operating system,
 * coarse device form factor, and a human-readable display label with safe fallback.
 */
export function parseDeviceAgent(userAgentSummary: string | null | undefined, fallbackId?: string): ParsedDeviceAgent {
  const raw = userAgentSummary?.trim() ?? '';
  if (!raw) {
    return {
      browser: null,
      os: null,
      deviceKind: 'unknown',
      label: fallbackId?.trim() ?? '',
    };
  }

  const browser = detectBrowser(raw);
  const { os, deviceKind } = detectPlatform(raw);

  const label = browser && os ? `${browser}, ${os}` : (browser ?? os ?? raw);
  return {
    browser,
    os,
    deviceKind,
    label,
  };
}
