import { create } from '@bufbuild/protobuf';
import { TeamMembershipSchema, TeamMemberSchema, TeamSchema } from '@memoh/api-sdk';
import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import {
  TAB_TEAM_STORAGE_KEY,
  USER_LAST_TEAM_STORAGE_KEY,
  buildHrefWithoutTeamId,
  getActiveTeamId,
  getActiveTeamUserId,
  getConsumedExplicitHref,
  markExplicitTeamHrefConsumed,
  readExplicitTeamIdFromSearch,
  readTabTeamRecord,
  readUserLastTeamId,
  removeUserLastTeamId,
  resolveTargetTeamId,
  selectDefaultTeamId,
  setActiveTeamId,
  stripExplicitTeamIdFromLocation,
  writeUserLastTeamId,
} from './teamStore';

function makeMembership(
  id: string,
  opts: { readonly status?: string; readonly suspended?: boolean; readonly role?: string } = {},
) {
  return create(TeamMembershipSchema, {
    team: create(TeamSchema, {
      id,
      slug: id,
      displayName: id,
      status: opts.status ?? 'ACTIVE',
      suspended: opts.suspended ?? false,
    }),
    member: create(TeamMemberSchema, {
      teamId: id,
      role: opts.role ?? 'OWNER',
    }),
  });
}

