import type { SiteCapabilities } from '@memoh/api-sdk';
import {
  FEATURE_IAM_EMAIL_CHANGE,
  FEATURE_IAM_PASSKEY,
  hasFeatureRoleAccess,
  isMultiTenantDeployment,
  parseAuthCapabilities,
  type FeatureRoleGate,
} from '#shared/auth/capabilities';
import type { SettingsHrefQuery } from '#shared/deeplink/catalog';
import { useMessages, type PortalMessages } from '#shared/i18n';
import {
  LazyAboutSection,
  LazyAccountSection,
  LazyAppearanceSection,
  LazyMcpSection,
  LazyNotificationsPanel,
  LazyProvidersSection,
  LazySchedulesSection,
  LazyTenantSection,
  LazyWorkspacePage,
} from './RoutePrimitives';
import coreSearchKeywords from './settingsSearchKeywords.json';

export type SettingsSearchDestination =
  | { readonly kind: 'settings'; readonly section: string; readonly query?: SettingsHrefQuery }
  | { readonly kind: 'route'; readonly href: string }
  | { readonly kind: 'action'; readonly onSelect: () => void };

export interface SettingsSearchEntry {
  /** Explicit unique identifier (used as React key and option identity; never derive key from destination). */
  readonly id: string;
  /** Matches a SettingsNavItem.id or a standalone group identifier for route/action entries. */
  readonly sectionId: string;
  /** Active-locale primary label displayed in search results and highlighted on match. */
  readonly label: string;
  /** Breadcrumb parent label (for example Account or Team). */
  readonly sectionLabel: string;
  /** Optional sub-tab breadcrumb label (for example Security, Profile, or Preferences). */
  readonly subLabel?: string;
  /** Concise cross-locale synonyms and abbreviations (zero async locale fetching during render). */
  readonly keywords?: readonly string[];
  readonly destination: SettingsSearchDestination;
  /** Optional feature/role gate; unmet entries are omitted from search results. */
  readonly gate?: FeatureRoleGate;
  /** Optional explicit access-denied flag for custom host-composed access checks. */
  readonly accessDenied?: boolean;
  /** When true, include this entry only in mobile viewports. */
  readonly mobileOnly?: boolean;
  /** When true, include this entry only in desktop viewports. */
  readonly desktopOnly?: boolean;
  /** Optional chunk preloader invoked on highlight, hover, or focus. */
  readonly preload?: () => void;
}

export type TextHighlightRange = readonly [start: number, end: number];

export interface SettingsSearchMatch {
  readonly entry: SettingsSearchEntry;
  /** Deterministic relevance score (lower is better). */
  readonly score: number;
  /** Sorted, non-overlapping UTF-16 [start, end) ranges in `entry.label` for visual highlighting. */
  readonly matchRanges: readonly TextHighlightRange[];
}

export interface SearchSettingsOptions {
  readonly capabilities?: SiteCapabilities;
  readonly currentRole?: string;
  readonly isMobile?: boolean;
  /** Optional maximum number of matches to return. */
  readonly limit?: number;
}

export interface BuildCoreSettingsSearchEntriesContext {
  readonly capabilities?: SiteCapabilities;
  readonly currentRole?: string;
  readonly activeTenantId?: string | null;
}

const COMBINING_DIACRITICS_RE = /[\u0300-\u036f]/g;
const COMBINING_MARK_OR_HALFWIDTH_VOICED_RE = /^(?:\p{Mn}|[\uff9e\uff9f])$/u;
const NON_ALNUM_RUN_RE = /[^\p{L}\p{N}]+/gu;
const ALNUM_CHAR_RE = /^[\p{L}\p{N}]$/u;
const QUERY_TERM_SPLIT_RE = /[\s\u203a>\u2192/|,;\uff0c\u3001]+/u;

const LABEL_SCORES = {
  exact: 0,
  prefix: 10,
  boundary: 20,
  substring: 42,
} as const;

const KEYWORD_SCORES = {
  exact: 25,
  prefix: 32,
  boundary: 36,
  substring: 55,
} as const;

const BREADCRUMB_SCORES = {
  exact: 60,
  prefix: 65,
  boundary: 68,
  substring: 75,
} as const;

const SECTION_ID_SCORES = {
  exact: 80,
  prefix: 82,
  boundary: 84,
  substring: 85,
} as const;

interface ScoreTier {
  readonly exact: number;
  readonly prefix: number;
  readonly boundary: number;
  readonly substring: number;
}

