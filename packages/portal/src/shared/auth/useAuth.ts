import type { GetMeResponse, GetSiteMetaResponse } from '@memoh/api-sdk';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { useNavigate, useRouter } from '@tanstack/react-router';
import { toast } from 'sonner';
import { accountClient, authClient, notificationClient, siteClient, tenantClient } from '#shared/api/clients';
import { setErrorTrackingPrincipal } from '#shared/api/errorTracking';
import { describePortalError, isUnauthenticatedError } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { isMultiTenantDeployment } from '#shared/auth/capabilities';
import { usePortalLifecycle } from '#shared/auth/lifecycleContext';
import { resetLoginLocaleState } from '#shared/auth/loginLocale';
import { resetPortalTenantQueries } from '#shared/auth/tenantLifecycle';
import { getMessages } from '#shared/i18n';
import { clearPendingConditionalPasskeyUpgrade } from '#shared/session/conditionalPasskeyUpgrade';
import { clearPendingMfaChallenge } from '#shared/session/mfaSession';
import { broadcastPortalSessionEnded } from '#shared/session/sessionSync';
import {
  getActiveTenantId,
  getActiveTenantUserId,
  selectDefaultTenantId,
  setActiveTenantId,
  stripExplicitTenantIdFromLocation,
  useActiveTenantId,
} from '#shared/session/tenantStore';

export { portalQueryKeys as authQueryKeys };

export function useSiteMetaQuery(options?: { readonly enabled?: boolean }) {
  return useQuery({
    queryKey: portalQueryKeys.siteMeta,
    queryFn: () => siteClient.getSiteMeta({}),
    enabled: options?.enabled ?? true,
    staleTime: 5 * 60_000,
  });
}

export function useMeQuery(options?: { readonly enabled?: boolean }) {
  return useQuery({
    queryKey: portalQueryKeys.me,
    queryFn: () => accountClient.getMe({}),
    enabled: options?.enabled ?? true,
    retry: false,
  });
}

export function useMyTenantsQuery(options?: { readonly enabled?: boolean }) {
  return useQuery({
    queryKey: portalQueryKeys.myTenants,
    queryFn: () => tenantClient.listMyTenants({ pageSize: 100 }),
    enabled: options?.enabled ?? true,
  });
}

export function useCurrentTenantQuery(options?: { readonly enabled?: boolean }) {
  const activeTenantId = useActiveTenantId();
  return useQuery({
    queryKey: portalQueryKeys.currentTenant(activeTenantId),
    queryFn: () => tenantClient.getCurrentTenant({}),
    enabled: Boolean(activeTenantId) && (options?.enabled ?? true),
  });
}

export function useUnreadCountQuery(options?: { readonly enabled?: boolean }) {
  return useQuery({
    queryKey: portalQueryKeys.unreadCount,
    queryFn: () => notificationClient.getUnreadCount({}),
    enabled: options?.enabled ?? true,
    refetchInterval: 60_000,
  });
}

export function usePortalAccess() {
  const siteMetaQuery = useSiteMetaQuery();
  const tenantsQuery = useMyTenantsQuery();
  const activeTenantId = useActiveTenantId();

  const capabilities = siteMetaQuery.data?.capabilities;
  const tenants = tenantsQuery.data?.items ?? [];
  const activeMembership =
    tenants.find((item) => item.tenant?.id === activeTenantId) ??
    (() => {
      const fallbackId = selectDefaultTenantId(tenants);
      return fallbackId ? tenants.find((item) => item.tenant?.id === fallbackId) : undefined;
    })();
  const currentRole = activeMembership?.member?.role;

  return {
    capabilities,
    tenants,
    activeTenantId,
    activeMembership,
    currentRole,
    isPending: siteMetaQuery.isPending || tenantsQuery.isPending,
  };
}

export interface UseSwitchTenantOptions {
  readonly onTenantChanged?: (tenantId: string) => void;
}

export function useSwitchTenant(options?: UseSwitchTenantOptions) {
  const qc = useQueryClient();
  const lifecycle = usePortalLifecycle();
  const router = useRouter({ warn: false }) as
    | { navigate?: (opts: { href: string; replace?: boolean }) => Promise<void> }
    | undefined;
  return (nextTenantId: string) => {
    const normalized = nextTenantId.trim();
    if (!normalized) return;

    const prevTenantId = getActiveTenantId();
    const userId = qc.getQueryData<GetMeResponse>(portalQueryKeys.me)?.user?.id ?? getActiveTenantUserId();
    const capabilities = qc.getQueryData<GetSiteMetaResponse>(portalQueryKeys.siteMeta)?.capabilities;
    const multiTenant = Boolean(capabilities && isMultiTenantDeployment(capabilities));

    setActiveTenantId(normalized, {
      userId,
      persistPreference: multiTenant,
    });
    stripExplicitTenantIdFromLocation(
      router?.navigate
        ? (nextHref) => {
            void router.navigate?.({ href: nextHref, replace: true });
          }
        : undefined,
    );

    if (prevTenantId !== normalized) {
      resetPortalTenantQueries(qc);
      lifecycle.onTenantChanged?.(normalized);
      options?.onTenantChanged?.(normalized);
    }
  };
}

export interface UseLogoutMutationOptions {
  readonly onLoggedOut?: () => void;
  /** Optional redirect destination after confirmed logout; defaults to '/login'. Pass null to skip navigation. */
  readonly redirectTo?: string | null;
}

export function useLogoutMutation(options?: UseLogoutMutationOptions) {
  const qc = useQueryClient();
  const navigate = useNavigate();
  const lifecycle = usePortalLifecycle();

  return useMutation({
    networkMode: 'always',
    retry: false,
    async mutationFn() {
      try {
        await authClient.logout({});
      } catch (error) {
        // A 401/unauthenticated response confirms the server session is already gone.
        if (isUnauthenticatedError(error)) {
          return;
        }
        throw error;
      }
    },
    async onSuccess() {
      setActiveTenantId(null);
      clearPendingMfaChallenge();
      clearPendingConditionalPasskeyUpgrade();
      resetLoginLocaleState('logout');
      setErrorTrackingPrincipal(null);
      qc.clear();
      broadcastPortalSessionEnded('logout');
      lifecycle.onLoggedOut?.();
      options?.onLoggedOut?.();
      if (options?.redirectTo !== null) {
        if (options?.redirectTo) {
          await navigate({ href: options.redirectTo, replace: true });
        } else {
          await navigate({ to: '/login', replace: true });
        }
      }
    },
    onError(error) {
      const m = getMessages();
      const described = describePortalError(error);
      const message =
        described.showReferenceId && described.requestId
          ? `${m.auth_logoutFailed()}${m.error_referenceIdSuffix({ id: described.requestId })}`
          : m.auth_logoutFailed();
      toast.error(message);
    },
  });
}
