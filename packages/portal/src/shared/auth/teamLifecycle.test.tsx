import { create } from '@bufbuild/protobuf';
import {
  CredentialKind,
  GetMeResponseSchema,
  ListMyTeamsResponseSchema,
  TeamMemberSchema,
  TeamMembershipSchema,
  TeamSchema,
  TenancyMode,
  UserSchema,
} from '@memoh/api-sdk';
import { QueryClient } from '@tanstack/react-query';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { portalQueryKeys } from '#shared/api/queryKeys';
import {
  getActiveTeamId,
  getActiveTeamUserId,
  readUserLastTeamId,
  setActiveTeamId,
  writeUserLastTeamId,
} from '#shared/session/teamStore';
import {
  prepareAuthenticatedSession,
  removeTeamFromMyTeamsCache,
  resetPortalTeamQueries,
  upsertMyTeamsCache,
} from './teamLifecycle';

describe('teamLifecycle cache and session handoff helpers', () => {
  beforeEach(() => {
    window.sessionStorage.clear();
    window.localStorage.clear();
    setActiveTeamId(null);
  });

  afterEach(() => {
    window.sessionStorage.clear();
    window.localStorage.clear();
    setActiveTeamId(null);
  });

  it('evicts stale prior-user queries while preserving siteMeta on prepareAuthenticatedSession', () => {
    const qc = new QueryClient();
    const onResetSession = vi.fn<() => void>();
    qc.setQueryData(portalQueryKeys.siteMeta, {
      edition: 'oss',
      capabilities: { tenancyMode: TenancyMode.MULTI },
    });
    qc.setQueryData(portalQueryKeys.me, create(GetMeResponseSchema, { user: create(UserSchema, { id: 'usr_old' }) }));
    qc.setQueryData(portalQueryKeys.myTeams, create(ListMyTeamsResponseSchema, { items: [] }));
    qc.setQueryData(portalQueryKeys.currentTeam('tm_old'), { team: { id: 'tm_old' } });

    prepareAuthenticatedSession(qc, {
      activeTeamId: 'tm_new',
      userId: 'usr_new',
      onResetSession,
    });

    expect(onResetSession).toHaveBeenCalledTimes(1);
    expect(qc.getQueryData(portalQueryKeys.siteMeta)).toBeDefined();
    expect(qc.getQueryData(portalQueryKeys.me)).toBeUndefined();
    expect(qc.getQueryData(portalQueryKeys.myTeams)).toBeUndefined();
    expect(qc.getQueryData(portalQueryKeys.currentTeam('tm_old'))).toBeUndefined();
    expect(getActiveTeamId()).toBe('tm_new');
    expect(readUserLastTeamId('usr_new')).toBe('tm_new');
  });

  it('preserves same-browser localStorage preference on multi-tenant relogin instead of clobbering with server default', () => {
    const qc = new QueryClient();
    qc.setQueryData(portalQueryKeys.siteMeta, {
      edition: 'oss',
      capabilities: { tenancyMode: TenancyMode.MULTI },
    });
    writeUserLastTeamId('usr_returning', 'tm_remembered');

    prepareAuthenticatedSession(qc, {
      activeTeamId: 'tm_server_default',
      userId: 'usr_returning',
    });

    // Tab activeTeamId is cleared so AuthGuard validates and restores tm_remembered from localStorage.
    expect(getActiveTeamId()).toBeNull();
    expect(readUserLastTeamId('usr_returning')).toBe('tm_remembered');
  });

  it('preserves localStorage relogin memory and defers userId binding when siteMeta is not yet cached (OAuth -> MFA/Signup)', () => {
    const qc = new QueryClient();
    writeUserLastTeamId('usr_oauth', 'tm_oauth_prev');

    prepareAuthenticatedSession(qc, {
      activeTeamId: 'tm_default',
      userId: 'usr_oauth',
    });
    expect(getActiveTeamId()).toBeNull();
    expect(readUserLastTeamId('usr_oauth')).toBe('tm_oauth_prev');

    // Fresh user without prior localStorage gets immediate activeTeamId with userId=null so AuthGuard binds & persists.
    prepareAuthenticatedSession(qc, {
      activeTeamId: 'tm_fresh',
      userId: 'usr_fresh',
    });
    expect(getActiveTeamId()).toBe('tm_fresh');
    expect(getActiveTeamUserId()).toBeNull();
  });

  it('resets only team-scoped queries and optimistically updates myTeams cache cleanly', () => {
    const qc = new QueryClient();
    const mA = create(TeamMembershipSchema, {
      team: create(TeamSchema, { id: 'tm_a', slug: 'a', displayName: 'A', status: 'ACTIVE' }),
      member: create(TeamMemberSchema, { teamId: 'tm_a', role: 'OWNER' }),
    });
    const mB = create(TeamMembershipSchema, {
      team: create(TeamSchema, { id: 'tm_b', slug: 'b', displayName: 'B', status: 'ACTIVE' }),
      member: create(TeamMemberSchema, { teamId: 'tm_b', role: 'OWNER' }),
    });

    qc.setQueryData(portalQueryKeys.siteMeta, { edition: 'oss' });
    qc.setQueryData(portalQueryKeys.me, create(GetMeResponseSchema, { user: create(UserSchema, { id: 'usr_1' }) }));
    qc.setQueryData(portalQueryKeys.myTeams, create(ListMyTeamsResponseSchema, { items: [mA] }));
    qc.setQueryData(portalQueryKeys.unreadCount, { unreadCount: 3 });
    qc.setQueryData(portalQueryKeys.currentTeam('tm_a'), { team: mA.team });
    qc.setQueryData(portalQueryKeys.teamMembers('tm_a', ''), { items: [] });
    qc.setQueryData(portalQueryKeys.grantableScopes(CredentialKind.TEAM_API_KEY, 'tm_a'), { scopes: [] });
    qc.setQueryData(portalQueryKeys.grantableScopes(CredentialKind.PERSONAL_ACCESS_TOKEN, 'usr_1'), { scopes: [] });

    resetPortalTeamQueries(qc);
    expect(qc.getQueryData(portalQueryKeys.currentTeam('tm_a'))).toBeUndefined();
    expect(qc.getQueryData(portalQueryKeys.teamMembers('tm_a', ''))).toBeUndefined();
    expect(qc.getQueryData(portalQueryKeys.grantableScopes(CredentialKind.TEAM_API_KEY, 'tm_a'))).toBeUndefined();
    expect(qc.getQueryData(portalQueryKeys.siteMeta)).toBeDefined();
    expect(qc.getQueryData(portalQueryKeys.me)).toBeDefined();
    expect(qc.getQueryData(portalQueryKeys.myTeams)).toBeDefined();
    expect(qc.getQueryData(portalQueryKeys.unreadCount)).toBeDefined();
    expect(
      qc.getQueryData(portalQueryKeys.grantableScopes(CredentialKind.PERSONAL_ACCESS_TOKEN, 'usr_1')),
    ).toBeDefined();

    upsertMyTeamsCache(qc, mB);
    const remaining = removeTeamFromMyTeamsCache(qc, 'tm_a');
    expect(remaining.map((entry) => entry.team?.id)).toEqual(['tm_b']);
  });
});