interface IndexedText {
  readonly words: readonly string[];
  readonly compact: string;
}

interface IndexedLabel {
  readonly normalized: string;
  readonly map: readonly TextHighlightRange[];
  readonly compactNormalized: string;
  readonly compactMap: readonly TextHighlightRange[];
}

/**
 * Normalizes text for locale-friendly settings search: NFKC compatibility folding,
 * Latin diacritic stripping (preserving Japanese kana voiced marks), NFC recomposition, and lowercasing.
 */
export function normalizeSearchText(value: string): string {
  return value.normalize('NFKC').normalize('NFD').replace(COMBINING_DIACRITICS_RE, '').normalize('NFC').toLowerCase();
}

function toCompact(normalized: string): string {
  return normalized.replace(NON_ALNUM_RUN_RE, '');
}

function indexText(raw: string | undefined): IndexedText {
  if (!raw) {
    return { words: [], compact: '' };
  }
  const normalized = normalizeSearchText(raw).trim();
  if (!normalized) {
    return { words: [], compact: '' };
  }
  const words = normalized.split(NON_ALNUM_RUN_RE).filter((word) => word.length > 0);
  return {
    words,
    compact: words.join(''),
  };
}

function matchesAtWordBoundary(words: readonly string[], targetCompact: string): boolean {
  for (let i = 0; i < words.length; i += 1) {
    if (words.slice(i).join('').startsWith(targetCompact)) {
      return true;
    }
  }
  return false;
}

function scoreIndexedText(field: IndexedText, targetCompact: string, tiers: ScoreTier): number | null {
  if (!field.compact || !targetCompact) {
    return null;
  }
  if (field.compact === targetCompact) {
    return tiers.exact;
  }
  if (field.compact.startsWith(targetCompact)) {
    return tiers.prefix;
  }
  if (matchesAtWordBoundary(field.words, targetCompact)) {
    return tiers.boundary;
  }
  if (field.compact.includes(targetCompact)) {
    return tiers.substring;
  }
  return null;
}

interface ParsedQuery {
  readonly normalizedFull: string;
  readonly compactFull: string;
  readonly normalizedTerms: readonly string[];
  readonly compactTerms: readonly string[];
}

function parseQuery(rawQuery: string): ParsedQuery | null {
  const trimmed = rawQuery.trim();
  if (trimmed.length === 0) {
    return null;
  }
  const normalizedFull = normalizeSearchText(trimmed).replace(/\s+/g, ' ').trim();
  const rawTerms = normalizedFull.split(QUERY_TERM_SPLIT_RE).filter((part) => part.length > 0);
  const normalizedTerms: string[] = [];
  const compactTerms: string[] = [];
  for (const term of rawTerms) {
    const compact = toCompact(term);
    if (compact.length > 0) {
      normalizedTerms.push(term);
      compactTerms.push(compact);
    }
  }
  if (compactTerms.length === 0) {
    return null;
  }
  return {
    normalizedFull,
    compactFull: compactTerms.join(''),
    normalizedTerms,
    compactTerms,
  };
}

function indexLabelForHighlight(label: string): IndexedLabel {
  const units = Array.from(label);
  let normalized = '';
  const map: TextHighlightRange[] = [];
  let compactNormalized = '';
  const compactMap: TextHighlightRange[] = [];

  let offset = 0;
  for (let idx = 0; idx < units.length; idx += 1) {
    const start = offset;
    let chunk = units[idx] ?? '';
    offset += chunk.length;
    while (idx + 1 < units.length && COMBINING_MARK_OR_HALFWIDTH_VOICED_RE.test(units[idx + 1] ?? '')) {
      idx += 1;
      const mark = units[idx] ?? '';
      chunk += mark;
      offset += mark.length;
    }
    const end = offset;
    const piece = normalizeSearchText(chunk);
    for (const pieceChar of piece) {
      for (let i = 0; i < pieceChar.length; i += 1) {
        map.push([start, end]);
      }
      normalized += pieceChar;
      if (ALNUM_CHAR_RE.test(pieceChar)) {
        for (let i = 0; i < pieceChar.length; i += 1) {
          compactMap.push([start, end]);
        }
        compactNormalized += pieceChar;
      }
    }
  }

  return { normalized, map, compactNormalized, compactMap };
}

