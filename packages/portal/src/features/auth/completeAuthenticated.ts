import type { QueryClient } from '@tanstack/react-query';
import type { MutableRefObject } from 'react';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { reconcileSignInLocale } from '#shared/auth/loginLocale';
import { prepareAuthenticatedSession } from '#shared/auth/tenantLifecycle';
import { prefersReducedMotion } from '#shared/lib/browser';

const AUTH_EXIT_DURATION_MS = 175;

export interface AuthenticatedUserIdentity {
  readonly id?: string;
  readonly locale?: string;
}

export interface CompleteAuthenticatedNavigationOptions {
  readonly queryClient: QueryClient;
  readonly activeTenantId: string | undefined;
  readonly user: AuthenticatedUserIdentity | undefined;
  readonly onResetSession?: () => void;
  readonly invalidateSiteMeta?: boolean;
  readonly returnTo: string;
  readonly navigate: (opts: { readonly href: string; readonly replace: boolean }) => Promise<unknown>;
  readonly setExiting: (exiting: boolean) => void;
  readonly exitTimerRef: MutableRefObject<number | null>;
  readonly mountedRef: MutableRefObject<boolean>;
  readonly onBeforePrepare?: () => void;
}

export async function completeAuthenticatedNavigation({
  queryClient,
  activeTenantId,
  user,
  onResetSession,
  invalidateSiteMeta = false,
  returnTo,
  navigate,
  setExiting,
  exitTimerRef,
  mountedRef,
  onBeforePrepare,
}: CompleteAuthenticatedNavigationOptions): Promise<void> {
  onBeforePrepare?.();
  prepareAuthenticatedSession(queryClient, {
    activeTenantId,
    userId: user?.id,
    onResetSession,
  });
  if (user?.id) {
    try {
      await reconcileSignInLocale({ id: user.id, locale: user.locale ?? '' });
    } catch {
      // Keep the per-tab locale guard active so stale GetMe responses do not revert the UI.
    }
  }
  if (invalidateSiteMeta) {
    await queryClient.invalidateQueries({ queryKey: portalQueryKeys.siteMeta });
  }
  if (prefersReducedMotion()) {
    await navigate({ href: returnTo, replace: true });
    return;
  }
  setExiting(true);
  await new Promise<void>((resolve) => {
    exitTimerRef.current = window.setTimeout(() => {
      exitTimerRef.current = null;
      resolve();
    }, AUTH_EXIT_DURATION_MS);
  });
  if (!mountedRef.current) return;
  await navigate({ href: returnTo, replace: true });
}
