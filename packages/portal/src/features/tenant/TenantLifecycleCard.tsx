import type { GetMeResponse, Tenant } from '@memoh/api-sdk';
import { AlertDialog, Button, CalloutBanner, SettingsRow, SettingsSection, Skeleton } from '@memoh/ui';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { useRouter } from '@tanstack/react-router';
import { useState } from 'react';
import { toast } from 'sonner';
import { tenantClient } from '#shared/api/clients';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { isStepUpCanceledError } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { TENANT_ID_HEADER } from '#shared/api/transport';
import { usePortalLifecycle } from '#shared/auth/lifecycleContext';
import { useStepUp } from '#shared/auth/stepUpContext';
import {
  removeTenantFromMyTenantsCache,
  resetPortalTenantQueries,
  updateTenantInMyTenantsCache,
} from '#shared/auth/tenantLifecycle';
import { useSwitchTenant } from '#shared/auth/useAuth';
import { useMessages } from '#shared/i18n';
import {
  getActiveTenantId,
  readUserLastTenantId,
  selectDefaultTenantId,
  setActiveTenantId,
  stripExplicitTenantIdFromLocation,
  useActiveTenantId,
  writeUserLastTenantId,
} from '#shared/session/tenantStore';
import { QueryErrorState } from '#shared/ui/QueryErrorState';

export interface TenantLifecycleCardProps {
  readonly tenant: Tenant | undefined;
  readonly myRole: string;
  readonly loading?: boolean;
  readonly error?: unknown;
  readonly retrying?: boolean;
  readonly onRetry?: () => void;
}

