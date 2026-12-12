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
import { getActiveTeamId, setActiveTeamId } from '#shared/session/teamStore';
import {
  cancelPendingLastTeamSync,
  prepareAuthenticatedSession,
  removeTeamFromMyTeamsCache,
  resetPortalTeamQueries,
  schedulePersistLastTeam,
  syncMeLastTeamCache,
  upsertMyTeamsCache,
} from './teamLifecycle';

const mocks = vi.hoisted(() => ({
  setLastTeam: vi.fn<(req: { teamId: string }, opts?: { signal?: AbortSignal }) => Promise<{ lastTeamId: string }>>(),
}));

vi.mock('#shared/api/clients', () => ({
  accountClient: { setLastTeam: mocks.setLastTeam },
}));

describe('teamLifecycle helpers and serialized SetLastTeam queue', () => {
  beforeEach(() => {
    cancelPendingLastTeamSync();
    vi.clearAllMocks();
  });

  afterEach(() => {
    cancelPendingLastTeamSync();
  });

  it('serializes rapid A -> B -> C switches with latest-wins coalescing', async () => {
    let resolveFirst!: (val: { lastTeamId: string }) => void;
    mocks.setLastTeam
      .mockImplementationOnce(
        () =>
          new Promise((resolve) => {
            resolveFirst = resolve;
          }),
      )
      .mockResolvedValueOnce({ lastTeamId: 'tm_c' });

    schedulePersistLastTeam('tm_a');
    schedulePersistLastTeam('tm_b');
    schedulePersistLastTeam('tm_c');

    expect(mocks.setLastTeam).toHaveBeenCalledTimes(1);
    expect(mocks.setLastTeam).toHaveBeenNthCalledWith(1, { teamId: 'tm_a' }, { signal: expect.any(AbortSignal) });

    resolveFirst({ lastTeamId: 'tm_a' });
    await vi.waitFor(() => {
      expect(mocks.setLastTeam).toHaveBeenCalledTimes(2);
    });
    // Intermediate tm_b was coalesced; tm_c ran strictly after tm_a completed.
    expect(mocks.setLastTeam).toHaveBeenNthCalledWith(2, { teamId: 'tm_c' }, { signal: expect.any(AbortSignal) });
  });

  it('aborts in-flight SetLastTeam on logout and still drains a new user switch queued before the old call settles', async () => {
    let resolveFirst!: (val: { lastTeamId: string }) => void;
    let firstSignal: AbortSignal | undefined;
    mocks.setLastTeam
      .mockImplementationOnce((_req, opts) => {
        firstSignal = opts?.signal;
        return new Promise((resolve) => {
          resolveFirst = resolve;
        });
      })
      .mockResolvedValueOnce({ lastTeamId: 'tm_user_b' });

    schedulePersistLastTeam('tm_user_a');
    schedulePersistLastTeam('tm_user_a_2');
    cancelPendingLastTeamSync();
    expect(firstSignal?.aborted).toBe(true);

    // User B logs in and switches teams before User A's aborted promise settles.
    schedulePersistLastTeam('tm_user_b');
    resolveFirst({ lastTeamId: 'tm_user_a' });

    await vi.waitFor(() => {
      expect(mocks.setLastTeam).toHaveBeenCalledTimes(2);
    });
    expect(mocks.setLastTeam).toHaveBeenNthCalledWith(2, { teamId: 'tm_user_b' }, { signal: expect.any(AbortSignal) });
  });

  it('evicts stale prior-user queries while preserving siteMeta on prepareAuthenticatedSession', () => {
    const qc = new QueryClient();
    const onResetSession = vi.fn<() => void>();
    qc.setQueryData(portalQueryKeys.siteMeta, {
      edition: 'oss',
      capabilities: { tenancyMode: TenancyMode.MULTI },
    });
    qc.setQueryData(
      portalQueryKeys.me,
      create(GetMeResponseSchema, { user: create(UserSchema, { id: 'usr_old', lastTeamId: 'tm_old' }) }),
    );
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
    setActiveTeamId(null);
  });

  it('resets only team-scoped queries and updates myTeams and me caches cleanly', () => {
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
    qc.setQueryData(
      portalQueryKeys.me,
      create(GetMeResponseSchema, { user: create(UserSchema, { id: 'usr_1', lastTeamId: 'tm_a' }) }),
    );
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
    // Account-scoped, site, team-list, notifications, and PAT scopes stay intact.
    expect(qc.getQueryData(portalQueryKeys.siteMeta)).toBeDefined();
    expect(qc.getQueryData(portalQueryKeys.me)).toBeDefined();
    expect(qc.getQueryData(portalQueryKeys.myTeams)).toBeDefined();
    expect(qc.getQueryData(portalQueryKeys.unreadCount)).toBeDefined();
    expect(
      qc.getQueryData(portalQueryKeys.grantableScopes(CredentialKind.PERSONAL_ACCESS_TOKEN, 'usr_1')),
    ).toBeDefined();

    upsertMyTeamsCache(qc, mB);
    expect(qc.getQueryData<typeof ListMyTeamsResponseSchema>(portalQueryKeys.myTeams)).toBeDefined();
    const remaining = removeTeamFromMyTeamsCache(qc, 'tm_a');
    expect(remaining.map((entry) => entry.team?.id)).toEqual(['tm_b']);

    syncMeLastTeamCache(qc, 'tm_b');
    const me = qc.getQueryData<ReturnType<typeof create<typeof GetMeResponseSchema>>>(portalQueryKeys.me);
    expect(me?.user?.lastTeamId).toBe('tm_b');
  });
});
