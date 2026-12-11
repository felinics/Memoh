import { useMutation, useQueryClient } from '@tanstack/react-query';
import { useState, type FormEvent } from 'react';
import { toast } from 'sonner';
import { accountClient } from '#shared/api/clients';
import { formatErrorMessage } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { useStepUp } from '#shared/auth/stepUpContext';
import { useI18n } from '#shared/i18n';
import { Button, Input, SettingsRow, SettingsSection, Switch } from '#shared/ui';

export function PasswordCard({ hasPassword }: { readonly hasPassword: boolean }) {
  const { m } = useI18n();
  const queryClient = useQueryClient();
  const { runWithStepUp } = useStepUp();

  const [currentPassword, setCurrentPassword] = useState('');
  const [newPassword, setNewPassword] = useState('');
  const [revokeOthers, setRevokeOthers] = useState(true);

  const changePasswordMutation = useMutation({
    mutationFn: () =>
      runWithStepUp(() =>
        accountClient.changePassword({
          currentPassword: currentPassword.trim() ? currentPassword : undefined,
          newPassword,
          revokeOtherSessions: revokeOthers,
        }),
      ),
    onSuccess() {
      setCurrentPassword('');
      setNewPassword('');
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.sessionsRoot });
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.mfaStatus });
      toast.success(m.common.saved);
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common.unknownError));
    },
  });

  function handleSubmit(event: FormEvent) {
    event.preventDefault();
    if (!newPassword) return;
    changePasswordMutation.mutate();
  }

  return (
    <form onSubmit={handleSubmit}>
      <SettingsSection
        title={m.account.passwordSection}
        footer={
          <Button
            type="submit"
            variant="secondary"
            size="sm"
            loading={changePasswordMutation.isPending}
            disabled={!newPassword}
          >
            {m.account.updatePassword}
          </Button>
        }
      >
        {hasPassword && (
          <SettingsRow label={m.account.currentPassword} stack="sm">
            <Input
              type="password"
              autoComplete="current-password"
              value={currentPassword}
              onChange={(event) => setCurrentPassword(event.target.value)}
              className="sm:w-64"
            />
          </SettingsRow>
        )}
        <SettingsRow label={m.account.newPassword} stack="sm">
          <Input
            type="password"
            autoComplete="new-password"
            value={newPassword}
            onChange={(event) => setNewPassword(event.target.value)}
            className="sm:w-64"
          />
        </SettingsRow>
        <SettingsRow label={m.account.revokeOtherSessions}>
          <Switch checked={revokeOthers} onCheckedChange={setRevokeOthers} />
        </SettingsRow>
      </SettingsSection>
    </form>
  );
}
