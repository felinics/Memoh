import { getActiveLocale, getMessages, type Messages } from '@/infra/i18n'

export interface FormatDateOptions {
  readonly fallback?: string
  readonly invalidFallback?: string
  readonly locale?: string
  readonly timeZone?: string
  readonly m?: Messages
}

type DateResolution =
  | { readonly kind: 'missing' }
  | { readonly kind: 'zero' }
  | { readonly kind: 'invalid' }
  | { readonly kind: 'valid'; readonly date: Date }

/**
 * Go serializes zero `time.Time{}` values as year 0001 (e.g. `"0001-01-01T00:00:00Z"`).
 */
export function isGoZeroDate(value: string | Date | null | undefined): boolean {
  if (!value) return false
  const parsed = value instanceof Date ? value : new Date(value)
  if (Number.isNaN(parsed.getTime())) return false
  return parsed.getUTCFullYear() <= 1
}

function resolveDate(value: string | Date | null | undefined): DateResolution {
  if (!value) return { kind: 'missing' }
  const parsed = value instanceof Date ? value : new Date(value)
  if (Number.isNaN(parsed.getTime())) return { kind: 'invalid' }
  if (parsed.getUTCFullYear() <= 1) return { kind: 'zero' }
  return { kind: 'valid', date: parsed }
}

function resolveInvalid(value: string, options: FormatDateOptions): string {
  if (options.invalidFallback !== undefined) return options.invalidFallback
  if (options.fallback !== undefined) return options.fallback
  return value
}

function resolveZeroFallback(options: FormatDateOptions): string {
  return options.fallback !== undefined
    ? options.fallback
    : (options.m ?? getMessages()).common_never()
}

function resolveLocale(options: FormatDateOptions): string {
  return options.locale ?? getActiveLocale()
}

function formatWithOptions(
  date: Date,
  locale: string,
  intlOptions: Intl.DateTimeFormatOptions,
  timeZone?: string,
): string {
  const effectiveOptions = timeZone ? { ...intlOptions, timeZone } : intlOptions
  try {
    return new Intl.DateTimeFormat(locale, effectiveOptions).format(date)
  } catch {
    return new Intl.DateTimeFormat(locale, intlOptions).format(date)
  }
}

export function formatDateTime(
  value: string | Date | null | undefined,
  options: FormatDateOptions = {},
): string {
  const resolved = resolveDate(value)
  if (resolved.kind === 'missing') return options.fallback ?? ''
  if (resolved.kind === 'zero') return resolveZeroFallback(options)
  if (resolved.kind === 'invalid') return resolveInvalid(String(value ?? ''), options)
  const locale = resolveLocale(options)
  if (options.timeZone) {
    return formatWithOptions(
      resolved.date,
      locale,
      { dateStyle: 'medium', timeStyle: 'short' },
      options.timeZone,
    )
  }
  return resolved.date.toLocaleString(locale)
}

export function formatDate(
  value: string | Date | null | undefined,
  options: FormatDateOptions = {},
): string {
  const resolved = resolveDate(value)
  if (resolved.kind === 'missing') return options.fallback ?? ''
  if (resolved.kind === 'zero') return resolveZeroFallback(options)
  if (resolved.kind === 'invalid') return resolveInvalid(String(value ?? ''), options)
  const locale = resolveLocale(options)
  if (options.timeZone) {
    return formatWithOptions(
      resolved.date,
      locale,
      { dateStyle: 'medium' },
      options.timeZone,
    )
  }
  return resolved.date.toLocaleDateString(locale)
}

export function formatDateOrNever(
  value: string | Date | null | undefined,
  options: FormatDateOptions = {},
): string {
  return formatDate(value, { fallback: (options.m ?? getMessages()).common_never(), ...options })
}

export function formatDateTimeOrNever(
  value: string | Date | null | undefined,
  options: FormatDateOptions = {},
): string {
  return formatDateTime(value, { fallback: (options.m ?? getMessages()).common_never(), ...options })
}

export function formatDateTimeSeconds(
  value: string | Date | null | undefined,
  options: FormatDateOptions = {},
): string {
  const resolved = resolveDate(value)
  if (resolved.kind === 'missing') return options.fallback ?? ''
  if (resolved.kind === 'zero') return resolveZeroFallback(options)
  if (resolved.kind === 'invalid') return resolveInvalid(String(value ?? ''), options)
  const parsed = resolved.date

  const year = parsed.getFullYear()
  const month = String(parsed.getMonth() + 1).padStart(2, '0')
  const day = String(parsed.getDate()).padStart(2, '0')
  const hours = String(parsed.getHours()).padStart(2, '0')
  const minutes = String(parsed.getMinutes()).padStart(2, '0')
  const seconds = String(parsed.getSeconds()).padStart(2, '0')
  return `${year}-${month}-${day} ${hours}:${minutes}:${seconds}`
}

