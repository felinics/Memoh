import { describe, expect, it } from 'vitest';
import {
  PAT_DEFAULT_SCOPES,
  TENANT_API_KEY_DEFAULT_SCOPES,
  computeDefaultScopes,
  computeExpiryTimestamp,
  expiryDaysForOption,
  extractScopeDomain,
  findViolatedScopeConstraint,
  formatFallbackDomainTitle,
  groupScopesByDomain,
  haveSameScopeSet,
  pruneSelectedScopes,
  summarizeVisibleScopes,
  type ScopePairingConstraint,
} from './credentialScopes';

describe('credentialScopes helpers', () => {
  it('groups scopes dynamically by domain prefix with iam and notifications prioritized', () => {
    const groups = groupScopesByDomain([
      'zebra:items:write',
      'notifications:inbox:write',
      'iam:tenant:write',
      'acme_core:widgets:read',
      'iam:tenant:read',
      'notifications:inbox:read',
      'iam:tenant:read',
      'standalone',
    ]);

    expect(groups).toEqual([
      { domain: 'iam', scopes: ['iam:tenant:read', 'iam:tenant:write'] },
      { domain: 'notifications', scopes: ['notifications:inbox:read', 'notifications:inbox:write'] },
      { domain: 'acme_core', scopes: ['acme_core:widgets:read'] },
      { domain: 'other', scopes: ['standalone'] },
      { domain: 'zebra', scopes: ['zebra:items:write'] },
    ]);
  });

  it('extracts domains and formats clean fallback titles for unknown domains', () => {
    expect(extractScopeDomain('iam:tenant:read')).toBe('iam');
    expect(extractScopeDomain('Custom_Ops:jobs:run')).toBe('custom_ops');
    expect(extractScopeDomain('unprefixed')).toBe('other');

    expect(formatFallbackDomainTitle('acme')).toBe('Acme');
    expect(formatFallbackDomainTitle('custom_ops')).toBe('Custom Ops');
    expect(formatFallbackDomainTitle('edge-hooks')).toBe('Edge Hooks');
    expect(formatFallbackDomainTitle('')).toBe('Other');
  });

  it('computes default intersections and prunes removed scopes cleanly', () => {
    expect(computeDefaultScopes(['iam:member:read', 'iam:tenant:read'], TENANT_API_KEY_DEFAULT_SCOPES)).toEqual([
      'iam:tenant:read',
    ]);
    expect(computeDefaultScopes(['iam:member:read'], TENANT_API_KEY_DEFAULT_SCOPES)).toEqual([]);
    expect(computeDefaultScopes(['iam:self:read', 'notifications:inbox:read'], PAT_DEFAULT_SCOPES)).toEqual([
      'iam:self:read',
    ]);

    expect(
      pruneSelectedScopes(
        ['iam:self:read', 'iam:tenant:write', 'acme:widgets:read', 'iam:self:read'],
        ['iam:self:read', 'iam:tenant:read'],
      ),
    ).toEqual(['iam:self:read']);

    expect(haveSameScopeSet(['a', 'b'], ['b', 'a'])).toBe(true);
    expect(haveSameScopeSet(['a'], ['a', 'b'])).toBe(false);
  });

  it('computes expiration timestamps and summarizes visible scope badges', () => {
    expect(expiryDaysForOption('never')).toBeNull();
    expect(expiryDaysForOption('30d')).toBe(30);
    expect(expiryDaysForOption('90d')).toBe(90);
    expect(expiryDaysForOption('180d')).toBe(180);
    expect(expiryDaysForOption('365d')).toBe(365);

    const baseMs = 1_750_000_000_500;
    expect(computeExpiryTimestamp('never', baseMs)).toBeUndefined();
    const ts90 = computeExpiryTimestamp('90d', baseMs);
    expect(ts90?.seconds).toBe(1_750_000_000n + BigInt(90 * 86_400));
    expect(ts90?.nanos).toBe(0);

    expect(summarizeVisibleScopes(['a', 'b', 'c'])).toEqual({
      visible: ['a', 'b', 'c'],
      overflowCount: 0,
    });
    expect(summarizeVisibleScopes(['a', 'b', 'c', 'd', 'e'])).toEqual({
      visible: ['a', 'b', 'c'],
      overflowCount: 2,
    });
  });

  it('evaluates declarative bidirectional scope pairing constraints', () => {
    const constraints: readonly ScopePairingConstraint<'alpha' | 'beta'>[] = [
      {
        id: 'alpha',
        domain: 'alpha',
        requiredScopes: ['alpha:scope'],
        actionScopes: ['alpha:read', 'alpha:write'],
      },
      {
        id: 'beta',
        domain: 'beta',
        requiredScopes: ['beta:org', 'beta:team'],
        actionScopes: ['beta:run'],
      },
    ];

    expect(findViolatedScopeConstraint([], constraints)).toBeNull();
    expect(findViolatedScopeConstraint(['iam:tenant:read'], constraints)).toBeNull();
    expect(findViolatedScopeConstraint(['alpha:read'], [])).toBeNull();

    // Selecting only one side of a pairing constraint triggers a violation.
    expect(findViolatedScopeConstraint(['iam:tenant:read', 'alpha:read'], constraints)).toBe(constraints[0]);
    expect(findViolatedScopeConstraint(['alpha:scope'], constraints)).toBe(constraints[0]);
    expect(findViolatedScopeConstraint(['beta:team'], constraints)).toBe(constraints[1]);

    // Selecting both sides (including trimmed whitespace or multiple actions) satisfies the constraint.
    expect(findViolatedScopeConstraint([' alpha:scope ', 'alpha:read', 'alpha:write'], constraints)).toBeNull();
    expect(findViolatedScopeConstraint(['beta:org', 'beta:run'], constraints)).toBeNull();

    // Returns the first violated constraint when multiple groups are incomplete.
    expect(findViolatedScopeConstraint(['alpha:write', 'beta:run'], constraints)).toBe(constraints[0]);
    expect(findViolatedScopeConstraint(['alpha:scope', 'alpha:write', 'beta:run'], constraints)).toBe(constraints[1]);
  });
});
