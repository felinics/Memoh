import { describe, expect, it } from 'vitest';
import enUS from './locales/en-US.json';
import jaJP from './locales/ja-JP.json';
import zhCN from './locales/zh-CN.json';

function collectLeafEntries(value: unknown, prefix = '', out = new Map<string, string>()): Map<string, string> {
  if (typeof value === 'string') {
    out.set(prefix, value);
    return out;
  }
  if (value !== null && typeof value === 'object') {
    for (const [key, nested] of Object.entries(value)) {
      const path = prefix ? `${prefix}.${key}` : key;
      collectLeafEntries(nested, path, out);
    }
  }
  return out;
}

describe('Portal core i18n bundles', () => {
  const enEntries = collectLeafEntries(enUS);
  const zhEntries = collectLeafEntries(zhCN);
  const jaEntries = collectLeafEntries(jaJP);

  it('has identical keys and non-empty strings across en-US, zh-CN, and ja-JP', () => {
    const expectedKeys = [...enEntries.keys()].toSorted();
    expect([...zhEntries.keys()].toSorted()).toEqual(expectedKeys);
    expect([...jaEntries.keys()].toSorted()).toEqual(expectedKeys);

    for (const key of expectedKeys) {
      expect(enEntries.get(key)?.trim().length, `en-US ${key}`).toBeGreaterThan(0);
      expect(zhEntries.get(key)?.trim().length, `zh-CN ${key}`).toBeGreaterThan(0);
      expect(jaEntries.get(key)?.trim().length, `ja-JP ${key}`).toBeGreaterThan(0);
    }
  });

  it('provides localized signup and legal document translations in zh-CN and ja-JP', () => {
    expect(zhCN.auth.signupCompleteTitle).not.toBe(enUS.auth.signupCompleteTitle);
    expect(jaJP.auth.signupCompleteTitle).not.toBe(enUS.auth.signupCompleteTitle);
    expect(zhCN.auth.legalDocTypes.terms_of_service).not.toBe(enUS.auth.legalDocTypes.terms_of_service);
    expect(jaJP.auth.legalDocTypes.terms_of_service).not.toBe(enUS.auth.legalDocTypes.terms_of_service);
    expect(zhCN.auth.signupConsentTemplate).toContain('{documents}');
    expect(jaJP.auth.signupConsentTemplate).toContain('{documents}');
    expect(enUS.auth.signupConsentTemplate).toContain('{documents}');
  });
});
