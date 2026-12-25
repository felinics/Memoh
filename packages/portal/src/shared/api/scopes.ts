import { getActiveLocale, getMessages, normalizeLocale, type Locale, type PortalMessages } from '#shared/i18n';
import {
  findViolatedScopeConstraint,
  formatFallbackDomainTitle,
  type ScopePairingConstraint,
} from '#shared/lib/credentialScopes';

/**
 * Built-in OSS credential scope domains.
 * Kept in 1:1 parity with OSS backend customer-grantable permission domains.
 * The agentsession directory owns both the agentsession and llmrequests domains.
 */
export const OSS_SCOPE_DOMAINS = ['iam', 'notifications', 'agentsession', 'llmrequests', 'workspace'] as const;

export type OssScopeDomain = (typeof OSS_SCOPE_DOMAINS)[number];

/**
 * Built-in OSS customer-grantable credential scopes (PAT and Tenant API Key).
 * Daemon credentials have their own connection permission outside this catalog.
 */
export const OSS_GRANTABLE_SCOPES = [
  'iam:self:read',
  'iam:tenant:read',
  'iam:tenant:write',
  'iam:tenant:delete',
  'iam:tenant:transfer',
  'iam:member:read',
  'iam:member:write',
  'iam:member:manage',
  'iam:invitation:manage',
  'iam:tenant_key:manage',
  'notifications:inbox:read',
  'notifications:inbox:write',
  'agentsession:chat:use',
  'llmrequests:providers:read',
  'llmrequests:providers:write',
  'workspace:team',
  'workspace:read',
  'workspace:write',
  'workspace:execute',
  'workspace:manage',
] as const;

export type OssGrantableScope = (typeof OSS_GRANTABLE_SCOPES)[number];

/**
 * Optional host-domain resolver for credential scope domain group titles.
 * Receives the canonical trimmed lowercase domain name and active locale.
 * Return a non-empty localized string to override or extend built-in OSS domains,
 * or undefined to fall back to the built-in catalog and safe fallback title.
 */
export type ScopeDomainLabelResolver = (domain: string, locale: Locale) => string | undefined;

/**
 * Optional host-domain resolver for credential scope labels.
 * Receives the trimmed scope identifier and active locale.
 * Return a non-empty localized string to override or extend built-in OSS scopes,
 * or undefined to fall back to the built-in catalog and raw scope identifier.
 */
export type ScopeLabelResolver = (scope: string, locale: Locale) => string | undefined;

/** Composable host override bundle for credential scope domain and scope labels. */
export interface ScopeLabelResolvers {
  readonly resolveScopeDomain?: ScopeDomainLabelResolver;
  readonly resolveScopeLabel?: ScopeLabelResolver;
}

export interface FormatScopeDomainOptions {
  readonly locale?: Locale;
  readonly messages?: PortalMessages;
  readonly resolveScopeDomain?: ScopeDomainLabelResolver;
}

export interface FormatScopeLabelOptions {
  readonly locale?: Locale;
  readonly messages?: PortalMessages;
  readonly resolveScopeLabel?: ScopeLabelResolver;
}

export interface FormatScopeValidationOptions {
  readonly locale?: Locale;
  readonly messages?: PortalMessages;
}

export interface OssScopeConstraint extends ScopePairingConstraint<OssScopeDomain> {
  readonly requiredScopes: readonly OssGrantableScope[];
  readonly actionScopes: readonly OssGrantableScope[];
  readonly formatError: (m: PortalMessages) => string;
}

/**
 * Declarative pairing constraints for built-in OSS credential scopes.
 * Machine credentials cannot access personal workspaces or inherit individual
 * team grants, so team workspace access must be paired with at least one
 * workspace action.
 */
export const OSS_SCOPE_CONSTRAINTS: readonly OssScopeConstraint[] = [
  {
    id: 'workspace',
    domain: 'workspace',
    requiredScopes: ['workspace:team'],
    actionScopes: ['workspace:read', 'workspace:write', 'workspace:execute', 'workspace:manage'],
    formatError: (m) => m.credential_workspaceScopesIncomplete(),
  },
];

const DOMAIN_MESSAGE_RECORD: Readonly<Record<OssScopeDomain, (m: PortalMessages) => string>> = {
  iam: (m) => m.credential_scopeGroup_iam(),
  notifications: (m) => m.credential_scopeGroup_notifications(),
  agentsession: (m) => m.credential_scopeGroup_agentsession(),
  llmrequests: (m) => m.credential_scopeGroup_llmrequests(),
  workspace: (m) => m.credential_scopeGroup_workspace(),
};

