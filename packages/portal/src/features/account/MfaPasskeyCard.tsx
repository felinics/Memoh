import type { GetMFAStatusResponse, GetMeResponse } from '@memoh/api-sdk';
import {
  AlertDialog,
  Badge,
  Button,
  CalloutBanner,
  CopyButton,
  Dialog,
  DialogBody,
  DialogFooter,
  FieldStack,
  IconButton,
  Input,
  InputOTP,
  SettingsRow,
  SettingsSection,
  Skeleton,
  Switch,
} from '@memoh/ui';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import {
  ChevronDown,
  ChevronRight,
  Fingerprint,
  KeyRound,
  Pencil,
  Plus,
  ShieldAlert,
  ShieldCheck,
  Trash2,
} from 'lucide-react';
import { useEffect, useId, useRef, useState, type ReactNode } from 'react';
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
import { formatDateTime, timestampToDate } from '#shared/lib/format';
import { lookupPasskeyAuthenticator, type PasskeyAuthenticatorVendor } from '#shared/lib/passkeyAaguid';
import {
  performPasskeyRegistration,
  signalAllAcceptedPasskeyCredentials,
  supportsWebAuthn,
  userIdToWebAuthnHandle,
} from '#shared/lib/webauthn';
import { InlineRefreshErrorBanner } from '#shared/ui/InlineRefreshErrorBanner';
import { OAuthProviderIcon } from '#shared/ui/OAuthProviderIcon';
import { QueryErrorState } from '#shared/ui/QueryErrorState';
import { RecoveryCodesDialog } from './RecoveryCodesDialog';
import { RecoveryVerifyDialog } from './RecoveryVerifyDialog';
import { isBlockingPreconditionError } from './preconditions';
import { TotpQrCode } from './TotpQrCode';

const MAX_TIMEOUT_MS = 2_147_483_647;

function PasskeyAuthenticatorIcon({ vendor }: { readonly vendor: PasskeyAuthenticatorVendor | null }) {
  let icon: ReactNode;
  switch (vendor) {
    case 'apple':
    case 'google':
    case 'microsoft':
      icon = <OAuthProviderIcon provider={vendor} className="size-[18px] text-ink-2" />;
      break;
    case 'yubikey':
      icon = <KeyRound size={17} strokeWidth={1.65} className="text-ink-2" aria-hidden="true" />;
      break;
    case '1password':
    case 'bitwarden':
    case 'dashlane':
    case 'proton':
    case 'keeper':
    case 'nordpass':
    case 'keepassxc':
      icon = <ShieldCheck size={17} strokeWidth={1.65} className="text-ink-2" aria-hidden="true" />;
      break;
    default:
      icon = <Fingerprint size={17} strokeWidth={1.65} className="text-ink-2" aria-hidden="true" />;
      break;
  }
  return <span className="flex size-5 shrink-0 items-center justify-center">{icon}</span>;
}

export interface MfaPasskeyCardProps {
  /** Opens a safe TOTP enrollment draft dialog when MFA is not yet enabled. */
  readonly autoOpenSetup?: boolean;
  /** Opens the Passkeys management dialog (e.g. from ?focus=account.security.passkeys or #account.security.passkeys). */
  readonly autoOpenPasskeys?: boolean;
  /** Called when the TOTP setup dialog closes or is ineligible (e.g. already enabled) so callers can scrub ?modal=. */
  readonly onSetupModalDismiss?: () => void;
}

