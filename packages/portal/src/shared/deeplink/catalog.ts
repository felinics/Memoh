import { sanitizeReturnTo } from './safeReturnTo';

export const PORTAL_ROUTE_PATHS = {
  login: '/login',
  loginMfa: '/login/mfa',
  loginMagic: '/login/magic',
  loginHelp: '/login/help',
  signupComplete: '/signup/complete',
  device: '/device',
  tenantInvite: '/teams/invites/:token',
  settingsEmailChange: '/settings/email-change',
  chat: '/chat',
  notifications: '/notifications',
  settingsAccount: '/settings/account',
  settingsTenant: '/settings/team',
  settingsProviders: '/settings/providers',
  settingsMcp: '/settings/mcp',
  settingsSchedules: '/settings/schedules',
  settingsWorkspaces: '/settings/workspaces',
  settingsNotifications: '/settings/notifications',
  settingsAppearance: '/settings/appearance',
  settingsAbout: '/settings/about',
} as const;
export type PortalRoutePath = (typeof PORTAL_ROUTE_PATHS)[keyof typeof PORTAL_ROUTE_PATHS];

export const LEGACY_WORKSPACE_ROUTE_PATH = '/workspace';
export const SETTINGS_PATH_PREFIX = '/settings';
export const TENANT_INVITE_PATH_PREFIX = '/teams/invites/';
export const PUBLIC_SETTINGS_PATHS = [PORTAL_ROUTE_PATHS.settingsEmailChange] as const;

export const OSS_SETTINGS_SECTIONS = [
  'account',
  'team',
  'providers',
  'mcp',
  'schedules',
  'workspaces',
  'notifications',
  'appearance',
  'about',
] as const;
export type OssSettingsSection = (typeof OSS_SETTINGS_SECTIONS)[number];

export const DEFAULT_SETTINGS_SECTION: OssSettingsSection = 'account';

export const OSS_NOTIFICATIONS_TABS = ['inbox', 'preferences'] as const;
export type OssNotificationsTab = (typeof OSS_NOTIFICATIONS_TABS)[number];

export const OSS_NOTIFICATIONS_FILTERS = ['all', 'unread'] as const;
export type OssNotificationsFilter = (typeof OSS_NOTIFICATIONS_FILTERS)[number];

export const OSS_ACCOUNT_MODALS = ['mfa-setup'] as const;
export type OssAccountModal = (typeof OSS_ACCOUNT_MODALS)[number];

export const OSS_TENANT_MODALS = ['invite', 'create-team'] as const;
export type OssTenantModal = (typeof OSS_TENANT_MODALS)[number];

export const OSS_LOGIN_HELP_TOPICS = [
  'otp',
  'mfa',
  'email-change',
  'team-suspended',
  'owner-unreachable',
  'account-access',
] as const;
export type LoginHelpTopic = (typeof OSS_LOGIN_HELP_TOPICS)[number];

const NOTIFICATIONS_ANCHORS = ['notifications.inbox', 'notifications.preferences'] as const;
const ACCOUNT_ANCHORS = [
  'account.profile',
  'account.email',
  'account.oauth',
  'account.danger',
  'account.security.password',
  'account.security.mfa',
  'account.security.passkeys',
  'account.security.sessions',
  'account.tokens',
] as const;
const TENANT_ANCHORS = ['team.general', 'team.members', 'team.invitations', 'team.api-keys', 'team.lifecycle'] as const;
const APPEARANCE_ANCHORS = ['appearance.theme', 'appearance.locale'] as const;

export const OSS_DEEP_LINK_ANCHORS = [
  ...NOTIFICATIONS_ANCHORS,
  ...ACCOUNT_ANCHORS,
  ...TENANT_ANCHORS,
  ...APPEARANCE_ANCHORS,
] as const;
export type OssDeepLinkAnchor = (typeof OSS_DEEP_LINK_ANCHORS)[number];

const MAX_SEARCH_VALUE_LEN = 512;
const RESERVED_OBJECT_KEYS: ReadonlySet<string> = new Set(['__proto__', 'constructor', 'prototype']);

export type DeepLinkQueryValue = string | number | boolean | null | undefined;
export type DeepLinkQuery = Readonly<Record<string, DeepLinkQueryValue>>;

export interface PortalSettingsSearch {
  readonly tab?: string;
  readonly modal?: string;
  readonly focus?: string;
  readonly filter?: string;
  readonly team_id?: string;
  readonly [key: string]: string | undefined;
}

