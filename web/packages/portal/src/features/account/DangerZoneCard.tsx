import { useMutation, useQueryClient } from '@tanstack/react-query';
import { useState } from 'react';
import { useNavigate } from 'react-router';
import { toast } from 'sonner';
import { accountClient } from '#shared/api/clients';
import { setErrorTrackingPrincipal } from '#shared/api/errorTracking';
import { formatErrorMessage } from '#shared/api/errors';
import { useStepUp } from '#shared/auth/stepUpContext';
import { useI18n } from '#shared/i18n';
import { clearPendingMfaChallenge } from '#shared/session/mfaSession';
import { setActiveTeamId } from '#shared/session/teamStore';
import { AlertDialog, Button, SettingsRow, SettingsSection } from '#shared/ui';

export function DangerZoneCard() {
  const { m } = useI18n();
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
      await navigate('/login', { replace: true });
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common.unknownError));
    },
  });

  return (
    <>
      <SettingsSection title={m.account.dangerSection}>
        <SettingsRow label={m.account.deleteAccount} description={m.account.deleteAccountDesc} stack="sm">
          <Button variant="dangerGhost" size="xs" onClick={() => setConfirmOpen(true)}>
            {m.account.deleteAccount}
          </Button>
        </SettingsRow>
      </SettingsSection>

      <AlertDialog
        open={confirmOpen}
        onOpenChange={setConfirmOpen}
        title={m.account.deleteAccountConfirmTitle}
        description={m.account.deleteAccountConfirmDesc}
        confirmLabel={m.account.deleteAccount}
        cancelLabel={m.common.cancel}
        tone="danger"
        loading={deleteMutation.isPending}
        onConfirm={() => deleteMutation.mutate()}
      />
    </>
  );
}
