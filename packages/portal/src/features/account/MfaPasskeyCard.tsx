import {
  AlertDialog,
  Badge,
  Button,
  CalloutBanner,
  Checkbox,
  CopyButton,
  Dialog,
  DialogBody,
  DialogFooter,
  FieldStack,
  IconButton,
  Input,
  InputOTP,
  SectionAction,
  SettingsRow,
  SettingsSection,
  Skeleton,
} from '@memoh/ui';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import {
  ChevronDown,
  ChevronRight,
  Download,
  Fingerprint,
  KeyRound,
  Pencil,
  Plus,
  ShieldCheck,
  Trash2,
} from 'lucide-react';
import { useEffect, useId, useState } from 'react';
import { toast } from 'sonner';
import { accountClient } from '#shared/api/clients';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { isStepUpCanceledError, isUserCanceledError } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { FEATURE_IAM_PASSKEY, hasSiteFeature } from '#shared/auth/capabilities';
import { useStepUp } from '#shared/auth/stepUpContext';
import { useSiteMetaQuery } from '#shared/auth/useAuth';
import { DeepLinkAnchor } from '#shared/deeplink/DeepLinkAnchor';
import { useLocale, useMessages } from '#shared/i18n';
import { formatDateTime } from '#shared/lib/format';
import { performPasskeyRegistration, supportsWebAuthn } from '#shared/lib/webauthn';
import { InlineRefreshErrorBanner } from '#shared/ui/InlineRefreshErrorBanner';
import { QueryErrorState } from '#shared/ui/QueryErrorState';
import { isBlockingPreconditionError } from './preconditions';
import { TotpQrCode } from './TotpQrCode';

function downloadRecoveryCodesFile(codes: readonly string[]): void {
  if (typeof document === 'undefined' || codes.length === 0) return;
  const content = [
    'Memoh Two-Factor Authentication Recovery Codes',
    '==============================================',
    '',
    ...codes,
    '',
  ].join('\n');
  const blob = new Blob([content], { type: 'text/plain;charset=utf-8' });
  const url = URL.createObjectURL(blob);
  const link = document.createElement('a');
  link.href = url;
  link.download = 'memoh-recovery-codes.txt';
  document.body.appendChild(link);
  link.click();
  link.remove();
  URL.revokeObjectURL(url);
}

export interface MfaPasskeyCardProps {
  /** Opens a safe TOTP enrollment draft dialog when MFA is not yet enabled. */
  readonly autoOpenSetup?: boolean;
  /** Called when the TOTP setup dialog closes or is ineligible (e.g. already enabled) so callers can scrub ?modal=. */
  readonly onSetupModalDismiss?: () => void;
}