export interface AccountSettingsSearch {
  readonly modal?: OssAccountModal;
  readonly focus?: (typeof ACCOUNT_ANCHORS)[number];
  readonly team_id?: string;
  /** Machine-readable error code appended by the OAuth link callback redirect. */
  readonly error?: string;
  /** Provider id appended by the OAuth link callback redirect after a successful link. */
  readonly oauth_linked?: string;
}

export interface TenantSettingsSearch {
  readonly modal?: OssTenantModal;
  readonly focus?: (typeof TENANT_ANCHORS)[number];
  readonly team_id?: string;
}

export interface NotificationsSearch {
  readonly tab?: OssNotificationsTab;
  readonly filter?: OssNotificationsFilter;
  readonly focus?: (typeof NOTIFICATIONS_ANCHORS)[number];
  readonly team_id?: string;
}

export interface AppearanceSettingsSearch {
  readonly focus?: (typeof APPEARANCE_ANCHORS)[number];
  readonly team_id?: string;
}

export interface ParsedSettingsPathname {
  readonly isSettingsRoute: boolean;
  readonly section: string | null;
}

export interface SettingsHrefQuery {
  readonly tab?: string;
  readonly modal?: string;
  readonly focus?: string;
  readonly filter?: string;
  readonly team_id?: string;
  readonly [key: string]: DeepLinkQueryValue;
}

export type NotificationsHrefQuery = {
  readonly tab?: OssNotificationsTab;
  readonly filter?: OssNotificationsFilter;
  readonly focus?: (typeof NOTIFICATIONS_ANCHORS)[number];
  readonly team_id?: string;
};

export type LoginHrefQuery = {
  readonly return_to?: string;
  readonly outcome?: string;
  readonly error?: string;
  readonly invite_token?: string;
  readonly signup_invite_code?: string;
};

export type LoginMfaHrefQuery = {
  readonly return_to?: string;
  readonly methods?: string;
};

export type LoginMagicHrefQuery = {
  readonly return_to?: string;
  readonly invite_token?: string;
  readonly signup_invite_code?: string;
};

export type LoginHelpHrefQuery = {
  readonly topic?: LoginHelpTopic;
  readonly return_to?: string;
};

export interface LoginHelpSearch {
  readonly topic?: LoginHelpTopic;
  readonly return_to?: string;
}

export type DeviceHrefQuery = {
  readonly user_code?: string;
  readonly team_id?: string;
};

export interface DeepLinkCatalogEntry {
  readonly id: string;
  readonly path: string;
  readonly allowedParams: readonly string[];
  readonly anchors: readonly string[];
  readonly modals: readonly string[];
}

function hasControlChars(value: string): boolean {
  for (let i = 0; i < value.length; i += 1) {
    const code = value.charCodeAt(i);
    if (code <= 0x1f || code === 0x7f) {
      return true;
    }
  }
  return false;
}

/**
 * Extracts a safe, trimmed, non-empty string query parameter or returns undefined.
 */
export function readSearchString(value: unknown): string | undefined {
  if (typeof value !== 'string') return undefined;
  const trimmed = value.trim();
  if (!trimmed || trimmed.length > MAX_SEARCH_VALUE_LEN || hasControlChars(trimmed)) {
    return undefined;
  }
  return trimmed;
}

/**
 * Validates a query parameter against a fixed enum list, sanitizing invalid values to undefined.
 */
export function sanitizeEnumParam<T extends string>(value: unknown, allowed: readonly T[]): T | undefined {
  const normalized = readSearchString(value);
  if (!normalized) return undefined;
  return allowed.find((item) => item === normalized);
}

/**
 * Converts a URL search string (with or without leading '?') into a plain record for parsers.
 */
export function searchStrToRecord(searchStr: string | null | undefined): Record<string, string> {
  const out: Record<string, string> = {};
  if (!searchStr) return out;
  const normalized = searchStr.startsWith('?') ? searchStr.slice(1) : searchStr;
  if (!normalized) return out;
  const params = new URLSearchParams(normalized);
  for (const [key, value] of params.entries()) {
    if (!RESERVED_OBJECT_KEYS.has(key) && !(key in out)) {
      out[key] = value;
    }
  }
  return out;
}

/**
 * Sanitizes route-level settings search params without throwing.
 * Keeps canonical keys (tab, modal, focus, filter, team_id) and preserves additional safe string
 * parameters so host-composed settings sections can read their own query parameters.
 */
export function parseSettingsRouteSearch(search: Record<string, unknown>): PortalSettingsSearch {
  const result: Record<string, string | undefined> = {};
  for (const [key, rawValue] of Object.entries(search)) {
    if (RESERVED_OBJECT_KEYS.has(key)) continue;
    const clean = readSearchString(rawValue);
    if (clean !== undefined) {
      result[key] = clean;
    }
  }
  return result;
}