export function MfaPasskeyCard({
  autoOpenSetup = false,
  autoOpenPasskeys = false,
  onSetupModalDismiss,
}: MfaPasskeyCardProps = {}) {
  const m = useMessages();
  const { locale } = useLocale();
  const { formatError } = usePortalErrorFormatter();
  const queryClient = useQueryClient();
  const siteMetaQuery = useSiteMetaQuery();
  const { runWithStepUp } = useStepUp();
  const passkeyNicknameId = useId();
  const renameNicknameId = useId();
  const loginMfaSwitchId = useId();
  const lastSignaledAcceptedKeyRef = useRef<string | null>(null);

  const serverPasskeyEnabled = hasSiteFeature(siteMetaQuery.data?.capabilities, FEATURE_IAM_PASSKEY);
  const webAuthnRpId = siteMetaQuery.data?.capabilities?.webauthnRpId?.trim() ?? '';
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
  const [disableConfirmOpen, setDisableConfirmOpen] = useState(false);
  const [disableLoginMfaConfirmOpen, setDisableLoginMfaConfirmOpen] = useState(false);
  const [regenConfirmOpen, setRegenConfirmOpen] = useState(false);
  const [recoveryVerifyOpen, setRecoveryVerifyOpen] = useState(false);
  const [expiredRecoveryWindowMs, setExpiredRecoveryWindowMs] = useState<number | null>(null);

  const [passkeysManageOpen, setPasskeysManageOpen] = useState(autoOpenPasskeys);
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
      }
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.mfaStatus });
    },
    onError(error) {
      if (isStepUpCanceledError(error)) return;
      toast.error(formatError(error, m.common_unknownError()));
    },
  });

  const setLoginMfaMutation = useMutation({
    mutationFn: (enabled: boolean) => runWithStepUp(() => accountClient.setLoginMFA({ enabled })),
    onSuccess(resp, enabled) {
      if (!enabled) {
        setDisableLoginMfaConfirmOpen(false);
      }
      if (resp.recoveryCodes.length > 0) {
        setRecoveryCodes([...resp.recoveryCodes]);
      }
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.mfaStatus });
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.me });
      toast.success(m.common_saved());
    },
    onError(error, enabled) {
      if (isStepUpCanceledError(error)) return;
      if (!enabled && isBlockingPreconditionError(error)) {
        setDisableLoginMfaConfirmOpen(false);
      }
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
          requireLoginMfa: false,
        });
      }),
    onSuccess(resp) {
      setPasskeyDialogOpen(false);
      setPasskeyNickname('');
      if (resp.recoveryCodes.length > 0) {
        setRecoveryCodes([...resp.recoveryCodes]);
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
    onSuccess(_data, deletedPasskeyId) {
      setDeleteTargetPasskeyId(null);
      const remainingCredentialIds = (passkeysQuery.data?.items ?? [])
        .filter((pk) => pk.id !== deletedPasskeyId)
        .map((pk) => pk.credentialId?.trim() ?? '')
        .filter((id) => id.length > 0);
      const cachedUserId = queryClient.getQueryData<GetMeResponse>(portalQueryKeys.me)?.user?.id;
      const effectiveWebAuthnUserId =
        passkeysQuery.data?.webauthnUserId?.trim() || userIdToWebAuthnHandle(cachedUserId) || '';
      if (webAuthnRpId && effectiveWebAuthnUserId) {
        const signalKey = `${webAuthnRpId}|${effectiveWebAuthnUserId}|${remainingCredentialIds.join(',')}`;
        lastSignaledAcceptedKeyRef.current = signalKey;
        void signalAllAcceptedPasskeyCredentials(webAuthnRpId, effectiveWebAuthnUserId, remainingCredentialIds);
      }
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
  const cachedUserIdForSignal = queryClient.getQueryData<GetMeResponse>(portalQueryKeys.me)?.user?.id;
  const webauthnUserIdForSignal =
    passkeysQuery.data?.webauthnUserId?.trim() || userIdToWebAuthnHandle(cachedUserIdForSignal) || '';
  const acceptedCredentialIdsKey = passkeys
    .map((pk) => pk.credentialId?.trim() ?? '')
    .filter((id) => id.length > 0)
    .join(',');

  useEffect(() => {
    if (!passkeysQuery.isSuccess || !webAuthnRpId || !webauthnUserIdForSignal) {
      return;
    }
    const signalKey = `${webAuthnRpId}|${webauthnUserIdForSignal}|${acceptedCredentialIdsKey}`;
    if (lastSignaledAcceptedKeyRef.current === signalKey) {
      return;
    }
    lastSignaledAcceptedKeyRef.current = signalKey;
    const credentialIds = acceptedCredentialIdsKey ? acceptedCredentialIdsKey.split(',') : [];
    void signalAllAcceptedPasskeyCredentials(webAuthnRpId, webauthnUserIdForSignal, credentialIds);
  }, [acceptedCredentialIdsKey, passkeysQuery.isSuccess, webAuthnRpId, webauthnUserIdForSignal]);

  const rawPasskeyCount = mfa?.passkeyCount ?? passkeys.length;
  // Once site metadata loads, ignore stranded passkeys when the instance has disabled WebAuthn so
  // strong-factor counts, recovery-code availability, and purge warnings match server enforcement.
  const usablePasskeyCount = !siteMetaQuery.data || serverPasskeyEnabled ? rawPasskeyCount : 0;
  const hasStrongFactor = Boolean(mfa?.totpEnabled) || usablePasskeyCount > 0;
  const loginMfaSupported = typeof mfa?.loginMfaEnabled === 'boolean';
  const loginMfaEnabled = mfa?.loginMfaEnabled === true;
  const showFirstPasskeyNotice = Boolean(mfa && !hasStrongFactor);
  const recoveryCodesRemaining = mfa?.recoveryCodesRemaining ?? 0;
  const recoveryExpiresAtMs = timestampToDate(mfa?.loginRecoveryExpiresAt)?.getTime() ?? null;
  const recoveryWindowActive =
    recoveryExpiresAtMs !== null && expiredRecoveryWindowMs !== recoveryExpiresAtMs && recoveryExpiresAtMs > Date.now();
  const showRecoveryVerifyEntry =
    loginMfaSupported && hasStrongFactor && recoveryCodesRemaining > 0 && recoveryWindowActive;
  const totpRowBusy = beginTotpMutation.isPending || disableTotpMutation.isPending;
  const passkeyRowBusy =
    deletePasskeyMutation.isPending || registerPasskeyMutation.isPending || renamePasskeyMutation.isPending;
  // Removing the last strong factor turns off sign-in two-factor verification and purges unused recovery codes; warn first.
  const deletingLastStrongFactor = Boolean(
    mfa && !mfa.totpEnabled && usablePasskeyCount === 1 && (recoveryCodesRemaining > 0 || loginMfaEnabled),
  );
  const disablingLastStrongFactor = Boolean(
    mfa?.totpEnabled && usablePasskeyCount === 0 && (recoveryCodesRemaining > 0 || loginMfaEnabled),
  );
  const recoveryCodesExhausted = hasStrongFactor && recoveryCodesRemaining === 0;

  useEffect(() => {
    if (!recoveryWindowActive || recoveryExpiresAtMs === null) return undefined;
    const remainingMs = recoveryExpiresAtMs - Date.now();
    const timerId = window.setTimeout(
      () => {
        setExpiredRecoveryWindowMs(recoveryExpiresAtMs);
      },
      Math.max(0, Math.min(remainingMs, MAX_TIMEOUT_MS)),
    );
    return () => window.clearTimeout(timerId);
  }, [recoveryWindowActive, recoveryExpiresAtMs]);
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
    if (autoOpenPasskeys) {
      setPasskeysManageOpen(true);
    }
  }, [autoOpenPasskeys]);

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

  function openRenameDialog(passkeyId: string, currentNickname: string) {
    setRenameNickname(currentNickname);
    setRenameTargetPasskeyId(passkeyId);
  }

  const passkeysSummary = passkeysQuery.isPending ? undefined : passkeysQuery.isError && !passkeysQuery.data ? (
    <span data-sentry-unmask="" className="text-danger">
      {m.account_passkeysLoadError()}
    </span>
  ) : passkeys.length === 0 && showPasskeyUnsupportedHint ? (
    <span data-sentry-unmask="">{m.account_passkeyUnsupportedBrowserHint()}</span>
  ) : passkeys.length === 0 ? (
    <span data-sentry-unmask="">{m.account_noPasskeys()}</span>
  ) : passkeys.length === 1 ? (
    m.account_passkeysCountOne()
  ) : (
    m.account_passkeysCount({ count: String(passkeys.length) })
  );

  return (
    <>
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
              {loginMfaSupported && (
                <SettingsRow
                  align="start"
                  leading={<ShieldCheck size={16} className="mt-0.5 text-ink-2" aria-hidden="true" />}
                  label={
                    <label htmlFor={loginMfaSwitchId} className="inline-flex min-w-0 cursor-pointer items-center gap-2">
                      <span data-sentry-unmask="">{m.account_loginMfaLabel()}</span>
                    </label>
                  }
                  description={
                    <span data-sentry-unmask="">
                      {!hasStrongFactor
                        ? m.account_loginMfaDescNoFactor()
                        : loginMfaEnabled
                          ? m.account_loginMfaDescEnabled()
                          : m.account_loginMfaDescDisabled()}
                    </span>
                  }
                >
                  <Switch
                    id={loginMfaSwitchId}
                    checked={loginMfaEnabled}
                    disabled={!hasStrongFactor || setLoginMfaMutation.isPending}
                    aria-label={m.account_loginMfaLabel()}
                    onCheckedChange={(nextChecked) => {
                      if (!hasStrongFactor || setLoginMfaMutation.isPending) return;
                      if (nextChecked) {
                        setLoginMfaMutation.mutate(true);
                      } else {
                        setDisableLoginMfaConfirmOpen(true);
                      }
                    }}
                  />
                </SettingsRow>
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
              {showRecoveryVerifyEntry && (
                <SettingsRow
                  align="start"
                  stack="sm"
                  leading={<ShieldAlert size={16} className="mt-0.5 text-ink-2" aria-hidden="true" />}
                  label={<span data-sentry-unmask="">{m.account_recoveryVerifyEntryTitle()}</span>}
                  description={<span data-sentry-unmask="">{m.account_recoveryVerifyEntryDesc()}</span>}
                >
                  <Button
                    variant="secondary"
                    size="sm"
                    data-sentry-unmask=""
                    onClick={() => setRecoveryVerifyOpen(true)}
                  >
                    {m.account_recoveryVerifyAction()}
                  </Button>
                </SettingsRow>
              )}
            </>
          )}

          {!hidePasskeysSection && (
            <DeepLinkAnchor id="account.security.passkeys">
              <SettingsRow
                first={false}
                leading={<Fingerprint size={16} className="text-ink-2" aria-hidden="true" />}
                label={<span data-sentry-unmask="">{m.account_passkeysSection()}</span>}
                description={passkeysSummary}
              >
                {passkeysQuery.isPending ? (
                  <Skeleton className="h-7 w-16" />
                ) : passkeysQuery.isError && !passkeysQuery.data ? (
                  <Button
                    variant="secondary"
                    size="sm"
                    data-sentry-unmask=""
                    loading={passkeysQuery.isFetching}
                    onClick={() => void passkeysQuery.refetch()}
                  >
                    {m.common_retry()}
                  </Button>
                ) : passkeys.length === 0 ? (
                  passkeyFeatureEnabled ? (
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
                  ) : null
                ) : (
                  <Button
                    variant="secondary"
                    size="sm"
                    data-sentry-unmask=""
                    onClick={() => setPasskeysManageOpen(true)}
                  >
                    {m.account_managePasskeys()}
                  </Button>
                )}
              </SettingsRow>
            </DeepLinkAnchor>
          )}
        </SettingsSection>
      </DeepLinkAnchor>

      <Dialog
        open={passkeysManageOpen && !hidePasskeysSection}
        onOpenChange={(next) => {
          if (
            !next &&
            (passkeyDialogOpen ||
              renameTargetPasskeyId !== null ||
              deleteTargetPasskeyId !== null ||
              recoveryCodes !== null)
          ) {
            return;
          }
          setPasskeysManageOpen(next);
        }}
        size="lg"
        mobilePresentation="sheet"
        title={<span data-sentry-unmask="">{m.account_passkeysSection()}</span>}
        description={<span data-sentry-unmask="">{m.account_passkeysDesc()}</span>}
        closeLabel={m.common_close()}
      >
        <DialogBody>
          {passkeysQuery.isPending ? (
            <SettingsSection bordered>
              <SettingsRow first>
                <div className="flex w-full items-center justify-between py-1">
                  <div className="space-y-1.5">
                    <Skeleton className="h-4 w-36" />
                    <Skeleton className="h-3 w-44" />
                  </div>
                  <Skeleton className="h-7 w-16" />
                </div>
              </SettingsRow>
            </SettingsSection>
          ) : passkeysQuery.isError && !passkeysQuery.data ? (
            <QueryErrorState
              compact
              error={passkeysQuery.error}
              onRetry={() => void passkeysQuery.refetch()}
              retrying={passkeysQuery.isFetching}
            />
          ) : (
            <>
              {passkeysQuery.isError && passkeysQuery.data && (
                <div className="mb-3">
                  <InlineRefreshErrorBanner
                    error={passkeysQuery.error}
                    onRetry={() => void passkeysQuery.refetch()}
                    retrying={passkeysQuery.isFetching}
                  />
                </div>
              )}
              {passkeys.length === 0 ? (
                <SettingsSection bordered>
                  <SettingsRow
                    first
                    leading={<Fingerprint size={17} strokeWidth={1.65} className="text-ink-3" aria-hidden="true" />}
                    label={<span data-sentry-unmask="">{m.account_noPasskeys()}</span>}
                    description={
                      showPasskeyUnsupportedHint ? (
                        <span data-sentry-unmask="">{m.account_passkeyUnsupportedBrowserHint()}</span>
                      ) : undefined
                    }
                  />
                </SettingsSection>
              ) : (
                <>
                  <SettingsSection bordered>
                    {passkeys.map((pk, index) => {
                      const deletingThis = deletePasskeyMutation.isPending && pendingDeletePasskeyId === pk.id;
                      const authenticator = lookupPasskeyAuthenticator(pk.aaguid);
                      return (
                        <SettingsRow
                          key={pk.id}
                          first={index === 0}
                          leading={<PasskeyAuthenticatorIcon vendor={authenticator?.vendor ?? null} />}
                          label={
                            <span className="inline-flex min-w-0 flex-wrap items-center gap-2">
                              <span className="truncate">{pk.nickname || pk.id}</span>
                              {authenticator && (
                                <Badge tone="neutral" data-sentry-unmask="">
                                  {authenticator.name}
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
                          <div className="flex items-center gap-1">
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
                          </div>
                        </SettingsRow>
                      );
                    })}
                  </SettingsSection>
                  {showPasskeyUnsupportedHint && (
                    <p data-sentry-unmask="" className="mt-3 px-1 text-[12.5px] leading-relaxed text-ink-3">
                      {m.account_passkeyUnsupportedBrowserHint()}
                    </p>
                  )}
                  {passkeyFeatureEnabled && (
                    <p data-sentry-unmask="" className="mt-3 px-1 text-[12.5px] leading-relaxed text-ink-3">
                      {m.account_passkeyNewPhoneHint()}
                    </p>
                  )}
                </>
              )}
            </>
          )}
        </DialogBody>
        <DialogFooter>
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
              <Plus size={13} aria-hidden="true" />
              {m.account_addPasskey()}
            </Button>
          )}
          <Button variant="primary" size="sm" data-sentry-unmask="" onClick={() => setPasskeysManageOpen(false)}>
            {m.common_done()}
          </Button>
        </DialogFooter>
      </Dialog>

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

      <RecoveryCodesDialog codes={recoveryCodes} onClose={() => setRecoveryCodes(null)} />

      <AlertDialog
        open={disableLoginMfaConfirmOpen}
        onOpenChange={(next) => {
          if (!setLoginMfaMutation.isPending) setDisableLoginMfaConfirmOpen(next);
        }}
        title={<span data-sentry-unmask="">{m.account_loginMfaDisableConfirmTitle()}</span>}
        description={<span data-sentry-unmask="">{m.account_loginMfaDisableConfirmDesc()}</span>}
        confirmLabel={m.account_loginMfaDisableConfirmAction()}
        cancelLabel={m.common_cancel()}
        tone="danger"
        loading={setLoginMfaMutation.isPending}
        onConfirm={() => setLoginMfaMutation.mutate(false)}
      />

      <RecoveryVerifyDialog
        open={recoveryVerifyOpen}
        onOpenChange={setRecoveryVerifyOpen}
        expiresAtMs={recoveryExpiresAtMs}
        windowActive={recoveryWindowActive}
        canAddPasskey={passkeyFeatureEnabled}
        onAddPasskey={() => {
          setPasskeyNickname('');
          setPasskeyDialogOpen(true);
        }}
        onVerified={(remainingCodes) => {
          queryClient.setQueryData<GetMFAStatusResponse>(portalQueryKeys.mfaStatus, (prev) =>
            prev
              ? {
                  ...prev,
                  recoveryCodesRemaining: remainingCodes,
                  loginRecoveryExpiresAt: undefined,
                }
              : prev,
          );
          void queryClient.invalidateQueries({ queryKey: portalQueryKeys.me });
          void queryClient.invalidateQueries({ queryKey: portalQueryKeys.mfaStatus });
        }}
        onExpired={() => {
          if (recoveryExpiresAtMs !== null) {
            setExpiredRecoveryWindowMs(recoveryExpiresAtMs);
          }
          queryClient.setQueryData<GetMFAStatusResponse>(portalQueryKeys.mfaStatus, (prev) =>
            prev
              ? {
                  ...prev,
                  loginRecoveryExpiresAt: undefined,
                }
              : prev,
          );
          void queryClient.invalidateQueries({ queryKey: portalQueryKeys.mfaStatus });
        }}
      />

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
            {passkeyFeatureEnabled && (
              <p data-sentry-unmask="" className="text-[12.5px] leading-relaxed text-ink-3">
                {m.account_passkeyNewPhoneHint()}
              </p>
            )}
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
