import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, cleanup, render, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { getActiveTeamId, setActiveTeamId } from '#shared/session/teamStore';
import { PortalRuntimeSync } from './PortalRuntimeSync';

const mocks = vi.hoisted(() => ({
  getSiteMeta: vi.fn<() => Promise<unknown>>(),
  getMe: vi.fn<() => Promise<unknown>>(),
  listMyTeams: vi.fn<() => Promise<unknown>>(),
  initErrorTracking: vi.fn<(meta: unknown) => Promise<void>>(),
  setErrorTrackingPrincipal: vi.fn<(principal: unknown) => void>(),
}));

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
    window.localStorage.clear();
    setActiveTeamId(null);
    vi.clearAllMocks();
    mocks.initErrorTracking.mockResolvedValue();
  });

  afterEach(() => {
    setActiveTeamId(null);
    cleanup();
  });

  it('passively observes cache updates without issuing eager RPCs and syncs runtime state', async () => {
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

    const meta = { edition: 'oss', errorTracking: { dsn: 'https://key@sentry.example/1' } };
    act(() => {
      qc.setQueryData(portalQueryKeys.siteMeta, meta);
      qc.setQueryData(portalQueryKeys.me, { user: { id: 'user_42' } });
      qc.setQueryData(portalQueryKeys.myTeams, {
        items: [{ team: { id: 'team_alpha' } }, { team: { id: 'team_beta' } }],
      });
    });

    await waitFor(() => {
      expect(mocks.initErrorTracking).toHaveBeenCalledWith(meta);
      expect(mocks.setErrorTrackingPrincipal).toHaveBeenCalledWith({
        actorId: 'user_42',
        plane: 'customer',
      });
      expect(getActiveTeamId()).toBe('team_alpha');
    });

    // Switching to another valid team is respected; switching to an invalid team reconciles back.
    act(() => {
      setActiveTeamId('team_beta');
    });
    expect(getActiveTeamId()).toBe('team_beta');

    act(() => {
      setActiveTeamId('team_deleted');
    });
    await waitFor(() => {
      expect(getActiveTeamId()).toBe('team_alpha');
    });
  });
});