function mergeHighlightRanges(ranges: readonly TextHighlightRange[]): readonly TextHighlightRange[] {
  if (ranges.length <= 1) {
    return ranges;
  }
  const sorted = [...ranges].toSorted((a, b) => a[0] - b[0] || a[1] - b[1]);
  const merged: TextHighlightRange[] = [];
  for (const range of sorted) {
    const prev = merged[merged.length - 1];
    if (prev && range[0] <= prev[1]) {
      merged[merged.length - 1] = [prev[0], Math.max(prev[1], range[1])];
    } else {
      merged.push(range);
    }
  }
  return merged;
}

function mapSpanToOriginal(
  map: readonly TextHighlightRange[],
  matchStart: number,
  matchLength: number,
): TextHighlightRange | null {
  if (matchStart < 0 || matchLength <= 0) {
    return null;
  }
  const first = map[matchStart];
  const last = map[matchStart + matchLength - 1];
  if (!first || !last) {
    return null;
  }
  return [first[0], last[1]];
}

/**
 * Computes UTF-16 code-unit highlight ranges in `label` for a normalized query without
 * splitting surrogate pairs or combining diacritic sequences.
 */
export function computeHighlightRanges(label: string, query: string): readonly TextHighlightRange[] {
  const parsed = parseQuery(query);
  if (!parsed || !label) {
    return [];
  }
  const indexed = indexLabelForHighlight(label);

  const directFullPos = indexed.normalized.indexOf(parsed.normalizedFull);
  if (directFullPos >= 0) {
    const mapped = mapSpanToOriginal(indexed.map, directFullPos, parsed.normalizedFull.length);
    if (mapped) {
      return [mapped];
    }
  }

  const ranges: TextHighlightRange[] = [];
  for (let i = 0; i < parsed.normalizedTerms.length; i += 1) {
    const termNorm = parsed.normalizedTerms[i] ?? '';
    const termCompact = parsed.compactTerms[i] ?? '';
    const directPos = indexed.normalized.indexOf(termNorm);
    if (directPos >= 0) {
      const mapped = mapSpanToOriginal(indexed.map, directPos, termNorm.length);
      if (mapped) {
        ranges.push(mapped);
        continue;
      }
    }
    const compactPos = indexed.compactNormalized.indexOf(termCompact);
    if (compactPos >= 0) {
      const mapped = mapSpanToOriginal(indexed.compactMap, compactPos, termCompact.length);
      if (mapped) {
        ranges.push(mapped);
      }
    }
  }

  return mergeHighlightRanges(ranges);
}

/** Evaluates viewport, explicit denial, and feature/role gates for a search entry. */
export function isSettingsSearchEntryAvailable(
  entry: SettingsSearchEntry,
  options: SearchSettingsOptions = {},
): boolean {
  if (entry.accessDenied) {
    return false;
  }
  const isMobile = Boolean(options.isMobile);
  if (entry.mobileOnly && !isMobile) {
    return false;
  }
  if (entry.desktopOnly && isMobile) {
    return false;
  }
  if (entry.gate && !hasFeatureRoleAccess(entry.gate, options.capabilities, options.currentRole)) {
    return false;
  }
  return true;
}

function minNullable(values: readonly (number | null)[]): number | null {
  let best: number | null = null;
  for (const value of values) {
    if (value !== null && (best === null || value < best)) {
      best = value;
    }
  }
  return best;
}

interface IndexedEntryFields {
  readonly label: IndexedText;
  readonly keywords: readonly IndexedText[];
  readonly breadcrumbs: readonly IndexedText[];
  readonly sectionId: IndexedText;
}

function indexEntryFields(entry: SettingsSearchEntry): IndexedEntryFields {
  return {
    label: indexText(entry.label),
    keywords: (entry.keywords ?? []).map((kw) => indexText(kw)),
    breadcrumbs: [indexText(entry.subLabel), indexText(entry.sectionLabel)],
    sectionId: indexText(entry.sectionId),
  };
}

function scoreCompactAgainstEntry(fields: IndexedEntryFields, targetCompact: string): number | null {
  const labelScore = scoreIndexedText(fields.label, targetCompact, LABEL_SCORES);
  const keywordScore = minNullable(fields.keywords.map((kw) => scoreIndexedText(kw, targetCompact, KEYWORD_SCORES)));
  const breadcrumbScore = minNullable(
    fields.breadcrumbs.map((bc) => scoreIndexedText(bc, targetCompact, BREADCRUMB_SCORES)),
  );
  const sectionIdScore = scoreIndexedText(fields.sectionId, targetCompact, SECTION_ID_SCORES);
  return minNullable([labelScore, keywordScore, breadcrumbScore, sectionIdScore]);
}

