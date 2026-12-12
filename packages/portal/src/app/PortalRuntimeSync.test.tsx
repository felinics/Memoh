import { TenancyMode } from '@memoh/api-sdk';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, cleanup, render, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { PortalLifecycleContext } from '#shared/auth/lifecycleContext';
import { PORTAL_LOGOUT_STORAGE_KEY } from '#shared/session/sessionSync';
import { getActiveTeamId, readUserLastTeamId, setActiveTeamId, writeUserLastTeamId } from '#shared/session/teamStore';
import { PortalRuntimeSync } from './PortalRuntimeSync';

const mocks = vi.hoisted(() => ({
  getSiteMeta: vi.fn<() => Promise<unknown>>(),
  getMe: vi.fn<() => Promise<unknown>>(),
  listMyTeams: vi.fn<() => Promise<unknown>>(),
  initErrorTracking: vi.fn<(meta: unknown) => Promise<void>>(),
  setErrorTrackingPrincipal: vi.fn<(principal: unknown) => void>(),
  onTeamChanged: vi.fn<(teamId: string) => void>(),
  onLoggedOut: vi.fn<() => void>(),
}));

const testLifecycleHandlers = {
  onTeamChanged: mocks.onTeamChanged,
  onLoggedOut: mocks.onLoggedOut,
};

vi.mock('#shared/api/clients', () => ({
  siteClient: { getSiteMeta: mocks.getSiteMeta },
  accountClient: { getMe: mocks.getMe },
  teamClient: { listMyTeams: mocks.listMyTeams },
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
    setActiveTeamId(null);
    vi.clearAllMocks();
    mocks.initErrorTracking.mockResolvedValue();
  });

  afterEach(() => {
    window.sessionStorage.clear();
    window.localStorage.clear();
    window.history.replaceState(null, '', '/');
    setActiveTeamId(null);
    cleanup();
  });

  it('passively observes cache updates, syncs principal with teamId, reconciles team switches, and clears principal on sign-out', async () => {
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
    expect(mocks.listMyTeams).not.toHaveBeenCalled();

    const meta = {
      edition: 'oss',
      capabilities: { tenancyMode: TenancyMode.MULTI },
      errorTracking: { dsn: 'https://key@sentry.example/1' },
    };
    act(() => {
      qc.setQueryData(portalQueryKeys.siteMeta, meta);
      qc.setQueryData(portalQueryKeys.me, { user: { id: 'user_42' } });
      qc.setQueryData(portalQueryKeys.myTeams, {
        items: [{ team: { id: 'team_alpha' } }, { team: { id: 'team_beta' } }],
      });
    });

    await waitFor(() => {
      expect(mocks.initErrorTracking).toHaveBeenCalledWith(meta);
      expect(getActiveTeamId()).toBe('team_alpha');
      expect(mocks.setErrorTrackingPrincipal).toHaveBeenLastCalledWith({
        actorId: 'user_42',
        teamId: 'team_alpha',
        plane: 'customer',
      });
    });

    // Switching to another valid team re-syncs principal teamId immediately.
    act(() => {
      setActiveTeamId('team_beta');
    });
    expect(getActiveTeamId()).toBe('team_beta');
    await waitFor(() => {
      expect(mocks.setErrorTrackingPrincipal).toHaveBeenLastCalledWith({
        actorId: 'user_42',
        teamId: 'team_beta',
        plane: 'customer',
      });
    });

    // Switching to an invalid team reconciles back to the first valid team.
    act(() => {
      setActiveTeamId('team_deleted');
    });
    await waitFor(() => {
      expect(getActiveTeamId()).toBe('team_alpha');
      expect(mocks.setErrorTrackingPrincipal).toHaveBeenLastCalledWith({
        actorId: 'user_42',
        teamId: 'team_alpha',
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

  it('clears state and redirects to /login when another tab ends the session, skipping public auth routes', async () => {
    const qc = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    });
    const onNavigate = vi.fn<(url: string) => void>();

    setActiveTeamId('team_alpha');
    qc.setQueryData(portalQueryKeys.me, { user: { id: 'user_42' } });
    window.history.replaceState(null, '', '/notifications');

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
      expect(getActiveTeamId()).toBeNull();
      expect(qc.getQueryData(portalQueryKeys.me)).toBeUndefined();
      expect(mocks.setErrorTrackingPrincipal).toHaveBeenLastCalledWith(null);
      expect(mocks.onLoggedOut).toHaveBeenCalledTimes(1);
      expect(onNavigate).toHaveBeenCalledWith('/login');
    });

    // On public auth paths, sibling tab session-end events must not clear or redirect.
    mocks.onLoggedOut.mockClear();
    onNavigate.mockClear();
    setActiveTeamId('team_keep');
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

    expect(getActiveTeamId()).toBe('team_keep');
    expect(mocks.onLoggedOut).not.toHaveBeenCalled();
    expect(onNavigate).not.toHaveBeenCalled();
  });

  it('honors server lastTeamId, clears team on zero memberships, flushes on account swap, and preserves per-user preference across logout', async () => {
    const qc = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    });

    render(
      <QueryClientProvider client={qc}>
        <PortalLifecycleContext.Provider value={testLifecycleHandlers}>
          <PortalRuntimeSync />
        </PortalLifecycleContext.Provider>
      </QueryClientProvider>,
    );

    // Does not reconcile prematurely before siteMeta.capabilities is loaded.
    act(() => {
      qc.setQueryData(portalQueryKeys.me, { user: { id: 'user_42', lastTeamId: 'team_beta' } });
      qc.setQueryData(portalQueryKeys.myTeams, {
        items: [{ team: { id: 'team_alpha', status: 'ACTIVE' } }, { team: { id: 'team_beta', status: 'ACTIVE' } }],
      });
    });
    expect(getActiveTeamId()).toBeNull();

    // Once siteMeta.capabilities arrives, cross-device server preference lands directly on team_beta.
    act(() => {
      qc.setQueryData(portalQueryKeys.siteMeta, {
        edition: 'oss',
        capabilities: { tenancyMode: TenancyMode.MULTI },
      });
    });

    await waitFor(() => {
      expect(getActiveTeamId()).toBe('team_beta');
      expect(readUserLastTeamId('user_42')).toBe('team_beta');
    });

    // Switching to another user in the same tab rejects user_42's tab team and triggers onTeamChanged cleanup.
    writeUserLastTeamId('user_99', 'team_gamma');
    act(() => {
      qc.setQueryData(portalQueryKeys.me, { user: { id: 'user_99', lastTeamId: '' } });
      qc.setQueryData(portalQueryKeys.myTeams, {
        items: [{ team: { id: 'team_beta', status: 'ACTIVE' } }, { team: { id: 'team_gamma', status: 'ACTIVE' } }],
      });
    });

    await waitFor(() => {
      expect(getActiveTeamId()).toBe('team_gamma');
      expect(mocks.onTeamChanged).toHaveBeenCalledWith('team_gamma');
    });

    // When all memberships vanish, activeTeamId clears to null cleanly.
    mocks.onTeamChanged.mockClear();
    act(() => {
      qc.setQueryData(portalQueryKeys.myTeams, { items: [] });
    });

    await waitFor(() => {
      expect(getActiveTeamId()).toBeNull();
      expect(mocks.onTeamChanged).toHaveBeenCalledWith('');
    });
  });
});
