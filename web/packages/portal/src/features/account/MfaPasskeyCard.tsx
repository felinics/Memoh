import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { KeyRound, Plus, ShieldCheck, Trash2 } from 'lucide-react';
import { useState } from 'react';
import { toast } from 'sonner';
import { accountClient } from '#shared/api/clients';
import { formatErrorMessage } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { FEATURE_IAM_PASSKEY, hasSiteFeature } from '#shared/auth/capabilities';
import { useStepUp } from '#shared/auth/stepUpContext';
import { useSiteMetaQuery } from '#shared/auth/useAuth';
import { useI18n } from '#shared/i18n';
import { formatDateTime } from '#shared/lib/format';
import { performPasskeyRegistration, supportsWebAuthn } from '#shared/lib/webauthn';
import {
  Badge,
  Button,
  CalloutBanner,
  CopyButton,
  Dialog,
  Input,
  SectionAction,
  SettingsRow,
  SettingsSection,
} from '#shared/ui';

export function MfaPasskeyCard() {
  const { m, locale } = useI18n();
  const queryClient = useQueryClient();
  const siteMetaQuery = useSiteMetaQuery();
  const { runWithStepUp } = useStepUp();

  const passkeyFeatureEnabled =
    supportsWebAuthn() && hasSiteFeature(siteMetaQuery.data?.capabilities, FEATURE_IAM_PASSKEY);

  const [totpDialogOpen, setTotpDialogOpen] = useState(false);
  const [totpSecret, setTotpSecret] = useState('');
  const [totpUri, setTotpUri] = useState('');
  const [totpCode, setTotpCode] = useState('');
  const [recoveryCodes, setRecoveryCodes] = useState<string[] | null>(null);

  const [passkeyDialogOpen, setPasskeyDialogOpen] = useState(false);
  const [passkeyNickname, setPasskeyNickname] = useState('');

  const mfaQuery = useQuery({
    queryKey: portalQueryKeys.mfaStatus,
    queryFn: () => accountClient.getMFAStatus({}),
  });

  const passkeysQuery = useQuery({
    queryKey: portalQueryKeys.passkeys,
    queryFn: () => accountClient.listPasskeys({}),
  });

  const beginTotpMutation = useMutation({
    mutationFn: () => runWithStepUp(() => accountClient.beginTOTPEnrollment({})),
    onSuccess(resp) {
      setTotpSecret(resp.secretBase32);
      setTotpUri(resp.otpauthUri);
      setTotpCode('');
      setRecoveryCodes(null);
      setTotpDialogOpen(true);
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common.unknownError));
    },
  });

  const confirmTotpMutation = useMutation({
    mutationFn: () => accountClient.confirmTOTPEnrollment({ code: totpCode.trim() }),
    onSuccess(resp) {
      setRecoveryCodes([...resp.recoveryCodes]);
      setTotpCode('');
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.mfaStatus });
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common.unknownError));
    },
  });

  const disableTotpMutation = useMutation({
    mutationFn: () => runWithStepUp(() => accountClient.disableTOTP({})),
    onSuccess() {
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.mfaStatus });
      toast.success(m.common.saved);
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common.unknownError));
    },
  });

  const regenRecoveryMutation = useMutation({
    mutationFn: () => runWithStepUp(() => accountClient.regenerateRecoveryCodes({})),
    onSuccess(resp) {
      setRecoveryCodes([...resp.recoveryCodes]);
      setTotpDialogOpen(true);
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.mfaStatus });
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common.unknownError));
    },
  });

  const registerPasskeyMutation = useMutation({
    mutationFn: async () => {
      const beginResp = await runWithStepUp(() => accountClient.beginPasskeyRegistration({}));
      const attestationJson = await performPasskeyRegistration(beginResp.optionsJson);
      return accountClient.finishPasskeyRegistration({
        challengeId: beginResp.challengeId,
        nickname: passkeyNickname.trim(),
        credentialCreationResponseJson: attestationJson,
      });
    },
    onSuccess() {
      setPasskeyDialogOpen(false);
      setPasskeyNickname('');
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.passkeys });
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.mfaStatus });
      toast.success(m.common.saved);
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common.unknownError));
    },
  });

  const deletePasskeyMutation = useMutation({
    mutationFn: (passkeyId: string) => runWithStepUp(() => accountClient.deletePasskey({ passkeyId })),
    onSuccess() {
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.passkeys });
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.mfaStatus });
      toast.success(m.common.saved);
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common.unknownError));
    },
  });

  const mfa = mfaQuery.data;
  const passkeys = passkeysQuery.data?.items ?? [];

  return (
    <>
      <SettingsSection title={m.account.mfaSection}>
        <SettingsRow
          leading={<ShieldCheck size={16} className="text-ink-2" />}
          label={m.account.totpStatus}
          description={
            mfa?.totpEnabled ? `${m.common.enabled} · ${mfa.recoveryCodesRemaining} recovery codes` : m.common.disabled
          }
        >
          {mfa?.totpEnabled ? (
            <div className="flex items-center gap-1.5">
              <Button
                variant="secondary"
                size="xs"
                loading={regenRecoveryMutation.isPending}
                onClick={() => regenRecoveryMutation.mutate()}
              >
                {m.account.regenerateRecoveryCodes}
              </Button>
              <Button
                variant="dangerGhost"
                size="xs"
                loading={disableTotpMutation.isPending}
                onClick={() => disableTotpMutation.mutate()}
              >
                {m.account.disableTotp}
              </Button>
            </div>
          ) : (
            <Button
              variant="secondary"
              size="xs"
              loading={beginTotpMutation.isPending}
              onClick={() => beginTotpMutation.mutate()}
            >
              {m.account.enableTotp}
            </Button>
          )}
        </SettingsRow>
      </SettingsSection>

      <SettingsSection
        title={m.account.passkeysSection}
        action={
          passkeyFeatureEnabled ? (
            <SectionAction
              onClick={() => {
                setPasskeyNickname('');
                setPasskeyDialogOpen(true);
              }}
            >
              <Plus size={13} />
              {m.account.addPasskey}
            </SectionAction>
          ) : undefined
        }
      >
        {passkeys.length === 0 ? (
          <SettingsRow>
            <span className="text-[13px] text-ink-3">{m.account.noPasskeys}</span>
          </SettingsRow>
        ) : (
          passkeys.map((pk) => (
            <SettingsRow
              key={pk.id}
              leading={<KeyRound size={15} className="text-ink-2" />}
              label={pk.nickname || pk.id}
              description={formatDateTime(pk.lastUsedAt ?? pk.createdAt, locale)}
            >
              <div className="flex items-center gap-2">
                {pk.backupState && <Badge tone="neutral">Synced</Badge>}
                <Button
                  variant="dangerGhost"
                  size="xs"
                  disabled={deletePasskeyMutation.isPending}
                  onClick={() => deletePasskeyMutation.mutate(pk.id)}
                >
                  <Trash2 size={13} />
                </Button>
              </div>
            </SettingsRow>
          ))
        )}
      </SettingsSection>

      <Dialog
        open={totpDialogOpen}
        onOpenChange={setTotpDialogOpen}
        title={recoveryCodes ? m.account.recoveryCodesTitle : m.account.enableTotp}
        closeLabel={m.common.close}
      >
        {recoveryCodes ? (
          <div className="flex flex-col gap-3">
            <CalloutBanner tone="warning">{m.account.recoveryCodesNotice}</CalloutBanner>
            <div className="grid grid-cols-2 gap-2 rounded-[var(--radius-control)] border border-line bg-inset p-3 font-mono text-[12.5px]">
              {recoveryCodes.map((code) => (
                <span key={code}>{code}</span>
              ))}
            </div>
            <div className="flex justify-end gap-2">
              <CopyButton value={recoveryCodes.join('\n')} copyLabel={m.common.copy} copiedLabel={m.common.copied} />
              <Button variant="primary" size="sm" onClick={() => setTotpDialogOpen(false)}>
                {m.common.close}
              </Button>
            </div>
          </div>
        ) : (
          <form
            className="flex flex-col gap-3.5"
            onSubmit={(event) => {
              event.preventDefault();
              confirmTotpMutation.mutate();
            }}
          >
            <div className="flex flex-col gap-1.5">
              <span className="text-[12.5px] text-ink-2">{m.account.totpSecretLabel}</span>
              <div className="flex items-center gap-2 rounded-[var(--radius-control)] border border-line bg-inset px-3 py-2 font-mono text-[12.5px]">
                <span className="min-w-0 flex-1 break-all">{totpSecret}</span>
                <CopyButton value={totpSecret} copyLabel={m.common.copy} copiedLabel={m.common.copied} />
              </div>
              {totpUri && (
                <span className="break-all font-mono text-[11px] text-ink-3" title={totpUri}>
                  {totpUri}
                </span>
              )}
            </div>
            <div className="flex flex-col gap-1.5">
              <span className="text-[12.5px] text-ink-2">{m.account.totpVerifyCode}</span>
              <Input
                value={totpCode}
                onChange={(event) => setTotpCode(event.target.value)}
                inputMode="numeric"
                placeholder="123456"
                required
              />
            </div>
            <div className="flex justify-end gap-2">
              <Button variant="secondary" size="sm" onClick={() => setTotpDialogOpen(false)}>
                {m.common.cancel}
              </Button>
              <Button
                type="submit"
                variant="primary"
                size="sm"
                loading={confirmTotpMutation.isPending}
                disabled={!totpCode.trim()}
              >
                {m.common.confirm}
              </Button>
            </div>
          </form>
        )}
      </Dialog>

      <Dialog
        open={passkeyDialogOpen}
        onOpenChange={setPasskeyDialogOpen}
        title={m.account.addPasskey}
        closeLabel={m.common.close}
      >
        <form
          className="flex flex-col gap-3"
          onSubmit={(event) => {
            event.preventDefault();
            registerPasskeyMutation.mutate();
          }}
        >
          <Input
            value={passkeyNickname}
            onChange={(event) => setPasskeyNickname(event.target.value)}
            placeholder={m.account.passkeyNicknamePlaceholder}
            aria-label={m.account.passkeyNickname}
          />
          <div className="flex justify-end gap-2 pt-1">
            <Button variant="secondary" size="sm" onClick={() => setPasskeyDialogOpen(false)}>
              {m.common.cancel}
            </Button>
            <Button type="submit" variant="primary" size="sm" loading={registerPasskeyMutation.isPending}>
              {m.account.addPasskey}
            </Button>
          </div>
        </form>
      </Dialog>
    </>
  );
}