function scoreEntry(entry: SettingsSearchEntry, parsed: ParsedQuery): number | null {
  const fields = indexEntryFields(entry);
  const termScores: number[] = [];
  for (const termCompact of parsed.compactTerms) {
    const score = scoreCompactAgainstEntry(fields, termCompact);
    if (score === null) {
      return null;
    }
    termScores.push(score);
  }

  if (termScores.length === 1) {
    return termScores[0] ?? null;
  }

  const fullScore = scoreCompactAgainstEntry(fields, parsed.compactFull);
  const avgScore = termScores.reduce((sum, value) => sum + value, 0) / termScores.length;
  if (fullScore !== null) {
    return Math.min(fullScore, avgScore);
  }
  return avgScore + 2;
}

/**
 * Performs deterministic, zero-side-effect filtering and relevance ranking across settings search entries.
 * Returns `[]` when `query` is empty or whitespace-only.
 */
export function searchSettingsEntries(
  entries: readonly SettingsSearchEntry[],
  query: string,
  options: SearchSettingsOptions = {},
): readonly SettingsSearchMatch[] {
  const parsed = parseQuery(query);
  if (!parsed) {
    return [];
  }

  const seenIds = new Set<string>();
  const ranked: { readonly match: SettingsSearchMatch; readonly order: number }[] = [];
  for (let idx = 0; idx < entries.length; idx += 1) {
    const entry = entries[idx];
    if (!entry || seenIds.has(entry.id)) {
      continue;
    }
    seenIds.add(entry.id);
    if (!isSettingsSearchEntryAvailable(entry, options)) {
      continue;
    }
    const score = scoreEntry(entry, parsed);
    if (score === null) {
      continue;
    }
    ranked.push({
      order: idx,
      match: {
        entry,
        score,
        matchRanges: computeHighlightRanges(entry.label, query),
      },
    });
  }

  ranked.sort((a, b) => a.match.score - b.match.score || a.order - b.order);

  const limited = options.limit !== undefined && options.limit >= 0 ? ranked.slice(0, options.limit) : ranked;
  return limited.map((item) => item.match);
}

const preloadTeam = () => void LazyTenantSection.preload();
const preloadAccount = () => void LazyAccountSection.preload();
const preloadNotifications = () => void LazyNotificationsPanel.preload();
const preloadAppearance = () => void LazyAppearanceSection.preload();
const preloadAbout = () => void LazyAboutSection.preload();

/**
 * Builds the core settings search index for the deployment, tenant and role.
 */
