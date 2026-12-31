const FALLBACK_TIMEZONES: readonly string[] = [
  'UTC',
  'Pacific/Honolulu',
  'America/Anchorage',
  'America/Los_Angeles',
  'America/Denver',
  'America/Chicago',
  'America/New_York',
  'America/Toronto',
  'America/Sao_Paulo',
  'Europe/London',
  'Europe/Dublin',
  'Europe/Paris',
  'Europe/Berlin',
  'Europe/Amsterdam',
  'Europe/Madrid',
  'Europe/Rome',
  'Europe/Stockholm',
  'Europe/Warsaw',
  'Europe/Athens',
  'Europe/Istanbul',
  'Europe/Moscow',
  'Africa/Cairo',
  'Africa/Johannesburg',
  'Asia/Dubai',
  'Asia/Karachi',
  'Asia/Kolkata',
  'Asia/Bangkok',
  'Asia/Jakarta',
  'Asia/Singapore',
  'Asia/Hong_Kong',
  'Asia/Taipei',
  'Asia/Shanghai',
  'Asia/Seoul',
  'Asia/Tokyo',
  'Australia/Perth',
  'Australia/Sydney',
  'Australia/Melbourne',
  'Pacific/Auckland',
]

export const EMPTY_TIMEZONE_VALUE = '__empty_timezone__'

function loadSupportedTimezones(): readonly string[] {
  if (typeof Intl !== 'undefined' && typeof Intl.supportedValuesOf === 'function') {
    try {
      const supported = Intl.supportedValuesOf('timeZone')
      if (supported.length > 0) {
        return supported.includes('UTC') ? supported : ['UTC', ...supported]
      }
    } catch {
      // Fallback to curated list below.
    }
  }
  return FALLBACK_TIMEZONES
}

export const TIMEZONES: readonly string[] = loadSupportedTimezones()

const offsetCache = new Map<string, string>()

export function getUtcOffsetLabel(tz: string): string {
  const cached = offsetCache.get(tz)
  if (cached !== undefined) return cached
  let label = ''
  try {
    const parts = new Intl.DateTimeFormat('en-US', {
      timeZone: tz,
      timeZoneName: 'shortOffset',
    }).formatToParts(new Date())
    label = parts.find((part) => part.type === 'timeZoneName')?.value ?? ''
  } catch {
    label = ''
  }
  offsetCache.set(tz, label)
  return label
}

export interface TimezoneOptionItem {
  readonly value: string
  readonly label: string
  readonly offset: string
}

let cachedOptions: readonly TimezoneOptionItem[] | null = null

export function getTimezoneOptions(): readonly TimezoneOptionItem[] {
  if (!cachedOptions) {
    cachedOptions = TIMEZONES.map((tz) => ({
      value: tz,
      label: tz,
      get offset() {
        return getUtcOffsetLabel(tz)
      },
    }))
  }
  return cachedOptions
}

// Warm the Intl offset cache during idle time so first open and offset searches are instant.
if (typeof window !== 'undefined') {
  const scheduleIdle: (cb: () => void) => void =
    typeof window.requestIdleCallback === 'function'
      ? (cb) => {
          window.requestIdleCallback(() => cb())
        }
      : (cb) => {
          setTimeout(cb, 16)
        }

  let cursor = 0
  const warmChunk = () => {
    const end = Math.min(cursor + 40, TIMEZONES.length)
    for (; cursor < end; cursor += 1) {
      const tz = TIMEZONES[cursor]
      if (tz) getUtcOffsetLabel(tz)
    }
    if (cursor < TIMEZONES.length) {
      scheduleIdle(warmChunk)
    }
  }
  scheduleIdle(warmChunk)
}
