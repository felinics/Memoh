import { MemohApiError } from '@memoh/api-sdk';
import { onlineManager } from '@tanstack/react-query';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { PORTAL_LOGOUT_STORAGE_KEY } from '#shared/session/sessionSync';
import { getActiveTeamId, setActiveTeamId } from '#shared/session/teamStore';
import { createPortalQueryClient } from './queryClient';

function makeApiError(overrides: Partial<ConstructorParameters<typeof MemohApiError>[0]>): MemohApiError {
  return new MemohApiError({
    kind: 'internal',
    code: 'internal_error',
    status: 500,
    message: 'Unexpected failure',
    retryable: false,
    retryAfterMs: null,
    requestId: null,
    traceId: null,
    fieldViolations: [],
    metadata: {},
    cause: undefined,
    ...overrides,
  });
}

function makeUnauthenticatedError(): MemohApiError {
  return makeApiError({
    kind: 'unauthenticated',
    code: 'iam.unauthenticated',
    status: 401,
    message: 'Session expired',
  });
}

describe('createPortalQueryClient', () => {
  beforeEach(() => {
    window.localStorage.clear();
    setActiveTeamId('team_active');
    window.history.replaceState(null, '', '/');
    onlineManager.setOnline(true);
  });

  afterEach(() => {
    window.history.replaceState(null, '', '/');
    setActiveTeamId(null);
    onlineManager.setOnline(true);
  });

  it('clears active team and cache, broadcasts session end, notifies onUnauthenticated, and redirects with return_to on 401', async () => {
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
    expect(window.localStorage.getItem(PORTAL_LOGOUT_STORAGE_KEY)).toContain('unauthenticated');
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

  it('configures online networkMode, refetchOnReconnect, SDK retry policy, and Retry-After backoff', () => {
    const qc = createPortalQueryClient();
    const defaults = qc.getDefaultOptions();

    expect(defaults.queries?.networkMode).toBe('online');
    expect(defaults.queries?.refetchOnReconnect).toBe(true);
    expect(defaults.mutations?.networkMode).toBe('online');
    expect(defaults.mutations?.retry).toBe(false);

    const retry = defaults.queries?.retry;
    const retryDelay = defaults.queries?.retryDelay;
    expect(typeof retry).toBe('function');
    expect(typeof retryDelay).toBe('function');

    const retryFn = typeof retry === 'function' ? retry : () => false;
    const retryDelayFn = typeof retryDelay === 'function' ? retryDelay : () => 0;

    const retryableNetwork = makeApiError({
      kind: 'network',
      code: 'client.network_error',
      status: 0,
      retryable: true,
    });
    const nonRetryable4xx = makeApiError({
      kind: 'invalid_input',
      code: 'iam.invalid_input',
      status: 400,
      retryable: false,
    });
    const shortRateLimit = makeApiError({
      kind: 'rate_limited',
      code: 'iam.rate_limited',
      status: 429,
      retryable: true,
      retryAfterMs: 3000,
    });
    const longRateLimit = makeApiError({
      kind: 'rate_limited',
      code: 'iam.rate_limited',
      status: 429,
      retryable: true,
      retryAfterMs: 30_000,
    });

    expect(retryFn(0, retryableNetwork)).toBe(true);
    expect(retryFn(1, retryableNetwork)).toBe(true);
    expect(retryFn(2, retryableNetwork)).toBe(false);
    expect(retryFn(0, nonRetryable4xx)).toBe(false);
    expect(retryFn(0, makeUnauthenticatedError())).toBe(false);
    expect(retryFn(0, shortRateLimit)).toBe(true);
    expect(retryFn(0, longRateLimit)).toBe(false);

    expect(retryDelayFn(0, shortRateLimit)).toBe(3000);
    expect(retryDelayFn(0, retryableNetwork)).toBe(1000);
    expect(retryDelayFn(1, retryableNetwork)).toBe(2000);
  });

  it('synchronizes browser offline and online events into TanStack Query onlineManager', () => {
    createPortalQueryClient();

    window.dispatchEvent(new Event('offline'));
    expect(onlineManager.isOnline()).toBe(false);

    window.dispatchEvent(new Event('online'));
    expect(onlineManager.isOnline()).toBe(true);
  });
});
