import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { useState, type FormEvent } from 'react';
import { toast } from 'sonner';
import { accountClient } from '#shared/api/clients';
import { formatErrorMessage } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { useStepUp } from '#shared/auth/stepUpContext';
import { useI18n } from '#shared/i18n';
import { Button, CalloutBanner, Input, SettingsRow, SettingsSection } from '#shared/ui';

export function EmailChangeCard() {
  const { m } = useI18n();
  const queryClient = useQueryClient();
  const { runWithStepUp } = useStepUp();

  const [newEmail, setNewEmail] = useState('');
  const [newCode, setNewCode] = useState('');
  const [oldCode, setOldCode] = useState('');

  const pendingQuery = useQuery({
    queryKey: portalQueryKeys.pendingEmailChange,
    queryFn: () => accountClient.getPendingEmailChange({}),
  });

  const beginMutation = useMutation({
    mutationFn: () => runWithStepUp(() => accountClient.beginEmailChange({ newEmail: newEmail.trim() })),
    onSuccess() {
      setNewEmail('');
      setNewCode('');
      setOldCode('');
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.pendingEmailChange });
      toast.success(m.auth.otpSent);
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common.unknownError));
    },
  });

  const confirmMutation = useMutation({
    mutationFn: (requestId: string) =>
      accountClient.confirmEmailChange({
        requestId,
        newEmailCode: newCode.trim(),
        oldEmailCode: oldCode.trim() ? oldCode.trim() : undefined,
      }),
    onSuccess() {
      setNewCode('');
      setOldCode('');
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.pendingEmailChange });
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.me });
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.sessionsRoot });
      toast.success(m.common.saved);
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common.unknownError));
    },
  });

  const abortMutation = useMutation({
    mutationFn: () => accountClient.abortPendingEmailChange({}),
    onSuccess() {
      setNewCode('');
      setOldCode('');
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.pendingEmailChange });
      toast.success(m.common.saved);
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common.unknownError));
    },
  });

  const pending = pendingQuery.data?.pending;

  function handleBegin(event: FormEvent) {
    event.preventDefault();
    if (!newEmail.trim()) return;
    beginMutation.mutate();
  }

  function handleConfirm(event: FormEvent) {
    event.preventDefault();
    if (!pending?.requestId || !newCode.trim()) return;
    confirmMutation.mutate(pending.requestId);
  }

  if (pending?.requestId) {
    return (
      <form onSubmit={handleConfirm}>
        <SettingsSection
          title={m.account.emailChangeSection}
          footer={
            <div className="flex items-center gap-2">
              <Button
                type="button"
                variant="secondary"
                size="sm"
                loading={abortMutation.isPending}
                onClick={() => abortMutation.mutate()}
              >
                {m.account.abortEmailChange}
              </Button>
              <Button
                type="submit"
                variant="primary"
                size="sm"
                loading={confirmMutation.isPending}
                disabled={!newCode.trim() || (pending.requiresOldEmailConfirm && !oldCode.trim())}
              >
                {m.account.confirmEmailChange}
              </Button>
            </div>
          }
        >
          <div className="p-3">
            <CalloutBanner tone="info">
              {m.account.pendingEmailNotice} {pending.newEmail}
            </CalloutBanner>
          </div>
          <SettingsRow label={m.account.newEmailCode} stack="sm">
            <Input
              value={newCode}
              onChange={(event) => setNewCode(event.target.value)}
              inputMode="numeric"
              className="sm:w-48"
              required
            />
          </SettingsRow>
          {pending.requiresOldEmailConfirm && (
            <SettingsRow label={m.account.oldEmailCode} stack="sm">
              <Input
                value={oldCode}
                onChange={(event) => setOldCode(event.target.value)}
                inputMode="numeric"
                className="sm:w-48"
                required
              />
            </SettingsRow>
          )}
        </SettingsSection>
      </form>
    );
  }

  return (
    <form onSubmit={handleBegin}>
      <SettingsSection
        title={m.account.emailChangeSection}
        footer={
          <Button
            type="submit"
            variant="secondary"
            size="sm"
            loading={beginMutation.isPending}
            disabled={!newEmail.trim()}
          >
            {m.account.beginEmailChange}
          </Button>
        }
      >
        <SettingsRow label={m.account.newEmail} stack="sm">
          <Input
            type="email"
            value={newEmail}
            onChange={(event) => setNewEmail(event.target.value)}
            placeholder={m.auth.emailPlaceholder}
            className="sm:w-64"
          />
        </SettingsRow>
      </SettingsSection>
    </form>
  );
}