export function MfaPasskeyCard({ autoOpenSetup = false, onSetupModalDismiss }: MfaPasskeyCardProps = {}) {
  const m = useMessages();
  const { locale } = useLocale();
  const { formatError } = usePortalErrorFormatter();
  const queryClient = useQueryClient();
  const siteMetaQuery = useSiteMetaQuery();
  const { runWithStepUp } = useStepUp();
  const passkeyNicknameId = useId();
  const renameNicknameId = useId();
  const savedConfirmId = useId();

  const serverPasskeyEnabled = hasSiteFeature(siteMetaQuery.data?.capabilities, FEATURE_IAM_PASSKEY);
  const browserSupportsPasskey = supportsWebAuthn();
  const passkeyFeatureEnabled = browserSupportsPasskey && serverPasskeyEnabled;
  const showPasskeyUnsupportedHint = serverPasskeyEnabled && !browserSupportsPasskey;
  const nicknameFieldLabels = { nickname: m.account_passkeyNickname() };

  const [totpDialogOpen, setTotpDialogOpen] = useState(false);
  const [dismissedAutoSetup, setDismissedAutoSetup] = useState(false);
  const [totpSecret, setTotpSecret] = useState('');
  const [totpUri, setTotpUri] = useState('');
  const [totpCode, setTotpCode] = useState('');
  const [showManualKey, setShowManualKey] = useState(false);
  const [recoveryCodes, setRecoveryCodes] = useState<string[] | null>(null);
  const [savedConfirmed, setSavedConfirmed] = useState(false);
  const [disableConfirmOpen, setDisableConfirmOpen] = useState(false);
  const [regenConfirmOpen, setRegenConfirmOpen] = useState(false);

  const [passkeyDialogOpen, setPasskeyDialogOpen] = useState(false);
  const [passkeyNickname, setPasskeyNickname] = useState('');
  const [pendingDeletePasskeyId, setPendingDeletePasskeyId] = useState<string | null>(null);
  const [deleteTargetPasskeyId, setDeleteTargetPasskeyId] = useState<string | null>(null);
  const [renameTargetPasskeyId, setRenameTargetPasskeyId] = useState<string | null>(null);
  const [renameNickname, setRenameNickname] = useState('');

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
      setShowManualKey(false);
      setTotpDialogOpen(true);
    },
    onError(error) {
      if (isStepUpCanceledError(error)) return;
      toast.error(formatError(error, m.common_unknownError()));
    },
  });

  const confirmTotpMutation = useMutation({
    mutationFn: (code: string) => runWithStepUp(() => accountClient.confirmTOTPEnrollment({ code: code.trim() })),
    onSuccess(resp) {
      setDismissedAutoSetup(true);
      setTotpDialogOpen(false);
      setTotpSecret('');
      setTotpUri('');
      setTotpCode('');
      setShowManualKey(false);
      onSetupModalDismiss?.();
      if (resp.recoveryCodes.length > 0) {
        setRecoveryCodes([...resp.recoveryCodes]);
        setSavedConfirmed(false);
      }
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.mfaStatus });
      toast.success(m.common_saved());
    },
    onError(error) {
      if (isStepUpCanceledError(error)) return;
      toast.error(formatError(error, m.common_unknownError()));
    },
  });

  const disableTotpMutation = useMutation({
    mutationFn: () => runWithStepUp(() => accountClient.disableTOTP({})),
    onSuccess() {
      setDisableConfirmOpen(false);
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.mfaStatus });
      toast.success(m.common_saved());
    },
    onError(error) {
      if (isStepUpCanceledError(error)) return;
      if (isBlockingPreconditionError(error)) {
        setDisableConfirmOpen(false);
      }
      toast.error(formatError(error, m.common_unknownError()));
    },
  });

  const regenRecoveryMutation = useMutation({
    mutationFn: () => runWithStepUp(() => accountClient.regenerateRecoveryCodes({})),
    onSuccess(resp) {
      setRegenConfirmOpen(false);
      if (resp.recoveryCodes.length > 0) {
        setRecoveryCodes([...resp.recoveryCodes]);
        setSavedConfirmed(false);
      }
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.mfaStatus });
    },
    onError(error) {
      if (isStepUpCanceledError(error)) return;
      toast.error(formatError(error, m.common_unknownError()));
    },
  });

  const registerPasskeyMutation = useMutation({
    // Step-Up wraps the whole ceremony: the server consumes the registration challenge on finish, so a
    // Step-Up window that lapses mid-prompt must replay a fresh begin -> browser prompt -> finish sequence.
    mutationFn: () =>
      runWithStepUp(async () => {
        const beginResp = await accountClient.beginPasskeyRegistration({});
        const attestationJson = await performPasskeyRegistration(beginResp.optionsJson);
        return accountClient.finishPasskeyRegistration({
          challengeId: beginResp.challengeId,
          nickname: passkeyNickname.trim(),
          credentialCreationResponseJson: attestationJson,
        });
      }),
    onSuccess(resp) {
      setPasskeyDialogOpen(false);
      setPasskeyNickname('');
      if (resp.recoveryCodes.length > 0) {
        setRecoveryCodes([...resp.recoveryCodes]);
        setSavedConfirmed(false);
      }
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.passkeys });
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.mfaStatus });
      toast.success(m.common_saved());
    },
    onError(error) {
      if (isUserCanceledError(error)) return;
      toast.error(formatError(error, m.common_unknownError(), { fieldLabels: nicknameFieldLabels }));
    },
  });

  const renamePasskeyMutation = useMutation({
    mutationFn: (input: { readonly passkeyId: string; readonly nickname: string }) =>
      accountClient.renamePasskey({ passkeyId: input.passkeyId, nickname: input.nickname.trim() }),
    onSuccess() {
      setRenameTargetPasskeyId(null);
      setRenameNickname('');
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.passkeys });
      toast.success(m.common_saved());
    },
    onError(error) {
      if (isUserCanceledError(error)) return;
      toast.error(formatError(error, m.common_unknownError(), { fieldLabels: nicknameFieldLabels }));
    },
  });

  const deletePasskeyMutation = useMutation({
    mutationFn: (passkeyId: string) => runWithStepUp(() => accountClient.deletePasskey({ passkeyId })),
    onMutate(passkeyId) {
      setPendingDeletePasskeyId(passkeyId);
    },
    onSuccess() {
      setDeleteTargetPasskeyId(null);
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.passkeys });
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.mfaStatus });
      toast.success(m.common_saved());
    },
    onError(error) {
      if (isStepUpCanceledError(error)) return;
      if (isBlockingPreconditionError(error)) {
        setDeleteTargetPasskeyId(null);
      }
      toast.error(formatError(error, m.common_unknownError()));
    },
    onSettled() {
      setPendingDeletePasskeyId(null);
    },
  });

  const mfa = mfaQuery.data;
  const passkeys = passkeysQuery.data?.items ?? [];
  const rawPasskeyCount = mfa?.passkeyCount ?? passkeys.length;
  // Once site metadata loads, ignore stranded passkeys when the instance has disabled WebAuthn so
  // strong-factor counts, recovery-code availability, and purge warnings match server enforcement.
  const usablePasskeyCount = !siteMetaQuery.data || serverPasskeyEnabled ? rawPasskeyCount : 0;
  const hasStrongFactor = Boolean(mfa?.totpEnabled) || usablePasskeyCount > 0;
  const showFirstPasskeyNotice = Boolean(mfa && !hasStrongFactor);
  const recoveryCodesRemaining = mfa?.recoveryCodesRemaining ?? 0;
  const totpRowBusy = beginTotpMutation.isPending || disableTotpMutation.isPending;
  const passkeyRowBusy =
    deletePasskeyMutation.isPending || registerPasskeyMutation.isPending || renamePasskeyMutation.isPending;
  const strongFactorCount = (mfa?.totpEnabled ? 1 : 0) + usablePasskeyCount;
  const showSingleFactorBackupHint = Boolean(mfa && strongFactorCount === 1);
  // Removing the last strong factor also purges unused recovery codes server-side; warn before confirming.
  const deletingLastStrongFactor = Boolean(
    mfa && !mfa.totpEnabled && usablePasskeyCount === 1 && recoveryCodesRemaining > 0,
  );
  const disablingLastStrongFactor = Boolean(mfa?.totpEnabled && usablePasskeyCount === 0 && recoveryCodesRemaining > 0);
  const recoveryCodesExhausted = hasStrongFactor && recoveryCodesRemaining === 0;
  const deleteTargetPasskey = passkeys.find((pk) => pk.id === deleteTargetPasskeyId);
  const passkeysLoaded = !passkeysQuery.isPending && !(passkeysQuery.isError && !passkeysQuery.data);
  // Keep the section visible while any passkey exists so lost credentials remain removable.
  const hidePasskeysSection =
    Boolean(siteMetaQuery.data) && !serverPasskeyEnabled && passkeysLoaded && passkeys.length === 0;
  if (!autoOpenSetup && dismissedAutoSetup) {
    setDismissedAutoSetup(false);
  }
  const deepLinkSetupEligible = Boolean(
    autoOpenSetup &&
    !dismissedAutoSetup &&
    recoveryCodes === null &&
    !mfaQuery.isPending &&
    !mfaQuery.isError &&
    mfa &&
    !mfa.totpEnabled,
  );
  const effectiveTotpDialogOpen = totpDialogOpen || deepLinkSetupEligible;

  useEffect(() => {
    if (!autoOpenSetup || mfaQuery.isPending) return;
    if (mfaQuery.isError || mfa?.totpEnabled) {
      onSetupModalDismiss?.();
    }
  }, [autoOpenSetup, mfa?.totpEnabled, mfaQuery.isError, mfaQuery.isPending, onSetupModalDismiss]);

  function handleTotpDialogOpenChange(nextOpen: boolean) {
    if (!nextOpen && (confirmTotpMutation.isPending || beginTotpMutation.isPending)) {
      return;
    }
    if (!nextOpen) {
      setDismissedAutoSetup(true);
    }
    setTotpDialogOpen(nextOpen);
    if (!nextOpen) {
      setTotpSecret('');
      setTotpUri('');
      setTotpCode('');
      setShowManualKey(false);
      onSetupModalDismiss?.();
    }
  }

  function handleRecoveryDialogOpenChange(nextOpen: boolean) {
    if (!nextOpen && !savedConfirmed) {
      return;
    }
    if (!nextOpen) {
      setRecoveryCodes(null);
      setSavedConfirmed(false);
    }
  }

  const showPasskeysHeaderAction = passkeyFeatureEnabled && passkeysLoaded && passkeys.length > 0;

  function openRenameDialog(passkeyId: string, currentNickname: string) {
    setRenameNickname(currentNickname);
    setRenameTargetPasskeyId(passkeyId);
  }

  return (
    <>
      {!hidePasskeysSection && (
        <DeepLinkAnchor id="account.security.passkeys">
          <SettingsSection
            title={m.account_passkeysSection()}
            action={
              showPasskeysHeaderAction ? (
                <SectionAction
                  data-sentry-unmask=""
                  disabled={passkeyRowBusy}
                  onClick={() => {
                    setPasskeyNickname('');
                    setPasskeyDialogOpen(true);
                  }}
                >
                  <Plus size={13} aria-hidden="true" />
                  <span>{m.account_addPasskey()}</span>
                </SectionAction>
              ) : undefined
            }
          >
            {passkeysQuery.isPending ? (
              <SettingsRow>
                <div className="flex w-full items-center justify-between py-1">
                  <div className="space-y-1.5">
                    <Skeleton className="h-4 w-36" />
                    <Skeleton className="h-3 w-44" />
                  </div>
                  <Skeleton className="h-7 w-24" />
                </div>
              </SettingsRow>
            ) : passkeysQuery.isError && !passkeysQuery.data ? (
              <QueryErrorState
                compact
                error={passkeysQuery.error}
                onRetry={() => void passkeysQuery.refetch()}
                retrying={passkeysQuery.isFetching}
              />
            ) : (
              <>
                {passkeysQuery.isError && (
                  <div className="p-3">
                    <InlineRefreshErrorBanner
                      error={passkeysQuery.error}
                      onRetry={() => void passkeysQuery.refetch()}
                      retrying={passkeysQuery.isFetching}
                    />
                  </div>
                )}
                {passkeys.length === 0 ? (
                  <SettingsRow
                    stack="sm"
                    leading={<Fingerprint size={16} className="text-ink-3" aria-hidden="true" />}
                    label={<span data-sentry-unmask="">{m.account_noPasskeys()}</span>}
                    description={
                      <span data-sentry-unmask="">
                        {showPasskeyUnsupportedHint
                          ? m.account_passkeyUnsupportedBrowserHint()
                          : m.account_passkeysDesc()}
                      </span>
                    }
                  >
                    {passkeyFeatureEnabled && (
                      <Button
                        variant="secondary"
                        size="sm"
                        data-sentry-unmask=""
                        disabled={passkeyRowBusy}
                        onClick={() => {
                          setPasskeyNickname('');
                          setPasskeyDialogOpen(true);
                        }}
                      >
                        {m.account_addPasskey()}
                      </Button>
                    )}
                  </SettingsRow>
                ) : (
                  passkeys.map((pk) => {
                    const deletingThis = deletePasskeyMutation.isPending && pendingDeletePasskeyId === pk.id;
                    return (
                      <SettingsRow
                        key={pk.id}
                        leading={<Fingerprint size={16} className="text-ink-2" aria-hidden="true" />}
                        label={
                          <span className="inline-flex min-w-0 flex-wrap items-center gap-2">
                            <span className="truncate">{pk.nickname || pk.id}</span>
                            {pk.backupState && (
                              <Badge tone="neutral" data-sentry-unmask="">
                                {m.account_passkeySynced()}
                              </Badge>
                            )}
                          </span>
                        }
                        description={
                          pk.lastUsedAt
                            ? m.account_passkeyLastUsed({ date: formatDateTime(pk.lastUsedAt, locale) })
                            : m.account_passkeyAdded({ date: formatDateTime(pk.createdAt, locale) })
                        }
                      >
                        <IconButton
                          size="sm"
                          label={m.account_renamePasskey()}
                          disabled={passkeyRowBusy}
                          onClick={() => openRenameDialog(pk.id, pk.nickname)}
                        >
                          <Pencil size={14} aria-hidden="true" />
                        </IconButton>
                        <IconButton
                          size="sm"
                          label={m.common_delete()}
                          loading={deletingThis}
                          disabled={passkeyRowBusy}
                          className="hover:bg-danger/10 hover:text-danger"
                          onClick={() => setDeleteTargetPasskeyId(pk.id)}
                        >
                          <Trash2 size={14} aria-hidden="true" />
                        </IconButton>
                      </SettingsRow>
                    );
                  })
                )}
                {showPasskeyUnsupportedHint && passkeys.length > 0 && (
                  <SettingsRow
                    description={<span data-sentry-unmask="">{m.account_passkeyUnsupportedBrowserHint()}</span>}
                  />
                )}
              </>
            )}
          </SettingsSection>
        </DeepLinkAnchor>
      )}

      <DeepLinkAnchor id="account.security.mfa">
        <SettingsSection title={m.account_mfaSection()}>
          {mfaQuery.isPending ? (
            <SettingsRow>
              <div className="flex w-full items-center justify-between py-1">
                <div className="space-y-1.5">
                  <Skeleton className="h-4 w-36" />
                  <Skeleton className="h-3 w-44" />
                </div>
                <Skeleton className="h-7 w-24" />
              </div>
            </SettingsRow>
          ) : mfaQuery.isError && !mfaQuery.data ? (
            <QueryErrorState
              compact
              error={mfaQuery.error}
              onRetry={() => void mfaQuery.refetch()}
              retrying={mfaQuery.isFetching}
            />
          ) : (
            <>
              {mfaQuery.isError && (
                <div className="p-3">
                  <InlineRefreshErrorBanner
                    error={mfaQuery.error}
                    onRetry={() => void mfaQuery.refetch()}
                    retrying={mfaQuery.isFetching}
                  />
                </div>
              )}
              <SettingsRow
                leading={<ShieldCheck size={16} className="text-ink-2" aria-hidden="true" />}
                label={
                  <span className="inline-flex min-w-0 flex-wrap items-center gap-2">
                    <span data-sentry-unmask="">{m.account_totpStatus()}</span>
                    {mfa?.totpEnabled && (
                      <Badge tone="ok" data-sentry-unmask="">
                        {m.common_enabled()}
                      </Badge>
                    )}
                  </span>
                }
                description={!mfa?.totpEnabled ? <span data-sentry-unmask="">{m.common_disabled()}</span> : undefined}
              >
                {mfa?.totpEnabled ? (
                  <Button
                    variant="dangerGhost"
                    size="sm"
                    data-sentry-unmask=""
                    loading={disableTotpMutation.isPending}
                    disabled={totpRowBusy}
                    onClick={() => setDisableConfirmOpen(true)}
                  >
                    {m.account_disableTotp()}
                  </Button>
                ) : (
                  <Button
                    variant="secondary"
                    size="sm"
                    data-sentry-unmask=""
                    loading={beginTotpMutation.isPending}
                    disabled={totpRowBusy}
                    onClick={() => beginTotpMutation.mutate()}
                  >
                    {m.account_enableTotp()}
                  </Button>
                )}
              </SettingsRow>
              {recoveryCodesExhausted && (
                <div className="p-3">
                  <CalloutBanner tone="warning">
                    <span data-sentry-unmask="">{m.account_recoveryCodesExhaustedNotice()}</span>
                  </CalloutBanner>
                </div>
              )}
              {hasStrongFactor && (
                <SettingsRow
                  leading={<KeyRound size={16} className="text-ink-2" aria-hidden="true" />}
                  label={<span data-sentry-unmask="">{m.account_recoveryCodesLabel()}</span>}
                  description={
                    recoveryCodesRemaining === 0
                      ? m.account_recoveryCodesNone()
                      : recoveryCodesRemaining === 1
                        ? m.account_recoveryCodesRemainingOne()
                        : m.account_recoveryCodesRemaining({ count: String(recoveryCodesRemaining) })
                  }
                >
                  {recoveryCodesRemaining > 0 ? (
                    <Button
                      variant="secondary"
                      size="sm"
                      data-sentry-unmask=""
                      loading={regenRecoveryMutation.isPending}
                      disabled={regenRecoveryMutation.isPending}
                      onClick={() => setRegenConfirmOpen(true)}
                    >
                      {m.account_regenerateRecoveryCodes()}
                    </Button>
                  ) : (
                    <Button
                      variant="primary"
                      size="sm"
                      data-sentry-unmask=""
                      loading={regenRecoveryMutation.isPending}
                      disabled={regenRecoveryMutation.isPending}
                      onClick={() => regenRecoveryMutation.mutate()}
                    >
                      {m.account_generateRecoveryCodes()}
                    </Button>
                  )}
                </SettingsRow>
              )}
              {showSingleFactorBackupHint && (
                <SettingsRow description={<span data-sentry-unmask="">{m.account_singleFactorBackupHint()}</span>} />
              )}
            </>
          )}
        </SettingsSection>
      </DeepLinkAnchor>

      <Dialog
        open={effectiveTotpDialogOpen}
        onOpenChange={handleTotpDialogOpenChange}
        title={<span data-sentry-unmask="">{m.account_enableTotp()}</span>}
        description={
          !totpUri && !totpSecret ? undefined : <span data-sentry-unmask="">{m.account_totpScanDesc()}</span>
        }
        mobilePresentation="sheet"
        closeLabel={m.common_close()}
        loading={confirmTotpMutation.isPending || beginTotpMutation.isPending}
      >
        {!totpUri && !totpSecret ? (
          <>
            <DialogBody>
              <p data-sentry-unmask="" className="text-[13.5px] leading-relaxed text-ink-2">
                {m.account_totpSetupIntroDesc()}
              </p>
            </DialogBody>
            <DialogFooter>
              <Button
                variant="secondary"
                size="sm"
                data-sentry-unmask=""
                disabled={beginTotpMutation.isPending}
                onClick={() => handleTotpDialogOpenChange(false)}
              >
                {m.common_cancel()}
              </Button>
              <Button
                variant="primary"
                size="sm"
                data-sentry-unmask=""
                loading={beginTotpMutation.isPending}
                onClick={() => beginTotpMutation.mutate()}
              >
                {m.account_enableTotp()}
              </Button>
            </DialogFooter>
          </>
        ) : (
          <form
            className="flex min-h-0 flex-1 flex-col"
            onSubmit={(event) => {
              event.preventDefault();
              if (totpCode.trim().length >= 6) {
                confirmTotpMutation.mutate(totpCode);
              }
            }}
          >
            <DialogBody className="flex flex-col gap-4">
              {totpUri && (
                <div data-sentry-block="" className="flex justify-center pt-1">
                  <TotpQrCode value={totpUri} alt={m.account_enableTotp()} />
                </div>
              )}

              {totpSecret && (
                <div className="flex flex-col gap-2">
                  <button
                    type="button"
                    onClick={() => setShowManualKey((prev) => !prev)}
                    className="inline-flex cursor-pointer items-center gap-1.5 self-start text-[12.5px] font-medium text-ink-2 outline-none hover:text-ink"
                  >
                    {showManualKey ? (
                      <ChevronDown size={13.5} strokeWidth={1.75} aria-hidden="true" />
                    ) : (
                      <ChevronRight size={13.5} strokeWidth={1.75} aria-hidden="true" />
                    )}
                    <KeyRound size={13} strokeWidth={1.65} aria-hidden="true" />
                    <span data-sentry-unmask="">{m.account_totpManualKeyToggle()}</span>
                  </button>

                  {showManualKey && (
                    <div
                      data-sentry-block=""
                      className="flex items-center gap-2 rounded-[var(--radius-control)] border border-line bg-inset px-3 py-2 font-mono text-[12.5px]"
                    >
                      <span className="min-w-0 flex-1 break-all select-text">{totpSecret}</span>
                      <CopyButton value={totpSecret} copyLabel={m.common_copy()} copiedLabel={m.common_copied()} />
                    </div>
                  )}
                </div>
              )}

              <FieldStack label={<span data-sentry-unmask="">{m.account_totpVerifyCode()}</span>}>
                <div data-sentry-block="" className="flex justify-center pt-0.5">
                  <InputOTP
                    maxLength={6}
                    separatorAfter={3}
                    value={totpCode}
                    onValueChange={setTotpCode}
                    aria-label={m.account_totpVerifyCode()}
                    disabled={confirmTotpMutation.isPending}
                  />
                </div>
              </FieldStack>
            </DialogBody>

            <DialogFooter>
              <Button
                variant="secondary"
                size="sm"
                data-sentry-unmask=""
                disabled={confirmTotpMutation.isPending}
                onClick={() => handleTotpDialogOpenChange(false)}
              >
                {m.common_cancel()}
              </Button>
              <Button
                type="submit"
                variant="primary"
                size="sm"
                data-sentry-unmask=""
                loading={confirmTotpMutation.isPending}
                disabled={totpCode.trim().length < 6}
              >
                {m.common_confirm()}
              </Button>
            </DialogFooter>
          </form>
        )}
      </Dialog>

      <Dialog
        open={recoveryCodes !== null}
        onOpenChange={handleRecoveryDialogOpenChange}
        title={<span data-sentry-unmask="">{m.account_recoveryCodesTitle()}</span>}
        mobilePresentation="sheet"
        dismissible={false}
      >
        {recoveryCodes && (
          <>
            <DialogBody className="flex flex-col gap-3.5">
              <CalloutBanner tone="warning">
                <span data-sentry-unmask="">{m.account_recoveryCodesNotice()}</span>
              </CalloutBanner>
              <div
                data-sentry-block=""
                className="grid grid-cols-1 gap-2 rounded-[var(--radius-control)] border border-line bg-inset p-3.5 font-mono text-[12.5px] select-text sm:grid-cols-2"
              >
                {recoveryCodes.map((code) => (
                  <span key={code} className="break-all">
                    {code}
                  </span>
                ))}
              </div>
              <div className="flex flex-wrap items-center gap-2">
                <CopyButton
                  value={recoveryCodes.join('\n')}
                  copyLabel={m.common_copy()}
                  copiedLabel={m.common_copied()}
                />
                <Button
                  type="button"
                  variant="secondary"
                  size="sm"
                  data-sentry-unmask=""
                  onClick={() => downloadRecoveryCodesFile(recoveryCodes)}
                >
                  <Download size={13} aria-hidden="true" />
                  {m.account_totpDownloadCodes()}
                </Button>
              </div>
              <div className="flex items-center gap-2 pt-0.5">
                <Checkbox id={savedConfirmId} checked={savedConfirmed} onCheckedChange={setSavedConfirmed} />
                <label
                  htmlFor={savedConfirmId}
                  data-sentry-unmask=""
                  className="cursor-pointer text-[12.5px] text-ink-2 select-none"
                >
                  {m.account_totpSavedConfirm()}
                </label>
              </div>
            </DialogBody>
            <DialogFooter>
              <Button
                variant="primary"
                size="sm"
                data-sentry-unmask=""
                disabled={!savedConfirmed}
                onClick={() => handleRecoveryDialogOpenChange(false)}
              >
                {m.common_close()}
              </Button>
            </DialogFooter>
          </>
        )}
      </Dialog>

      <AlertDialog
        open={disableConfirmOpen}
        onOpenChange={(next) => {
          if (!disableTotpMutation.isPending) setDisableConfirmOpen(next);
        }}
        title={<span data-sentry-unmask="">{m.account_totpDisableConfirmTitle()}</span>}
        description={
          <span data-sentry-unmask="">
            {m.account_totpDisableConfirmDesc()}
            {disablingLastStrongFactor && <span className="mt-1.5 block">{m.account_lastStrongFactorWarning()}</span>}
          </span>
        }
        confirmLabel={m.account_disableTotp()}
        cancelLabel={m.common_cancel()}
        tone="danger"
        loading={disableTotpMutation.isPending}
        onConfirm={() => disableTotpMutation.mutate()}
      />

      <AlertDialog
        open={regenConfirmOpen}
        onOpenChange={(next) => {
          if (!regenRecoveryMutation.isPending) setRegenConfirmOpen(next);
        }}
        title={<span data-sentry-unmask="">{m.account_totpRegenConfirmTitle()}</span>}
        description={<span data-sentry-unmask="">{m.account_totpRegenConfirmDesc()}</span>}
        confirmLabel={m.account_regenerateRecoveryCodes()}
        cancelLabel={m.common_cancel()}
        tone="danger"
        loading={regenRecoveryMutation.isPending}
        onConfirm={() => regenRecoveryMutation.mutate()}
      />

      <AlertDialog
        open={deleteTargetPasskeyId !== null}
        onOpenChange={(next) => {
          if (!next && !deletePasskeyMutation.isPending) setDeleteTargetPasskeyId(null);
        }}
        title={<span data-sentry-unmask="">{m.account_deletePasskeyConfirmTitle()}</span>}
        description={
          <span data-sentry-unmask="">
            {m.account_deletePasskeyConfirmDesc()}
            {deletingLastStrongFactor && <span className="mt-1.5 block">{m.account_lastStrongFactorWarning()}</span>}
          </span>
        }
        detail={deleteTargetPasskey ? deleteTargetPasskey.nickname || deleteTargetPasskey.id : undefined}
        confirmLabel={m.common_delete()}
        cancelLabel={m.common_cancel()}
        tone="danger"
        loading={deletePasskeyMutation.isPending}
        onConfirm={() => {
          if (deleteTargetPasskeyId) {
            deletePasskeyMutation.mutate(deleteTargetPasskeyId);
          }
        }}
      />

      <Dialog
        open={passkeyDialogOpen}
        onOpenChange={(next) => {
          if (!registerPasskeyMutation.isPending) setPasskeyDialogOpen(next);
        }}
        title={<span data-sentry-unmask="">{m.account_addPasskey()}</span>}
        mobilePresentation="sheet"
        closeLabel={m.common_close()}
        loading={registerPasskeyMutation.isPending}
      >
        <form
          className="flex min-h-0 flex-1 flex-col"
          onSubmit={(event) => {
            event.preventDefault();
            registerPasskeyMutation.mutate();
          }}
        >
          <DialogBody className="flex flex-col gap-3.5">
            {showFirstPasskeyNotice && (
              <CalloutBanner tone="info">
                <span data-sentry-unmask="">{m.account_passkeyFirstFactorNotice()}</span>
              </CalloutBanner>
            )}
            <FieldStack
              label={<span data-sentry-unmask="">{m.account_passkeyNickname()}</span>}
              htmlFor={passkeyNicknameId}
            >
              <Input
                id={passkeyNicknameId}
                value={passkeyNickname}
                maxLength={256}
                disabled={registerPasskeyMutation.isPending}
                onChange={(event) => setPasskeyNickname(event.target.value)}
                placeholder={m.account_passkeyNicknamePlaceholder()}
              />
            </FieldStack>
          </DialogBody>
          <DialogFooter>
            <Button
              variant="secondary"
              size="sm"
              data-sentry-unmask=""
              disabled={registerPasskeyMutation.isPending}
              onClick={() => setPasskeyDialogOpen(false)}
            >
              {m.common_cancel()}
            </Button>
            <Button
              type="submit"
              variant="primary"
              size="sm"
              data-sentry-unmask=""
              loading={registerPasskeyMutation.isPending}
            >
              {m.account_addPasskey()}
            </Button>
          </DialogFooter>
        </form>
      </Dialog>

      <Dialog
        open={renameTargetPasskeyId !== null}
        onOpenChange={(next) => {
          if (!next && !renamePasskeyMutation.isPending) setRenameTargetPasskeyId(null);
        }}
        title={<span data-sentry-unmask="">{m.account_renamePasskeyTitle()}</span>}
        mobilePresentation="sheet"
        closeLabel={m.common_close()}
        loading={renamePasskeyMutation.isPending}
      >
        <form
          className="flex min-h-0 flex-1 flex-col"
          onSubmit={(event) => {
            event.preventDefault();
            if (renameTargetPasskeyId) {
              renamePasskeyMutation.mutate({ passkeyId: renameTargetPasskeyId, nickname: renameNickname });
            }
          }}
        >
          <DialogBody className="flex flex-col gap-3.5">
            <FieldStack
              label={<span data-sentry-unmask="">{m.account_passkeyNickname()}</span>}
              htmlFor={renameNicknameId}
            >
              <Input
                id={renameNicknameId}
                value={renameNickname}
                maxLength={256}
                autoFocus
                disabled={renamePasskeyMutation.isPending}
                onChange={(event) => setRenameNickname(event.target.value)}
                placeholder={m.account_passkeyNicknamePlaceholder()}
              />
            </FieldStack>
          </DialogBody>
          <DialogFooter>
            <Button
              variant="secondary"
              size="sm"
              data-sentry-unmask=""
              disabled={renamePasskeyMutation.isPending}
              onClick={() => setRenameTargetPasskeyId(null)}
            >
              {m.common_cancel()}
            </Button>
            <Button
              type="submit"
              variant="primary"
              size="sm"
              data-sentry-unmask=""
              loading={renamePasskeyMutation.isPending}
            >
              {m.common_save()}
            </Button>
          </DialogFooter>
        </form>
      </Dialog>
    </>
  );
}
