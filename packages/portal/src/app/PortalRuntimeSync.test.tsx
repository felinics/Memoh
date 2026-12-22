import { TenancyMode } from '@memoh/api-sdk';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, cleanup, render, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { PortalLifecycleContext } from '#shared/auth/lifecycleContext';
import { getActiveLocale, registerPortalLocaleLoader, setPortalLocale } from '#shared/i18n';
import { PORTAL_LOGOUT_STORAGE_KEY } from '#shared/session/sessionSync';
import {
  getActiveTenantId,
  readUserLastTenantId,
  setActiveTenantId,
  writeUserLastTenantId,
} from '#shared/session/tenantStore';
import { PortalRuntimeSync } from './PortalRuntimeSync';

const mocks = vi.hoisted(() => ({
  getSiteMeta: vi.fn<() => Promise<unknown>>(),
  getMe: vi.fn<() => Promise<unknown>>(),
  listMyTenants: vi.fn<() => Promise<unknown>>(),
  initErrorTracking: vi.fn<(meta: unknown) => Promise<void>>(),
  setErrorTrackingPrincipal: vi.fn<(principal: unknown) => void>(),
  onTenantChanged: vi.fn<(tenantId: string) => void>(),
  onLoggedOut: vi.fn<() => void>(),
}));

const testLifecycleHandlers = {
  onTenantChanged: mocks.onTenantChanged,
  onLoggedOut: mocks.onLoggedOut,
};

vi.mock('#shared/api/clients', () => ({
  siteClient: { getSiteMeta: mocks.getSiteMeta },
  accountClient: { getMe: mocks.getMe },
  tenantClient: { listMyTenants: mocks.listMyTenants },
}));

vi.mock('#shared/api/errorTracking', () => ({
  initErrorTracking: mocks.initErrorTracking,
  setErrorTrackingPrincipal: mocks.setErrorTrackingPrincipal,
}));

