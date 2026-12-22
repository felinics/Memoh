import { create } from '@bufbuild/protobuf';
import { TimestampSchema } from '@bufbuild/protobuf/wkt';
import { describe, expect, it } from 'vitest';
import { formatBadgeCount, formatCount, formatDate, formatDateTime, timestampToDate } from './format';

describe('format helpers', () => {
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
