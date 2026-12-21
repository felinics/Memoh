import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { getLocale as getParaglideLocale } from '#paraglide/runtime';
import {
  SUPPORTED_LOCALES,
  getActiveLocale,
  getMessages,
  initLocale,
  isPortalLocaleLoaded,
  m,
  normalizeLocale,
  registerPortalLocaleLoader,
  setActiveLocale,
  setPortalLocale,
  type Locale,
  type PortalMessages,
} from './index';

const MESSAGES_DIR = resolve(import.meta.dirname, '../../../messages');
const LOCALES: readonly Locale[] = ['en-US', 'zh-CN', 'ja-JP'];
const VALID_JS_IDENT_RE = /^[A-Za-z_$][A-Za-z0-9_$]*$/;
const UNINTERPOLATED_PLACEHOLDER_RE = /\{[A-Za-z_$][A-Za-z0-9_$]*\}/;
const HAN_SCRIPT_RE = /[\u4e00-\u9fff]/;
const JAPANESE_SCRIPT_RE = /[\u3040-\u30ff\u4e00-\u9fff]/;
const KANA_SCRIPT_RE = /[\u3040-\u30ff]/;

function loadMessageCatalog(locale: Locale): ReadonlyMap<string, string> {
  const filePath = resolve(MESSAGES_DIR, `${locale}.json`);
  const parsed: unknown = JSON.parse(readFileSync(filePath, 'utf8'));
  if (parsed === null || typeof parsed !== 'object' || Array.isArray(parsed)) {
    throw new TypeError(`Expected plain JSON object in ${filePath}`);
  }
  const entries = new Map<string, string>();
  for (const [key, value] of Object.entries(parsed)) {
    if (key === '$schema') continue;
    if (typeof value !== 'string') {
      throw new TypeError(`Expected flat string for key "${key}" in ${filePath}`);
    }
    entries.set(key, value);
  }
  return entries;
}

function extractPlaceholders(value: string): {
  readonly placeholders: readonly string[];
  readonly invalid: readonly string[];
} {
  const placeholders = new Set<string>();
  const invalid: string[] = [];
  let depth = 0;
  let start = -1;

  for (let idx = 0; idx < value.length; idx += 1) {
    const ch = value[idx];
    if (ch === '\\' && idx + 1 < value.length) {
      idx += 1;
      continue;
    }
    if (ch === '{') {
      if (depth === 0) {
        start = idx;
      }
      depth += 1;
    } else if (ch === '}') {
      if (depth === 0) {
        invalid.push('unmatched closing brace "}"');
      } else {
        depth -= 1;
        if (depth === 0 && start >= 0) {
          const inner = value.slice(start + 1, idx);
          if (!VALID_JS_IDENT_RE.test(inner)) {
            invalid.push(`invalid placeholder "{${inner}}"`);
          } else {
            placeholders.add(inner);
          }
          start = -1;
        }
      }
    }
  }

  if (depth !== 0) {
    invalid.push('unclosed opening brace "{"');
  }

  return {
    placeholders: [...placeholders].toSorted((a, b) => (a < b ? -1 : a > b ? 1 : 0)),
    invalid,
  };
}

function synthesizeParams(placeholders: readonly string[]): Record<string, string> | undefined {
  if (placeholders.length === 0) return undefined;
  return Object.fromEntries(placeholders.map((name) => [name, `__${name}__`]));
}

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

const enSource = loadMessageCatalog('en-US');
const zhSource = loadMessageCatalog('zh-CN');
const jaSource = loadMessageCatalog('ja-JP');
const sourceKeys = [...enSource.keys()].toSorted();

