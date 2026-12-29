import { create } from '@bufbuild/protobuf';
import { SiteCapabilitiesSchema, TenancyMode } from '@memoh/api-sdk';
import { afterEach, beforeAll, describe, expect, it } from 'vitest';
import { FEATURE_IAM_EMAIL_CHANGE, FEATURE_IAM_MULTI_TENANT, FEATURE_IAM_PASSKEY } from '#shared/auth/capabilities';
import { OSS_ACCOUNT_MODALS, OSS_DEEP_LINK_ANCHORS, OSS_TENANT_MODALS } from '#shared/deeplink/catalog';
import { getMessages, preloadPortalLocale, setActiveLocale } from '#shared/i18n';
import {
  buildCoreSettingsSearchEntries,
  computeHighlightRanges,
  normalizeSearchText,
  searchSettingsEntries,
  type SettingsSearchEntry,
} from './settingsSearch';

const FULL_CAPABILITIES = create(SiteCapabilitiesSchema, {
  tenancyMode: TenancyMode.MULTI,
  authMethods: ['password', 'email_otp', 'passkey'],
  features: [FEATURE_IAM_MULTI_TENANT, FEATURE_IAM_EMAIL_CHANGE, FEATURE_IAM_PASSKEY],
});

const SINGLE_NO_PASSWORD_CAPS = create(SiteCapabilitiesSchema, {
  tenancyMode: TenancyMode.SINGLE,
  authMethods: ['email_otp'],
  features: [],
});

// Unicode-escaped CJK queries keep OSS TypeScript test sources strictly ASCII while exercising CJK matching.
const ZH_PASSWORD = '\u5bc6\u7801';
const ZH_TWO_FACTOR = '\u4e24\u6b65\u9a8c\u8bc1';
const ZH_DARK_MODE = '\u6df1\u8272\u6a21\u5f0f';
const JA_PASSWORD = '\u30d1\u30b9\u30ef\u30fc\u30c9';
const JA_HALFWIDTH_PASSWORD = '\uff8a\uff9f\uff7d\uff9c\uff70\uff84\uff9e';
const JA_TWO_FACTOR = '\u4e8c\u6bb5\u968e\u8a8d\u8a3c';