const ERROR_CODE_PATTERN = /^[a-z][a-z0-9_.]{0,127}$/;
const PROVIDER_ID_PATTERN = /^[a-z0-9][a-z0-9_-]{0,63}$/;

function readPatternParam(value: unknown, pattern: RegExp): string | undefined {
  const normalized = readSearchString(value);
  return normalized !== undefined && pattern.test(normalized) ? normalized : undefined;
}

export function parseAccountSettingsSearch(search: Record<string, unknown>): AccountSettingsSearch {
  const modal = sanitizeEnumParam(search.modal, OSS_ACCOUNT_MODALS);
  const focus = sanitizeEnumParam(search.focus, ACCOUNT_ANCHORS);
  const tenantId = readSearchString(search.team_id);
  const error = readPatternParam(search.error, ERROR_CODE_PATTERN);
  const oauthLinked = readPatternParam(search.oauth_linked, PROVIDER_ID_PATTERN);
  return {
    ...(modal !== undefined ? { modal } : {}),
    ...(focus !== undefined ? { focus } : {}),
    ...(tenantId !== undefined ? { team_id: tenantId } : {}),
    ...(error !== undefined ? { error } : {}),
    ...(oauthLinked !== undefined ? { oauth_linked: oauthLinked } : {}),
  };
}

export function parseTenantSettingsSearch(search: Record<string, unknown>): TenantSettingsSearch {
  const modal = sanitizeEnumParam(search.modal, OSS_TENANT_MODALS);
  const focus = sanitizeEnumParam(search.focus, TENANT_ANCHORS);
  const tenantId = readSearchString(search.team_id);
  return {
    ...(modal !== undefined ? { modal } : {}),
    ...(focus !== undefined ? { focus } : {}),
    ...(tenantId !== undefined ? { team_id: tenantId } : {}),
  };
}

export function parseNotificationsSearch(search: Record<string, unknown>): NotificationsSearch {
  const tab = sanitizeEnumParam(search.tab, OSS_NOTIFICATIONS_TABS);
  const filter = sanitizeEnumParam(search.filter, OSS_NOTIFICATIONS_FILTERS);
  const focus = sanitizeEnumParam(search.focus, NOTIFICATIONS_ANCHORS);
  const tenantId = readSearchString(search.team_id);
  return {
    ...(tab !== undefined ? { tab } : {}),
    ...(filter !== undefined ? { filter } : {}),
    ...(focus !== undefined ? { focus } : {}),
    ...(tenantId !== undefined ? { team_id: tenantId } : {}),
  };
}

export function parseAppearanceSettingsSearch(search: Record<string, unknown>): AppearanceSettingsSearch {
  const focus = sanitizeEnumParam(search.focus, APPEARANCE_ANCHORS);
  const tenantId = readSearchString(search.team_id);
  return {
    ...(focus !== undefined ? { focus } : {}),
    ...(tenantId !== undefined ? { team_id: tenantId } : {}),
  };
}

export function parseLoginHelpSearch(search: Record<string, unknown>): LoginHelpSearch {
  const rawTopic = readSearchString(search.topic)?.toLowerCase();
  const topic = rawTopic !== undefined ? sanitizeEnumParam(rawTopic, OSS_LOGIN_HELP_TOPICS) : undefined;
  const rawReturnTo = readSearchString(search.return_to);
  const safeReturnTo = rawReturnTo ? sanitizeReturnTo(rawReturnTo) : undefined;
  return {
    ...(topic !== undefined ? { topic } : {}),
    ...(safeReturnTo && safeReturnTo !== '/' ? { return_to: safeReturnTo } : {}),
  };
}

