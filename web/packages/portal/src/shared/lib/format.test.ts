import { create } from '@bufbuild/protobuf';
import { TimestampSchema } from '@bufbuild/protobuf/wkt';
import { describe, expect, it } from 'vitest';
import {
  currencyExponent,
  formatBadgeCount,
  formatCount,
  formatDate,
  formatDateTime,
  formatDisplayBalance,
  formatMinorAmount,
  timestampToDate,
} from './format';

describe('format helpers', () => {
  it('resolves ISO 4217 currency exponents', () => {
    expect(currencyExponent('USD')).toBe(2);
    expect(currencyExponent(' eur ')).toBe(2);
    expect(currencyExponent('JPY')).toBe(0);
    expect(currencyExponent('krw')).toBe(0);
    expect(currencyExponent('KWD')).toBe(3);
  });

  it('formats minor bigint amounts accurately across currency decimals', () => {
    expect(formatMinorAmount(1999n, 'USD', 'en-US')).toContain('19.99');
    expect(formatMinorAmount(-250n, 'USD', 'en-US')).toContain('2.50');
    expect(formatMinorAmount(1500n, 'JPY', 'ja-JP')).toContain('1,500');
    expect(formatMinorAmount(12345n, 'KWD', 'en-US')).toContain('12.345');
  });

  it('preserves full precision for huge bigint minor amounts above Number.MAX_SAFE_INTEGER', () => {
    const hugeMinor = 9_007_199_254_740_993_123n;
    expect(hugeMinor > BigInt(Number.MAX_SAFE_INTEGER)).toBe(true);

    const formatted = formatMinorAmount(hugeMinor, 'USD', 'en-US');
    const digitsOnly = formatted.replaceAll(/[^0-9.]/g, '');
    expect(digitsOnly).toBe('90071992547409931.23');

    const negativeHuge = -9_007_199_254_740_993_987n;
    const formattedNegative = formatMinorAmount(negativeHuge, 'USD', 'en-US');
    expect(formattedNegative).toContain('-');
    expect(formattedNegative.replaceAll(/[^0-9.]/g, '')).toBe('90071992547409939.87');
  });

  it('passes through server display balance strings without client nano math', () => {
    expect(formatDisplayBalance('42.50', 'usd')).toBe('42.50 USD');
    expect(formatDisplayBalance('', 'CNY')).toBe('0.00 CNY');
    expect(formatDisplayBalance(undefined, 'JPY')).toBe('0 JPY');
  });

  it('formats bigint counts and badge counts without narrowing through Number()', () => {
    expect(formatCount(undefined)).toBe('0');
    expect(formatCount(9_007_199_254_740_993_555n)).toBe('9007199254740993555');

    expect(formatBadgeCount(undefined)).toBeNull();
    expect(formatBadgeCount(0n)).toBeNull();
    expect(formatBadgeCount(7n)).toBe('7');
    expect(formatBadgeCount(99n)).toBe('99');
    expect(formatBadgeCount(100n)).toBe('99+');
    expect(formatBadgeCount(9_007_199_254_740_993_555n)).toBe('99+');
  });

  it('converts and formats protobuf timestamps safely', () => {
    expect(timestampToDate(undefined)).toBeNull();
    expect(formatDateTime(undefined, 'en-US')).toBe('—');
    expect(formatDate(undefined, 'en-US')).toBe('—');

    const validTs = create(TimestampSchema, { seconds: 1_700_000_000n, nanos: 500_000_000 });
    const parsed = timestampToDate(validTs);
    expect(parsed).toBeInstanceOf(Date);
    expect(parsed?.getTime()).toBe(1_700_000_000_500);
    expect(formatDate(validTs, 'en-US')).toContain('2023');
    expect(formatDateTime(validTs, 'en-US')).toContain('2023');

    const overflowTs = create(TimestampSchema, { seconds: 99_999_999_999_999n, nanos: 0 });
    expect(timestampToDate(overflowTs)).toBeNull();
  });
});
