import { describe, expect, it } from 'vitest';
import { isRecoveryCodeComplete, normalizeRecoveryCode } from './recoveryCode';

describe('recoveryCode', () => {
  it('folds full-width characters, drops whitespace and Unicode dashes, and uppercases', () => {
    expect(normalizeRecoveryCode('abcd\u2013efgh\u00a0jklm\t—npqr')).toBe('ABCDEFGHJKLMNPQR');
    expect(normalizeRecoveryCode('ＡＢＣＤ－１２３４')).toBe('ABCD1234');
  });

  it('requires at least 8 non-separator characters to be complete', () => {
    expect(isRecoveryCodeComplete('abc-123')).toBe(false);
    expect(isRecoveryCodeComplete('abcd-1234')).toBe(true);
  });
});
