/** Minimum recovery code characters (excluding separators) before submitting, so typos do not burn attempts. */
export const MIN_RECOVERY_CODE_CHARS = 8;

const RECOVERY_CODE_SEPARATORS = /[\s\u2010-\u2015\u2212\uFE58\uFE63\uFF0D-]+/gu;

/**
 * Normalizes a pasted recovery code: folds full-width characters, drops whitespace (including tabs and
 * non-breaking spaces) and ASCII or Unicode dashes, and uppercases the result.
 */
export function normalizeRecoveryCode(raw: string): string {
  return raw.normalize('NFKC').replace(RECOVERY_CODE_SEPARATORS, '').toUpperCase();
}

export function isRecoveryCodeComplete(raw: string): boolean {
  return normalizeRecoveryCode(raw).length >= MIN_RECOVERY_CODE_CHARS;
}