export function TenantLifecycleCard({
  tenant,
  myRole,
  loading = false,
  error = null,
  retrying = false,
  onRetry,
}: TenantLifecycleCardProps) {
  const m = useMessages();
  const { formatError } = usePortalErrorFormatter();
  const queryClient = useQueryClient();
  const activeTenantId = useActiveTenantId();
  const lifecycle = usePortalLifecycle();
  const switchTenant = useSwitchTenant();
  const router = useRouter({ warn: false }) as
    | { navigate?: (opts: { href: string; replace?: boolean }) => Promise<void> }
    | undefined;
  const { runWithStepUp } = useStepUp();

  const [deleteConfirmOpen, setDeleteConfirmOpen] = useState(false);
  const [leaveConfirmOpen, setLeaveConfirmOpen] = useState(false);

  const isOwner = myRole === 'OWNER';
  const isPendingDeletion = tenant?.status?.toUpperCase() === 'PENDING_DELETION';

  const scheduleDeletionMutation = useMutation({
    mutationFn: () => runWithStepUp(() => tenantClient.scheduleTenantDeletion({})),
    onSuccess(resp) {
      setDeleteConfirmOpen(false);
      if (resp.tenant) {
        updateTenantInMyTenantsCache(queryClient, resp.tenant);
      }
      resetPortalTenantQueries(queryClient);
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.myTenants });
      toast.success(m.common_saved());
    },
    onError(mutationError) {
      if (isStepUpCanceledError(mutationError)) return;
      toast.error(formatError(mutationError, m.common_unknownError()));
    },
  });

  const restoreTenantMutation = useMutation({
    mutationFn: (tenantId: string) =>
      runWithStepUp(() => tenantClient.restoreTenant({}, { headers: { [TENANT_ID_HEADER]: tenantId } })),
    onSuccess(resp, tenantId) {
      if (!getActiveTenantId()) return;
      if (resp.tenant) {
        updateTenantInMyTenantsCache(queryClient, resp.tenant);
      }
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.currentTenant(tenantId) });
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.myTenants });
      if (getActiveTenantId() === tenantId) toast.success(m.common_saved());
    },
    onError(mutationError, tenantId) {
      if (getActiveTenantId() !== tenantId || isStepUpCanceledError(mutationError)) return;
      toast.error(formatError(mutationError, m.common_unknownError()));
    },
  });

  const leaveTenantMutation = useMutation({
    mutationFn: (leavingTenantId: string | null) => tenantClient.leaveTenant({}).then(() => leavingTenantId),
    async onSuccess(leavingTenantId) {
      setLeaveConfirmOpen(false);
      const targetId = leavingTenantId ?? activeTenantId;
      const userId = queryClient.getQueryData<GetMeResponse>(portalQueryKeys.me)?.user?.id;
      await queryClient.cancelQueries({ queryKey: portalQueryKeys.myTenants });
      const remaining = removeTenantFromMyTenantsCache(queryClient, targetId);
      const nextTenantId = selectDefaultTenantId(remaining);
      if (userId && targetId && readUserLastTenantId(userId) === targetId) {
        writeUserLastTenantId(userId, nextTenantId);
      }
      if (nextTenantId) {
        switchTenant(nextTenantId);
      } else {
        setActiveTenantId(null);
        stripExplicitTenantIdFromLocation(
          router?.navigate
            ? (nextHref) => {
                void router.navigate?.({ href: nextHref, replace: true });
              }
            : undefined,
        );
        resetPortalTenantQueries(queryClient);
        lifecycle.onTenantChanged?.('');
      }
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.myTenants });
      toast.success(m.common_saved());
    },
    onError(mutationError) {
      toast.error(formatError(mutationError, m.common_unknownError()));
    },
  });

  if (loading) {
    return (
      <SettingsSection title={m.tenant_lifecycleSection()}>
        <SettingsRow>
          <div className="flex w-full items-center justify-between py-1">
            <div className="space-y-1.5">
              <Skeleton className="h-4 w-36" />
              <Skeleton className="h-3 w-56" />
            </div>
            <Skeleton className="h-7 w-24" />
          </div>
        </SettingsRow>
      </SettingsSection>
    );
  }

  if (error) {
    return (
      <SettingsSection title={m.tenant_lifecycleSection()}>
        <QueryErrorState compact error={error} onRetry={onRetry} retrying={retrying} />
      </SettingsSection>
    );
  }

  if (!myRole) {
    return null;
  }

  return (
    <>
      <SettingsSection title={m.tenant_lifecycleSection()}>
        {isPendingDeletion && (
          <div className="p-3">
            <CalloutBanner tone="warning">
              <span data-sentry-unmask="">{m.tenant_pendingDeletionNotice()}</span>
            </CalloutBanner>
          </div>
        )}
        {isOwner ? (
          isPendingDeletion ? (
            <SettingsRow label={<span data-sentry-unmask="">{m.tenant_restoreTenant()}</span>}>
              <Button
                variant="secondary"
                size="sm"
                data-sentry-unmask=""
                loading={restoreTenantMutation.isPending}
                onClick={() => {
                  if (activeTenantId) restoreTenantMutation.mutate(activeTenantId);
                }}
              >
                {m.tenant_restoreTenant()}
              </Button>
            </SettingsRow>
          ) : (
            <SettingsRow
              label={
                <span data-sentry-unmask="" className="text-danger">
                  {m.tenant_scheduleDeletion()}
                </span>
              }
              description={<span data-sentry-unmask="">{m.tenant_scheduleDeletionDesc()}</span>}
              stack="sm"
            >
              <Button
                variant="danger"
                size="sm"
                data-sentry-unmask=""
                disabled={scheduleDeletionMutation.isPending}
                onClick={() => setDeleteConfirmOpen(true)}
              >
                {m.tenant_scheduleDeletion()}
              </Button>
            </SettingsRow>
          )
        ) : (
          <SettingsRow
            label={
              <span data-sentry-unmask="" className="text-danger">
                {m.tenant_leaveTenant()}
              </span>
            }
            description={<span data-sentry-unmask="">{m.tenant_leaveTenantDesc()}</span>}
            stack="sm"
          >
            <Button
              variant="dangerGhost"
              size="sm"
              data-sentry-unmask=""
              disabled={leaveTenantMutation.isPending}
              onClick={() => setLeaveConfirmOpen(true)}
            >
              {m.tenant_leaveTenant()}
            </Button>
          </SettingsRow>
        )}
      </SettingsSection>

      <AlertDialog
        open={deleteConfirmOpen}
        onOpenChange={(next) => {
          if (!scheduleDeletionMutation.isPending) setDeleteConfirmOpen(next);
        }}
        title={<span data-sentry-unmask="">{m.tenant_scheduleDeletionTitle()}</span>}
        description={<span data-sentry-unmask="">{m.tenant_scheduleDeletionDesc()}</span>}
        confirmLabel={m.tenant_scheduleDeletion()}
        cancelLabel={m.common_cancel()}
        tone="danger"
        loading={scheduleDeletionMutation.isPending}
        onConfirm={() => scheduleDeletionMutation.mutate()}
      />

      <AlertDialog
        open={leaveConfirmOpen}
        onOpenChange={(next) => {
          if (!leaveTenantMutation.isPending) setLeaveConfirmOpen(next);
        }}
        title={<span data-sentry-unmask="">{m.tenant_leaveTenantTitle()}</span>}
        description={<span data-sentry-unmask="">{m.tenant_leaveTenantDesc()}</span>}
        confirmLabel={m.tenant_leaveTenant()}
        cancelLabel={m.common_cancel()}
        tone="danger"
        loading={leaveTenantMutation.isPending}
        onConfirm={() => leaveTenantMutation.mutate(activeTenantId)}
      />
    </>
  );
}
