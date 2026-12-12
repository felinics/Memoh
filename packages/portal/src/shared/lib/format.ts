import type { Timestamp } from '@bufbuild/protobuf/wkt';

const ZERO_DECIMAL_CURRENCIES = new Set(['JPY', 'KRW', 'VND']);
const THREE_DECIMAL_CURRENCIES = new Set(['BHD', 'JOD', 'KWD', 'OMR', 'TND']);
const MAX_DATE_EPOCH_MS = 8_640_000_000_000_000n;

export function currencyExponent(currencyCode: string): number {
  const code = currencyCode.trim().toUpperCase();
  if (ZERO_DECIMAL_CURRENCIES.has(code)) return 0;
  if (THREE_DECIMAL_CURRENCIES.has(code)) return 3;
  return 2;
}

function isStringNumericLiteral(value: string): value is Intl.StringNumericLiteral {
  return /^-?\d+(?:\.\d+)?$/.test(value);
}

/**
 * Formats an ISO 4217 integer minor-unit bigint amount without narrowing through IEEE-754 Number.
 */
export function formatMinorAmount(amountMinor: bigint, currencyCode: string, locale: string): string {
  const code = (currencyCode || 'USD').trim().toUpperCase();
  const exp = currencyExponent(code);
  const negative = amountMinor < 0n;
  const abs = negative ? -amountMinor : amountMinor;
  const divisor = 10n ** BigInt(exp);
  const major = abs / divisor;
  const minor = abs % divisor;
  const decimalStr = exp === 0 ? major.toString() : `${major.toString()}.${minor.toString().padStart(exp, '0')}`;
  const signedLiteral = `${negative ? '-' : ''}${decimalStr}`;

  if (!isStringNumericLiteral(signedLiteral)) {
    return `${signedLiteral} ${code}`;
  }

  try {
    return new Intl.NumberFormat(locale, {
      style: 'currency',
      currency: code,
      minimumFractionDigits: exp,
      maximumFractionDigits: exp,
    }).format(signedLiteral);
  } catch {
    return `${signedLiteral} ${code}`;
  }
}

/**
 * Renders server-computed decimal display strings paired with currency code without client-side nano arithmetic.
 */
export function formatDisplayBalance(displayValue: string | undefined, currencyCode: string): string {
  const value = (displayValue ?? '').trim();
  const code = (currencyCode || 'USD').trim().toUpperCase();
  if (!value) {
    const exp = currencyExponent(code);
    const zero = exp === 0 ? '0' : `0.${'0'.repeat(exp)}`;
    return `${zero} ${code}`;
  }
  return `${value} ${code}`;
}

export function formatCount(count: bigint | undefined): string {
  return (count ?? 0n).toString();
}

export function formatBadgeCount(count: bigint | undefined, cap = 99n): string | null {
  const value = count ?? 0n;
  if (value <= 0n) return null;
  return value > cap ? `${cap.toString()}+` : value.toString();
}

export function timestampToDate(ts: Timestamp | undefined): Date | null {
  if (!ts) return null;
  const millis = ts.seconds * 1000n + BigInt(Math.trunc(ts.nanos / 1_000_000));
  if (millis <= 0n || millis > MAX_DATE_EPOCH_MS) return null;
  return new Date(Number(millis));
}

export function formatDateTime(ts: Timestamp | undefined, locale: string): string {
  const d = timestampToDate(ts);
  if (!d) return '—';
  try {
    return new Intl.DateTimeFormat(locale, {
      year: 'numeric',
      month: 'short',
      day: 'numeric',
      hour: '2-digit',
      minute: '2-digit',
    }).format(d);
  } catch {
    return d.toISOString();
  }
}

export function formatDate(ts: Timestamp | undefined, locale: string): string {
  const d = timestampToDate(ts);
  if (!d) return '—';
  try {
    return new Intl.DateTimeFormat(locale, {
      year: 'numeric',
      month: 'short',
      day: 'numeric',
    }).format(d);
  } catch {
    return d.toISOString().slice(0, 10);
  }
}