describe('teamStore multi-tab isolation and 4-tier resolution funnel', () => {
  beforeEach(() => {
    window.sessionStorage.clear();
    window.localStorage.clear();
    window.history.replaceState(null, '', '/');
    setActiveTeamId(null);
  });

  afterEach(() => {
    window.sessionStorage.clear();
    window.localStorage.clear();
    window.history.replaceState(null, '', '/');
    setActiveTeamId(null);
  });

  it('stores active tab context in sessionStorage and isolates user preferences by userId in localStorage', () => {
    setActiveTeamId('tm_a', { userId: 'usr_1', persistPreference: true });

    expect(getActiveTeamId()).toBe('tm_a');
    expect(getActiveTeamUserId()).toBe('usr_1');
    expect(readTabTeamRecord()).toEqual({ userId: 'usr_1', teamId: 'tm_a' });
    expect(window.sessionStorage.getItem(TAB_TEAM_STORAGE_KEY)).toContain('tm_a');
    expect(readUserLastTeamId('usr_1')).toBe('tm_a');
    expect(readUserLastTeamId('usr_2')).toBeNull();

    // Separate user preference on shared device never overwrites usr_1.
    writeUserLastTeamId('usr_2', 'tm_b');
    expect(readUserLastTeamId('usr_1')).toBe('tm_a');
    expect(readUserLastTeamId('usr_2')).toBe('tm_b');

    // Clearing active tab on logout clears sessionStorage without erasing per-user localStorage preferences.
    setActiveTeamId(null);
    expect(readTabTeamRecord()).toBeNull();
    expect(readUserLastTeamId('usr_1')).toBe('tm_a');
    expect(readUserLastTeamId('usr_2')).toBe('tm_b');

    // Account deletion removes only the deleted user's preference entry.
    removeUserLastTeamId('usr_1');
    expect(readUserLastTeamId('usr_1')).toBeNull();
    expect(readUserLastTeamId('usr_2')).toBe('tm_b');

    // LRU cap trims oldest users beyond 16 entries.
    for (let i = 1; i <= 20; i += 1) {
      writeUserLastTeamId(`usr_cap_${i}`, `tm_${i}`);
    }
    const raw = JSON.parse(window.localStorage.getItem(USER_LAST_TEAM_STORAGE_KEY) ?? '{}') as Record<string, string>;
    expect(Object.keys(raw)).toHaveLength(16);
    expect(raw.usr_cap_1).toBeUndefined();
    expect(raw.usr_cap_20).toBe('tm_20');
  });

  it('evaluates resolution priority cleanly and prevents cross-user or single-tenant leakage', () => {
    const suspended = makeMembership('tm_susp', { status: 'ACTIVE', suspended: true });
    const pending = makeMembership('tm_pend', { status: 'PENDING_DELETION' });
    const healthyA = makeMembership('tm_a', { status: 'ACTIVE' });
    const healthyB = makeMembership('tm_b', { status: 'ACTIVE' });
    const teams = [suspended, pending, healthyA, healthyB];

    // Single-tenant strictly locks to teams[0], ignoring explicit/server/tab/local overrides.
    expect(
      resolveTargetTeamId({
        userId: 'usr_1',
        teams: [healthyA, healthyB],
        multiTenant: false,
        currentActiveTeamId: 'tm_b',
        currentOwnerUserId: 'usr_1',
        explicitTeamId: 'tm_b',
        serverLastTeamId: 'tm_b',
        tabRecord: { userId: 'usr_1', teamId: 'tm_b' },
        localLastTeamId: 'tm_b',
      }),
    ).toBe('tm_a');

    // Tier 1: explicit deep-link beats current tab and server preference.
    expect(
      resolveTargetTeamId({
        userId: 'usr_1',
        teams,
        multiTenant: true,
        currentActiveTeamId: 'tm_a',
        currentOwnerUserId: 'usr_1',
        explicitTeamId: 'tm_b',
        serverLastTeamId: 'tm_a',
      }),
    ).toBe('tm_b');

    // Tier 2 & 3 reject state owned by a different user and fall through to serverLastTeamId.
    expect(
      resolveTargetTeamId({
        userId: 'usr_2',
        teams,
        multiTenant: true,
        currentActiveTeamId: 'tm_a',
        currentOwnerUserId: 'usr_1',
        tabRecord: { userId: 'usr_1', teamId: 'tm_a' },
        serverLastTeamId: 'tm_b',
        localLastTeamId: 'tm_pend',
      }),
    ).toBe('tm_b');

    // Tier 4 server preference wins over stale localStorage preference.
    expect(
      resolveTargetTeamId({
        userId: 'usr_1',
        teams,
        multiTenant: true,
        currentActiveTeamId: null,
        currentOwnerUserId: null,
        serverLastTeamId: 'tm_b',
        localLastTeamId: 'tm_a',
      }),
    ).toBe('tm_b');

    // Tier 5 localStorage used when server preference is absent or no longer valid.
    expect(
      resolveTargetTeamId({
        userId: 'usr_1',
        teams,
        multiTenant: true,
        currentActiveTeamId: null,
        currentOwnerUserId: null,
        serverLastTeamId: 'tm_removed',
        localLastTeamId: 'tm_b',
      }),
    ).toBe('tm_b');

    // Tier 6 deterministic fallback prefers healthy ACTIVE over suspended lifeline over PENDING_DELETION.
    expect(selectDefaultTeamId([pending, suspended, healthyA])).toBe('tm_a');
    expect(selectDefaultTeamId([pending, suspended])).toBe('tm_susp');
    expect(selectDefaultTeamId([pending])).toBe('tm_pend');
    expect(selectDefaultTeamId([])).toBeNull();
  });

  it('parses and strips ?team_id= cleanly via history or router callback and clears consumedExplicitHref', () => {
    expect(readExplicitTeamIdFromSearch('?foo=1&team_id=tm_target&bar=2')).toBe('tm_target');
    expect(readExplicitTeamIdFromSearch('')).toBeNull();
    expect(buildHrefWithoutTeamId('https://app.example/?foo=1&team_id=tm_target#settings/team')).toBe(
      '/?foo=1#settings/team',
    );
    expect(buildHrefWithoutTeamId('https://app.example/?foo=1')).toBeNull();

    window.history.replaceState(null, '', '/?foo=1&team_id=tm_target#settings/team');
    markExplicitTeamHrefConsumed('/?foo=1&team_id=tm_target');
    let delegatedHref: string | null = null;
    stripExplicitTeamIdFromLocation((nextHref) => {
      delegatedHref = nextHref;
    });
    expect(delegatedHref).toBe('/?foo=1#settings/team');
    expect(getConsumedExplicitHref()).toBeNull();

    stripExplicitTeamIdFromLocation();
    expect(window.location.pathname).toBe('/');
    expect(window.location.search).toBe('?foo=1');
    expect(window.location.hash).toBe('#settings/team');
  });
});
