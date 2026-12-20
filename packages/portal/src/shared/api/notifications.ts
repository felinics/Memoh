import { getActiveLocale, getMessages, normalizeLocale, type Locale, type PortalMessages } from '#shared/i18n';

/**
 * Built-in OSS notification categories defined by the notifications domain.
 * Kept in 1:1 parity with OSS backend notification category constants.
 */
export const OSS_NOTIFICATION_CATEGORIES = [
  'SECURITY',
  'SERVICE_MANDATORY',
  'ACCOUNT',
  'TENANT',
  'SYSTEM',
  'OPERATIONAL',
] as const;

export type OssNotificationCategory = (typeof OSS_NOTIFICATION_CATEGORIES)[number];

/**
 * Built-in OSS notification preference channels defined by the notifications domain.
 * Kept in 1:1 parity with OSS backend notification channel constants.
 */
export const OSS_NOTIFICATION_CHANNELS = ['in_app'] as const;

export type OssNotificationChannel = (typeof OSS_NOTIFICATION_CHANNELS)[number];

/**
 * Optional host-domain resolver for notification category display labels.
 * Receives the canonical trimmed uppercase category code and active locale.
 * Return a non-empty localized string to override or extend built-in OSS categories,
 * or undefined to fall back to the built-in catalog and safe humanizer.
 */
export type NotificationCategoryLabelResolver = (category: string, locale: Locale) => string | undefined;

/**
 * Optional host-domain resolver for notification channel display labels.
 * Receives the canonical trimmed lowercase channel code and active locale.
 * Return a non-empty localized string to override or extend built-in channels,
 * or undefined to fall back to the built-in catalog and safe humanizer.
 */
export type NotificationChannelLabelResolver = (channel: string, locale: Locale) => string | undefined;

/** Composable host override bundle for notification category and channel display labels. */
export interface NotificationLabelResolvers {
  readonly resolveCategory?: NotificationCategoryLabelResolver;
  readonly resolveChannel?: NotificationChannelLabelResolver;
}

export interface FormatNotificationCategoryOptions {
  readonly locale?: Locale;
  readonly resolveCategory?: NotificationCategoryLabelResolver;
}

export interface FormatNotificationChannelOptions {
  readonly locale?: Locale;
  readonly resolveChannel?: NotificationChannelLabelResolver;
}

const CATEGORY_MESSAGE_MAP: Readonly<Record<OssNotificationCategory, (m: PortalMessages) => string>> = {
  SECURITY: (m) => m.notifications_category_security(),
  SERVICE_MANDATORY: (m) => m.notifications_category_service_mandatory(),
  ACCOUNT: (m) => m.notifications_category_account(),
  TENANT: (m) => m.notifications_category_tenant(),
  SYSTEM: (m) => m.notifications_category_system(),
  OPERATIONAL: (m) => m.notifications_category_operational(),
};

const CATEGORY_LOOKUP = new Map<string, (m: PortalMessages) => string>(Object.entries(CATEGORY_MESSAGE_MAP));

type KnownNotificationChannel = OssNotificationChannel | 'email';

const CHANNEL_MESSAGE_MAP: Readonly<Record<KnownNotificationChannel, (m: PortalMessages) => string>> = {
  in_app: (m) => m.notifications_channel_in_app(),
  email: (m) => m.notifications_channel_email(),
};

const CHANNEL_LOOKUP = new Map<string, (m: PortalMessages) => string>(Object.entries(CHANNEL_MESSAGE_MAP));

const IDENTIFIER_CODE_RE = /^[a-z0-9]+(?:[_-][a-z0-9]+)*$/i;

function humanizeNotificationCode(raw: string): string {
  const trimmed = raw.trim();
  if (!trimmed) {
    return '';
  }
  const isAllUpper = trimmed === trimmed.toUpperCase() && trimmed !== trimmed.toLowerCase();
  const isAllLower = trimmed === trimmed.toLowerCase() && trimmed !== trimmed.toUpperCase();
  if (!IDENTIFIER_CODE_RE.test(trimmed) || (!isAllUpper && !isAllLower)) {
    return trimmed;
  }
  const words = trimmed
    .split(/[_-]+/)
    .map((part) => part.trim().toLowerCase())
    .filter((part) => part.length > 0);
  const [first, ...rest] = words;
  if (!first) {
    return trimmed;
  }
  return [first.slice(0, 1).toUpperCase() + first.slice(1), ...rest].join(' ');
}

/**
 * Formats a notification category wire code (e.g. SECURITY, SERVICE_MANDATORY)
 * into a localized human-readable label.
 */
export function formatNotificationCategoryLabel(category: string, options?: FormatNotificationCategoryOptions): string {
  const trimmed = category.trim();
  if (!trimmed) {
    return '';
  }
  const locale = normalizeLocale(options?.locale ?? getActiveLocale());
  const normalized = trimmed.toUpperCase();

  const custom = options?.resolveCategory?.(normalized, locale)?.trim();
  if (custom) {
    return custom;
  }

  const resolver = CATEGORY_LOOKUP.get(normalized);
  if (resolver) {
    return resolver(getMessages(locale));
  }

  return humanizeNotificationCode(trimmed);
}

/**
 * Formats a notification channel wire code (e.g. in_app, email)
 * into a localized human-readable label.
 */
export function formatNotificationChannelLabel(channel: string, options?: FormatNotificationChannelOptions): string {
  const trimmed = channel.trim();
  if (!trimmed) {
    return '';
  }
  const locale = normalizeLocale(options?.locale ?? getActiveLocale());
  const normalized = trimmed.toLowerCase();

  const custom = options?.resolveChannel?.(normalized, locale)?.trim();
  if (custom) {
    return custom;
  }

  const resolver = CHANNEL_LOOKUP.get(normalized);
  if (resolver) {
    return resolver(getMessages(locale));
  }

  return humanizeNotificationCode(trimmed);
}
