import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { getMessages, setActiveLocale, type Locale } from '#shared/i18n';
import {
  OSS_NOTIFICATION_CATEGORIES,
  OSS_NOTIFICATION_CHANNELS,
  formatNotificationCategoryLabel,
  formatNotificationChannelLabel,
} from './notifications';

const HAN_RE = /[\u4e00-\u9fff]/;
const JAPANESE_SCRIPT_RE = /[\u3040-\u30ff\u4e00-\u9fff]/;

function extractFunctionBody(source: string, signature: string): string {
  const start = source.indexOf(signature);
  if (start === -1) {
    throw new Error(`Could not locate function signature: ${signature}`);
  }
  const openBrace = source.indexOf('{', start);
  if (openBrace === -1) {
    throw new Error(`Could not locate opening brace for: ${signature}`);
  }
  let depth = 0;
  for (let idx = openBrace; idx < source.length; idx += 1) {
    const ch = source[idx];
    if (ch === '{') {
      depth += 1;
    } else if (ch === '}') {
      depth -= 1;
      if (depth === 0) {
        return source.slice(openBrace + 1, idx);
      }
    }
  }
  throw new Error(`Unbalanced braces in function: ${signature}`);
}

describe('OSS notification vocabulary and Go-TS parity', () => {
  afterEach(() => {
    setActiveLocale('en-US');
  });

  it('maintains exact 1:1 Go-to-TS parity with OSS notifications public constants and built-in registries', () => {
    const publicApiPath = resolve(import.meta.dirname, '../../../../../server/domains/notifications/public/api.go');
    const preferencesPath = resolve(
      import.meta.dirname,
      '../../../../../server/domains/notifications/internal/domain/preferences.go',
    );

    const apiSource = readFileSync(publicApiPath, 'utf8');
    const preferencesSource = readFileSync(preferencesPath, 'utf8');

    const categoryConsts = new Map<string, string>();
    for (const match of apiSource.matchAll(/^\s*(Category[A-Za-z0-9]+)\s+Category\s*=\s*"([^"]+)"/gm)) {
      const ident = match[1];
      const value = match[2];
      if (ident && value) {
        categoryConsts.set(ident, value);
      }
    }

    const channelConsts = new Map<string, string>();
    for (const match of apiSource.matchAll(/^\s*(Channel[A-Za-z0-9]+)\s+Channel\s*=\s*"([^"]+)"/gm)) {
      const ident = match[1];
      const value = match[2];
      if (ident && value) {
        channelConsts.set(ident, value);
      }
    }

    expect(categoryConsts.size).toBeGreaterThan(0);
    expect(channelConsts.size).toBeGreaterThan(0);

    const builtinCatBody = extractFunctionBody(preferencesSource, 'func BuiltinCategorySpecs()');
    const builtinCategoryValues = [...builtinCatBody.matchAll(/Category:\s*public\.(Category[A-Za-z0-9]+)/g)].map(
      (match) => {
        const ident = match[1] ?? '';
        const val = categoryConsts.get(ident);
        expect(val, `Missing public constant for ${ident}`).toBeTruthy();
        return val ?? '';
      },
    );

    const builtinChBody = extractFunctionBody(preferencesSource, 'func BuiltinPreferenceChannels()');
    const builtinChannelValues = [...builtinChBody.matchAll(/Channel:\s*public\.(Channel[A-Za-z0-9]+)/g)].map(
      (match) => {
        const ident = match[1] ?? '';
        const val = channelConsts.get(ident);
        expect(val, `Missing public constant for ${ident}`).toBeTruthy();
        return val ?? '';
      },
    );

    // Every Go constant in public/api.go and every built-in registration matches TS 1:1.
    expect([...OSS_NOTIFICATION_CATEGORIES]).toEqual(builtinCategoryValues);
    expect([...OSS_NOTIFICATION_CATEGORIES].toSorted()).toEqual([...categoryConsts.values()].toSorted());

    expect([...OSS_NOTIFICATION_CHANNELS]).toEqual(builtinChannelValues);
    expect([...OSS_NOTIFICATION_CHANNELS].toSorted()).toEqual([...channelConsts.values()].toSorted());
  });

  it('localizes all OSS notification categories across en-US, zh-CN, and ja-JP without raw codes', () => {
    for (const category of OSS_NOTIFICATION_CATEGORIES) {
      const en = formatNotificationCategoryLabel(category, { locale: 'en-US' });
      const zh = formatNotificationCategoryLabel(category, { locale: 'zh-CN' });
      const ja = formatNotificationCategoryLabel(category, { locale: 'ja-JP' });

      expect(en.trim().length, `en-US ${category}`).toBeGreaterThan(0);
      expect(zh.trim().length, `zh-CN ${category}`).toBeGreaterThan(0);
      expect(ja.trim().length, `ja-JP ${category}`).toBeGreaterThan(0);

      expect(en, `en-US should not emit raw ${category}`).not.toBe(category);
      expect(zh, `zh-CN should contain Chinese script for ${category}`).toMatch(HAN_RE);
      expect(zh, `zh-CN should differ from en-US for ${category}`).not.toBe(en);
      expect(ja, `ja-JP should contain Japanese script for ${category}`).toMatch(JAPANESE_SCRIPT_RE);
      expect(ja, `ja-JP should differ from en-US for ${category}`).not.toBe(en);
    }

    expect(formatNotificationCategoryLabel('SECURITY', { locale: 'en-US' })).toBe(
      getMessages('en-US').notifications_category_security(),
    );
    expect(formatNotificationCategoryLabel('SERVICE_MANDATORY', { locale: 'zh-CN' })).toBe(
      getMessages('zh-CN').notifications_category_service_mandatory(),
    );
    expect(formatNotificationCategoryLabel('OPERATIONAL', { locale: 'ja-JP' })).toBe(
      getMessages('ja-JP').notifications_category_operational(),
    );
  });

  it('localizes built-in OSS notification channels across all 3 locales and delegates non-OSS channels to host resolvers or humanizer', () => {
    for (const channel of OSS_NOTIFICATION_CHANNELS) {
      const en = formatNotificationChannelLabel(channel, { locale: 'en-US' });
      const zh = formatNotificationChannelLabel(channel, { locale: 'zh-CN' });
      const ja = formatNotificationChannelLabel(channel, { locale: 'ja-JP' });

      expect(en.trim().length, `en-US ${channel}`).toBeGreaterThan(0);
      expect(zh.trim().length, `zh-CN ${channel}`).toBeGreaterThan(0);
      expect(ja.trim().length, `ja-JP ${channel}`).toBeGreaterThan(0);

      expect(en, `en-US should not emit raw ${channel}`).not.toBe(channel);
      expect(zh, `zh-CN should contain Chinese script for ${channel}`).toMatch(HAN_RE);
      expect(zh, `zh-CN should differ from en-US for ${channel}`).not.toBe(en);
      expect(ja, `ja-JP should contain Japanese script for ${channel}`).toMatch(JAPANESE_SCRIPT_RE);
      expect(ja, `ja-JP should differ from en-US for ${channel}`).not.toBe(en);
    }

    expect(formatNotificationChannelLabel('in_app', { locale: 'en-US' })).toBe('In-app');
    // Non-OSS channels (e.g. email) fall back to the neutral humanizer until a host resolver is composed.
    expect(formatNotificationChannelLabel('email', { locale: 'en-US' })).toBe('Email');
    expect(formatNotificationChannelLabel('email', { locale: 'zh-CN' })).toBe('Email');
    expect(formatNotificationChannelLabel('email', { locale: 'ja-JP' })).toBe('Email');
  });

  it('normalizes casing/whitespace and reads the active locale when locale option is omitted', () => {
    setActiveLocale('zh-CN');
    expect(formatNotificationCategoryLabel(' system ')).toBe(getMessages('zh-CN').notifications_category_system());
    expect(formatNotificationCategoryLabel('service_mandatory')).toBe(
      getMessages('zh-CN').notifications_category_service_mandatory(),
    );
    expect(formatNotificationChannelLabel(' IN_APP ')).toBe(getMessages('zh-CN').notifications_channel_in_app());
    expect(formatNotificationChannelLabel('Email')).toBe('Email');

    setActiveLocale('ja-JP');
    expect(formatNotificationCategoryLabel('tenant')).toBe(getMessages('ja-JP').notifications_category_tenant());
    expect(formatNotificationChannelLabel('in_app')).toBe(getMessages('ja-JP').notifications_channel_in_app());
  });

  it('supports composable host resolvers ahead of built-in labels and falls back cleanly on undefined or blank results', () => {
    const resolveCategory = vi.fn<(category: string, locale: Locale) => string | undefined>((category, locale) => {
      if (category === 'CUSTOM_ALERT') {
        return `Custom alert (${locale})`;
      }
      if (category === 'SYSTEM') {
        return 'Platform status';
      }
      if (category === 'TENANT') {
        return '   ';
      }
      return undefined;
    });

    const resolveChannel = vi.fn<(channel: string, locale: Locale) => string | undefined>((channel, locale) => {
      if (channel === 'webhook') {
        return `Webhook (${locale})`;
      }
      if (channel === 'in_app') {
        return 'Personal inbox';
      }
      if (channel === 'email') {
        return '';
      }
      return undefined;
    });

    expect(formatNotificationCategoryLabel(' custom_alert ', { locale: 'ja-JP', resolveCategory })).toBe(
      'Custom alert (ja-JP)',
    );
    expect(resolveCategory).toHaveBeenCalledWith('CUSTOM_ALERT', 'ja-JP');

    // Host resolver can override built-in categories.
    expect(formatNotificationCategoryLabel('SYSTEM', { locale: 'en-US', resolveCategory })).toBe('Platform status');
    // Blank resolver return falls back cleanly to built-in catalog.
    expect(formatNotificationCategoryLabel('TENANT', { locale: 'en-US', resolveCategory })).toBe('Team');
    // Undefined resolver return falls back to built-in catalog or humanizer.
    expect(formatNotificationCategoryLabel('ACCOUNT', { locale: 'en-US', resolveCategory })).toBe('Account');

    expect(formatNotificationChannelLabel(' WEBHOOK ', { locale: 'zh-CN', resolveChannel })).toBe('Webhook (zh-CN)');
    expect(resolveChannel).toHaveBeenCalledWith('webhook', 'zh-CN');
    expect(formatNotificationChannelLabel('in_app', { locale: 'en-US', resolveChannel })).toBe('Personal inbox');
    expect(formatNotificationChannelLabel('email', { locale: 'en-US', resolveChannel })).toBe('Email');
  });

  it('humanizes unknown future codes safely without prototype hazards or empty-string failures', () => {
    expect(formatNotificationCategoryLabel('QUOTA_ALERTS')).toBe('Quota alerts');
    expect(formatNotificationCategoryLabel('DIGEST_V2')).toBe('Digest v2');
    expect(formatNotificationCategoryLabel('Custom Category')).toBe('Custom Category');
    expect(formatNotificationCategoryLabel('')).toBe('');
    expect(formatNotificationCategoryLabel('   ')).toBe('');

    expect(formatNotificationChannelLabel('push_mobile')).toBe('Push mobile');
    expect(formatNotificationChannelLabel('webhook_v2')).toBe('Webhook v2');
    expect(formatNotificationChannelLabel('custom-feed')).toBe('Custom feed');
    expect(formatNotificationChannelLabel('Slack DM')).toBe('Slack DM');
    expect(formatNotificationChannelLabel('')).toBe('');
    expect(formatNotificationChannelLabel('   ')).toBe('');

    // Prototype property names must never resolve to Object.prototype methods.
    expect(formatNotificationCategoryLabel('constructor')).toBe('Constructor');
    expect(formatNotificationChannelLabel('constructor')).toBe('Constructor');
    expect(formatNotificationChannelLabel('toString')).toBe('toString');
  });
});
