import {
  CredentialKind,
  type GetSiteMetaResponse,
  type ListMyTenantsResponse,
  type Tenant,
  type TenantMembership,
} from '@memoh/api-sdk';
import type { QueryClient } from '@tanstack/react-query';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { isMultiTenantDeployment } from '#shared/auth/capabilities';
import { broadcastPortalSessionStarted } from '#shared/session/sessionSync';
import { readUserLastTenantId, setActiveTenantId } from '#shared/session/tenantStore';

const TENANT_SCOPED_SUBKEYS = new Set(['current', 'members', 'invitations', 'apiKeys']);

export function invalidateTenantMetadata(queryClient: QueryClient, tenantId: string | null) {
  if (tenantId) void queryClient.invalidateQueries({ queryKey: portalQueryKeys.currentTenant(tenantId), exact: true });
  void queryClient.invalidateQueries({ queryKey: portalQueryKeys.myTenants });
}

/**
 * Cancels and removes all tenant-scoped core portal queries so switching or leaving a tenant
 * never flashes data from the previous tenant while preserving account-level and tenant-list caches.
 */
export function resetPortalTenantQueries(queryClient: QueryClient): void {
  const predicate = (query: { readonly queryKey: readonly unknown[] }): boolean => {
    const [root, sub, kind] = query.queryKey;
    if (root === 'tenant' && typeof sub === 'string' && TENANT_SCOPED_SUBKEYS.has(sub)) {
      return true;
    }
    return root === 'credentials' && sub === 'grantableScopes' && kind === CredentialKind.TENANT_API_KEY;
  };
  void queryClient.cancelQueries({ predicate });
  queryClient.removeQueries({ predicate });
}

/**
 * Optimistically inserts or replaces a TenantMembership inside the cached ListMyTenants response
 * so switching into a newly created or accepted tenant never snaps back to an older tenant
 * while the background list refetch is in flight.
 */
export function upsertMyTenantsCache(queryClient: QueryClient, membership: TenantMembership): void {
  const targetId = membership.tenant?.id;
  if (!targetId) return;
  queryClient.setQueryData<ListMyTenantsResponse>(portalQueryKeys.myTenants, (prev) => {
    if (!prev) return prev;
    const exists = prev.items.some((entry) => entry.tenant?.id === targetId);
    const items = exists
      ? prev.items.map((entry) => (entry.tenant?.id === targetId ? membership : entry))
      : [...prev.items, membership];
    return {
      ...prev,
      items,
    };
  });
}

/**
 * Removes tenantId from the cached ListMyTenants response and returns the remaining memberships
 * so leaving a tenant immediately computes a valid fallback without snapping back to the left tenant.
 */
export function removeTenantFromMyTenantsCache(
  queryClient: QueryClient,
  tenantId: string | null | undefined,
): readonly TenantMembership[] {
  const target = tenantId?.trim();
  if (!target) {
    return queryClient.getQueryData<ListMyTenantsResponse>(portalQueryKeys.myTenants)?.items ?? [];
  }
  let remaining: readonly TenantMembership[] = [];
  queryClient.setQueryData<ListMyTenantsResponse>(portalQueryKeys.myTenants, (prev) => {
    if (!prev) return prev;
    remaining = prev.items.filter((entry) => entry.tenant?.id !== target);
    return {
      ...prev,
      items: [...remaining],
    };
  });
  return remaining;
}

/**
 * Updates a single Tenant record inside the cached ListMyTenants response (e.g. after scheduling
 * deletion or restoring a tenant) so UI transitions immediately without stale status flashes.
 */
export function updateTenantInMyTenantsCache(queryClient: QueryClient, tenant: Tenant, targetId = tenant.id): void {
  if (!targetId) return;
  queryClient.setQueryData<ListMyTenantsResponse>(portalQueryKeys.myTenants, (prev) => {
    if (!prev) return prev;
    let changed = false;
    const items = prev.items.map((entry) => {
      if (entry.tenant?.id !== targetId) return entry;
      changed = true;
      return { ...entry, tenant };
    });
    return changed ? { ...prev, items } : prev;
  });
}

export interface PrepareAuthenticatedSessionOptions {
  readonly activeTenantId: string | undefined;
  readonly userId: string | undefined;
  readonly onResetSession?: () => void;
}

/**
 * Cancels and evicts all previous-session cached queries (preserving public siteMeta) and binds
 * the newly authenticated user's landing tenant before navigating into protected routes.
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
  // is not yet cached after an OAuth redirect to MFA) so AuthGuard restores the remembered tenant;
  // single-tenant AuthGuard still unconditionally locks to tenants[0].
  if ((!capabilities || multiTenant) && readUserLastTenantId(options.userId)) {
    setActiveTenantId(null);
    broadcastPortalSessionStarted(options.userId);
    return;
  }
  // When siteMeta is uncached, leave userId unbound (null) so AuthGuard binds userId and persists
  // localStorage accurately once siteMeta loads.
  setActiveTenantId(options.activeTenantId || null, {
    userId: capabilities ? (options.userId ?? null) : null,
    persistPreference: Boolean(options.activeTenantId && multiTenant),
  });
  broadcastPortalSessionStarted(options.userId);
}
