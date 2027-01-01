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
