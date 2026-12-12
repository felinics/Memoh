import { AlertDialog, Button, SettingsRow, SettingsSection } from '@memoh/ui';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { useNavigate } from '@tanstack/react-router';
import { useState } from 'react';
import { toast } from 'sonner';
import { accountClient } from '#shared/api/clients';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { setErrorTrackingPrincipal } from '#shared/api/errorTracking';
import { isStepUpCanceledError } from '#shared/api/errors';
import { useStepUp } from '#shared/auth/stepUpContext';
import { useMessages } from '#shared/i18n';
import { clearPendingMfaChallenge } from '#shared/session/mfaSession';
import { broadcastPortalSessionEnded } from '#shared/session/sessionSync';
import { setActiveTeamId } from '#shared/session/teamStore';

export function DangerZoneCard() {
  const m = useMessages();
  const { formatError } = usePortalErrorFormatter();
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const { runWithStepUp } = useStepUp();
  const [confirmOpen, setConfirmOpen] = useState(false);

  const deleteMutation = useMutation({
    mutationFn: () => runWithStepUp(() => accountClient.deleteMyAccount({})),
    async onSuccess() {
      setConfirmOpen(false);
      setActiveTeamId(null);
      clearPendingMfaChallenge();
      setErrorTrackingPrincipal(null);
      queryClient.clear();
      broadcastPortalSessionEnded('account_deleted');
      await navigate({ to: '/login', replace: true });
    },
    onError(error) {
      if (isStepUpCanceledError(error)) return;
      toast.error(formatError(error, m.common_unknownError()));
    },
  });

  return (
    <>
      <SettingsSection title={m.account_dangerSection()}>
        <SettingsRow label={m.account_deleteAccount()} description={m.account_deleteAccountDesc()} stack="sm">
          <Button
            variant="dangerGhost"
            size="xs"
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
        title={m.account_deleteAccountConfirmTitle()}
        description={m.account_deleteAccountConfirmDesc()}
        confirmLabel={m.account_deleteAccount()}
        cancelLabel={m.common_cancel()}
        tone="danger"
        loading={deleteMutation.isPending}
        onConfirm={() => deleteMutation.mutate()}
      />
    </>
  );
}
