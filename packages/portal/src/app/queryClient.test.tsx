import { MemohApiError } from '@memoh/api-sdk';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { getActiveTeamId, setActiveTeamId } from '#shared/session/teamStore';
import { createPortalQueryClient } from './queryClient';

function makeUnauthenticatedError(): MemohApiError {
  return new MemohApiError({
    kind: 'unauthenticated',
    code: 'iam.unauthenticated',
    status: 401,
    message: 'Session expired',
    retryable: false,
    retryAfterMs: null,
    requestId: null,
    traceId: null,
    fieldViolations: [],
    metadata: {},
    cause: undefined,
  });
}

describe('createPortalQueryClient', () => {
  beforeEach(() => {
    window.localStorage.clear();
    setActiveTeamId('team_active');
    window.history.replaceState(null, '', '/');
  });

  afterEach(() => {
    window.history.replaceState(null, '', '/');
    setActiveTeamId(null);
  });

  it('clears active team and cache, notifies onUnauthenticated, and redirects with return_to on unauthenticated query error', async () => {
    window.history.replaceState(null, '', '/settings/account?tab=sessions');
    const onNavigate = vi.fn<(url: string) => void>();
    const onUnauthenticated = vi.fn<() => void>();
    const qc = createPortalQueryClient({
      onUnauthenticatedNavigate: onNavigate,
      onUnauthenticated,
    });
    qc.setQueryData(['site', 'meta'], { edition: 'oss' });

    await expect(
      qc.fetchQuery({
        queryKey: ['account', 'me'],
        queryFn: () => Promise.reject(makeUnauthenticatedError()),
        retry: false,
      }),
    ).rejects.toThrow('Session expired');

    expect(getActiveTeamId()).toBeNull();
    expect(qc.getQueryData(['site', 'meta'])).toBeUndefined();
    expect(onUnauthenticated).toHaveBeenCalledTimes(1);
    expect(onNavigate).toHaveBeenCalledWith('/login?return_to=%2Fsettings%2Faccount%3Ftab%3Dsessions');
  });

  it.each(['/login', '/login/mfa', '/signup/complete', '/teams/invites/tok_1', '/settings/email-change'])(
    'does not clear or redirect when already on public auth path %s',
    async (publicPath) => {
      const onNavigate = vi.fn<(url: string) => void>();
      const qc = createPortalQueryClient({ onUnauthenticatedNavigate: onNavigate });

      setActiveTeamId('team_keep');
      window.history.replaceState(null, '', publicPath);
      await expect(
        qc.fetchQuery({
          queryKey: ['account', 'me', publicPath],
          queryFn: () => Promise.reject(makeUnauthenticatedError()),
          retry: false,
        }),
      ).rejects.toThrow('Session expired');

      expect(getActiveTeamId()).toBe('team_keep');
      expect(onNavigate).not.toHaveBeenCalled();
    },
  );
});
