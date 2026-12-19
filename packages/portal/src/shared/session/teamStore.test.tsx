import { create } from '@bufbuild/protobuf';
import { TeamMemberSchema, TeamMembershipSchema, TeamSchema, type TeamMembership } from '@memoh/api-sdk';
import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import {
  LAST_TEAM_STORAGE_KEY,
  TAB_TEAM_STORAGE_KEY,
  buildHrefWithoutTeamId,
  getActiveTeamId,
  getActiveTeamUserId,
  readExplicitTeamIdFromSearch,
  readTabTeamRecord,
  readUserLastTeamId,
  removeUserLastTeamId,
  resolveTargetTeam,
  resolveTargetTeamId,
  selectDefaultTeamId,
  setActiveTeamId,
  stripExplicitTeamIdFromLocation,
  writeUserLastTeamId,
} from './teamStore';

function makeMembership(
  id: string,
  opts: { status?: string; suspended?: boolean; role?: string } = {},
): TeamMembership {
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

describe('teamStore two-layer storage and team resolution', () => {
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

  it('isolates per-tab active team in sessionStorage and scopes localStorage last-team by userId', () => {
    setActiveTeamId('tm_alpha', { userId: 'usr_a', persistPreference: true });

    expect(getActiveTeamId()).toBe('tm_alpha');
    expect(getActiveTeamUserId()).toBe('usr_a');
    expect(readTabTeamRecord()).toEqual({ userId: 'usr_a', teamId: 'tm_alpha' });
    expect(window.sessionStorage.getItem(TAB_TEAM_STORAGE_KEY)).toContain('tm_alpha');
    expect(readUserLastTeamId('usr_a')).toBe('tm_alpha');
    expect(readUserLastTeamId('usr_b')).toBeNull();

    // Normal logout clears tab sessionStorage while preserving same-browser localStorage for usr_a.
    setActiveTeamId(null);
    expect(getActiveTeamId()).toBeNull();
    expect(readTabTeamRecord()).toBeNull();
    expect(readUserLastTeamId('usr_a')).toBe('tm_alpha');

    // Another user cannot remove usr_a's stored record; only usr_a's deletion clears it.
    removeUserLastTeamId('usr_b');
    expect(readUserLastTeamId('usr_a')).toBe('tm_alpha');

    removeUserLastTeamId('usr_a');
    expect(readUserLastTeamId('usr_a')).toBeNull();
    expect(window.localStorage.getItem(LAST_TEAM_STORAGE_KEY)).toBeNull();

    // Writing a new user overwrites the single localStorage slot cleanly.
    writeUserLastTeamId('usr_b', 'tm_beta');
    expect(readUserLastTeamId('usr_b')).toBe('tm_beta');
    expect(readUserLastTeamId('usr_a')).toBeNull();
  });

  it('resolves target team across single-tenant lock, ?team_id=, tab state, local preference, and healthy fallback', () => {
    const healthyA = makeMembership('tm_a');
    const healthyB = makeMembership('tm_b');
    const suspended = makeMembership('tm_susp', { suspended: true });
    const pending = makeMembership('tm_pend', { status: 'PENDING_DELETION' });
    const teams = [suspended, pending, healthyA, healthyB];

    // Single-tenant always locks to teams[0] regardless of explicit/local hints.
    expect(
      resolveTargetTeamId({
        userId: 'usr_1',
        teams: [healthyA, healthyB],
        multiTenant: false,
        currentActiveTeamId: 'tm_b',
        currentOwnerUserId: 'usr_1',
        explicitTeamId: 'tm_b',
        localLastTeamId: 'tm_b',
      }),
    ).toBe('tm_a');

    // Empty memberships always return null.
    expect(
      resolveTargetTeamId({
        userId: 'usr_1',
        teams: [],
        multiTenant: true,
        currentActiveTeamId: 'tm_a',
        currentOwnerUserId: 'usr_1',
      }),
    ).toBeNull();

    // Step 1: Explicit ?team_id= wins over tab state and local preference.
    expect(
      resolveTargetTeamId({
        userId: 'usr_1',
        teams,
        multiTenant: true,
        currentActiveTeamId: 'tm_a',
        currentOwnerUserId: 'usr_1',
        explicitTeamId: 'tm_b',
        localLastTeamId: 'tm_a',
      }),
    ).toBe('tm_b');

    // Step 2: Same-user tab state wins over localStorage (preserves multi-tab isolation).
    expect(
      resolveTargetTeamId({
        userId: 'usr_1',
        teams,
        multiTenant: true,
        currentActiveTeamId: 'tm_a',
        currentOwnerUserId: 'usr_1',
        localLastTeamId: 'tm_b',
      }),
    ).toBe('tm_a');

    // Cross-user tab state is ignored and falls through to localLastTeamId.
    expect(
      resolveTargetTeamId({
        userId: 'usr_2',
        teams,
        multiTenant: true,
        currentActiveTeamId: 'tm_a',
        currentOwnerUserId: 'usr_1',
        localLastTeamId: 'tm_b',
      }),
    ).toBe('tm_b');

    // Step 4: Deterministic fallback prefers healthy ACTIVE over suspended lifeline over PENDING_DELETION.
    expect(selectDefaultTeamId([pending, suspended, healthyA])).toBe('tm_a');
    expect(selectDefaultTeamId([pending, suspended])).toBe('tm_susp');
    expect(selectDefaultTeamId([pending])).toBe('tm_pend');
    expect(selectDefaultTeamId([])).toBeNull();
  });

  it('parses and strips ?team_id= cleanly without touching other query params or hash', () => {
    expect(readExplicitTeamIdFromSearch('?foo=1&team_id=tm_target&bar=2')).toBe('tm_target');
    expect(readExplicitTeamIdFromSearch('')).toBeNull();
    expect(buildHrefWithoutTeamId('https://app.example/settings/team?foo=1&team_id=tm_target#team.members')).toBe(
      '/settings/team?foo=1#team.members',
    );
    expect(buildHrefWithoutTeamId('https://app.example/?foo=1')).toBeNull();

    window.history.replaceState(null, '', '/settings/team?foo=1&team_id=tm_target#team.members');
    let delegatedHref: string | null = null;
    stripExplicitTeamIdFromLocation((nextHref) => {
      delegatedHref = nextHref;
    });
    expect(delegatedHref).toBe('/settings/team?foo=1#team.members');

    stripExplicitTeamIdFromLocation();
    expect(window.location.pathname).toBe('/settings/team');
    expect(window.location.search).toBe('?foo=1');
    expect(window.location.hash).toBe('#team.members');
  });

  it('reports explicitTeamDenied when ?team_id= is inaccessible while preserving the current valid team', () => {
    const healthyA = makeMembership('tm_a');
    const healthyB = makeMembership('tm_b');

    expect(
      resolveTargetTeam({
        userId: 'usr_1',
        teams: [healthyA, healthyB],
        multiTenant: true,
        currentActiveTeamId: 'tm_a',
        currentOwnerUserId: 'usr_1',
        explicitTeamId: 'tm_foreign',
      }),
    ).toEqual({ teamId: 'tm_a', explicitTeamDenied: true });

    expect(
      resolveTargetTeam({
        userId: 'usr_1',
        teams: [healthyA, healthyB],
        multiTenant: true,
        currentActiveTeamId: 'tm_a',
        currentOwnerUserId: 'usr_1',
        explicitTeamId: 'tm_b',
      }),
    ).toEqual({ teamId: 'tm_b', explicitTeamDenied: false });

    expect(
      resolveTargetTeam({
        userId: 'usr_1',
        teams: [healthyA],
        multiTenant: false,
        currentActiveTeamId: 'tm_a',
        currentOwnerUserId: 'usr_1',
        explicitTeamId: 'tm_other',
      }),
    ).toEqual({ teamId: 'tm_a', explicitTeamDenied: true });
  });
});
