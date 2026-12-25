import { timestampFromDate, type Timestamp } from '@bufbuild/protobuf/wkt';

export const TENANT_API_KEY_DEFAULT_SCOPES = ['iam:tenant:read'] as const;
export const PAT_DEFAULT_SCOPES = ['iam:self:read', 'iam:tenant:read'] as const;

export const TENANT_API_KEY_EXPIRY_OPTIONS = ['never', '30d', '90d', '365d'] as const;
export type TenantApiKeyExpiryOption = (typeof TENANT_API_KEY_EXPIRY_OPTIONS)[number];

export const PAT_EXPIRY_OPTIONS = ['30d', '90d', '180d', '365d'] as const;
export type PatExpiryOption = (typeof PAT_EXPIRY_OPTIONS)[number];

export type CredentialExpiryOption = TenantApiKeyExpiryOption | PatExpiryOption;

export const MAX_VISIBLE_SCOPE_BADGES = 3;

const SECONDS_PER_DAY = 86_400;
const DOMAIN_PRIORITY: readonly string[] = ['iam', 'notifications'];

export interface ScopeGroup {
  readonly domain: string;
  readonly scopes: readonly string[];
}

export interface VisibleScopesSummary {
  readonly visible: readonly string[];
  readonly overflowCount: number;
}

/**
 * Declarative bidirectional pairing constraint within a scope group:
 * selecting any scope from either side requires selecting at least one scope
 * from the other side as well.
 */
export interface ScopePairingConstraint<TKey extends string = string> {
  readonly id: TKey;
  readonly domain: string;
  readonly requiredScopes: readonly string[];
  readonly actionScopes: readonly string[];
}

/**
 * Returns the first violated scope pairing constraint for the selected scopes,
 * or null when every constraint is satisfied.
 */
export function findViolatedScopeConstraint<TConstraint extends ScopePairingConstraint>(
  selectedScopes: readonly string[],
  constraints: readonly TConstraint[],
): TConstraint | null {
  if (constraints.length === 0 || selectedScopes.length === 0) {
    return null;
  }
  const selectedSet = new Set<string>();
  for (const raw of selectedScopes) {
    const scope = raw.trim();
    if (scope) {
      selectedSet.add(scope);
    }
  }
  if (selectedSet.size === 0) {
    return null;
  }
  for (const constraint of constraints) {
    const hasRequired = constraint.requiredScopes.some((scope) => selectedSet.has(scope));
    const hasAction = constraint.actionScopes.some((scope) => selectedSet.has(scope));
    if (hasRequired !== hasAction) {
      return constraint;
    }
  }
  return null;
}

export function expiryDaysForOption(option: CredentialExpiryOption): number | null {
  switch (option) {
    case '30d':
      return 30;
    case '90d':
      return 90;
    case '180d':
      return 180;
    case '365d':
      return 365;
    case 'never':
    default:
      return null;
  }
}

export function computeExpiryTimestamp(option: CredentialExpiryOption, nowMs = Date.now()): Timestamp | undefined {
  const days = expiryDaysForOption(option);
  if (days === null) {
    return undefined;
  }
  const baseSeconds = Math.floor(nowMs / 1000);
  return timestampFromDate(new Date((baseSeconds + days * SECONDS_PER_DAY) * 1000));
}

export function extractScopeDomain(scope: string): string {
  const trimmed = scope.trim();
  const sepIdx = trimmed.indexOf(':');
  if (sepIdx <= 0) {
    return 'other';
  }
  return trimmed.slice(0, sepIdx).toLowerCase();
}

export function formatFallbackDomainTitle(domain: string): string {
  const cleaned = domain.trim().replaceAll(/[_-]+/g, ' ');
  if (!cleaned) {
    return 'Other';
  }
  return cleaned
    .split(/\s+/)
    .map((part) => (part ? `${part[0]?.toUpperCase() ?? ''}${part.slice(1)}` : ''))
    .join(' ');
}

function compareDomains(a: string, b: string): number {
  const idxA = DOMAIN_PRIORITY.indexOf(a);
  const idxB = DOMAIN_PRIORITY.indexOf(b);
  if (idxA !== -1 && idxB !== -1) return idxA - idxB;
  if (idxA !== -1) return -1;
  if (idxB !== -1) return 1;
  return a < b ? -1 : a > b ? 1 : 0;
}

export function groupScopesByDomain(scopes: readonly string[]): readonly ScopeGroup[] {
  const buckets = new Map<string, Set<string>>();
  for (const raw of scopes) {
    const scope = raw.trim();
    if (!scope) continue;
    const domain = extractScopeDomain(scope);
    let set = buckets.get(domain);
    if (!set) {
      set = new Set<string>();
      buckets.set(domain, set);
    }
    set.add(scope);
  }

  return [...buckets.entries()]
    .toSorted(([a], [b]) => compareDomains(a, b))
    .map(([domain, set]) => ({
      domain,
      scopes: [...set].toSorted((a, b) => (a < b ? -1 : a > b ? 1 : 0)),
    }));
}

export function computeDefaultScopes(grantable: readonly string[], preferred: readonly string[]): string[] {
  const allowed = new Set(grantable);
  const out: string[] = [];
  for (const scope of preferred) {
    if (allowed.has(scope) && !out.includes(scope)) {
      out.push(scope);
    }
  }
  return out;
}

export function pruneSelectedScopes(selected: readonly string[], grantable: readonly string[]): string[] {
  const allowed = new Set(grantable);
  const out: string[] = [];
  for (const scope of selected) {
    if (allowed.has(scope) && !out.includes(scope)) {
      out.push(scope);
    }
  }
  return out;
}

export function summarizeVisibleScopes(
  scopes: readonly string[],
  maxVisible = MAX_VISIBLE_SCOPE_BADGES,
): VisibleScopesSummary {
  if (scopes.length <= maxVisible) {
    return { visible: scopes, overflowCount: 0 };
  }
  return {
    visible: scopes.slice(0, maxVisible),
    overflowCount: scopes.length - maxVisible,
  };
}

export function haveSameScopeSet(a: readonly string[], b: readonly string[]): boolean {
  if (a.length !== b.length) return false;
  const setA = new Set(a);
  if (setA.size !== b.length) return false;
  for (const item of b) {
    if (!setA.has(item)) return false;
  }
  return true;
}