export function buildCoreSettingsSearchEntries(
  m: PortalMessages,
  ctx?: BuildCoreSettingsSearchEntriesContext,
): readonly SettingsSearchEntry[] {
  const hasCapabilitiesContext = ctx !== undefined && 'capabilities' in ctx;
  const hasTenantContext = ctx !== undefined && 'activeTenantId' in ctx;
  const multiTenant = hasCapabilitiesContext ? isMultiTenantDeployment(ctx.capabilities) : true;
  const supportsPassword = hasCapabilitiesContext
    ? parseAuthCapabilities(ctx.capabilities, false).supportsPassword
    : true;
  const hasActiveTenant = hasTenantContext ? Boolean(ctx.activeTenantId) : true;

  const teamLabel = m.nav_tenant();
  const accountLabel = m.nav_account();
  const notificationsLabel = m.nav_notifications();
  const appearanceLabel = m.nav_appearance();
  const aboutLabel = m.nav_about();

  return [
    {
      id: 'team.general',
      sectionId: 'team',
      label: m.tenant_infoSection(),
      sectionLabel: teamLabel,
      keywords: multiTenant
        ? [...coreSearchKeywords['team.general'], ...coreSearchKeywords['team.general.slug']]
        : coreSearchKeywords['team.general'],
      destination: { kind: 'settings', section: 'team', query: { focus: 'team.general' } },
      preload: preloadTeam,
    },
    {
      id: 'team.create',
      sectionId: 'team',
      label: m.tenant_createTenant(),
      sectionLabel: teamLabel,
      keywords: coreSearchKeywords['team.create'],
      destination: { kind: 'settings', section: 'team', query: { modal: 'create-team' } },
      accessDenied: !multiTenant,
      preload: preloadTeam,
    },
    {
      id: 'team.members',
      sectionId: 'team',
      label: m.tenant_membersSection(),
      sectionLabel: teamLabel,
      keywords: coreSearchKeywords['team.members'],
      destination: { kind: 'settings', section: 'team', query: { focus: 'team.members' } },
      accessDenied: !hasActiveTenant,
      preload: preloadTeam,
    },
    {
      id: 'team.invite',
      sectionId: 'team',
      label: m.tenant_inviteMember(),
      sectionLabel: teamLabel,
      keywords: coreSearchKeywords['team.invite'],
      destination: { kind: 'settings', section: 'team', query: { modal: 'invite' } },
      gate: { requiredRoles: ['OWNER', 'ADMIN'] },
      accessDenied: !hasActiveTenant,
      preload: preloadTeam,
    },
    {
      id: 'team.invitations',
      sectionId: 'team',
      label: m.tenant_invitationsSection(),
      sectionLabel: teamLabel,
      keywords: coreSearchKeywords['team.invitations'],
      destination: { kind: 'settings', section: 'team', query: { focus: 'team.invitations' } },
      accessDenied: !hasActiveTenant,
      preload: preloadTeam,
    },
    {
      id: 'team.api-keys',
      sectionId: 'team',
      label: m.tenant_apiKeysSection(),
      sectionLabel: teamLabel,
      keywords: coreSearchKeywords['team.api-keys'],
      destination: { kind: 'settings', section: 'team', query: { focus: 'team.api-keys' } },
      accessDenied: !hasActiveTenant,
      preload: preloadTeam,
    },
    {
      id: 'team.lifecycle',
      sectionId: 'team',
      label: m.tenant_lifecycleSection(),
      sectionLabel: teamLabel,
      keywords: coreSearchKeywords['team.lifecycle'],
      destination: { kind: 'settings', section: 'team', query: { focus: 'team.lifecycle' } },
      accessDenied: !hasActiveTenant || !multiTenant,
      preload: preloadTeam,
    },
    {
      id: 'providers.overview',
      sectionId: 'providers',
      label: m.chat_provider_title(),
      sectionLabel: teamLabel,
      keywords: coreSearchKeywords['providers.overview'],
      destination: { kind: 'settings', section: 'providers' },
      accessDenied: !hasActiveTenant,
      preload: () => void LazyProvidersSection.preload(),
    },
    {
      id: 'mcp.overview',
      sectionId: 'mcp',
      label: m.mcp_title(),
      sectionLabel: teamLabel,
      keywords: coreSearchKeywords['mcp.overview'],
      destination: { kind: 'settings', section: 'mcp' },
      accessDenied: !hasActiveTenant,
      preload: () => void LazyMcpSection.preload(),
    },
    {
      id: 'schedules.overview',
      sectionId: 'schedules',
      label: m.schedule_title(),
      sectionLabel: teamLabel,
      keywords: coreSearchKeywords['schedules.overview'],
      destination: { kind: 'settings', section: 'schedules' },
      accessDenied: !hasActiveTenant,
      preload: () => void LazySchedulesSection.preload(),
    },
    {
      id: 'workspaces.overview',
      sectionId: 'workspaces',
      label: m.settings_workspaces(),
      sectionLabel: teamLabel,
      keywords: coreSearchKeywords['workspaces.overview'],
      destination: { kind: 'settings', section: 'workspaces' },
      accessDenied: !hasActiveTenant,
      preload: () => void LazyWorkspacePage.preload(),
    },
    {
      id: 'account.profile',
      sectionId: 'account',
      label: m.account_profileSection(),
      sectionLabel: accountLabel,
      keywords: coreSearchKeywords['account.profile'],
      destination: { kind: 'settings', section: 'account', query: { focus: 'account.profile' } },
      preload: preloadAccount,
    },
    {
      id: 'account.email',
      sectionId: 'account',
      label: m.account_emailChangeSection(),
      sectionLabel: accountLabel,
      keywords: coreSearchKeywords['account.email'],
      destination: { kind: 'settings', section: 'account', query: { focus: 'account.email' } },
      gate: { requiredFeatures: [FEATURE_IAM_EMAIL_CHANGE] },
      preload: preloadAccount,
    },
    {
      id: 'account.oauth',
      sectionId: 'account',
      label: m.account_oauthSection(),
      sectionLabel: accountLabel,
      keywords: coreSearchKeywords['account.oauth'],
      destination: { kind: 'settings', section: 'account', query: { focus: 'account.oauth' } },
      preload: preloadAccount,
    },
    {
      id: 'account.danger',
      sectionId: 'account',
      label: m.account_deleteAccount(),
      sectionLabel: accountLabel,
      keywords: [m.account_dangerSection(), ...coreSearchKeywords['account.danger']],
      destination: { kind: 'settings', section: 'account', query: { focus: 'account.danger' } },
      preload: preloadAccount,
    },
    {
      id: 'account.password',
      sectionId: 'account',
      label: m.account_passwordSection(),
      sectionLabel: accountLabel,
      keywords: coreSearchKeywords['account.password'],
      destination: {
        kind: 'settings',
        section: 'account',
        query: { focus: 'account.security.password' },
      },
      accessDenied: !supportsPassword,
      preload: preloadAccount,
    },
    {
      id: 'account.mfa',
      sectionId: 'account',
      label: m.account_mfaSection(),
      sectionLabel: accountLabel,
      keywords: coreSearchKeywords['account.mfa'],
      destination: { kind: 'settings', section: 'account', query: { focus: 'account.security.mfa' } },
      preload: preloadAccount,
    },
    {
      id: 'account.passkeys',
      sectionId: 'account',
      label: m.account_passkeysSection(),
      sectionLabel: accountLabel,
      subLabel: m.account_mfaSection(),
      keywords: coreSearchKeywords['account.passkeys'],
      destination: {
        kind: 'settings',
        section: 'account',
        query: { focus: 'account.security.passkeys' },
      },
      gate: { requiredFeatures: [FEATURE_IAM_PASSKEY] },
      preload: preloadAccount,
    },
    {
      id: 'account.sessions',
      sectionId: 'account',
      label: m.account_sessionsSection(),
      sectionLabel: accountLabel,
      keywords: coreSearchKeywords['account.sessions'],
      destination: {
        kind: 'settings',
        section: 'account',
        query: { focus: 'account.security.sessions' },
      },
      preload: preloadAccount,
    },
    {
      id: 'account.tokens',
      sectionId: 'account',
      label: m.account_patsSection(),
      sectionLabel: accountLabel,
      keywords: coreSearchKeywords['account.tokens'],
      destination: { kind: 'settings', section: 'account', query: { focus: 'account.tokens' } },
      preload: preloadAccount,
    },
    {
      id: 'notifications.inbox',
      sectionId: 'notifications',
      label: m.notifications_inboxTab(),
      sectionLabel: notificationsLabel,
      keywords: coreSearchKeywords['notifications.inbox'],
      destination: {
        kind: 'settings',
        section: 'notifications',
        query: { tab: 'inbox', focus: 'notifications.inbox' },
      },
      preload: preloadNotifications,
    },
    {
      id: 'notifications.preferences',
      sectionId: 'notifications',
      label: m.notifications_preferencesTab(),
      sectionLabel: notificationsLabel,
      keywords: coreSearchKeywords['notifications.preferences'],
      destination: {
        kind: 'settings',
        section: 'notifications',
        query: { tab: 'preferences', focus: 'notifications.preferences' },
      },
      preload: preloadNotifications,
    },
    {
      id: 'appearance.locale',
      sectionId: 'appearance',
      label: m.appearance_languageLabel(),
      sectionLabel: appearanceLabel,
      keywords: coreSearchKeywords['appearance.locale'],
      destination: { kind: 'settings', section: 'appearance', query: { focus: 'appearance.locale' } },
      preload: preloadAppearance,
    },
    {
      id: 'appearance.theme',
      sectionId: 'appearance',
      label: m.appearance_themeLabel(),
      sectionLabel: appearanceLabel,
      keywords: coreSearchKeywords['appearance.theme'],
      destination: { kind: 'settings', section: 'appearance', query: { focus: 'appearance.theme' } },
      preload: preloadAppearance,
    },
    {
      id: 'about.overview',
      sectionId: 'about',
      label: aboutLabel,
      sectionLabel: aboutLabel,
      keywords: coreSearchKeywords['about.overview'],
      destination: { kind: 'settings', section: 'about' },
      preload: preloadAbout,
    },
  ];
}

export function useCoreSettingsSearchEntries(
  ctx?: BuildCoreSettingsSearchEntriesContext,
): readonly SettingsSearchEntry[] {
  const m = useMessages();
  return buildCoreSettingsSearchEntries(m, ctx);
}