const SCOPE_MESSAGE_RECORD: Readonly<Record<OssGrantableScope, (m: PortalMessages) => string>> = {
  'iam:self:read': (m) => m.credential_scope_iam_self_read(),
  'iam:tenant:read': (m) => m.credential_scope_iam_tenant_read(),
  'iam:tenant:write': (m) => m.credential_scope_iam_tenant_write(),
  'iam:tenant:delete': (m) => m.credential_scope_iam_tenant_delete(),
  'iam:tenant:transfer': (m) => m.credential_scope_iam_tenant_transfer(),
  'iam:member:read': (m) => m.credential_scope_iam_member_read(),
  'iam:member:write': (m) => m.credential_scope_iam_member_write(),
  'iam:member:manage': (m) => m.credential_scope_iam_member_manage(),
  'iam:invitation:manage': (m) => m.credential_scope_iam_invitation_manage(),
  'iam:tenant_key:manage': (m) => m.credential_scope_iam_tenant_key_manage(),
  'notifications:inbox:read': (m) => m.credential_scope_notifications_inbox_read(),
  'notifications:inbox:write': (m) => m.credential_scope_notifications_inbox_write(),
  'agentsession:chat:use': (m) => m.credential_scope_agentsession_chat_use(),
  'llmrequests:providers:read': (m) => m.credential_scope_llmrequests_providers_read(),
  'llmrequests:providers:write': (m) => m.credential_scope_llmrequests_providers_write(),
  'workspace:team': (m) => m.credential_scope_workspace_team(),
  'workspace:read': (m) => m.credential_scope_workspace_read(),
  'workspace:write': (m) => m.credential_scope_workspace_write(),
  'workspace:execute': (m) => m.credential_scope_workspace_execute(),
  'workspace:manage': (m) => m.credential_scope_workspace_manage(),
};

const DOMAIN_LOOKUP = new Map<string, (m: PortalMessages) => string>(Object.entries(DOMAIN_MESSAGE_RECORD));
const SCOPE_LOOKUP = new Map<string, (m: PortalMessages) => string>(Object.entries(SCOPE_MESSAGE_RECORD));

/**
 * Resolves a localized domain title from an optional host resolver or the built-in OSS catalog.
 * Returns undefined when the domain is unknown.
 */
export function lookupScopeDomainLabel(domain: string, options?: FormatScopeDomainOptions): string | undefined {
  const trimmed = domain.trim();
  if (!trimmed) {
    return undefined;
  }
  const locale = normalizeLocale(options?.locale ?? getActiveLocale());
  const normalized = trimmed.toLowerCase();

  const custom = options?.resolveScopeDomain?.(normalized, locale)?.trim();
  if (custom) {
    return custom;
  }

  const builtin = DOMAIN_LOOKUP.get(normalized);
  if (builtin) {
    return builtin(options?.messages ?? getMessages(locale));
  }

  return undefined;
}

/**
 * Formats a credential scope domain identifier (e.g. iam, notifications, agentsession, llmrequests)
 * into a localized title, falling back to a readable title for unknown domains.
 */
export function formatScopeDomainLabel(domain: string, options?: FormatScopeDomainOptions): string {
  const trimmed = domain.trim();
  if (!trimmed) {
    return '';
  }
  return lookupScopeDomainLabel(trimmed, options) ?? formatFallbackDomainTitle(trimmed);
}

/**
 * Resolves a localized scope label from an optional host resolver or the built-in OSS catalog.
 * Returns undefined when no translation matches so callers can distinguish translated labels from raw codes.
 */
export function lookupScopeLabel(scope: string, options?: FormatScopeLabelOptions): string | undefined {
  const trimmed = scope.trim();
  if (!trimmed) {
    return undefined;
  }
  const locale = normalizeLocale(options?.locale ?? getActiveLocale());

  const custom = options?.resolveScopeLabel?.(trimmed, locale)?.trim();
  if (custom) {
    return custom;
  }

  const builtin = SCOPE_LOOKUP.get(trimmed);
  if (builtin) {
    return builtin(options?.messages ?? getMessages(locale));
  }

  return undefined;
}

/**
 * Formats a credential scope identifier (e.g. iam:tenant:read) into a localized label,
 * falling back to the trimmed raw scope code when unrecognized.
 */
export function formatScopeLabel(scope: string, options?: FormatScopeLabelOptions): string {
  const trimmed = scope.trim();
  if (!trimmed) {
    return '';
  }
  return lookupScopeLabel(trimmed, options) ?? trimmed;
}

/**
 * Validates selected credential scopes against built-in OSS scope pairing rules
 * and returns a localized inline error message for the first violation, or undefined.
 */
export function validateCredentialScopes(
  selectedScopes: readonly string[],
  options?: FormatScopeValidationOptions,
): string | undefined {
  const violated = findViolatedScopeConstraint(selectedScopes, OSS_SCOPE_CONSTRAINTS);
  if (!violated) {
    return undefined;
  }
  const locale = normalizeLocale(options?.locale ?? getActiveLocale());
  return violated.formatError(options?.messages ?? getMessages(locale));
}
