import { PairingStatus, parseApiError, type WorkspacePairing } from '@memoh/api-sdk';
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
  Input,
} from '@memoh/ui';
import { useLayoutEffect, useRef, useState } from 'react';
import { toast } from 'sonner';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { useLocale, useMessages, type PortalMessages } from '#shared/i18n';
import { formatDateTime } from '#shared/lib/format';
import {
  buildConnectCommand,
  formatPairingCode,
  isPairingTerminalOrConflictError,
  isTenantTypeId,
  isUncertainReply,
  isValidPairingCode,
  normalizePairingCode,
  trustedHttpsOrigin,
  validateWorkspaceName,
} from './helpers';
import { accessLost, isCurrent, options, pairingClient, type SessionIdentity } from './pty';

type ConnectDeviceDialogProps = {
  open: boolean;
  identity: SessionIdentity;
  disabled: boolean;
  onOpenChange: (open: boolean) => void;
  onApproved: () => void;
  onAccessLost: () => void;
};

function pairingStatusMeta(
  status: PairingStatus,
  m: PortalMessages,
): { label: string; tone: 'warning' | 'ok' | 'danger' | 'neutral' } {
  switch (status) {
    case PairingStatus.PENDING:
      return { label: m.workspace_pair_status_pending(), tone: 'warning' };
    case PairingStatus.APPROVED:
      return { label: m.workspace_pair_status_approved(), tone: 'ok' };
    case PairingStatus.DENIED:
      return { label: m.workspace_pair_status_denied(), tone: 'danger' };
    case PairingStatus.CANCELLED:
      return { label: m.workspace_pair_status_cancelled(), tone: 'neutral' };
    case PairingStatus.EXPIRED:
      return { label: m.workspace_pair_status_expired(), tone: 'neutral' };
    default:
      return { label: m.workspace_pair_status_unknown(), tone: 'neutral' };
  }
}

export function ConnectDeviceDialog({ open, ...rest }: ConnectDeviceDialogProps) {
  if (!open) return null;
  return <ConnectDeviceDialogOpen {...rest} />;
}

