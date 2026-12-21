import type { GetMeResponse } from '@memoh/api-sdk';
import { AlertDialog, Button, SettingsRow, SettingsSection } from '@memoh/ui';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { useNavigate } from '@tanstack/react-router';
import { useState } from 'react';
import { toast } from 'sonner';
import { accountClient } from '#shared/api/clients';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { setErrorTrackingPrincipal } from '#shared/api/errorTracking';
import { isStepUpCanceledError } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { clearLastAuthMethod, clearPendingOAuthMethod } from '#shared/auth/lastAuthMethod';
import { usePortalLifecycle } from '#shared/auth/lifecycleContext';
import { useStepUp } from '#shared/auth/stepUpContext';
import { useMessages } from '#shared/i18n';
import { clearPendingMfaChallenge } from '#shared/session/mfaSession';
import { broadcastPortalSessionEnded } from '#shared/session/sessionSync';
import { removeUserLastTenantId, setActiveTenantId } from '#shared/session/tenantStore';
import { isBlockingPreconditionError } from './preconditions';

export function DangerZoneCard() {
  const m = useMessages();
  const { formatError } = usePortalErrorFormatter();
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const lifecycle = usePortalLifecycle();
  const { runWithStepUp } = useStepUp();
  const [confirmOpen, setConfirmOpen] = useState(false);

  const deleteMutation = useMutation({
    mutationFn: () => runWithStepUp(() => accountClient.deleteMyAccount({})),
    async onSuccess() {
      const userId = queryClient.getQueryData<GetMeResponse>(portalQueryKeys.me)?.user?.id;
      setConfirmOpen(false);
      clearLastAuthMethod();
      clearPendingOAuthMethod();
      removeUserLastTenantId(userId);
      setActiveTenantId(null);
      clearPendingMfaChallenge();
      setErrorTrackingPrincipal(null);
      queryClient.clear();
      broadcastPortalSessionEnded('account_deleted');
      lifecycle.onLoggedOut?.();
      await navigate({ to: '/login', replace: true });
    },
    onError(error) {
      if (isStepUpCanceledError(error)) return;
      if (isBlockingPreconditionError(error)) {
        setConfirmOpen(false);
      }
      toast.error(formatError(error, m.common_unknownError()));
    },
  });

  return (
    <>
      <SettingsSection title={m.account_dangerSection()}>
        <SettingsRow
          label={
            <span data-sentry-unmask="" className="font-medium text-danger">
              {m.account_deleteAccount()}
            </span>
          }
          description={<span data-sentry-unmask="">{m.account_deleteAccountDesc()}</span>}
          stack="sm"
        >
          <Button
            variant="dangerGhost"
            size="sm"
            data-sentry-unmask=""
            disabled={deleteMutation.isPending}
            onClick={() => setConfirmOpen(true)}
          >
            {m.account_deleteAccount()}
          </Button>
        </SettingsRow>
      </SettingsSection>

      <AlertDialog
        open={confirmOpen}
        onOpenChange={(next) => {
          if (!deleteMutation.isPending) setConfirmOpen(next);
        }}
        title={<span data-sentry-unmask="">{m.account_deleteAccountConfirmTitle()}</span>}
        description={<span data-sentry-unmask="">{m.account_deleteAccountConfirmDesc()}</span>}
        confirmLabel={m.account_deleteAccount()}
        cancelLabel={m.common_cancel()}
        tone="danger"
        loading={deleteMutation.isPending}
        onConfirm={() => deleteMutation.mutate()}
      />
    </>
  );
}
