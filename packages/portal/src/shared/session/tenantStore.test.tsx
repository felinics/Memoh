import { create } from '@bufbuild/protobuf';
import { TenantMemberSchema, TenantMembershipSchema, TenantSchema, type TenantMembership } from '@memoh/api-sdk';
import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import {
  LAST_TENANT_STORAGE_KEY,
  TAB_TENANT_STORAGE_KEY,
  buildHrefWithoutTenantId,
  getActiveTenantId,
  getActiveTenantUserId,
  readExplicitTenantIdFromSearch,
  readTabTenantRecord,
  readUserLastTenantId,
  removeUserLastTenantId,
  resolveTargetTenant,
  resolveTargetTenantId,
  selectDefaultTenantId,
  setActiveTenantId,
  stripExplicitTenantIdFromLocation,
  writeUserLastTenantId,
} from './tenantStore';

function makeMembership(
  id: string,
  opts: { status?: string; suspended?: boolean; role?: string } = {},
): TenantMembership {
  return create(TenantMembershipSchema, {
    tenant: create(TenantSchema, {
      id,
      slug: id,
      displayName: id,
      status: opts.status ?? 'ACTIVE',
      suspended: opts.suspended ?? false,
    }),
    member: create(TenantMemberSchema, {
      tenantId: id,
      role: opts.role ?? 'OWNER',
    }),
  });
}