export function inferNotificationsTabFromSearch(search: NotificationsSearch, hash?: string): OssNotificationsTab {
  if (search.tab) return search.tab;
  const targetAnchor = search.focus ?? hash?.replace(/^#/, '').trim();
  if (targetAnchor === 'notifications.preferences') return 'preferences';
  return 'inbox';
}

export function isOssSettingsSection(section: string): section is OssSettingsSection {
  return (OSS_SETTINGS_SECTIONS as readonly string[]).includes(section);
}

/**
 * Parses a canonical pathname for the SettingsOverlay.
 * Excludes public standalone routes under /settings/* such as /settings/email-change.
 */
export function parseSettingsPathname(pathname: string): ParsedSettingsPathname {
  const normalized = pathname.trim().replace(/\/+$/, '') || '/';
  if ((PUBLIC_SETTINGS_PATHS as readonly string[]).includes(normalized)) {
    return { isSettingsRoute: false, section: null };
  }
  if (normalized === SETTINGS_PATH_PREFIX) {
    return { isSettingsRoute: true, section: null };
  }
  if (normalized.startsWith(`${SETTINGS_PATH_PREFIX}/`)) {
    const rawSegment = normalized.slice(SETTINGS_PATH_PREFIX.length + 1).split('/')[0] ?? '';
    let decoded = rawSegment;
    try {
      decoded = decodeURIComponent(rawSegment);
    } catch {
      decoded = rawSegment;
    }
    const clean = decoded.trim();
    return { isSettingsRoute: true, section: clean || null };
  }
  return { isSettingsRoute: false, section: null };
}

/**
 * Builds a canonical relative URL with normalized query parameters and optional hash anchor.
 */
export function buildDeepLinkUrl(path: string, query?: DeepLinkQuery, hash?: string): string {
  const normalizedPath = path.startsWith('/') ? path : `/${path}`;
  const params = new URLSearchParams();
  if (query) {
    for (const [key, value] of Object.entries(query)) {
      if (value === undefined || value === null) continue;
      const serialized = String(value).trim();
      if (!serialized) continue;
      params.set(key, serialized);
    }
  }
  const search = params.toString();
  const cleanHash = hash ? hash.replace(/^#/, '').trim() : '';
  return `${normalizedPath}${search ? `?${search}` : ''}${cleanHash ? `#${cleanHash}` : ''}`;
}

export const ossPortalHref = {
  home(query?: { readonly team_id?: string }): string {
    return buildDeepLinkUrl('/', query);
  },
  settings(section: OssSettingsSection | (string & {}) = DEFAULT_SETTINGS_SECTION, query?: SettingsHrefQuery): string {
    const normalized = section.trim() || DEFAULT_SETTINGS_SECTION;
    return buildDeepLinkUrl(`${SETTINGS_PATH_PREFIX}/${encodeURIComponent(normalized)}`, query);
  },
  notifications(query?: NotificationsHrefQuery): string {
    return buildDeepLinkUrl(PORTAL_ROUTE_PATHS.notifications, query);
  },
  login(query?: LoginHrefQuery): string {
    if (!query) return PORTAL_ROUTE_PATHS.login;
    const safeReturnTo = query.return_to ? sanitizeReturnTo(query.return_to) : undefined;
    return buildDeepLinkUrl(PORTAL_ROUTE_PATHS.login, {
      error: query.error,
      outcome: query.outcome,
      return_to: safeReturnTo && safeReturnTo !== '/' ? safeReturnTo : undefined,
      invite_token: query.invite_token,
      signup_invite_code: query.signup_invite_code,
    });
  },
  loginMfa(query?: LoginMfaHrefQuery): string {
    if (!query) return PORTAL_ROUTE_PATHS.loginMfa;
    const safeReturnTo = query.return_to ? sanitizeReturnTo(query.return_to) : undefined;
    return buildDeepLinkUrl(PORTAL_ROUTE_PATHS.loginMfa, {
      return_to: safeReturnTo && safeReturnTo !== '/' ? safeReturnTo : undefined,
      methods: query.methods,
    });
  },
  loginMagic(query?: LoginMagicHrefQuery): string {
    if (!query) return PORTAL_ROUTE_PATHS.loginMagic;
    const safeReturnTo = query.return_to ? sanitizeReturnTo(query.return_to) : undefined;
    return buildDeepLinkUrl(PORTAL_ROUTE_PATHS.loginMagic, {
      return_to: safeReturnTo && safeReturnTo !== '/' ? safeReturnTo : undefined,
      invite_token: query.invite_token,
      signup_invite_code: query.signup_invite_code,
    });
  },
  loginHelp(query?: LoginHelpHrefQuery): string {
    if (!query) return PORTAL_ROUTE_PATHS.loginHelp;
    const normalizedTopic = query.topic
      ? sanitizeEnumParam(query.topic.trim().toLowerCase(), OSS_LOGIN_HELP_TOPICS)
      : undefined;
    const safeReturnTo = query.return_to ? sanitizeReturnTo(query.return_to) : undefined;
    return buildDeepLinkUrl(PORTAL_ROUTE_PATHS.loginHelp, {
      topic: normalizedTopic,
      return_to: safeReturnTo && safeReturnTo !== '/' ? safeReturnTo : undefined,
    });
  },
  device(query?: DeviceHrefQuery): string {
    return buildDeepLinkUrl(PORTAL_ROUTE_PATHS.device, query);
  },
  tenantInvite(token: string): string {
    return PORTAL_ROUTE_PATHS.tenantInvite.replace(':token', encodeURIComponent(token.trim()));
  },
  emailChange(status?: 'canceled' | 'invalid' | (string & {})): string {
    return buildDeepLinkUrl(PORTAL_ROUTE_PATHS.settingsEmailChange, status ? { status } : undefined);
  },
} as const;

export const OSS_DEEP_LINK_CATALOG: readonly DeepLinkCatalogEntry[] = [
  {
    id: 'home',
    path: '/',
    allowedParams: ['team_id'],
    anchors: [],
    modals: [],
  },
  {
    id: 'chat',
    path: PORTAL_ROUTE_PATHS.chat,
    allowedParams: ['team_id'],
    anchors: [],
    modals: [],
  },
  {
    id: 'login',
    path: PORTAL_ROUTE_PATHS.login,
    allowedParams: ['return_to', 'outcome', 'error', 'invite_token', 'signup_invite_code'],
    anchors: [],
    modals: [],
  },
  {
    id: 'login.mfa',
    path: PORTAL_ROUTE_PATHS.loginMfa,
    allowedParams: ['methods', 'return_to'],
    anchors: [],
    modals: [],
  },
  {
    id: 'login.magic',
    path: PORTAL_ROUTE_PATHS.loginMagic,
    allowedParams: ['return_to', 'invite_token', 'signup_invite_code'],
    anchors: [],
    modals: [],
  },
  {
    id: 'login.help',
    path: PORTAL_ROUTE_PATHS.loginHelp,
    allowedParams: ['topic', 'return_to'],
    anchors: [],
    modals: [],
  },
  {
    id: 'signup.complete',
    path: PORTAL_ROUTE_PATHS.signupComplete,
    allowedParams: ['return_to'],
    anchors: [],
    modals: [],
  },
  {
    id: 'device',
    path: PORTAL_ROUTE_PATHS.device,
    allowedParams: ['user_code', 'team_id'],
    anchors: [],
    modals: [],
  },
  {
    id: 'team.invite',
    path: PORTAL_ROUTE_PATHS.tenantInvite,
    allowedParams: [],
    anchors: [],
    modals: [],
  },
  {
    id: 'settings.email-change',
    path: PORTAL_ROUTE_PATHS.settingsEmailChange,
    allowedParams: ['status'],
    anchors: [],
    modals: [],
  },
  {
    id: 'notifications',
    path: PORTAL_ROUTE_PATHS.notifications,
    allowedParams: ['team_id', 'tab', 'filter', 'focus'],
    anchors: NOTIFICATIONS_ANCHORS,
    modals: [],
  },
  {
    id: 'settings.account',
    path: PORTAL_ROUTE_PATHS.settingsAccount,
    allowedParams: ['team_id', 'modal', 'focus', 'error', 'oauth_linked'],
    anchors: ACCOUNT_ANCHORS,
    modals: OSS_ACCOUNT_MODALS,
  },
  {
    id: 'settings.team',
    path: PORTAL_ROUTE_PATHS.settingsTenant,
    allowedParams: ['team_id', 'modal', 'focus'],
    anchors: TENANT_ANCHORS,
    modals: OSS_TENANT_MODALS,
  },
  {
    id: 'settings.providers',
    path: PORTAL_ROUTE_PATHS.settingsProviders,
    allowedParams: ['team_id'],
    anchors: [],
    modals: [],
  },
  {
    id: 'settings.mcp',
    path: PORTAL_ROUTE_PATHS.settingsMcp,
    allowedParams: ['team_id'],
    anchors: [],
    modals: [],
  },
  {
    id: 'settings.schedules',
    path: PORTAL_ROUTE_PATHS.settingsSchedules,
    allowedParams: ['team_id'],
    anchors: [],
    modals: [],
  },
  {
    id: 'settings.workspaces',
    path: PORTAL_ROUTE_PATHS.settingsWorkspaces,
    allowedParams: ['team_id'],
    anchors: [],
    modals: [],
  },
  {
    id: 'settings.notifications',
    path: PORTAL_ROUTE_PATHS.settingsNotifications,
    allowedParams: ['team_id', 'tab', 'filter', 'focus'],
    anchors: NOTIFICATIONS_ANCHORS,
    modals: [],
  },
  {
    id: 'settings.appearance',
    path: PORTAL_ROUTE_PATHS.settingsAppearance,
    allowedParams: ['team_id', 'focus'],
    anchors: APPEARANCE_ANCHORS,
    modals: [],
  },
  {
    id: 'settings.about',
    path: PORTAL_ROUTE_PATHS.settingsAbout,
    allowedParams: ['team_id'],
    anchors: [],
    modals: [],
  },
];