describe('settingsSearch engine and core OSS search index', () => {
  beforeAll(async () => {
    await Promise.all([preloadPortalLocale('en-US'), preloadPortalLocale('zh-CN'), preloadPortalLocale('ja-JP')]);
  });

  afterEach(() => {
    setActiveLocale('en-US');
  });

  it.each(['en-US', 'zh-CN', 'ja-JP'] as const)('finds MCP settings by transport in %s', (locale) => {
    const messages = getMessages(locale);
    const entries = buildCoreSettingsSearchEntries(messages, {
      capabilities: FULL_CAPABILITIES,
      currentRole: 'MEMBER',
      activeTenantId: 'tnt_1',
    });
    expect(searchSettingsEntries(entries, 'stdio')[0]?.entry).toMatchObject({
      label: messages.mcp_title(),
      destination: { kind: 'settings', section: 'mcp' },
      accessDenied: false,
    });
  });

  it('assigns unique IDs and maps every settings focus anchor and modal to valid OSS deep-link catalog entries', () => {
    const entries = buildCoreSettingsSearchEntries(getMessages('en-US'), {
      capabilities: FULL_CAPABILITIES,
      currentRole: 'OWNER',
      activeTenantId: 'tnt_1',
    });

    const ids = entries.map((entry) => entry.id);
    expect(new Set(ids).size).toBe(ids.length);

    const validAnchors = new Set<string>(OSS_DEEP_LINK_ANCHORS);
    const validModals = new Set<string>([...OSS_ACCOUNT_MODALS, ...OSS_TENANT_MODALS]);
    const coveredAnchors = new Set<string>();
    const invalidAnchors: string[] = [];
    const invalidModals: string[] = [];

    for (const entry of entries) {
      expect(entry.label.trim().length).toBeGreaterThan(0);
      expect(entry.sectionLabel.trim().length).toBeGreaterThan(0);
      if (entry.destination.kind === 'settings') {
        const focus = entry.destination.query?.focus;
        if (focus !== undefined) {
          if (!validAnchors.has(focus)) {
            invalidAnchors.push(`${entry.id}:${focus}`);
          }
          coveredAnchors.add(focus);
        }
        const modal = entry.destination.query?.modal;
        if (modal !== undefined && !validModals.has(modal)) {
          invalidModals.push(`${entry.id}:${modal}`);
        }
      }
    }

    expect(invalidAnchors).toEqual([]);
    expect(invalidModals).toEqual([]);

    // Every OSS deep-link anchor is searchable from core settings entries.
    expect([...coveredAnchors].toSorted()).toEqual([...OSS_DEEP_LINK_ANCHORS].toSorted());

    // Account entries omit dead sub-tab params and subLabels, except Passkeys which nests under MFA.
    const accountEntries = entries.filter((entry) => entry.sectionId === 'account');
    expect(
      accountEntries.map((entry) => (entry.destination.kind === 'settings' ? entry.destination.query?.tab : undefined)),
    ).toEqual(accountEntries.map(() => undefined));
    expect(accountEntries.map((entry) => [entry.id, entry.subLabel])).toEqual(
      accountEntries.map((entry) => [
        entry.id,
        entry.id === 'account.passkeys' ? getMessages('en-US').account_mfaSection() : undefined,
      ]),
    );
  });

  it('returns empty matches for empty, whitespace-only, or punctuation-only queries', () => {
    const entries = buildCoreSettingsSearchEntries(getMessages('en-US'));
    expect(searchSettingsEntries(entries, '')).toEqual([]);
    expect(searchSettingsEntries(entries, '   \t\n  ')).toEqual([]);
    expect(searchSettingsEntries(entries, '///---')).toEqual([]);
  });

  it('normalizes NFKC fullwidth/halfwidth characters and strips Latin diacritics while preserving Japanese voiced marks', () => {
    expect(normalizeSearchText('\uff21\uff30\uff29\u3000\uff12\uff26\uff21')).toBe('api 2fa');
    expect(normalizeSearchText('Caf\u00e9')).toBe('cafe');
    expect(normalizeSearchText('Cafe\u0301')).toBe('cafe');
    expect(normalizeSearchText(JA_HALFWIDTH_PASSWORD)).toBe(JA_PASSWORD);
    expect(normalizeSearchText(JA_PASSWORD)).toBe(JA_PASSWORD);
  });

  it('ranks matches in deterministic tiered order with stable tie-breaking by entry order', () => {
    const syntheticEntries: readonly SettingsSearchEntry[] = [
      {
        id: 'section-id-only',
        sectionId: 'token',
        label: 'Credentials',
        sectionLabel: 'General',
        destination: { kind: 'settings', section: 'token' },
      },
      {
        id: 'breadcrumb-match',
        sectionId: 'account',
        label: 'Overview',
        sectionLabel: 'Token Center',
        destination: { kind: 'settings', section: 'account' },
      },
      {
        id: 'keyword-substring',
        sectionId: 'account',
        label: 'Keys A',
        sectionLabel: 'Account',
        keywords: ['mytokenizer'],
        destination: { kind: 'settings', section: 'account' },
      },
      {
        id: 'keyword-prefix',
        sectionId: 'account',
        label: 'Keys B',
        sectionLabel: 'Account',
        keywords: ['tokenization'],
        destination: { kind: 'settings', section: 'account' },
      },
      {
        id: 'keyword-exact',
        sectionId: 'account',
        label: 'Keys C',
        sectionLabel: 'Account',
        keywords: ['token'],
        destination: { kind: 'settings', section: 'account' },
      },
      {
        id: 'label-substring',
        sectionId: 'account',
        label: 'Betoken',
        sectionLabel: 'Account',
        destination: { kind: 'settings', section: 'account' },
      },
      {
        id: 'label-boundary-first',
        sectionId: 'account',
        label: 'Access token',
        sectionLabel: 'Account',
        destination: { kind: 'settings', section: 'account' },
      },
      {
        id: 'label-boundary-second',
        sectionId: 'account',
        label: 'Personal token',
        sectionLabel: 'Account',
        destination: { kind: 'settings', section: 'account' },
      },
      {
        id: 'label-prefix',
        sectionId: 'account',
        label: 'Tokens',
        sectionLabel: 'Account',
        destination: { kind: 'settings', section: 'account' },
      },
      {
        id: 'label-exact',
        sectionId: 'account',
        label: 'Token',
        sectionLabel: 'Account',
        destination: { kind: 'settings', section: 'account' },
      },
    ];

    const results = searchSettingsEntries(syntheticEntries, 'token');
    expect(results.map((match) => match.entry.id)).toEqual([
      'label-exact',
      'label-prefix',
      'label-boundary-first',
      'label-boundary-second',
      'keyword-exact',
      'keyword-prefix',
      'label-substring',
      'keyword-substring',
      'breadcrumb-match',
      'section-id-only',
    ]);

    for (let i = 1; i < results.length; i += 1) {
      expect(results[i].score).toBeGreaterThanOrEqual(results[i - 1].score);
    }

    // Exact acronym keywords outrank accidental mid-word substrings in unrelated labels,
    // and entries matching both a mid-word label substring and an exact keyword take the stronger keyword score.
    const acronymEntries: readonly SettingsSearchEntry[] = [
      {
        id: 'mid-word-label',
        sectionId: 'general',
        label: 'Compatibility mode',
        sectionLabel: 'General',
        destination: { kind: 'settings', section: 'general' },
      },
      {
        id: 'exact-keyword',
        sectionId: 'account',
        label: 'Personal access tokens',
        sectionLabel: 'Account',
        keywords: ['pat'],
        destination: { kind: 'settings', section: 'account' },
      },
      {
        id: 'mid-word-label-plus-exact-keyword',
        sectionId: 'account',
        label: 'Compatibility tokens',
        sectionLabel: 'Account',
        keywords: ['pat'],
        destination: { kind: 'settings', section: 'account' },
      },
    ];
    const patResults = searchSettingsEntries(acronymEntries, 'pat');
    expect(patResults.map((match) => match.entry.id)).toEqual([
      'exact-keyword',
      'mid-word-label-plus-exact-keyword',
      'mid-word-label',
    ]);
    expect(patResults[1].score).toBe(patResults[0].score);
    expect(patResults[0].score).toBeLessThan(patResults[2].score);
  });

  it('supports multi-term AND queries across label, keywords, and breadcrumbs', () => {
    const entries = buildCoreSettingsSearchEntries(getMessages('en-US'), {
      capabilities: FULL_CAPABILITIES,
      currentRole: 'OWNER',
      activeTenantId: 'tnt_1',
    });

    const teamKeys = searchSettingsEntries(entries, 'team keys', {
      capabilities: FULL_CAPABILITIES,
      currentRole: 'OWNER',
    });
    expect(teamKeys.map((match) => match.entry.id)).toEqual(['team.api-keys']);

    const accountMfa = searchSettingsEntries(entries, 'account 2fa', {
      capabilities: FULL_CAPABILITIES,
      currentRole: 'OWNER',
    });
    expect(accountMfa[0]?.entry.id).toBe('account.mfa');

    const mfaPasskeys = searchSettingsEntries(entries, 'multi-factor passkey', {
      capabilities: FULL_CAPABILITIES,
      currentRole: 'OWNER',
    });
    expect(mfaPasskeys[0]?.entry.id).toBe('account.passkeys');

    const impossible = searchSettingsEntries(entries, 'password appearance', {
      capabilities: FULL_CAPABILITIES,
      currentRole: 'OWNER',
    });
    expect(impossible).toEqual([]);
  });

  it('matches cross-locale EN, ZH, and JA keywords without fetching additional locale bundles', () => {
    const enEntries = buildCoreSettingsSearchEntries(getMessages('en-US'), {
      capabilities: FULL_CAPABILITIES,
      currentRole: 'OWNER',
      activeTenantId: 'tnt_1',
    });
    const opts = { capabilities: FULL_CAPABILITIES, currentRole: 'OWNER' };

    expect(searchSettingsEntries(enEntries, ZH_PASSWORD, opts)[0]?.entry.id).toBe('account.password');
    expect(searchSettingsEntries(enEntries, ZH_TWO_FACTOR, opts)[0]?.entry.id).toBe('account.mfa');
    expect(searchSettingsEntries(enEntries, ZH_DARK_MODE, opts)[0]?.entry.id).toBe('appearance.theme');
    expect(searchSettingsEntries(enEntries, JA_PASSWORD, opts)[0]?.entry.id).toBe('account.password');
    expect(searchSettingsEntries(enEntries, JA_HALFWIDTH_PASSWORD, opts)[0]?.entry.id).toBe('account.password');
    expect(searchSettingsEntries(enEntries, JA_TWO_FACTOR, opts)[0]?.entry.id).toBe('account.mfa');

    // English abbreviations also resolve when UI is rendered in zh-CN or ja-JP.
    const zhEntries = buildCoreSettingsSearchEntries(getMessages('zh-CN'), {
      capabilities: FULL_CAPABILITIES,
      currentRole: 'OWNER',
      activeTenantId: 'tnt_1',
    });
    expect(searchSettingsEntries(zhEntries, '2fa', opts)[0]?.entry.id).toBe('account.mfa');
    expect(searchSettingsEntries(zhEntries, 'pat', opts)[0]?.entry.id).toBe('account.tokens');

    const jaEntries = buildCoreSettingsSearchEntries(getMessages('ja-JP'), {
      capabilities: FULL_CAPABILITIES,
      currentRole: 'OWNER',
      activeTenantId: 'tnt_1',
    });
    expect(searchSettingsEntries(jaEntries, 'passkey', opts)[0]?.entry.id).toBe('account.passkeys');
  });

  it('respects capabilities, activeTenantId, currentRole, accessDenied, and mobileOnly/desktopOnly gates', () => {
    const restrictedEntries = buildCoreSettingsSearchEntries(getMessages('en-US'), {
      capabilities: SINGLE_NO_PASSWORD_CAPS,
      currentRole: 'MEMBER',
      activeTenantId: 'tnt_1',
    });
    const restrictedOpts = { capabilities: SINGLE_NO_PASSWORD_CAPS, currentRole: 'MEMBER' };

    expect(searchSettingsEntries(restrictedEntries, 'password', restrictedOpts)).toEqual([]);
    expect(
      searchSettingsEntries(restrictedEntries, 'email', restrictedOpts).map((match) => match.entry.id),
    ).not.toContain('account.email');
    expect(searchSettingsEntries(restrictedEntries, 'passkey', restrictedOpts)).toEqual([]);
    expect(searchSettingsEntries(restrictedEntries, 'create team', restrictedOpts)).toEqual([]);
    expect(searchSettingsEntries(restrictedEntries, 'team management', restrictedOpts)).toEqual([]);
    expect(
      searchSettingsEntries(restrictedEntries, 'invite member', restrictedOpts).map((match) => match.entry.id),
    ).not.toContain('team.invite');
    // Single-tenant keeps team.general reachable for team name/details while omitting hidden slug keywords.
    expect(searchSettingsEntries(restrictedEntries, 'team details', restrictedOpts)[0]?.entry.id).toBe('team.general');
    expect(searchSettingsEntries(restrictedEntries, 'slug', restrictedOpts)).toEqual([]);

    const multiTenantEntries = buildCoreSettingsSearchEntries(getMessages('en-US'), {
      capabilities: FULL_CAPABILITIES,
      currentRole: 'OWNER',
      activeTenantId: 'tnt_1',
    });
    expect(
      searchSettingsEntries(multiTenantEntries, 'slug', {
        capabilities: FULL_CAPABILITIES,
        currentRole: 'OWNER',
      })[0]?.entry.id,
    ).toBe('team.general');

    // Zero-tenant users see team.general but not tenant-scoped cards.
    const noTenantEntries = buildCoreSettingsSearchEntries(getMessages('en-US'), {
      capabilities: FULL_CAPABILITIES,
      currentRole: undefined,
      activeTenantId: null,
    });
    const noTenantOpts = { capabilities: FULL_CAPABILITIES, currentRole: undefined };
    expect(
      searchSettingsEntries(noTenantEntries, 'members', noTenantOpts).map((match) => match.entry.id),
    ).not.toContain('team.members');
    expect(
      searchSettingsEntries(noTenantEntries, 'api keys', noTenantOpts).map((match) => match.entry.id),
    ).not.toContain('team.api-keys');
    expect(searchSettingsEntries(noTenantEntries, 'team details', noTenantOpts)[0]?.entry.id).toBe('team.general');
    expect(searchSettingsEntries(noTenantEntries, 'create team', noTenantOpts)[0]?.entry.id).toBe('team.create');

    const workspaceCaps = create(SiteCapabilitiesSchema, {
      tenancyMode: TenancyMode.MULTI,
      authMethods: ['password'],
      features: [FEATURE_IAM_MULTI_TENANT],
    });
    const workspaceEntries = buildCoreSettingsSearchEntries(getMessages('en-US'), {
      capabilities: workspaceCaps,
      currentRole: 'MEMBER',
      activeTenantId: 'tnt_1',
    });
    const workspaceOpts = { capabilities: workspaceCaps, currentRole: 'MEMBER' };
    expect(searchSettingsEntries(workspaceEntries, 'workspaces', workspaceOpts)[0]?.entry.id).toBe(
      'workspaces.overview',
    );
    expect(searchSettingsEntries(workspaceEntries, 'terminal', workspaceOpts)[0]?.entry.id).toBe('workspaces.overview');
    expect(searchSettingsEntries(workspaceEntries, '\u5de5\u4f5c\u73af\u5883', workspaceOpts)[0]?.entry.id).toBe(
      'workspaces.overview',
    );
    expect(
      searchSettingsEntries(workspaceEntries, '\u30ef\u30fc\u30af\u30b9\u30da\u30fc\u30b9', workspaceOpts)[0]?.entry.id,
    ).toBe('workspaces.overview');
    const noTenantWorkspaceEntries = buildCoreSettingsSearchEntries(getMessages('en-US'), {
      capabilities: workspaceCaps,
      currentRole: undefined,
      activeTenantId: null,
    });
    expect(searchSettingsEntries(noTenantWorkspaceEntries, 'workspaces', workspaceOpts)).toEqual([]);

    // Viewport-only and explicit accessDenied entries.
    const viewportEntries: readonly SettingsSearchEntry[] = [
      {
        id: 'mobile-only',
        sectionId: 'custom',
        label: 'Mobile tool',
        sectionLabel: 'Custom',
        mobileOnly: true,
        destination: { kind: 'action', onSelect: () => {} },
      },
      {
        id: 'desktop-only',
        sectionId: 'custom',
        label: 'Desktop tool',
        sectionLabel: 'Custom',
        desktopOnly: true,
        destination: { kind: 'action', onSelect: () => {} },
      },
      {
        id: 'denied-tool',
        sectionId: 'custom',
        label: 'Hidden tool',
        sectionLabel: 'Custom',
        accessDenied: true,
        destination: { kind: 'action', onSelect: () => {} },
      },
    ];

    expect(searchSettingsEntries(viewportEntries, 'tool', { isMobile: false }).map((m) => m.entry.id)).toEqual([
      'desktop-only',
    ]);
    expect(searchSettingsEntries(viewportEntries, 'tool', { isMobile: true }).map((m) => m.entry.id)).toEqual([
      'mobile-only',
    ]);
  });

  it('computes accurate highlight ranges across case, diacritics, fullwidth, compact punctuation, multi-term, and surrogate pairs', () => {
    expect(computeHighlightRanges('Local password', 'PASS')).toEqual([[6, 10]]);
    expect(computeHighlightRanges('Team API keys', 'team keys')).toEqual([
      [0, 4],
      [9, 13],
    ]);
    expect(computeHighlightRanges('Team API keys', 'apikey')).toEqual([[5, 12]]);
    expect(computeHighlightRanges('Team API keys', '\uff21\uff30\uff29')).toEqual([[5, 8]]);
    expect(computeHighlightRanges('Caf\u00e9 mode', 'cafe')).toEqual([[0, 4]]);
    expect(computeHighlightRanges('Cafe\u0301 mode', 'cafe')).toEqual([[0, 5]]);

    // Surrogate-pair emoji (2 UTF-16 code units) before matched text stays intact.
    const emojiLabel = '\ud83d\udd11 Passkeys';
    const ranges = computeHighlightRanges(emojiLabel, 'pass');
    expect(ranges).toEqual([[3, 7]]);
    expect(emojiLabel.slice(ranges[0][0], ranges[0][1])).toBe('Pass');

    // Japanese halfwidth voiced kana and NFD combining voiced marks stay grouped for highlighting.
    const jaPrefix = '\u30d1\u30b9';
    const jaNfdPassword = '\u30cf\u309a\u30b9\u30ef\u30fc\u30c9';
    expect(computeHighlightRanges(JA_HALFWIDTH_PASSWORD, JA_PASSWORD)).toEqual([[0, JA_HALFWIDTH_PASSWORD.length]]);
    expect(computeHighlightRanges(JA_HALFWIDTH_PASSWORD, jaPrefix)).toEqual([[0, 3]]);
    expect(computeHighlightRanges(jaNfdPassword, jaPrefix)).toEqual([[0, 3]]);

    // Non-label keyword-only match yields empty highlight ranges.
    expect(computeHighlightRanges('Multi-factor authentication', '2fa')).toEqual([]);
  });

  it('deduplicates entries with identical IDs using first-wins semantics', () => {
    const duplicatedEntries: readonly SettingsSearchEntry[] = [
      {
        id: 'shared.entry',
        sectionId: 'account',
        label: 'Primary security',
        sectionLabel: 'Account',
        destination: { kind: 'settings', section: 'account' },
      },
      {
        id: 'shared.entry',
        sectionId: 'account',
        label: 'Duplicate security',
        sectionLabel: 'Account',
        destination: { kind: 'settings', section: 'account' },
      },
      {
        id: 'denied.override',
        sectionId: 'account',
        label: 'Security hidden',
        sectionLabel: 'Account',
        accessDenied: true,
        destination: { kind: 'settings', section: 'account' },
      },
      {
        id: 'denied.override',
        sectionId: 'account',
        label: 'Security fallback',
        sectionLabel: 'Account',
        destination: { kind: 'settings', section: 'account' },
      },
    ];

    const matches = searchSettingsEntries(duplicatedEntries, 'security');
    expect(matches.map((match) => `${match.entry.id}:${match.entry.label}`)).toEqual(['shared.entry:Primary security']);
  });
});
