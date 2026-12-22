import { MemohApiError } from '@memoh/api-sdk';
import { MutationObserver, onlineManager } from '@tanstack/react-query';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { PORTAL_LOGOUT_STORAGE_KEY } from '#shared/session/sessionSync';
import { getActiveTenantId, setActiveTenantId } from '#shared/session/tenantStore';
import { createPortalQueryClient, isPublicAuthPath } from './queryClient';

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
    setActiveTenantId('tenant_active');
    window.history.replaceState(null, '', '/');
    onlineManager.setOnline(true);
  });

  afterEach(() => {
    window.history.replaceState(null, '', '/');
    setActiveTenantId(null);
    onlineManager.setOnline(true);
  });

  it('clears active tenant and cache, broadcasts session end, notifies onUnauthenticated, and redirects with return_to on 401', async () => {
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

    expect(getActiveTenantId()).toBeNull();
    expect(qc.getQueryData(['site', 'meta'])).toBeUndefined();
    expect(window.localStorage.getItem(PORTAL_LOGOUT_STORAGE_KEY)).toContain('unauthenticated');
    expect(onUnauthenticated).toHaveBeenCalledTimes(1);
    expect(onNavigate).toHaveBeenCalledWith('/login?return_to=%2Fsettings%2Faccount%3Ftab%3Dsessions');
  });

  it('uses window.location.replace by default on 401 so Back does not trap users on expired protected routes', async () => {
    window.history.replaceState(null, '', '/settings/security');
    const replaceSpy = vi.spyOn(window.location, 'replace').mockImplementation(() => undefined);
    const assignSpy = vi.spyOn(window.location, 'assign').mockImplementation(() => undefined);
    try {
      const qc = createPortalQueryClient();
      await expect(
        qc.fetchQuery({
          queryKey: ['account', 'me', 'replace-default'],
          queryFn: () => Promise.reject(makeUnauthenticatedError()),
          retry: false,
        }),
      ).rejects.toThrow('Session expired');

      expect(replaceSpy).toHaveBeenCalledWith('/login?return_to=%2Fsettings%2Fsecurity');
      expect(assignSpy).not.toHaveBeenCalled();
    } finally {
      replaceSpy.mockRestore();
      assignSpy.mockRestore();
    }
  });

  it('deduplicates redirect, callback, and logout broadcast when parallel GetMe and ListMyTenants both return 401', async () => {
    window.history.replaceState(null, '', '/');
    const onNavigate = vi.fn<(url: string) => void>();
    const onUnauthenticated = vi.fn<() => void>();
    const setItemSpy = vi.spyOn(window.localStorage, 'setItem');
    const qc = createPortalQueryClient({
      onUnauthenticatedNavigate: onNavigate,
      onUnauthenticated,
    });

    try {
      const results = await Promise.allSettled([
        qc.fetchQuery({
          queryKey: portalQueryKeys.me,
          queryFn: () => Promise.reject(makeUnauthenticatedError()),
          retry: false,
        }),
        qc.fetchQuery({
          queryKey: portalQueryKeys.myTenants,
          queryFn: () => Promise.reject(makeUnauthenticatedError()),
          retry: false,
        }),
      ]);

      expect(results.every((entry) => entry.status === 'rejected')).toBe(true);
      expect(onUnauthenticated).toHaveBeenCalledTimes(1);
      expect(onNavigate).toHaveBeenCalledTimes(1);
      expect(onNavigate).toHaveBeenCalledWith('/login');
      const logoutBroadcasts = setItemSpy.mock.calls.filter(([key]) => key === PORTAL_LOGOUT_STORAGE_KEY);
      expect(logoutBroadcasts).toHaveLength(1);
    } finally {
      setItemSpy.mockRestore();
    }
  });

  it.each([
    '/login',
    '/login/help',
    '/login/mfa',
    '/login/magic',
    '/signup/complete',
    '/teams/invites/tok_1',
    '/settings/email-change',
  ])('does not clear or redirect when already on public auth path %s', async (publicPath) => {
    expect(isPublicAuthPath(publicPath)).toBe(true);
    const onNavigate = vi.fn<(url: string) => void>();
    const qc = createPortalQueryClient({ onUnauthenticatedNavigate: onNavigate });

    setActiveTenantId('tenant_keep');
    window.history.replaceState(null, '', publicPath);
    await expect(
      qc.fetchQuery({
        queryKey: ['account', 'me', publicPath],
        queryFn: () => Promise.reject(makeUnauthenticatedError()),
        retry: false,
      }),
    ).rejects.toThrow('Session expired');

    expect(getActiveTenantId()).toBe('tenant_keep');
    expect(onNavigate).not.toHaveBeenCalled();
  });

  it('honors host extraPublicPathPrefixes case-insensitively while rejecting collisions, percent-encoded bypasses, and invalid prefixes', async () => {
    const extra = [
      '/p',
      '/r',
      '/share/',
      '/',
      '//',
      '///',
      '//settings',
      '/p//sub',
      '/p/../settings',
      '/p?tab=1',
      '/p#hash',
      '',
      'relative',
    ];
    expect(isPublicAuthPath('/p', extra)).toBe(true);
    expect(isPublicAuthPath('/p/sample-code', extra)).toBe(true);
    expect(isPublicAuthPath('/P/SAMPLE-CODE', extra)).toBe(true);
    expect(isPublicAuthPath('/R/CODE123', extra)).toBe(true);
    expect(isPublicAuthPath('/share/item-1', extra)).toBe(true);
    expect(isPublicAuthPath('/SHARE/Item-1', extra)).toBe(true);

    // Prefix collisions and percent-encoded paths must fail closed.
    expect(isPublicAuthPath('/profile', extra)).toBe(false);
    expect(isPublicAuthPath('/reset-password', extra)).toBe(false);
    expect(isPublicAuthPath('/register', extra)).toBe(false);
    expect(isPublicAuthPath('/r%2Ffoo', extra)).toBe(false);
    expect(isPublicAuthPath('/%72/code', extra)).toBe(false);
    expect(isPublicAuthPath('/p%2Ffoo', extra)).toBe(false);
    expect(isPublicAuthPath('/%70/code', extra)).toBe(false);

    // Root, multi-slash, traversal, query/hash, and relative prefixes must be ignored.
    expect(isPublicAuthPath('/', extra)).toBe(false);
    expect(isPublicAuthPath('//settings', extra)).toBe(false);
    expect(isPublicAuthPath('///settings', extra)).toBe(false);
    expect(isPublicAuthPath('/relative/path', extra)).toBe(false);

    let activePrefixes: readonly string[] = ['/p'];
    const onNavigate = vi.fn<(url: string) => void>();
    const qc = createPortalQueryClient({
      onUnauthenticatedNavigate: onNavigate,
      extraPublicPathPrefixes: () => activePrefixes,
    });

    setActiveTenantId('tenant_keep');
    window.history.replaceState(null, '', '/P/sample-code');
    await expect(
      qc.fetchQuery({
        queryKey: ['account', 'me', 'extra-public'],
        queryFn: () => Promise.reject(makeUnauthenticatedError()),
        retry: false,
      }),
    ).rejects.toThrow('Session expired');

    expect(getActiveTenantId()).toBe('tenant_keep');
    expect(onNavigate).not.toHaveBeenCalled();

    // Updating the prefix getter dynamically takes effect on subsequent 401 errors.
    activePrefixes = ['/share/'];
    await expect(
      qc.fetchQuery({
        queryKey: ['account', 'me', 'extra-public-removed'],
        queryFn: () => Promise.reject(makeUnauthenticatedError()),
        retry: false,
      }),
    ).rejects.toThrow('Session expired');

    expect(getActiveTenantId()).toBeNull();
    expect(onNavigate).toHaveBeenCalledWith('/login?return_to=%2FP%2Fsample-code');
  });

  it('configures online query networkMode, always-on mutations, refetchOnReconnect, SDK retry policy, and Retry-After backoff', () => {
    const qc = createPortalQueryClient();
    const defaults = qc.getDefaultOptions();

    expect(defaults.queries?.networkMode).toBe('online');
    expect(defaults.queries?.refetchOnReconnect).toBe(true);
    expect(defaults.mutations?.networkMode).toBe('always');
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

  it('fails mutations fast while offline instead of pausing them for a silent replay on reconnect', async () => {
    const qc = createPortalQueryClient();
    onlineManager.setOnline(false);
    const networkErr = makeApiError({ kind: 'network', code: 'client.network_error', status: 0, retryable: true });
    const mutationFn = vi.fn<() => Promise<never>>(() => Promise.reject(networkErr));
    const observer = new MutationObserver(qc, { mutationFn });

    const outcome = await Promise.race([
      observer.mutate().then(
        () => 'resolved',
        (error: unknown) => error,
      ),
      new Promise((resolve) => {
        window.setTimeout(() => resolve('paused'), 200);
      }),
    ]);

    expect(outcome).toBe(networkErr);
    expect(mutationFn).toHaveBeenCalledTimes(1);
    expect(observer.getCurrentResult().isPaused).toBe(false);
    expect(observer.getCurrentResult().isError).toBe(true);
  });

  it('synchronizes browser offline and online events into TanStack Query onlineManager', () => {
    createPortalQueryClient();

    window.dispatchEvent(new Event('offline'));
    expect(onlineManager.isOnline()).toBe(false);

    window.dispatchEvent(new Event('online'));
    expect(onlineManager.isOnline()).toBe(true);
  });

  it('centrally invalidates myTenants on auth.tenant_required with dedupe, ignoring auth.forbidden and PENDING_DELETION tenants', async () => {
    const qc = createPortalQueryClient();
    const invalidateSpy = vi.spyOn(qc, 'invalidateQueries');
    setActiveTenantId('tnt_revoked', { userId: 'usr_1' });
    qc.setQueryData(portalQueryKeys.myTenants, {
      items: [{ tenant: { id: 'tnt_revoked', status: 'ACTIVE' } }],
    });

    const revokedErr = makeApiError({ code: 'auth.tenant_required', kind: 'permission_denied', status: 403 });
    await expect(
      qc.fetchQuery({
        queryKey: ['support', 'tickets', 'tnt_revoked'],
        queryFn: () => Promise.reject(revokedErr),
        retry: false,
      }),
    ).rejects.toBe(revokedErr);

    expect(invalidateSpy).toHaveBeenCalledTimes(1);
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: portalQueryKeys.myTenants });

    // Second failure within cooldown for the same tenant is deduped.
    await expect(
      qc.fetchQuery({
        queryKey: ['billing', 'summary', 'tnt_revoked'],
        queryFn: () => Promise.reject(revokedErr),
        retry: false,
      }),
    ).rejects.toBe(revokedErr);
    expect(invalidateSpy).toHaveBeenCalledTimes(1);

    // Generic role permission denial (auth.forbidden) does not trigger myTenants invalidation.
    invalidateSpy.mockClear();
    setActiveTenantId('tnt_other', { userId: 'usr_1' });
    const forbiddenErr = makeApiError({ code: 'auth.forbidden', kind: 'permission_denied', status: 403 });
    await expect(
      qc.fetchQuery({
        queryKey: ['audit', 'events', 'tnt_other'],
        queryFn: () => Promise.reject(forbiddenErr),
        retry: false,
      }),
    ).rejects.toBe(forbiddenErr);
    expect(invalidateSpy).not.toHaveBeenCalled();

    // Known PENDING_DELETION tenant does not loop myTenants invalidation on auth.tenant_required.
    setActiveTenantId('tnt_pending', { userId: 'usr_1' });
    qc.setQueryData(portalQueryKeys.myTenants, {
      items: [{ tenant: { id: 'tnt_pending', status: 'PENDING_DELETION' } }],
    });
    await expect(
      qc.fetchQuery({
        queryKey: ['tenant', 'current', 'tnt_pending'],
        queryFn: () => Promise.reject(revokedErr),
        retry: false,
      }),
    ).rejects.toBe(revokedErr);
    expect(invalidateSpy).not.toHaveBeenCalled();
  });
});