function ConnectDeviceDialogOpen({
  identity,
  disabled,
  onOpenChange,
  onApproved,
  onAccessLost,
}: Omit<ConnectDeviceDialogProps, 'open'>) {
  const m = useMessages();
  const { locale } = useLocale();
  const { formatError } = usePortalErrorFormatter();
  const requestRef = useRef<AbortController | null>(null);

  const [codeInput, setCodeInput] = useState('');
  const [inspectedCode, setInspectedCode] = useState('');
  const [pairing, setPairing] = useState<WorkspacePairing | null>(null);
  const [workspaceName, setWorkspaceName] = useState('');
  const [riskAck, setRiskAck] = useState(false);
  const [pendingAction, setPendingAction] = useState<'inspect' | 'approve' | 'deny' | null>(null);
  const [errorText, setErrorText] = useState<string | null>(null);
  const [checkReason, setCheckReason] = useState<'uncertain' | 'conflict' | null>(null);
  const [confirmDeny, setConfirmDeny] = useState(false);

  const rawOrigin = typeof window !== 'undefined' ? window.location.origin : '';
  const safeOrigin = trustedHttpsOrigin(rawOrigin);
  const validTeam = isTenantTypeId(identity.tenantId);
  const connectCommand = buildConnectCommand(rawOrigin, identity.tenantId);
  const pairingReady = Boolean(safeOrigin && validTeam);
  const controlsDisabled = disabled || !pairingReady;

  const normalizedInput = normalizePairingCode(codeInput);
  const codeValid = isValidPairingCode(codeInput);
  const nameCheck = validateWorkspaceName(workspaceName);
  const busy = pendingAction !== null;

  function abortInFlight() {
    requestRef.current?.abort();
    requestRef.current = null;
  }

  function resetPairingState() {
    abortInFlight();
    setCodeInput('');
    setInspectedCode('');
    setPairing(null);
    setWorkspaceName('');
    setRiskAck(false);
    setPendingAction(null);
    setErrorText(null);
    setCheckReason(null);
    setConfirmDeny(false);
  }

  useLayoutEffect(() => {
    return () => {
      requestRef.current?.abort();
      requestRef.current = null;
    };
  }, []);

  function startRequest() {
    abortInFlight();
    const controller = new AbortController();
    requestRef.current = controller;
    return controller;
  }

  async function inspectCode(targetCode: string) {
    if (controlsDisabled || busy || !isCurrent(identity) || !isValidPairingCode(targetCode)) return;
    const normalized = normalizePairingCode(targetCode);
    const controller = startRequest();
    setPendingAction('inspect');
    setErrorText(null);
    try {
      const { pairing: result } = await pairingClient.inspectPairing(
        { userCode: normalized },
        options(identity, controller.signal),
      );
      if (controller.signal.aborted || !isCurrent(identity)) return;
      if (!result?.pairingId) {
        setPairing(null);
        setErrorText(m.error_kind_not_found());
        return;
      }
      setInspectedCode(normalized);
      setPairing(result);
      setCheckReason(null);
      setRiskAck(false);
      if (result.status === PairingStatus.APPROVED) {
        setCodeInput('');
        onApproved();
      }
    } catch (error) {
      if (controller.signal.aborted || !isCurrent(identity)) return;
      const api = parseApiError(error);
      if (accessLost(api) && api.kind !== 'not_found') {
        resetPairingState();
        onAccessLost();
        return;
      }
      setErrorText(formatError(error));
    } finally {
      if (requestRef.current === controller) {
        requestRef.current = null;
        setPendingAction(null);
      }
    }
  }

  async function approvePairing() {
    if (
      controlsDisabled ||
      busy ||
      !isCurrent(identity) ||
      !pairing ||
      pairing.status !== PairingStatus.PENDING ||
      !inspectedCode ||
      nameCheck.invalid ||
      !riskAck
    ) {
      return;
    }
    const controller = startRequest();
    setPendingAction('approve');
    setErrorText(null);
    setCheckReason(null);
    try {
      const { pairing: result } = await pairingClient.approvePairing(
        { userCode: inspectedCode, pairingId: pairing.pairingId, name: nameCheck.value },
        options(identity, controller.signal),
      );
      if (controller.signal.aborted || !isCurrent(identity)) return;
      if (result) {
        setPairing(result);
      }
      setRiskAck(false);
      setCodeInput('');
      if (result?.status === PairingStatus.APPROVED) {
        toast.success(m.workspace_pair_approved_done());
        onApproved();
      }
    } catch (error) {
      if (controller.signal.aborted || !isCurrent(identity)) return;
      const { uncertain, api } = isUncertainReply(error);
      if (accessLost(api) && api.kind !== 'not_found') {
        resetPairingState();
        onAccessLost();
        return;
      }
      if (uncertain) {
        setCheckReason('uncertain');
        setErrorText(formatError(error));
      } else if (isPairingTerminalOrConflictError(api)) {
        setCheckReason('conflict');
        setErrorText(formatError(error));
      } else {
        setErrorText(formatError(error));
      }
    } finally {
      if (requestRef.current === controller) {
        requestRef.current = null;
        setPendingAction(null);
      }
    }
  }

  async function denyPairing() {
    if (
      controlsDisabled ||
      busy ||
      !isCurrent(identity) ||
      !pairing ||
      pairing.status !== PairingStatus.PENDING ||
      !inspectedCode
    ) {
      return;
    }
    setConfirmDeny(false);
    const controller = startRequest();
    setPendingAction('deny');
    setErrorText(null);
    setCheckReason(null);
    try {
      const { pairing: result } = await pairingClient.denyPairing(
        { userCode: inspectedCode, pairingId: pairing.pairingId },
        options(identity, controller.signal),
      );
      if (controller.signal.aborted || !isCurrent(identity)) return;
      if (result) {
        setPairing(result);
      }
      setRiskAck(false);
      setCodeInput('');
      toast.success(m.workspace_pair_denied_done());
    } catch (error) {
      if (controller.signal.aborted || !isCurrent(identity)) return;
      const { uncertain, api } = isUncertainReply(error);
      if (accessLost(api) && api.kind !== 'not_found') {
        resetPairingState();
        onAccessLost();
        return;
      }
      if (uncertain) {
        setCheckReason('uncertain');
      } else if (isPairingTerminalOrConflictError(api)) {
        setCheckReason('conflict');
      }
      setErrorText(formatError(error));
    } finally {
      if (requestRef.current === controller) {
        requestRef.current = null;
        setPendingAction(null);
      }
    }
  }

  const statusMeta = pairing ? pairingStatusMeta(pairing.status, m) : null;
  const isPending = pairing?.status === PairingStatus.PENDING;
  const canApprove = !controlsDisabled && !busy && isPending && !checkReason && !nameCheck.invalid && riskAck;

  return (
    <>
      <Dialog
        open
        onOpenChange={(nextOpen) => {
          if (!nextOpen) {
            abortInFlight();
            onOpenChange(false);
          }
        }}
        title={m.workspace_connect_title()}
        description={m.workspace_connect_description()}
        size="md"
      >
        <DialogBody className="flex flex-col gap-5" data-sentry-block="">
          <section className="space-y-2">
            <h4 className="text-[13px] font-medium text-ink">{m.workspace_connect_step1()}</h4>
            <p className="text-[12.5px] leading-relaxed text-ink-2">{m.workspace_connect_step1_hint()}</p>
            {connectCommand ? (
              <div className="flex items-start gap-2 rounded-[var(--radius-control)] border border-line bg-surface px-3 py-2">
                <code
                  aria-label={m.workspace_connect_command_label()}
                  className="min-w-0 flex-1 font-mono text-[12.5px] break-all whitespace-pre-wrap text-ink select-all"
                >
                  {connectCommand}
                </code>
                <CopyButton value={connectCommand} copyLabel={m.common_copy()} copiedLabel={m.common_copied()} />
              </div>
            ) : (
              <CalloutBanner tone="warning">
                {!safeOrigin
                  ? m.workspace_connect_insecure_origin()
                  : !validTeam
                    ? m.workspace_connect_invalid_team()
                    : m.workspace_connect_insecure_origin()}
              </CalloutBanner>
            )}
          </section>

          <section className="space-y-3 border-t border-line pt-4">
            <div className="space-y-1">
              <h4 className="text-[13px] font-medium text-ink">{m.workspace_connect_step2()}</h4>
              <p className="text-[12px] text-ink-3">{m.workspace_pair_no_cache_hint()}</p>
            </div>

            {!pairing ? (
              <form
                className="flex flex-col gap-2 sm:flex-row sm:items-end"
                onSubmit={(event) => {
                  event.preventDefault();
                  void inspectCode(normalizedInput);
                }}
              >
                <FieldStack className="flex-1" label={m.workspace_pair_code_label()} htmlFor="workspace-pairing-code">
                  <Input
                    id="workspace-pairing-code"
                    className="font-mono text-[13.5px] tracking-wider uppercase"
                    placeholder={m.workspace_pair_code_placeholder()}
                    autoComplete="off"
                    spellCheck={false}
                    disabled={controlsDisabled || busy}
                    aria-invalid={Boolean(codeInput) && !codeValid}
                    value={codeInput}
                    onChange={(event) => {
                      setCodeInput(event.target.value);
                      setErrorText(null);
                    }}
                  />
                </FieldStack>
                <Button
                  type="submit"
                  variant="primary"
                  loading={pendingAction === 'inspect'}
                  disabled={controlsDisabled || busy || !codeValid}
                >
                  {m.workspace_pair_inspect()}
                </Button>
              </form>
            ) : (
              <div className="space-y-3 rounded-[var(--radius-control)] border border-line p-3.5 text-sm">
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <code className="font-mono text-[14px] font-medium tracking-wider text-ink select-all">
                    {formatPairingCode(inspectedCode)}
                  </code>
                  {statusMeta && <Badge tone={statusMeta.tone}>{statusMeta.label}</Badge>}
                </div>

                <dl className="grid grid-cols-1 gap-2 text-[12.5px] sm:grid-cols-2">
                  <div>
                    <dt className="text-ink-3">{m.workspace_pair_verify_origin()}</dt>
                    <dd className="mt-0.5 break-all font-mono text-ink">{safeOrigin ?? rawOrigin}</dd>
                  </div>
                  <div>
                    <dt className="text-ink-3">{m.workspace_pair_verify_team()}</dt>
                    <dd className="mt-0.5 break-all font-mono text-ink">{identity.tenantId}</dd>
                  </div>
                  <div>
                    <dt className="text-ink-3">{m.workspace_pair_verify_id()}</dt>
                    <dd className="mt-0.5 break-all font-mono text-ink select-all">{pairing.pairingId}</dd>
                  </div>
                  <div>
                    <dt className="text-ink-3">{m.workspace_pair_expires_at()}</dt>
                    <dd className="mt-0.5 text-ink">{formatDateTime(pairing.expiresAt, locale)}</dd>
                  </div>
                  {pairing.status === PairingStatus.APPROVED && pairing.workspaceId && (
                    <div className="sm:col-span-2">
                      <dt className="text-ink-3">{m.workspace_pair_workspace_id()}</dt>
                      <dd className="mt-0.5 break-all font-mono text-ink select-all">{pairing.workspaceId}</dd>
                    </div>
                  )}
                </dl>

                {isPending && !checkReason && (
                  <div className="space-y-3 border-t border-line pt-3">
                    <FieldStack
                      label={m.workspace_pair_name_label()}
                      htmlFor="workspace-pairing-name"
                      hint={m.workspace_rename_help()}
                      error={Boolean(workspaceName) && nameCheck.invalid ? m.workspace_name_invalid() : undefined}
                    >
                      <Input
                        id="workspace-pairing-name"
                        autoComplete="off"
                        disabled={controlsDisabled || busy}
                        aria-invalid={Boolean(workspaceName) && nameCheck.invalid}
                        value={workspaceName}
                        onChange={(event) => setWorkspaceName(event.target.value)}
                      />
                    </FieldStack>

                    <label className="flex cursor-pointer items-start gap-2.5 text-[12.5px] leading-relaxed text-ink-2">
                      <Checkbox
                        id="workspace-pairing-risk"
                        className="mt-0.5"
                        checked={riskAck}
                        disabled={controlsDisabled || busy}
                        onCheckedChange={setRiskAck}
                      />
                      <span>{m.workspace_pair_risk_ack()}</span>
                    </label>

                    <div className="flex flex-wrap items-center justify-end gap-2">
                      <Button
                        variant="danger"
                        size="sm"
                        disabled={controlsDisabled || busy}
                        onClick={() => setConfirmDeny(true)}
                      >
                        {m.workspace_pair_deny()}
                      </Button>
                      <Button
                        variant="primary"
                        size="sm"
                        loading={pendingAction === 'approve'}
                        disabled={!canApprove}
                        onClick={() => void approvePairing()}
                      >
                        {m.workspace_pair_approve()}
                      </Button>
                    </div>
                  </div>
                )}

                {(checkReason || !isPending) && (
                  <div className="flex flex-wrap items-center justify-end gap-2 border-t border-line pt-3">
                    {checkReason && (
                      <Button
                        variant="primary"
                        size="sm"
                        loading={pendingAction === 'inspect'}
                        disabled={controlsDisabled || busy}
                        onClick={() => void inspectCode(inspectedCode)}
                      >
                        {m.workspace_pair_check_result()}
                      </Button>
                    )}
                    <Button size="sm" disabled={busy} onClick={resetPairingState}>
                      {m.workspace_pair_reset()}
                    </Button>
                  </div>
                )}
              </div>
            )}

            {Boolean(codeInput) && !codeValid && !pairing && (
              <p role="alert" className="text-[12.5px] text-danger">
                {m.workspace_pair_code_invalid()}
              </p>
            )}

            {checkReason === 'uncertain' && (
              <CalloutBanner tone="warning">{m.workspace_pair_reply_uncertain()}</CalloutBanner>
            )}

            {errorText && (
              <p role="alert" className="text-[12.5px] text-danger">
                {errorText}
              </p>
            )}
          </section>
        </DialogBody>
        <DialogFooter>
          <Button
            variant="ghost"
            disabled={busy}
            onClick={() => {
              resetPairingState();
              onOpenChange(false);
            }}
          >
            {m.common_close()}
          </Button>
        </DialogFooter>
      </Dialog>

      <AlertDialog
        open={confirmDeny && isPending && !controlsDisabled}
        onOpenChange={setConfirmDeny}
        title={m.workspace_pair_deny_title()}
        description={m.workspace_pair_deny_description()}
        confirmLabel={m.workspace_pair_deny_confirm()}
        cancelLabel={m.common_cancel()}
        loading={pendingAction === 'deny'}
        onConfirm={() => void denyPairing()}
      />
    </>
  );
}
