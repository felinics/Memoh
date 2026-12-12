import {
  CredentialKind,
  type GetMeResponse,
  type GetSiteMetaResponse,
  type ListMyTeamsResponse,
  type TeamMembership,
} from '@memoh/api-sdk';
import type { QueryClient } from '@tanstack/react-query';
import { accountClient } from '#shared/api/clients';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { isMultiTenantDeployment } from '#shared/auth/capabilities';
import { setActiveTeamId } from '#shared/session/teamStore';

const TEAM_SCOPED_SUBKEYS = new Set(['current', 'members', 'invitations', 'apiKeys']);

/**
 * Cancels and removes all team-scoped core portal queries so switching or leaving a team
 * never flashes data from the previous tenant while preserving account-level and team-list caches.
 */
export function resetPortalTeamQueries(queryClient: QueryClient): void {
  const predicate = (query: { readonly queryKey: readonly unknown[] }): boolean => {
    const [root, sub, kind] = query.queryKey;
    if (root === 'team' && typeof sub === 'string' && TEAM_SCOPED_SUBKEYS.has(sub)) {
      return true;
    }
    return root === 'credentials' && sub === 'grantableScopes' && kind === CredentialKind.TEAM_API_KEY;
  };
  void queryClient.cancelQueries({ predicate });
  queryClient.removeQueries({ predicate });
}

/**
 * Updates the cached GetMe user's lastTeamId in place so subsequent reconciliation reads
 * immediately observe the newly selected team before the next server refetch.
 */
export function syncMeLastTeamCache(queryClient: QueryClient, teamId: string): void {
  queryClient.setQueryData<GetMeResponse>(portalQueryKeys.me, (prev) => {
    if (!prev?.user || prev.user.lastTeamId === teamId) {
      return prev;
    }
    return {
      ...prev,
      user: {
        ...prev.user,
        lastTeamId: teamId,
      },
    };
  });
}

/**
 * Optimistically inserts or replaces a TeamMembership inside the cached ListMyTeams response
 * so switching into a newly created or accepted team never snaps back to an older team
 * while the background list refetch is in flight.
 */
export function upsertMyTeamsCache(queryClient: QueryClient, membership: TeamMembership): void {
  const targetId = membership.team?.id;
  if (!targetId) return;
  queryClient.setQueryData<ListMyTeamsResponse>(portalQueryKeys.myTeams, (prev) => {
    if (!prev) return prev;
    const exists = prev.items.some((entry) => entry.team?.id === targetId);
    const items = exists
      ? prev.items.map((entry) => (entry.team?.id === targetId ? membership : entry))
      : [...prev.items, membership];
    return {
      ...prev,
      items,
    };
  });
}

/**
 * Removes teamId from the cached ListMyTeams response and returns the remaining memberships
 * so leaving a team immediately computes a valid fallback without snapping back to the left team.
 */
export function removeTeamFromMyTeamsCache(
  queryClient: QueryClient,
  teamId: string | null | undefined,
): readonly TeamMembership[] {
  const target = teamId?.trim();
  if (!target) {
    return queryClient.getQueryData<ListMyTeamsResponse>(portalQueryKeys.myTeams)?.items ?? [];
  }
  let remaining: readonly TeamMembership[] = [];
  queryClient.setQueryData<ListMyTeamsResponse>(portalQueryKeys.myTeams, (prev) => {
    if (!prev) return prev;
    remaining = prev.items.filter((entry) => entry.team?.id !== target);
    return {
      ...prev,
      items: [...remaining],
    };
  });
  return remaining;
}

let inFlightLastTeam = false;
let queuedLastTeamId: string | null = null;
let syncEpoch = 0;
let activeSyncAbort: AbortController | null = null;

/**
 * Cancels any pending or in-flight remote last-team sync (called on logout, session expiry, or account erasure).
 */
export function cancelPendingLastTeamSync(): void {
  syncEpoch += 1;
  queuedLastTeamId = null;
  activeSyncAbort?.abort();
  activeSyncAbort = null;
}

async function flushLastTeamQueue(epoch: number): Promise<void> {
  if (inFlightLastTeam) return;
  inFlightLastTeam = true;
  try {
    while (queuedLastTeamId !== null && epoch === syncEpoch) {
      const nextTeamId = queuedLastTeamId;
      queuedLastTeamId = null;
      const controller = new AbortController();
      activeSyncAbort = controller;
      try {
        await accountClient.setLastTeam({ teamId: nextTeamId }, { signal: controller.signal });
      } catch {
        // Best-effort preference persistence: local tab and user-keyed storage remain authoritative on transient errors.
      } finally {
        if (activeSyncAbort === controller) {
          activeSyncAbort = null;
        }
      }
    }
  } finally {
    inFlightLastTeam = false;
    activeSyncAbort = null;
    if (queuedLastTeamId !== null) {
      void flushLastTeamQueue(syncEpoch);
    }
  }
}

/**
 * Serializes SetLastTeam RPCs with latest-wins coalescing so rapid A -> B -> C switches
 * can never commit out of order on the server.
 */
export function schedulePersistLastTeam(teamId: string): void {
  const trimmed = teamId.trim();
  if (!trimmed) return;
  queuedLastTeamId = trimmed;
  if (!inFlightLastTeam) {
    void flushLastTeamQueue(syncEpoch);
  }
}

export interface PrepareAuthenticatedSessionOptions {
  readonly activeTeamId: string | undefined;
  readonly userId: string | undefined;
  readonly onResetSession?: () => void;
}

/**
 * Evicts all previous-session cached queries (preserving public siteMeta), cancels stale last-team syncs,
 * and binds the newly authenticated user's landing team before navigating into protected routes.
 */
export function prepareAuthenticatedSession(
  queryClient: QueryClient,
  options: PrepareAuthenticatedSessionOptions,
): void {
  cancelPendingLastTeamSync();
  options.onResetSession?.();
  queryClient.removeQueries({
    predicate: (query) => query.queryKey[0] !== 'site',
  });
  const capabilities = queryClient.getQueryData<GetSiteMetaResponse>(portalQueryKeys.siteMeta)?.capabilities;
  const multiTenant = capabilities ? isMultiTenantDeployment(capabilities) : false;
  setActiveTeamId(options.activeTeamId || null, {
    userId: options.userId ?? null,
    persistPreference: Boolean(options.activeTeamId && multiTenant),
  });
}