describe('Portal core Paraglide v3 i18n', () => {
  afterEach(() => {
    setActiveLocale('en-US');
  });

  it('compiles exact message key sets from messages/en-US.json and renders non-empty values across en-US, zh-CN, and ja-JP', () => {
    const en = getMessages('en-US');
    const zh = getMessages('zh-CN');
    const ja = getMessages('ja-JP');

    expect(sourceKeys.length).toBeGreaterThan(0);
    expect([...zhSource.keys()].toSorted()).toEqual(sourceKeys);
    expect([...jaSource.keys()].toSorted()).toEqual(sourceKeys);

    const enKeys = Object.keys(en).toSorted();
    expect(enKeys.length).toBeGreaterThan(0);
    expect(enKeys).toEqual(sourceKeys);
    expect(Object.keys(zh).toSorted()).toEqual(sourceKeys);
    expect(Object.keys(ja).toSorted()).toEqual(sourceKeys);

    const catalogs: Readonly<Record<Locale, PortalMessages>> = {
      'en-US': en,
      'zh-CN': zh,
      'ja-JP': ja,
    };

    for (const key of sourceKeys) {
      const { placeholders, invalid } = extractPlaceholders(enSource.get(key) ?? '');
      expect(invalid, `en-US ${key} placeholder syntax`).toEqual([]);
      const params = synthesizeParams(placeholders);

      for (const locale of LOCALES) {
        const rendered = invokeMessage(catalogs[locale], key, params);
        expect(rendered.trim().length, `${locale} ${key}`).toBeGreaterThan(0);
        expect(rendered, `${locale} ${key} left uninterpolated placeholder`).not.toMatch(UNINTERPOLATED_PLACEHOLDER_RE);
      }
    }
  });

  it('dynamically interpolates every parameterized key across en-US, zh-CN, and ja-JP without leaving raw placeholders', () => {
    const catalogs: Readonly<Record<Locale, PortalMessages>> = {
      'en-US': getMessages('en-US'),
      'zh-CN': getMessages('zh-CN'),
      'ja-JP': getMessages('ja-JP'),
    };

    const parameterizedEntries: { readonly key: string; readonly placeholders: readonly string[] }[] = [];
    for (const key of sourceKeys) {
      const { placeholders, invalid } = extractPlaceholders(enSource.get(key) ?? '');
      expect(invalid, `en-US ${key} placeholder syntax`).toEqual([]);
      if (placeholders.length > 0) {
        parameterizedEntries.push({ key, placeholders });
      }
    }

    expect(parameterizedEntries.length).toBeGreaterThan(0);

    for (const { key, placeholders } of parameterizedEntries) {
      const params = synthesizeParams(placeholders);
      for (const locale of LOCALES) {
        const rendered = invokeMessage(catalogs[locale], key, params);
        expect(rendered.trim().length, `${locale} ${key}`).toBeGreaterThan(0);
        for (const param of placeholders) {
          expect(rendered, `${locale} ${key} missing interpolated {${param}}`).toContain(`__${param}__`);
          expect(rendered, `${locale} ${key} left raw {${param}}`).not.toContain(`{${param}}`);
        }
        expect(rendered, `${locale} ${key} left uninterpolated placeholder`).not.toMatch(UNINTERPOLATED_PLACEHOLDER_RE);
      }
    }
  });

  it('renders localized Chinese and Japanese catalogs without falling back to English', () => {
    const en = getMessages('en-US');
    const zh = getMessages('zh-CN');
    const ja = getMessages('ja-JP');

    let zhTranslatedCount = 0;
    let zhHanCount = 0;
    let jaTranslatedCount = 0;
    let jaKanaCount = 0;
    const zhFallbacks: string[] = [];
    const jaFallbacks: string[] = [];

    for (const key of sourceKeys) {
      const { placeholders } = extractPlaceholders(enSource.get(key) ?? '');
      const params = synthesizeParams(placeholders);
      const enRendered = invokeMessage(en, key, params);
      const zhRendered = invokeMessage(zh, key, params);
      const jaRendered = invokeMessage(ja, key, params);

      if (zhSource.get(key) !== enSource.get(key)) {
        zhTranslatedCount += 1;
        if (zhRendered === enRendered) zhFallbacks.push(key);
        if (HAN_SCRIPT_RE.test(zhRendered)) zhHanCount += 1;
      }
      if (jaSource.get(key) !== enSource.get(key)) {
        jaTranslatedCount += 1;
        if (jaRendered === enRendered) jaFallbacks.push(key);
        if (KANA_SCRIPT_RE.test(jaRendered)) jaKanaCount += 1;
      }
    }

    expect(zhTranslatedCount).toBeGreaterThan(0);
    expect(zhFallbacks).toEqual([]);
    expect(zhHanCount).toBeGreaterThan(0);
    expect(jaTranslatedCount).toBeGreaterThan(0);
    expect(jaFallbacks).toEqual([]);
    expect(jaKanaCount).toBeGreaterThan(0);

    const sampleGetters: readonly ((catalog: PortalMessages) => string)[] = [
      (c) => c.auth_signupCompleteTitle(),
      (c) => c.auth_legalDocTypes_terms_of_service(),
      (c) => c.auth_legalDocTypes_privacy_policy(),
    ];

    for (const getLabel of sampleGetters) {
      const enText = getLabel(en);
      const zhText = getLabel(zh);
      const jaText = getLabel(ja);

      expect(enText.trim().length).toBeGreaterThan(0);
      expect(zhText).not.toBe(enText);
      expect(HAN_SCRIPT_RE.test(zhText)).toBe(true);
      expect(jaText).not.toBe(enText);
      expect(JAPANESE_SCRIPT_RE.test(jaText)).toBe(true);
    }
  });

  it('switches active locale via Zustand store and preserves cached per-locale proxy identity', () => {
    expect(initLocale()).toBe('en-US');
    expect(getActiveLocale()).toBe('en-US');
    expect(getParaglideLocale()).toBe('en-US');

    const enProxyFirst = getMessages('en-US');
    const enProxySecond = getMessages('en-US');
    expect(getMessages()).toBe(enProxyFirst);
    expect(enProxyFirst).toBe(enProxySecond);
    expect(enProxyFirst.common_save).toBe(enProxySecond.common_save);
    const enSave = enProxyFirst.common_save();
    const enCancel = enProxyFirst.common_cancel();
    expect(enSave.trim().length).toBeGreaterThan(0);
    expect(enCancel.trim().length).toBeGreaterThan(0);

    setActiveLocale('zh-CN');
    expect(getActiveLocale()).toBe('zh-CN');
    expect(getParaglideLocale()).toBe('zh-CN');
    const zhProxy = getMessages();
    expect(zhProxy).toBe(getMessages('zh-CN'));
    expect(zhProxy).not.toBe(enProxyFirst);
    const zhSave = zhProxy.common_save();
    expect(zhSave).not.toBe(enSave);
    expect(HAN_SCRIPT_RE.test(zhSave)).toBe(true);
    // Existing locale-bound proxy must remain pinned to its original locale.
    expect(enProxyFirst.common_save()).toBe(enSave);

    setActiveLocale('ja-JP');
    expect(getActiveLocale()).toBe('ja-JP');
    expect(getParaglideLocale()).toBe('ja-JP');
    const jaProxy = getMessages();
    expect(jaProxy).toBe(getMessages('ja-JP'));
    expect(jaProxy).not.toBe(zhProxy);
    const jaCancel = jaProxy.common_cancel();
    expect(jaCancel).not.toBe(enCancel);
    expect(jaCancel).not.toBe(zhProxy.common_cancel());
    expect(JAPANESE_SCRIPT_RE.test(jaCancel)).toBe(true);
    expect(enProxyFirst.common_cancel()).toBe(enCancel);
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

  it('exposes a live typed m facade tracking active locale and loads only requested locale chunks dynamically', async () => {
    setActiveLocale('en-US');
    const enSave = m.common_save();
    expect(enSave).toBe(getMessages('en-US').common_save());
    expect(isPortalLocaleLoaded('en-US')).toBe(true);

    await setPortalLocale('zh-CN');
    expect(m.common_save()).toBe(getMessages('zh-CN').common_save());
    expect(m.common_save()).not.toBe(enSave);

    await setPortalLocale('en-US');
    expect(m.common_save()).toBe(enSave);

    // Fresh module instance pre-seeds en-US fallback while keeping zh-CN and ja-JP dynamic.
    vi.resetModules();
    const fresh = await import('./index');
    expect(fresh.isPortalLocaleLoaded('en-US')).toBe(true);
    expect(fresh.isPortalLocaleLoaded('zh-CN')).toBe(false);
    expect(fresh.isPortalLocaleLoaded('ja-JP')).toBe(false);

    // Reading an unloaded locale falls back to en-US copy rather than raw message keys.
    const zhBeforeLoad = fresh.getMessages('zh-CN');
    expect(zhBeforeLoad.auth_welcomeTitle()).toBe(fresh.getMessages('en-US').auth_welcomeTitle());
    expect(zhBeforeLoad.auth_welcomeTitle()).not.toBe('auth_welcomeTitle');

    await fresh.preloadPortalLocale('ja-JP');
    expect(fresh.isPortalLocaleLoaded('ja-JP')).toBe(true);
    expect(fresh.isPortalLocaleLoaded('en-US')).toBe(true);
    expect(fresh.isPortalLocaleLoaded('zh-CN')).toBe(false);
    expect(JAPANESE_SCRIPT_RE.test(fresh.getMessages('ja-JP').common_cancel())).toBe(true);

    await fresh.setPortalLocale('zh-CN');
    expect(fresh.getActiveLocale()).toBe('zh-CN');
    expect(fresh.isPortalLocaleLoaded('zh-CN')).toBe(true);
    expect(HAN_SCRIPT_RE.test(fresh.m.common_save())).toBe(true);

    // Loading a new catalog invalidates the cached proxy identity for memoized consumers
    // while keeping identity stable across repeated reads at the same catalogVersion.
    const zhAfterLoad = fresh.getMessages('zh-CN');
    expect(zhAfterLoad).not.toBe(zhBeforeLoad);
    expect(zhAfterLoad).toBe(fresh.getMessages('zh-CN'));
    expect(HAN_SCRIPT_RE.test(zhAfterLoad.auth_welcomeTitle())).toBe(true);
  });

  it('rejects empty dynamic locale modules without poisoning the cache or leaking raw keys', async () => {
    vi.resetModules();
    vi.doMock('#paraglide/catalogs/zh-CN', () => ({}));
    try {
      const fresh = await import('./index');
      await expect(fresh.preloadPortalLocale('zh-CN')).rejects.toThrow(/exported no message functions/i);
      expect(fresh.isPortalLocaleLoaded('zh-CN')).toBe(false);
      expect(fresh.getMessages('zh-CN').auth_welcomeTitle()).toBe(fresh.getMessages('en-US').auth_welcomeTitle());
    } finally {
      vi.doUnmock('#paraglide/catalogs/zh-CN');
      vi.resetModules();
    }
  });

  it('keeps CJK locale loading healthy when optional simplified Chinese webfont link fails and retries cleanly later', async () => {
    vi.resetModules();
    const prevDocument = globalThis.document;
    const appendedLinks: {
      rel: string;
      href: string;
      attrs: Map<string, string>;
      listeners: Map<string, () => void>;
      removed: boolean;
      setAttribute: (name: string, value: string) => void;
      addEventListener: (type: string, cb: () => void) => void;
      removeEventListener: (type: string, cb: () => void) => void;
      remove: () => void;
    }[] = [];

    const fakeDocument = {
      documentElement: { lang: 'en-US' },
      createElement: () => {
        const link = {
          rel: '',
          href: '',
          attrs: new Map<string, string>(),
          listeners: new Map<string, () => void>(),
          removed: false,
          setAttribute(name: string, value: string) {
            this.attrs.set(name, value);
          },
          addEventListener(type: string, cb: () => void) {
            this.listeners.set(type, cb);
          },
          removeEventListener(type: string) {
            this.listeners.delete(type);
          },
          remove() {
            this.removed = true;
          },
        };
        return link;
      },
      head: {
        querySelector: () =>
          appendedLinks.find((item) => !item.removed && item.attrs.get('data-memoh-cjk-fonts') === 'loaded') ?? null,
        append: (node: (typeof appendedLinks)[number]) => {
          appendedLinks.push(node);
          if (appendedLinks.length === 1) {
            node.listeners.get('error')?.();
          } else {
            node.listeners.get('load')?.();
          }
        },
      },
    };
    Object.defineProperty(globalThis, 'document', {
      configurable: true,
      writable: true,
      value: fakeDocument,
    });
    vi.doMock('@memoh/ui/fonts-cjk.css?url', () => ({ default: '/assets/misans-vf-test.css' }));

    try {
      const fresh = await import('./index');
      // ja-JP uses local Japanese fallbacks and must never mount the Simplified Chinese MiSans stylesheet.
      await expect(fresh.setPortalLocale('ja-JP')).resolves.toBeUndefined();
      expect(appendedLinks).toHaveLength(0);

      // First zh-CN attempt fails the optional stylesheet link; text switching still succeeds and removes the failed link.
      await expect(fresh.setPortalLocale('zh-CN')).resolves.toBeUndefined();
      expect(fresh.getActiveLocale()).toBe('zh-CN');
      expect(fresh.isPortalLocaleLoaded('zh-CN')).toBe(true);
      expect(HAN_SCRIPT_RE.test(fresh.m.auth_welcomeTitle())).toBe(true);
      expect(appendedLinks).toHaveLength(1);
      expect(appendedLinks[0]?.rel).toBe('stylesheet');
      expect(appendedLinks[0]?.href).toBe('/assets/misans-vf-test.css');
      expect(appendedLinks[0]?.removed).toBe(true);

      // Re-invoking setPortalLocale('zh-CN') retries cleanly and marks the loaded link without duplicating it later.
      await expect(fresh.setPortalLocale('zh-CN')).resolves.toBeUndefined();
      expect(appendedLinks).toHaveLength(2);
      expect(appendedLinks[1]?.removed).toBe(false);
      expect(appendedLinks[1]?.attrs.get('data-memoh-cjk-fonts')).toBe('loaded');

      await expect(fresh.setPortalLocale('zh-CN')).resolves.toBeUndefined();
      expect(appendedLinks).toHaveLength(2);
    } finally {
      vi.doUnmock('@memoh/ui/fonts-cjk.css?url');
      if (prevDocument === undefined) {
        Reflect.deleteProperty(globalThis, 'document');
      } else {
        Object.defineProperty(globalThis, 'document', {
          configurable: true,
          writable: true,
          value: prevDocument,
        });
      }
      vi.resetModules();
    }
  });

  it('awaits registered external locale loaders before committing active locale switches and guards superseded switches', async () => {
    setActiveLocale('en-US');
    const hostLoaded = new Set<Locale>(['en-US']);
    const pending = new Map<Locale, () => void>();
    const loadCalls: Locale[] = [];

    const unregister = registerPortalLocaleLoader({
      isLoaded: (locale) => hostLoaded.has(locale),
      load: (locale) => {
        loadCalls.push(locale);
        if (hostLoaded.has(locale)) {
          return Promise.resolve();
        }
        return new Promise<void>((resolve) => {
          pending.set(locale, () => {
            hostLoaded.add(locale);
            resolve();
          });
        });
      },
    });

    try {
      expect(isPortalLocaleLoaded('en-US')).toBe(true);
      expect(isPortalLocaleLoaded('zh-CN')).toBe(false);
      expect(isPortalLocaleLoaded('ja-JP')).toBe(false);

      // Start switching to zh-CN; active locale must stay en-US until external loader settles.
      const zhSwitch = setPortalLocale('zh-CN');
      expect(getActiveLocale()).toBe('en-US');
      expect(loadCalls).toEqual(['zh-CN']);

      // Supersede with ja-JP before zh-CN finishes.
      const jaSwitch = setPortalLocale('ja-JP');
      expect(getActiveLocale()).toBe('en-US');
      expect(loadCalls).toEqual(['zh-CN', 'ja-JP']);

      // Resolving superseded zh-CN must not commit zh-CN over pending ja-JP.
      pending.get('zh-CN')?.();
      await zhSwitch;
      expect(getActiveLocale()).toBe('en-US');
      expect(isPortalLocaleLoaded('zh-CN')).toBe(true);

      // Resolving ja-JP commits ja-JP atomically.
      pending.get('ja-JP')?.();
      await jaSwitch;
      expect(getActiveLocale()).toBe('ja-JP');
      expect(isPortalLocaleLoaded('ja-JP')).toBe(true);

      // Switching back to an already-loaded locale commits synchronously.
      void setPortalLocale('zh-CN');
      expect(getActiveLocale()).toBe('zh-CN');
    } finally {
      unregister();
    }

    expect(isPortalLocaleLoaded('en-US')).toBe(true);
    expect(isPortalLocaleLoaded('zh-CN')).toBe(true);
    expect(isPortalLocaleLoaded('ja-JP')).toBe(true);
  });
});
