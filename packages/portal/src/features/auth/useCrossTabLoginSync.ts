import { useQueryClient } from '@tanstack/react-query';
import { useNavigate } from '@tanstack/react-router';
import { useEffect, useEffectEvent, useRef } from 'react';
import { accountClient } from '#shared/api/clients';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { clearPendingMfaChallenge } from '#shared/session/mfaSession';
import { subscribePortalSessionStarted } from '#shared/session/sessionSync';

export interface UseCrossTabLoginSyncOptions {
  readonly returnTo: string;
  readonly enabled?: boolean;
  readonly onBeforeNavigate?: () => void;
}

/**
 * Listens for cross-tab login completion broadcasts on public authentication routes.
 * Verifies that the browser now holds a live session via GetMe before invalidating cached auth
 * queries and navigating smoothly to returnTo, preventing spoofed or stale storage events from
 * redirecting unauthenticated tabs.
 */
export function useCrossTabLoginSync({
  returnTo,
  enabled = true,
  onBeforeNavigate,
}: UseCrossTabLoginSyncOptions): void {
  const queryClient = useQueryClient();
  const navigate = useNavigate();
  const verifyingRef = useRef(false);
  const mountedRef = useRef(true);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

  const handleSessionStarted = useEffectEvent(async () => {
    if (!enabled || verifyingRef.current || !mountedRef.current) {
      return;
    }
    verifyingRef.current = true;
    try {
      const me = await accountClient.getMe({});
      if (!mountedRef.current || !me?.user?.id) {
        return;
      }
      clearPendingMfaChallenge();
      queryClient.removeQueries({ queryKey: portalQueryKeys.pendingSignup });
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: portalQueryKeys.me }),
        queryClient.invalidateQueries({ queryKey: portalQueryKeys.myTenants }),
      ]);
      if (!mountedRef.current) {
        return;
      }
      onBeforeNavigate?.();
      await navigate({ href: returnTo, replace: true });
    } catch {
      // Keep the current auth page active if session verification fails or is unauthenticated.
    } finally {
      verifyingRef.current = false;
    }
  });

  useEffect(() => {
    if (!enabled) {
      return undefined;
    }
    return subscribePortalSessionStarted(() => {
      void handleSessionStarted();
    });
  }, [enabled]);
}