describe('PortalRuntimeSync', () => {
  beforeEach(() => {
    window.sessionStorage.clear();
    window.localStorage.clear();
    window.history.replaceState(null, '', '/');
    setActiveTenantId(null);
    vi.clearAllMocks();
    mocks.initErrorTracking.mockResolvedValue();
  });

  afterEach(() => {
    window.sessionStorage.clear();
    window.localStorage.clear();
    window.history.replaceState(null, '', '/');
    setActiveTenantId(null);
    cleanup();
  });

  it('passively observes siteMeta and me updates, syncs principal with activeTenantId, and clears principal on sign-out', async () => {
    const qc = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    });

    render(
      <QueryClientProvider client={qc}>
        <PortalRuntimeSync />
      </QueryClientProvider>,
    );

    expect(mocks.getSiteMeta).not.toHaveBeenCalled();
    expect(mocks.getMe).not.toHaveBeenCalled();
    expect(mocks.listMyTenants).not.toHaveBeenCalled();

    const meta = {
      edition: 'oss',
      capabilities: { tenancyMode: TenancyMode.MULTI },
      errorTracking: { dsn: 'https://key@sentry.example/1' },
    };
    act(() => {
      qc.setQueryData(portalQueryKeys.siteMeta, meta);
      qc.setQueryData(portalQueryKeys.me, { user: { id: 'user_42' } });
      setActiveTenantId('tenant_alpha', { userId: 'user_42' });
    });

    await waitFor(() => {
      expect(mocks.initErrorTracking).toHaveBeenCalledWith(meta);
      expect(mocks.setErrorTrackingPrincipal).toHaveBeenLastCalledWith({
        actorId: 'user_42',
        tenantId: 'tenant_alpha',
        plane: 'customer',
      });
    });

    // Switching activeTenantId re-syncs error tracking principal immediately.
    act(() => {
      setActiveTenantId('tenant_beta', { userId: 'user_42' });
    });
    await waitFor(() => {
      expect(mocks.setErrorTrackingPrincipal).toHaveBeenLastCalledWith({
        actorId: 'user_42',
        tenantId: 'tenant_beta',
        plane: 'customer',
      });
    });

    // Clearing signed-in user data clears the error tracking principal.
    act(() => {
      qc.removeQueries({ queryKey: portalQueryKeys.me });
    });
    await waitFor(() => {
      expect(mocks.setErrorTrackingPrincipal).toHaveBeenLastCalledWith(null);
    });
  });

  it('clears state on cross-tab logout (preserving localStorage preference), clears localStorage on account_deleted, and skips public auth paths', async () => {
    const qc = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    });
    const onNavigate = vi.fn<(url: string) => void>();

    setActiveTenantId('tenant_alpha', { userId: 'user_42', persistPreference: true });
    qc.setQueryData(portalQueryKeys.me, { user: { id: 'user_42' } });
    window.history.replaceState(null, '', '/notifications?tab=preferences');

    render(
      <QueryClientProvider client={qc}>
        <PortalLifecycleContext.Provider value={testLifecycleHandlers}>
          <PortalRuntimeSync onSessionEndedNavigate={onNavigate} />
        </PortalLifecycleContext.Provider>
      </QueryClientProvider>,
    );

    act(() => {
      window.dispatchEvent(
        new StorageEvent('storage', {
          key: PORTAL_LOGOUT_STORAGE_KEY,
          newValue: JSON.stringify({
            type: 'session_ended',
            eventId: 'evt-other-tab-1',
            senderId: 'other-tab',
            reason: 'logout',
            at: Date.now(),
          }),
        }),
      );
    });

    await waitFor(() => {
      expect(getActiveTenantId()).toBeNull();
      expect(readUserLastTenantId('user_42')).toBe('tenant_alpha');
      expect(qc.getQueryData(portalQueryKeys.me)).toBeUndefined();
      expect(mocks.setErrorTrackingPrincipal).toHaveBeenLastCalledWith(null);
      expect(mocks.onLoggedOut).toHaveBeenCalledTimes(1);
      expect(onNavigate).toHaveBeenCalledWith('/login?return_to=%2Fnotifications%3Ftab%3Dpreferences');
    });

    // Cross-tab account_deleted clears the deleted user's localStorage last-tenant record.
    mocks.onLoggedOut.mockClear();
    onNavigate.mockClear();
    writeUserLastTenantId('user_42', 'tenant_alpha');
    setActiveTenantId('tenant_alpha', { userId: 'user_42' });
    qc.setQueryData(portalQueryKeys.me, { user: { id: 'user_42' } });

    act(() => {
      window.dispatchEvent(
        new StorageEvent('storage', {
          key: PORTAL_LOGOUT_STORAGE_KEY,
          newValue: JSON.stringify({
            type: 'session_ended',
            eventId: 'evt-other-tab-delete',
            senderId: 'other-tab',
            reason: 'account_deleted',
            at: Date.now(),
          }),
        }),
      );
    });

    await waitFor(() => {
      expect(getActiveTenantId()).toBeNull();
      expect(readUserLastTenantId('user_42')).toBeNull();
      expect(mocks.onLoggedOut).toHaveBeenCalledTimes(1);
      expect(onNavigate).toHaveBeenCalledWith('/login?return_to=%2Fnotifications%3Ftab%3Dpreferences');
    });

    // On public auth paths, sibling tab session-end events must not clear or redirect.
    mocks.onLoggedOut.mockClear();
    onNavigate.mockClear();
    setActiveTenantId('tenant_keep');
    window.history.replaceState(null, '', '/login');

    act(() => {
      window.dispatchEvent(
        new StorageEvent('storage', {
          key: PORTAL_LOGOUT_STORAGE_KEY,
          newValue: JSON.stringify({
            type: 'session_ended',
            eventId: 'evt-other-tab-2',
            senderId: 'other-tab',
            reason: 'logout',
            at: Date.now(),
          }),
        }),
      );
    });

    expect(getActiveTenantId()).toBe('tenant_keep');
    expect(mocks.onLoggedOut).not.toHaveBeenCalled();
    expect(onNavigate).not.toHaveBeenCalled();
  });

  it('re-synchronizes locale on bfcache pageshow restore and removes listener on unmount', async () => {
    const qc = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    });
    window.localStorage.setItem('memoh:locale', 'en-US');
    await setPortalLocale('en-US');

    const { unmount } = render(
      <QueryClientProvider client={qc}>
        <PortalRuntimeSync />
      </QueryClientProvider>,
    );

    expect(getActiveLocale()).toBe('en-US');

    // Simulate locale updated in storage while page was frozen in bfcache.
    window.localStorage.setItem('memoh:locale', 'ja-JP');
    const persistedEvent = new Event('pageshow');
    Object.defineProperty(persistedEvent, 'persisted', { value: true });

    act(() => {
      window.dispatchEvent(persistedEvent);
    });

    await waitFor(() => {
      expect(getActiveLocale()).toBe('ja-JP');
      expect(document.documentElement.lang).toBe('ja-JP');
    });

    // After unmount, pageshow no longer mutates active locale.
    unmount();
    window.localStorage.setItem('memoh:locale', 'zh-CN');
    const afterUnmountEvent = new Event('pageshow');
    Object.defineProperty(afterUnmountEvent, 'persisted', { value: true });
    act(() => {
      window.dispatchEvent(afterUnmountEvent);
    });
    expect(getActiveLocale()).toBe('ja-JP');
    await setPortalLocale('en-US');
  });

  it('cancels pending locale retry timers on unmount and recovers unloaded external loaders on pageshow', async () => {
    vi.useFakeTimers();
    const qc = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    });
    window.localStorage.setItem('memoh:locale', 'zh-CN');
    await setPortalLocale('zh-CN');

    let externalAttempts = 0;
    let externalLoaded = false;
    const unregister = registerPortalLocaleLoader({
      isLoaded: (loc) => loc === 'en-US' || (loc === 'zh-CN' && externalLoaded),
      load: (loc) => {
        if (loc !== 'zh-CN') return Promise.resolve();
        externalAttempts += 1;
        if (externalAttempts === 1) {
          return Promise.reject(new Error('host chunk failed on mount'));
        }
        externalLoaded = true;
        return Promise.resolve();
      },
    });

    try {
      const { unmount } = render(
        <QueryClientProvider client={qc}>
          <PortalRuntimeSync />
        </QueryClientProvider>,
      );

      await act(async () => {
        await Promise.resolve();
        await Promise.resolve();
      });
      expect(externalAttempts).toBe(1);

      // Unmounting must cancel the scheduled 300ms retry timer.
      unmount();
      await act(async () => {
        await vi.advanceTimersByTimeAsync(2000);
      });
      expect(externalAttempts).toBe(1);

      // Remounting and firing a non-persisted pageshow while external loader is still missing recovers it.
      const second = render(
        <QueryClientProvider client={qc}>
          <PortalRuntimeSync />
        </QueryClientProvider>,
      );
      await act(async () => {
        await Promise.resolve();
        await Promise.resolve();
      });
      expect(externalAttempts).toBe(2);
      expect(externalLoaded).toBe(true);

      // Reset external loader state and verify pageshow triggers recovery when unloaded.
      externalLoaded = false;
      const pageShowEvent = new Event('pageshow');
      Object.defineProperty(pageShowEvent, 'persisted', { value: false });
      act(() => {
        window.dispatchEvent(pageShowEvent);
      });
      await act(async () => {
        await Promise.resolve();
        await Promise.resolve();
      });
      expect(externalAttempts).toBe(3);
      expect(externalLoaded).toBe(true);
      second.unmount();
    } finally {
      unregister();
      vi.useRealTimers();
      await setPortalLocale('en-US');
    }
  });

  it('replaces history entry instead of pushing when default cross-tab session-end redirect runs', async () => {
    const qc = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    });
    const replaceSpy = vi.spyOn(window.location, 'replace').mockImplementation(() => undefined);
    const assignSpy = vi.spyOn(window.location, 'assign').mockImplementation(() => undefined);
    try {
      window.history.replaceState(null, '', '/settings/account');
      render(
        <QueryClientProvider client={qc}>
          <PortalRuntimeSync />
        </QueryClientProvider>,
      );

      act(() => {
        window.dispatchEvent(
          new StorageEvent('storage', {
            key: PORTAL_LOGOUT_STORAGE_KEY,
            newValue: JSON.stringify({
              type: 'session_ended',
              eventId: 'evt-replace-check',
              senderId: 'other-tab',
              reason: 'logout',
              at: Date.now(),
            }),
          }),
        );
      });

      await waitFor(() => {
        expect(replaceSpy).toHaveBeenCalledWith('/login?return_to=%2Fsettings%2Faccount');
      });
      expect(assignSpy).not.toHaveBeenCalled();
    } finally {
      replaceSpy.mockRestore();
      assignSpy.mockRestore();
    }
  });

  it('clears cache and redirects on bfcache pageshow when a sibling tab logged out while frozen', async () => {
    const qc = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    });
    const invalidateSpy = vi.spyOn(qc, 'invalidateQueries');
    const onNavigate = vi.fn<(url: string) => void>();

    setActiveTenantId('tenant_alpha', { userId: 'user_42', persistPreference: true });
    qc.setQueryData(portalQueryKeys.me, { user: { id: 'user_42' } });
    window.history.replaceState(null, '', '/settings/account');

    render(
      <QueryClientProvider client={qc}>
        <PortalLifecycleContext.Provider value={testLifecycleHandlers}>
          <PortalRuntimeSync onSessionEndedNavigate={onNavigate} />
        </PortalLifecycleContext.Provider>
      </QueryClientProvider>,
    );

    // Simulate logout written to localStorage by another tab while this page was frozen in bfcache
    // (frozen pages do not receive live storage or BroadcastChannel events).
    window.localStorage.setItem(
      PORTAL_LOGOUT_STORAGE_KEY,
      JSON.stringify({
        type: 'session_ended',
        eventId: 'evt-bfcache-logout',
        senderId: 'other-tab',
        reason: 'logout',
        at: Date.now() + 100,
      }),
    );

    const persistedEvent = new Event('pageshow');
    Object.defineProperty(persistedEvent, 'persisted', { value: true });
    act(() => {
      window.dispatchEvent(persistedEvent);
    });

    await waitFor(() => {
      expect(getActiveTenantId()).toBeNull();
      expect(readUserLastTenantId('user_42')).toBe('tenant_alpha');
      expect(qc.getQueryData(portalQueryKeys.me)).toBeUndefined();
      expect(mocks.setErrorTrackingPrincipal).toHaveBeenLastCalledWith(null);
      expect(mocks.onLoggedOut).toHaveBeenCalledTimes(1);
      expect(onNavigate).toHaveBeenCalledWith('/login?return_to=%2Fsettings%2Faccount');
    });
    expect(invalidateSpy).not.toHaveBeenCalled();
  });

  it('revalidates GetMe on bfcache pageshow without false logout from stale pre-login markers, and skips public auth paths', async () => {
    const qc = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    });
    const invalidateSpy = vi.spyOn(qc, 'invalidateQueries');
    const onNavigate = vi.fn<(url: string) => void>();

    // Pre-existing logout marker from a prior session before this page mounted.
    window.localStorage.setItem(
      PORTAL_LOGOUT_STORAGE_KEY,
      JSON.stringify({
        type: 'session_ended',
        eventId: 'evt-prior-session',
        senderId: 'prior-tab',
        reason: 'logout',
        at: Date.now() - 60_000,
      }),
    );
    setActiveTenantId('tenant_alpha', { userId: 'user_42' });
    qc.setQueryData(portalQueryKeys.me, { user: { id: 'user_42' } });
    window.history.replaceState(null, '', '/settings/team');

    render(
      <QueryClientProvider client={qc}>
        <PortalLifecycleContext.Provider value={testLifecycleHandlers}>
          <PortalRuntimeSync onSessionEndedNavigate={onNavigate} />
        </PortalLifecycleContext.Provider>
      </QueryClientProvider>,
    );

    const persistedEvent = new Event('pageshow');
    Object.defineProperty(persistedEvent, 'persisted', { value: true });
    act(() => {
      window.dispatchEvent(persistedEvent);
    });

    await waitFor(() => {
      expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: portalQueryKeys.me });
    });
    expect(getActiveTenantId()).toBe('tenant_alpha');
    expect(mocks.onLoggedOut).not.toHaveBeenCalled();
    expect(onNavigate).not.toHaveBeenCalled();

    // Public auth paths must not invalidate GetMe or redirect on bfcache pageshow.
    invalidateSpy.mockClear();
    window.history.replaceState(null, '', '/login');
    window.localStorage.setItem(
      PORTAL_LOGOUT_STORAGE_KEY,
      JSON.stringify({
        type: 'session_ended',
        eventId: 'evt-public-path',
        senderId: 'other-tab',
        reason: 'logout',
        at: Date.now() + 200,
      }),
    );
    const loginPageShow = new Event('pageshow');
    Object.defineProperty(loginPageShow, 'persisted', { value: true });
    act(() => {
      window.dispatchEvent(loginPageShow);
    });

    expect(invalidateSpy).not.toHaveBeenCalled();
    expect(mocks.onLoggedOut).not.toHaveBeenCalled();
    expect(onNavigate).not.toHaveBeenCalled();
  });

  it('skips cross-tab session-end redirects and bfcache revalidation on host-configured extraPublicPathPrefixes', () => {
    const qc = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    });
    const invalidateSpy = vi.spyOn(qc, 'invalidateQueries');
    const onNavigate = vi.fn<(url: string) => void>();

    setActiveTenantId('tenant_keep');
    window.history.replaceState(null, '', '/p/demo-item');

    render(
      <QueryClientProvider client={qc}>
        <PortalLifecycleContext.Provider value={testLifecycleHandlers}>
          <PortalRuntimeSync onSessionEndedNavigate={onNavigate} extraPublicPathPrefixes={['/p']} />
        </PortalLifecycleContext.Provider>
      </QueryClientProvider>,
    );

    act(() => {
      window.dispatchEvent(
        new StorageEvent('storage', {
          key: PORTAL_LOGOUT_STORAGE_KEY,
          newValue: JSON.stringify({
            type: 'session_ended',
            eventId: 'evt-other-tab-extra-public',
            senderId: 'other-tab',
            reason: 'logout',
            at: Date.now(),
          }),
        }),
      );
    });

    expect(getActiveTenantId()).toBe('tenant_keep');
    expect(mocks.onLoggedOut).not.toHaveBeenCalled();
    expect(onNavigate).not.toHaveBeenCalled();

    // bfcache pageshow restore on an extraPublicPathPrefix must not invalidate GetMe or trigger logout.
    window.localStorage.setItem(
      PORTAL_LOGOUT_STORAGE_KEY,
      JSON.stringify({
        type: 'session_ended',
        eventId: 'evt-bfcache-extra-public',
        senderId: 'other-tab',
        reason: 'logout',
        at: Date.now() + 200,
      }),
    );
    const persistedEvent = new Event('pageshow');
    Object.defineProperty(persistedEvent, 'persisted', { value: true });
    act(() => {
      window.dispatchEvent(persistedEvent);
    });

    expect(invalidateSpy).not.toHaveBeenCalled();
    expect(getActiveTenantId()).toBe('tenant_keep');
    expect(mocks.onLoggedOut).not.toHaveBeenCalled();
    expect(onNavigate).not.toHaveBeenCalled();
  });

  it('keeps listeners stable across inline extraPublicPathPrefixes re-renders while reading updated prefixes', async () => {
    const qc = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    });
    const onNavigate = vi.fn<(url: string) => void>();
    const addSpy = vi.spyOn(window, 'addEventListener');
    const removeSpy = vi.spyOn(window, 'removeEventListener');

    try {
      setActiveTenantId('tenant_keep');
      window.history.replaceState(null, '', '/P/demo-item');

      const { rerender } = render(
        <QueryClientProvider client={qc}>
          <PortalLifecycleContext.Provider value={testLifecycleHandlers}>
            <PortalRuntimeSync onSessionEndedNavigate={onNavigate} extraPublicPathPrefixes={['/p']} />
          </PortalLifecycleContext.Provider>
        </QueryClientProvider>,
      );

      const initialAddCount = addSpy.mock.calls.filter(([type]) => type === 'storage' || type === 'pageshow').length;
      const initialRemoveCount = removeSpy.mock.calls.filter(
        ([type]) => type === 'storage' || type === 'pageshow',
      ).length;

      // Re-rendering with a fresh inline array reference must not tear down or re-bind listeners.
      rerender(
        <QueryClientProvider client={qc}>
          <PortalLifecycleContext.Provider value={testLifecycleHandlers}>
            <PortalRuntimeSync onSessionEndedNavigate={onNavigate} extraPublicPathPrefixes={['/p']} />
          </PortalLifecycleContext.Provider>
        </QueryClientProvider>,
      );

      expect(addSpy.mock.calls.filter(([type]) => type === 'storage' || type === 'pageshow')).toHaveLength(
        initialAddCount,
      );
      expect(removeSpy.mock.calls.filter(([type]) => type === 'storage' || type === 'pageshow')).toHaveLength(
        initialRemoveCount,
      );

      // Uppercase path matching the active prefix still suppresses logout redirect.
      act(() => {
        window.dispatchEvent(
          new StorageEvent('storage', {
            key: PORTAL_LOGOUT_STORAGE_KEY,
            newValue: JSON.stringify({
              type: 'session_ended',
              eventId: 'evt-inline-still-public',
              senderId: 'other-tab',
              reason: 'logout',
              at: Date.now(),
            }),
          }),
        );
      });
      expect(onNavigate).not.toHaveBeenCalled();

      // Updating extraPublicPathPrefixes removes /p exemption without re-subscribing listeners.
      rerender(
        <QueryClientProvider client={qc}>
          <PortalLifecycleContext.Provider value={testLifecycleHandlers}>
            <PortalRuntimeSync onSessionEndedNavigate={onNavigate} extraPublicPathPrefixes={['/other']} />
          </PortalLifecycleContext.Provider>
        </QueryClientProvider>,
      );

      expect(addSpy.mock.calls.filter(([type]) => type === 'storage' || type === 'pageshow')).toHaveLength(
        initialAddCount,
      );

      act(() => {
        window.dispatchEvent(
          new StorageEvent('storage', {
            key: PORTAL_LOGOUT_STORAGE_KEY,
            newValue: JSON.stringify({
              type: 'session_ended',
              eventId: 'evt-inline-now-protected',
              senderId: 'other-tab',
              reason: 'logout',
              at: Date.now() + 10,
            }),
          }),
        );
      });

      await waitFor(() => {
        expect(onNavigate).toHaveBeenCalledWith('/login?return_to=%2FP%2Fdemo-item');
      });
      expect(getActiveTenantId()).toBeNull();
    } finally {
      addSpy.mockRestore();
      removeSpy.mockRestore();
    }
  });
});
