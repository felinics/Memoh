import { TenancyMode } from '@memoh/api-sdk';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, cleanup, render, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { PortalLifecycleContext } from '#shared/auth/lifecycleContext';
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
});