export function formatDateTimeShort(
  value: string | Date | null | undefined,
  options: FormatDateOptions & { readonly showSeconds?: boolean } = {},
): string {
  const resolved = resolveDate(value)
  if (resolved.kind === 'missing') return options.fallback ?? ''
  if (resolved.kind === 'zero') return resolveZeroFallback(options)
  if (resolved.kind === 'invalid') return resolveInvalid(String(value ?? ''), options)
  return formatWithOptions(
    resolved.date,
    resolveLocale(options),
    {
      month: 'short',
      day: 'numeric',
      hour: 'numeric',
      minute: '2-digit',
      second: options.showSeconds ? '2-digit' : undefined,
      hour12: true,
    },
    options.timeZone,
  )
}

export function formatClockTime(
  value: string | Date | null | undefined,
  options: FormatDateOptions = {},
): string {
  const resolved = resolveDate(value)
  if (resolved.kind !== 'valid') return options.fallback ?? ''
  return formatWithOptions(resolved.date, resolveLocale(options), { timeStyle: 'short' }, options.timeZone)
}

export function formatCalendarTime(
  value: string | Date | null | undefined,
  options: FormatDateOptions & { readonly hour12?: boolean } = {},
): string {
  const resolved = resolveDate(value)
  if (resolved.kind === 'missing') return options.fallback ?? ''
  if (resolved.kind === 'zero') return resolveZeroFallback(options)
  if (resolved.kind === 'invalid') return resolveInvalid(String(value ?? ''), options)
  const parsed = resolved.date
  const locale = resolveLocale(options)

  const hour12 = options.hour12 ?? true
  const clock: Intl.DateTimeFormatOptions = {
    hour: hour12 ? 'numeric' : '2-digit',
    minute: '2-digit',
    hour12,
  }
  const time = formatWithOptions(parsed, locale, clock, options.timeZone)

  const startOfDay = (d: Date) => new Date(d.getFullYear(), d.getMonth(), d.getDate()).getTime()
  const dayDiff = Math.round((startOfDay(parsed) - startOfDay(new Date())) / 86_400_000)

  if (dayDiff === 0 || dayDiff === -1) {
    const rtf = new Intl.RelativeTimeFormat(locale, { numeric: 'auto' })
    const day = rtf.format(dayDiff, 'day')
    return `${day.charAt(0).toUpperCase()}${day.slice(1)} ${time}`
  }

  const sameYear = parsed.getFullYear() === new Date().getFullYear()
  return formatWithOptions(
    parsed,
    locale,
    {
      year: sameYear ? undefined : 'numeric',
      month: 'short',
      day: 'numeric',
      ...clock,
    },
    options.timeZone,
  )
}

export function formatRelativeTime(
  value: string | Date | null | undefined,
  options: FormatDateOptions = {},
): string {
  const resolved = resolveDate(value)
  if (resolved.kind === 'missing') return options.fallback ?? ''
  if (resolved.kind === 'zero') return resolveZeroFallback(options)
  if (resolved.kind === 'invalid') return resolveInvalid(String(value ?? ''), options)
  const date = resolved.date
  const locale = resolveLocale(options)

  const diffMs = date.getTime() - Date.now()
  const absDiffSec = Math.abs(diffMs) / 1000
  const rtf = new Intl.RelativeTimeFormat(locale, { numeric: 'auto' })

  if (absDiffSec < 60) return rtf.format(Math.round(diffMs / 1000), 'second')
  if (absDiffSec < 3_600) return rtf.format(Math.round(diffMs / 60_000), 'minute')
  if (absDiffSec < 86_400) return rtf.format(Math.round(diffMs / 3_600_000), 'hour')
  if (absDiffSec < 604_800) return rtf.format(Math.round(diffMs / 86_400_000), 'day')

  return formatDate(date, { ...options, locale })
}

export function formatLocalIsoDate(date: Date): string {
  const y = String(date.getFullYear()).padStart(4, '0')
  const mo = String(date.getMonth() + 1).padStart(2, '0')
  const d = String(date.getDate()).padStart(2, '0')
  return `${y}-${mo}-${d}`
}
