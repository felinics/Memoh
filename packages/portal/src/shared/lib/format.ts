import type { Timestamp } from '@bufbuild/protobuf/wkt';

const MAX_DATE_EPOCH_MS = 8_640_000_000_000_000n;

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
