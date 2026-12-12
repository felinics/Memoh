import {
  CredentialKind,
  type GetSiteMetaResponse,
  type ListMyTeamsResponse,
  type Team,
  type TeamMembership,
} from '@memoh/api-sdk';
import type { QueryClient } from '@tanstack/react-query';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { isMultiTenantDeployment } from '#shared/auth/capabilities';
import { readUserLastTeamId, setActiveTeamId } from '#shared/session/teamStore';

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

/**
 * Updates a single Team record inside the cached ListMyTeams response (e.g. after scheduling
 * deletion or restoring a team) so UI transitions immediately without stale status flashes.
 */
export function updateTeamInMyTeamsCache(queryClient: QueryClient, team: Team): void {
  const targetId = team.id;
  if (!targetId) return;
  queryClient.setQueryData<ListMyTeamsResponse>(portalQueryKeys.myTeams, (prev) => {
    if (!prev) return prev;
    let changed = false;
    const items = prev.items.map((entry) => {
      if (entry.team?.id !== targetId) return entry;
      changed = true;
      return {
        ...entry,
        team,
      };
    });
    return changed ? { ...prev, items } : prev;
  });
}

export interface PrepareAuthenticatedSessionOptions {
  readonly activeTeamId: string | undefined;
  readonly userId: string | undefined;
  readonly onResetSession?: () => void;
}

/**
 * Cancels and evicts all previous-session cached queries (preserving public siteMeta) and binds
 * the newly authenticated user's landing team before navigating into protected routes.
 */
export function prepareAuthenticatedSession(
  queryClient: QueryClient,
  options: PrepareAuthenticatedSessionOptions,
): void {
  options.onResetSession?.();
  const nonSitePredicate = (query: { readonly queryKey: readonly unknown[] }) => query.queryKey[0] !== 'site';
  void queryClient.cancelQueries({ predicate: nonSitePredicate });
  queryClient.removeQueries({ predicate: nonSitePredicate });
  const capabilities = queryClient.getQueryData<GetSiteMetaResponse>(portalQueryKeys.siteMeta)?.capabilities;
  const multiTenant = capabilities ? isMultiTenantDeployment(capabilities) : false;
  // Preserve same-browser localStorage preference on multi-tenant relogin (including when siteMeta
  // is not yet cached after an OAuth redirect to MFA) so AuthGuard restores the remembered team;
  // single-tenant AuthGuard still unconditionally locks to teams[0].
  if ((!capabilities || multiTenant) && readUserLastTeamId(options.userId)) {
    setActiveTeamId(null);
    return;
  }
  // When siteMeta is uncached, leave userId unbound (null) so AuthGuard binds userId and persists
  // localStorage accurately once siteMeta loads.
  setActiveTeamId(options.activeTeamId || null, {
    userId: capabilities ? (options.userId ?? null) : null,
    persistPreference: Boolean(options.activeTeamId && multiTenant),
  });
}
