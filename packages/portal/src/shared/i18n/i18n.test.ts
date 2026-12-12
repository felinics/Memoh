import { afterEach, describe, expect, it } from 'vitest';
import { getLocale as getParaglideLocale } from '#paraglide/runtime';
import { SUPPORTED_LOCALES, getActiveLocale, getMessages, initLocale, normalizeLocale, setActiveLocale } from './index';

function invokeMessage(catalog: object, key: string, params?: Record<string, string>): string {
  const fn: unknown = Reflect.get(catalog, key);
  if (typeof fn !== 'function') {
    throw new TypeError(`Expected message function for key "${key}"`);
  }
  const result: unknown = Reflect.apply(fn, catalog, params ? [params] : []);
  if (typeof result !== 'string') {
    throw new TypeError(`Expected string output for key "${key}"`);
  }
  return result;
}

describe('Portal core Paraglide v3 i18n', () => {
  afterEach(() => {
    setActiveLocale('en-US');
  });

  it('compiles all flat message functions and renders non-empty values across en-US, zh-CN, and ja-JP', () => {
    const en = getMessages('en-US');
    const zh = getMessages('zh-CN');
    const ja = getMessages('ja-JP');

    const keys = Object.keys(en).toSorted();
    expect(keys).toHaveLength(517);
    expect(Object.keys(zh).toSorted()).toEqual(keys);
    expect(Object.keys(ja).toSorted()).toEqual(keys);

    const sampleParams: Readonly<Record<string, Record<string, string>>> = {
      auth_signupCompleteJoinTeamSubtitle: { team: 'Acme Workspace' },
      auth_signupConsentTemplate: { documents: '__DOCS__' },
      credential_scopesSelectedCount: { count: '2', total: '8' },
      credential_scopeCount: { count: '3' },
      credential_expiresOn: { date: 'Jan 1, 2027' },
      credential_teamScopeLocked: { team: 'Acme' },
      error_referenceIdSuffix: { id: 'req_123' },
      error_refreshFailedPrefix: { message: 'Network error' },
      error_fieldSummary: { field: 'Email', reason: 'Invalid format' },
      error_kind_rate_limited_retry: { seconds: '30' },
      error_violation_invalid_format_expected: { expected: 'RFC 3339' },
      error_violation_invalid_type_expected: { expected: 'string' },
      error_violation_invalid_enum_allowed: { allowed: 'ADMIN, MEMBER' },
      error_violation_min_length_min: { min: '8' },
      error_violation_max_length_max: { max: '120' },
      error_violation_max_length_bytes: { max_bytes: '128' },
      error_violation_out_of_range_bounds: { min: '1', max: '100' },
      error_violation_out_of_range_seconds: { min_seconds: '60', max_seconds: '3600' },
      error_violation_out_of_range_min_seconds: { min_seconds: '60' },
      error_violation_out_of_range_max_seconds: { max_seconds: '3600' },
      error_violation_min_value_min: { min: '1' },
      error_violation_min_value_min_seconds: { min_seconds: '5' },
      error_violation_max_value_max: { max: '200' },
      error_violation_max_value_max_bytes: { max_bytes: '1024' },
      error_violation_max_value_max_seconds: { max_seconds: '600' },
      error_violation_min_items_min: { min: '1' },
      error_violation_max_items_max: { max: '20' },
      error_violation_max_depth_max: { max: '8' },
      error_violation_conflict_target: { target: 'End time' },
      error_violation_must_be_after_target: { target: 'Start time' },
      error_violation_must_be_before_target: { target: 'End time' },
      error_violation_not_allowed_allowed: { allowed: 'live, test' },
      error_violation_not_allowed_supported: { supported: 'en-US, zh-CN' },
      error_violation_mismatch_target: { target: 'Password' },
      error_violation_throttled_window: { window_seconds: '60' },
    };

    for (const key of keys) {
      const params = sampleParams[key];
      const enVal = invokeMessage(en, key, params);
      const zhVal = invokeMessage(zh, key, params);
      const jaVal = invokeMessage(ja, key, params);

      expect(enVal.trim().length, `en-US ${key}`).toBeGreaterThan(0);
      expect(zhVal.trim().length, `zh-CN ${key}`).toBeGreaterThan(0);
      expect(jaVal.trim().length, `ja-JP ${key}`).toBeGreaterThan(0);
    }
  });

  it('interpolates named parameters cleanly across all locales', () => {
    const en = getMessages('en-US');
    const zh = getMessages('zh-CN');
    const ja = getMessages('ja-JP');

    const enJoin = en.auth_signupCompleteJoinTeamSubtitle({ team: 'Acme' });
    const zhJoin = zh.auth_signupCompleteJoinTeamSubtitle({ team: 'Acme' });
    const jaJoin = ja.auth_signupCompleteJoinTeamSubtitle({ team: 'Acme' });

    expect(enJoin).toBe('Review your details to create your account and join Acme.');
    expect(zhJoin).toContain('Acme');
    expect(zhJoin).not.toBe(enJoin);
    expect(/[\u4e00-\u9fff]/.test(zhJoin)).toBe(true);
    expect(jaJoin).toContain('Acme');
    expect(jaJoin).not.toBe(enJoin);
    expect(/[\u3040-\u30ff]/.test(jaJoin)).toBe(true);

    const enConsent = en.auth_signupConsentTemplate({ documents: '__DOCS__' });
    const zhConsent = zh.auth_signupConsentTemplate({ documents: '__DOCS__' });
    const jaConsent = ja.auth_signupConsentTemplate({ documents: '__DOCS__' });

    expect(enConsent).toBe('I have read and agree to the __DOCS__.');
    expect(zhConsent).toContain('__DOCS__');
    expect(zhConsent).not.toBe(enConsent);
    expect(jaConsent).toContain('__DOCS__');
    expect(jaConsent).not.toBe(enConsent);
  });

  it('provides localized signup and legal document labels in zh-CN and ja-JP', () => {
    const en = getMessages('en-US');
    const zh = getMessages('zh-CN');
    const ja = getMessages('ja-JP');

    expect(zh.auth_signupCompleteTitle()).not.toBe(en.auth_signupCompleteTitle());
    expect(ja.auth_signupCompleteTitle()).not.toBe(en.auth_signupCompleteTitle());
    expect(zh.auth_legalDocTypes_terms_of_service()).not.toBe(en.auth_legalDocTypes_terms_of_service());
    expect(ja.auth_legalDocTypes_terms_of_service()).not.toBe(en.auth_legalDocTypes_terms_of_service());
    expect(zh.auth_legalDocTypes_privacy_policy()).not.toBe(en.auth_legalDocTypes_privacy_policy());
    expect(ja.auth_legalDocTypes_privacy_policy()).not.toBe(en.auth_legalDocTypes_privacy_policy());
  });

  it('switches active locale via Zustand store and preserves cached per-locale proxy identity', () => {
    expect(initLocale()).toBe('en-US');
    expect(getActiveLocale()).toBe('en-US');
    expect(getParaglideLocale()).toBe('en-US');
    expect(getMessages().common_save()).toBe('Save');

    const enProxyFirst = getMessages('en-US');
    const enProxySecond = getMessages('en-US');
    expect(enProxyFirst).toBe(enProxySecond);
    expect(enProxyFirst.common_save).toBe(enProxySecond.common_save);

    setActiveLocale('zh-CN');
    expect(getActiveLocale()).toBe('zh-CN');
    expect(getParaglideLocale()).toBe('zh-CN');
    const zhProxy = getMessages();
    expect(zhProxy).not.toBe(enProxyFirst);
    expect(zhProxy.common_save()).not.toBe('Save');
    expect(enProxyFirst.common_save()).toBe('Save');

    setActiveLocale('ja-JP');
    expect(getActiveLocale()).toBe('ja-JP');
    expect(getParaglideLocale()).toBe('ja-JP');
    const jaProxy = getMessages();
    expect(jaProxy).not.toBe(zhProxy);
    expect(jaProxy.common_cancel()).not.toBe(enProxyFirst.common_cancel());
    expect(enProxyFirst.common_cancel()).toBe('Cancel');
  });

  it('normalizes BCP-47 tags and exposes supported locale descriptors', () => {
    expect(normalizeLocale('zh')).toBe('zh-CN');
    expect(normalizeLocale('zh-Hans-SG')).toBe('zh-CN');
    expect(normalizeLocale('ja')).toBe('ja-JP');
    expect(normalizeLocale('JA-jp')).toBe('ja-JP');
    expect(normalizeLocale('en-GB')).toBe('en-US');
    expect(normalizeLocale('fr-FR')).toBe('en-US');
    expect(normalizeLocale(undefined)).toBe('en-US');
    expect(normalizeLocale(null)).toBe('en-US');

    expect(SUPPORTED_LOCALES.map((item) => item.code)).toEqual(['zh-CN', 'en-US', 'ja-JP']);
    for (const item of SUPPORTED_LOCALES) {
      expect(item.label.trim().length).toBeGreaterThan(0);
      expect(item.shortLabel.trim().length).toBeGreaterThan(0);
    }
  });
});