describe('tenantStore two-layer storage and tenant resolution', () => {
  beforeEach(() => {
    window.sessionStorage.clear();
    window.localStorage.clear();
    window.history.replaceState(null, '', '/');
    setActiveTenantId(null);
  });

  afterEach(() => {
    window.sessionStorage.clear();
    window.localStorage.clear();
    window.history.replaceState(null, '', '/');
    setActiveTenantId(null);
  });

  it('isolates per-tab active tenant in sessionStorage and scopes localStorage last-tenant by userId', () => {
    setActiveTenantId('tnt_alpha', { userId: 'usr_a', persistPreference: true });

    expect(getActiveTenantId()).toBe('tnt_alpha');
    expect(getActiveTenantUserId()).toBe('usr_a');
    expect(readTabTenantRecord()).toEqual({ userId: 'usr_a', tenantId: 'tnt_alpha' });
    expect(window.sessionStorage.getItem(TAB_TENANT_STORAGE_KEY)).toContain('tnt_alpha');
    expect(readUserLastTenantId('usr_a')).toBe('tnt_alpha');
    expect(readUserLastTenantId('usr_b')).toBeNull();

    // Normal logout clears tab sessionStorage while preserving same-browser localStorage for usr_a.
    setActiveTenantId(null);
    expect(getActiveTenantId()).toBeNull();
    expect(readTabTenantRecord()).toBeNull();
    expect(readUserLastTenantId('usr_a')).toBe('tnt_alpha');

    // Another user cannot remove usr_a's stored record; only usr_a's deletion clears it.
    removeUserLastTenantId('usr_b');
    expect(readUserLastTenantId('usr_a')).toBe('tnt_alpha');

    removeUserLastTenantId('usr_a');
    expect(readUserLastTenantId('usr_a')).toBeNull();
    expect(window.localStorage.getItem(LAST_TENANT_STORAGE_KEY)).toBeNull();

    // Writing a new user overwrites the single localStorage slot cleanly.
    writeUserLastTenantId('usr_b', 'tnt_beta');
    expect(readUserLastTenantId('usr_b')).toBe('tnt_beta');
    expect(readUserLastTenantId('usr_a')).toBeNull();
  });

  it('resolves target tenant across single-tenant lock, ?team_id=, tab state, local preference, and healthy fallback', () => {
    const healthyA = makeMembership('tnt_a');
    const healthyB = makeMembership('tnt_b');
    const suspended = makeMembership('tnt_susp', { suspended: true });
    const pending = makeMembership('tnt_pend', { status: 'PENDING_DELETION' });
    const tenants = [suspended, pending, healthyA, healthyB];

    // Single-tenant always locks to tenants[0] regardless of explicit/local hints.
    expect(
      resolveTargetTenantId({
        userId: 'usr_1',
        tenants: [healthyA, healthyB],
        multiTenant: false,
        currentActiveTenantId: 'tnt_b',
        currentOwnerUserId: 'usr_1',
        explicitTenantId: 'tnt_b',
        localLastTenantId: 'tnt_b',
      }),
    ).toBe('tnt_a');

    // Empty memberships always return null.
    expect(
      resolveTargetTenantId({
        userId: 'usr_1',
        tenants: [],
        multiTenant: true,
        currentActiveTenantId: 'tnt_a',
        currentOwnerUserId: 'usr_1',
      }),
    ).toBeNull();

    // Step 1: Explicit ?team_id= wins over tab state and local preference.
    expect(
      resolveTargetTenantId({
        userId: 'usr_1',
        tenants,
        multiTenant: true,
        currentActiveTenantId: 'tnt_a',
        currentOwnerUserId: 'usr_1',
        explicitTenantId: 'tnt_b',
        localLastTenantId: 'tnt_a',
      }),
    ).toBe('tnt_b');

    // Step 2: Same-user tab state wins over localStorage (preserves multi-tab isolation).
    expect(
      resolveTargetTenantId({
        userId: 'usr_1',
        tenants,
        multiTenant: true,
        currentActiveTenantId: 'tnt_a',
        currentOwnerUserId: 'usr_1',
        localLastTenantId: 'tnt_b',
      }),
    ).toBe('tnt_a');

    // Cross-user tab state is ignored and falls through to localLastTenantId.
    expect(
      resolveTargetTenantId({
        userId: 'usr_2',
        tenants,
        multiTenant: true,
        currentActiveTenantId: 'tnt_a',
        currentOwnerUserId: 'usr_1',
        localLastTenantId: 'tnt_b',
      }),
    ).toBe('tnt_b');

    // Step 4: Deterministic fallback prefers healthy ACTIVE over suspended lifeline over PENDING_DELETION.
    expect(selectDefaultTenantId([pending, suspended, healthyA])).toBe('tnt_a');
    expect(selectDefaultTenantId([pending, suspended])).toBe('tnt_susp');
    expect(selectDefaultTenantId([pending])).toBe('tnt_pend');
    expect(selectDefaultTenantId([])).toBeNull();
  });

  it('parses and strips ?team_id= cleanly without touching other query params or hash', () => {
    expect(readExplicitTenantIdFromSearch('?foo=1&team_id=tnt_target&bar=2')).toBe('tnt_target');
    expect(readExplicitTenantIdFromSearch('')).toBeNull();
    expect(buildHrefWithoutTenantId('https://app.example/settings/team?foo=1&team_id=tnt_target#team.members')).toBe(
      '/settings/team?foo=1#team.members',
    );
    expect(buildHrefWithoutTenantId('https://app.example/?foo=1')).toBeNull();

    window.history.replaceState(null, '', '/settings/team?foo=1&team_id=tnt_target#team.members');
    let delegatedHref: string | null = null;
    stripExplicitTenantIdFromLocation((nextHref) => {
      delegatedHref = nextHref;
    });
    expect(delegatedHref).toBe('/settings/team?foo=1#team.members');

    stripExplicitTenantIdFromLocation();
    expect(window.location.pathname).toBe('/settings/team');
    expect(window.location.search).toBe('?foo=1');
    expect(window.location.hash).toBe('#team.members');
  });

  it('reports explicitTenantDenied when ?team_id= is inaccessible while preserving the current valid tenant', () => {
    const healthyA = makeMembership('tnt_a');
    const healthyB = makeMembership('tnt_b');

    expect(
      resolveTargetTenant({
        userId: 'usr_1',
        tenants: [healthyA, healthyB],
        multiTenant: true,
        currentActiveTenantId: 'tnt_a',
        currentOwnerUserId: 'usr_1',
        explicitTenantId: 'tnt_foreign',
      }),
    ).toEqual({ tenantId: 'tnt_a', explicitTenantDenied: true });

    expect(
      resolveTargetTenant({
        userId: 'usr_1',
        tenants: [healthyA, healthyB],
        multiTenant: true,
        currentActiveTenantId: 'tnt_a',
        currentOwnerUserId: 'usr_1',
        explicitTenantId: 'tnt_b',
      }),
    ).toEqual({ tenantId: 'tnt_b', explicitTenantDenied: false });

    expect(
      resolveTargetTenant({
        userId: 'usr_1',
        tenants: [healthyA],
        multiTenant: false,
        currentActiveTenantId: 'tnt_a',
        currentOwnerUserId: 'usr_1',
        explicitTenantId: 'tnt_other',
      }),
    ).toEqual({ tenantId: 'tnt_a', explicitTenantDenied: true });
  });
});
