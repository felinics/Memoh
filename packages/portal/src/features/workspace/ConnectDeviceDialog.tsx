import {
  ConnectTokenStatus,
  parseApiError,
  WorkspaceOwnerScope,
  type CreateConnectTokenResponse,
  type GetConnectStatusResponse,
} from '@memoh/api-sdk';
import { Badge, Button, CopyButton, Dialog, DialogBody, DialogFooter, FieldStack, Input, Select } from '@memoh/ui';
import { useEffect, useLayoutEffect, useRef, useState } from 'react';
import { toast } from 'sonner';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { useLocale, useMessages, type PortalMessages } from '#shared/i18n';
import { formatDateTime } from '#shared/lib/format';
import { normalizeServerOrigin, validateOptionalWorkdir, validateOptionalWorkspaceName } from './helpers';
import { accessLost, isCurrent, options, pairingClient, type SessionIdentity } from './pty';

const CONNECT_STATUS_POLL_MS = 2_000;

type ConnectDeviceDialogProps = {
  open: boolean;
  identity: SessionIdentity;
  canManageTenant?: boolean;
  disabled: boolean;
  onOpenChange: (open: boolean) => void;
  onRegistered: () => void;
  onAccessLost: () => void;
};

function connectStatusMeta(
  status: ConnectTokenStatus,
  m: PortalMessages,
): { label: string; tone: 'warning' | 'ok' | 'neutral' } {
  switch (status) {
    case ConnectTokenStatus.PENDING:
      return { label: m.workspace_connect_status_waiting(), tone: 'warning' };
    case ConnectTokenStatus.REDEEMED:
      return { label: m.workspace_connect_status_registered(), tone: 'ok' };
    case ConnectTokenStatus.EXPIRED:
      return { label: m.workspace_connect_status_expired(), tone: 'neutral' };
    default:
      return { label: m.workspace_connect_status_waiting(), tone: 'warning' };
  }
}

export function ConnectDeviceDialog({ open, ...rest }: ConnectDeviceDialogProps) {
  if (!open) return null;
  return <ConnectDeviceDialogOpen {...rest} />;
}

function ConnectDeviceDialogOpen({
  identity,
  canManageTenant = false,
  disabled,
  onOpenChange,
  onRegistered,
  onAccessLost,
}: Omit<ConnectDeviceDialogProps, 'open'>) {
  const m = useMessages();
  const { locale } = useLocale();
  const { formatError } = usePortalErrorFormatter();
  const requestRef = useRef<AbortController | null>(null);
  const notifiedRef = useRef<string | null>(null);

  const [workspaceName, setWorkspaceName] = useState('');
  const [workdir, setWorkdir] = useState('');
  const [ownerScope, setOwnerScope] = useState<'user' | 'tenant'>('user');
  const [issued, setIssued] = useState<CreateConnectTokenResponse | null>(null);
  const [revealed, setRevealed] = useState(false);
  const [windows, setWindows] = useState(false);
  const [status, setStatus] = useState<GetConnectStatusResponse | null>(null);
  const [generating, setGenerating] = useState(false);
  const [errorText, setErrorText] = useState<string | null>(null);

  const nameCheck = validateOptionalWorkspaceName(workspaceName);
  const workdirCheck = validateOptionalWorkdir(workdir);
  const canGenerate = !disabled && !generating && !nameCheck.invalid && !workdirCheck.invalid;

  function abortInFlight() {
    requestRef.current?.abort();
    requestRef.current = null;
  }

  function clearIssuedState() {
    abortInFlight();
    notifiedRef.current = null;
    setIssued(null);
    setRevealed(false);
    setStatus(null);
    setErrorText(null);
  }

  useLayoutEffect(() => {
    return () => {
      requestRef.current?.abort();
      requestRef.current = null;
    };
  }, []);

  async function generateCode(requestedName: string, requestedWorkdir: string, requestedScope: 'user' | 'tenant') {
    if (disabled || !isCurrent(identity)) return;
    const checkedName = validateOptionalWorkspaceName(requestedName);
    const checkedWorkdir = validateOptionalWorkdir(requestedWorkdir);
    if (checkedName.invalid || checkedWorkdir.invalid) return;
    const effectiveScope = canManageTenant && requestedScope === 'tenant' ? 'tenant' : 'user';

    abortInFlight();
    const controller = new AbortController();
    requestRef.current = controller;
    setGenerating(true);
    setErrorText(null);
    setRevealed(false);
    try {
      const rawOrigin = typeof window !== 'undefined' ? window.location.origin : '';
      const serverOrigin = normalizeServerOrigin(rawOrigin) ?? '';
      const response = await pairingClient.createConnectToken(
        {
          name: checkedName.value,
          workdir: checkedWorkdir.value,
          serverOrigin,
          ownerScope: effectiveScope === 'tenant' ? WorkspaceOwnerScope.TENANT : WorkspaceOwnerScope.USER,
        },
        options(identity, controller.signal),
      );
      if (controller.signal.aborted || !isCurrent(identity)) return;
      notifiedRef.current = null;
      setIssued(response);
      setRevealed(false);
      setStatus(null);
    } catch (error) {
      if (controller.signal.aborted || !isCurrent(identity)) return;
      const api = parseApiError(error);
      if (accessLost(api) && api.kind !== 'not_found') {
        clearIssuedState();
        onAccessLost();
        return;
      }
      setErrorText(formatError(error));
    } finally {
      if (requestRef.current === controller) {
        requestRef.current = null;
        setGenerating(false);
      }
    }
  }

  useEffect(() => {
    if (disabled) {
      requestRef.current?.abort();
      requestRef.current = null;
      notifiedRef.current = null;
      setIssued(null);
      setRevealed(false);
      setStatus(null);
      setErrorText(null);
    }
  }, [disabled]);

  const activeEnrollmentId = issued?.enrollmentId ?? '';
  const currentStatus = status?.status ?? ConnectTokenStatus.PENDING;
  const shouldPoll = Boolean(activeEnrollmentId) && !disabled && currentStatus === ConnectTokenStatus.PENDING;

  useEffect(() => {
    if (!shouldPoll || !activeEnrollmentId) return;
    let cancelled = false;
    let timer: ReturnType<typeof setTimeout> | undefined;
    let activeController: AbortController | null = null;

    const poll = async () => {
      if (cancelled || !isCurrent(identity)) return;
      activeController = new AbortController();
      try {
        const next = await pairingClient.getConnectStatus(
          { enrollmentId: activeEnrollmentId },
          options(identity, activeController.signal),
        );
        if (cancelled || !isCurrent(identity)) return;
        setStatus(next);
        if (next.status === ConnectTokenStatus.REDEEMED) {
          setRevealed(false);
          setIssued((prev) => (prev ? { ...prev, token: '' } : prev));
          if (notifiedRef.current !== activeEnrollmentId) {
            notifiedRef.current = activeEnrollmentId;
            toast.success(m.workspace_connect_registered_toast());
            onRegistered();
          }
          return;
        }
        if (next.status === ConnectTokenStatus.EXPIRED) {
          setRevealed(false);
          setIssued((prev) => (prev ? { ...prev, token: '' } : prev));
          return;
        }
      } catch (error) {
        if (cancelled || activeController.signal.aborted || !isCurrent(identity)) return;
        const api = parseApiError(error);
        if (accessLost(api) && api.kind !== 'not_found') {
          clearIssuedState();
          onAccessLost();
          return;
        }
      }
      if (!cancelled) {
        timer = setTimeout(() => void poll(), CONNECT_STATUS_POLL_MS);
      }
    };

    timer = setTimeout(() => void poll(), CONNECT_STATUS_POLL_MS);
    return () => {
      cancelled = true;
      if (timer !== undefined) clearTimeout(timer);
      activeController?.abort();
    };
  }, [activeEnrollmentId, identity, m, onAccessLost, onRegistered, shouldPoll]);

  const command = windows && issued?.powershellCommand ? issued.powershellCommand : issued?.command;
  const statusMeta = issued ? connectStatusMeta(currentStatus, m) : null;
  const isRegistered = currentStatus === ConnectTokenStatus.REDEEMED;

  return (
    <Dialog
      open
      onOpenChange={(nextOpen) => {
        if (!nextOpen) {
          clearIssuedState();
          onOpenChange(false);
        }
      }}
      title={m.workspace_connect_title()}
      description={m.workspace_connect_description()}
      size="md"
    >
      <DialogBody className="flex flex-col gap-5" data-sentry-block="">
        <form
          className="space-y-3"
          onSubmit={(event) => {
            event.preventDefault();
            void generateCode(workspaceName, workdir, ownerScope);
          }}
        >
          <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
            <FieldStack
              label={m.workspace_connect_name_label()}
              htmlFor="workspace-connect-name"
              error={Boolean(workspaceName) && nameCheck.invalid ? m.workspace_name_invalid() : undefined}
            >
              <Input
                id="workspace-connect-name"
                placeholder={m.workspace_connect_name_placeholder()}
                autoComplete="off"
                disabled={disabled || generating}
                aria-invalid={Boolean(workspaceName) && nameCheck.invalid}
                value={workspaceName}
                onChange={(event) => setWorkspaceName(event.target.value)}
              />
            </FieldStack>

            <FieldStack
              label={m.workspace_connect_workdir_label()}
              htmlFor="workspace-connect-workdir"
              error={Boolean(workdir) && workdirCheck.invalid ? m.workspace_connect_workdir_invalid() : undefined}
            >
              <Input
                id="workspace-connect-workdir"
                className="font-mono text-[13px]"
                placeholder={m.workspace_connect_workdir_placeholder()}
                autoComplete="off"
                spellCheck={false}
                disabled={disabled || generating}
                aria-invalid={Boolean(workdir) && workdirCheck.invalid}
                value={workdir}
                onChange={(event) => setWorkdir(event.target.value)}
              />
            </FieldStack>
          </div>

          <FieldStack
            label={m.workspace_scope_label()}
            htmlFor="workspace-connect-scope"
            hint={
              canManageTenant && ownerScope === 'tenant'
                ? m.workspace_scope_tenant_hint()
                : m.workspace_scope_user_hint()
            }
          >
            {canManageTenant ? (
              <Select
                id="workspace-connect-scope"
                variant="field"
                aria-label={m.workspace_scope_label()}
                disabled={disabled || generating}
                value={ownerScope}
                onValueChange={(next: 'user' | 'tenant') => {
                  clearIssuedState();
                  setOwnerScope(next);
                }}
                options={[
                  { value: 'user', label: m.workspace_scope_user_option() },
                  { value: 'tenant', label: m.workspace_scope_tenant_option() },
                ]}
              />
            ) : (
              <div className="flex items-center gap-2 pt-1">
                <Badge tone="surface">{m.workspace_scope_user_option()}</Badge>
              </div>
            )}
          </FieldStack>

          <div className="flex justify-end">
            <Button type="submit" size="sm" variant="primary" loading={generating} disabled={!canGenerate}>
              {issued ? m.workspace_connect_regenerate() : m.workspace_connect_generate()}
            </Button>
          </div>
        </form>

        {issued && (canManageTenant || issued.ownerScope !== WorkspaceOwnerScope.TENANT) && (
          <section className="space-y-4 border-t border-line pt-4">
            <div className="space-y-2.5">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <h4 className="text-[13px] font-medium text-ink">{m.workspace_connect_step1_title()}</h4>
                {statusMeta && <Badge tone={statusMeta.tone}>{statusMeta.label}</Badge>}
              </div>
              <p className="text-[12px] leading-relaxed text-ink-3">{m.workspace_connect_step1_hint()}</p>

              {issued.powershellCommand && (
                <div className="flex items-center gap-3 text-[13px]">
                  <button
                    type="button"
                    aria-pressed={!windows}
                    className="aria-pressed:font-semibold aria-pressed:underline"
                    onClick={() => setWindows(false)}
                  >
                    macOS / Linux
                  </button>
                  <button
                    type="button"
                    aria-pressed={windows}
                    className="aria-pressed:font-semibold aria-pressed:underline"
                    onClick={() => setWindows(true)}
                  >
                    Windows PowerShell
                  </button>
                </div>
              )}
              <div className="flex items-start gap-2 rounded-[var(--radius-control)] border border-line bg-surface px-3 py-2">
                <code
                  aria-label={m.workspace_connect_command_label()}
                  className="min-w-0 flex-1 font-mono text-[12.5px] break-all whitespace-pre-wrap text-ink select-all"
                >
                  {command ?? ''}
                </code>
                <CopyButton
                  value={command ?? ''}
                  copyLabel={m.workspace_connect_copy_command()}
                  copiedLabel={m.common_copied()}
                />
              </div>
            </div>

            {issued.token && (
              <div className="space-y-2.5 border-t border-line pt-4" data-sentry-block="">
                <h4 className="text-[13px] font-medium text-ink">{m.workspace_connect_step2_title()}</h4>
                <p className="text-[12px] leading-relaxed text-ink-3">{m.workspace_connect_step2_hint()}</p>
                <div className="flex items-center gap-2">
                  <Input
                    readOnly
                    type={revealed ? 'text' : 'password'}
                    value={issued.token}
                    aria-label={m.workspace_connect_code_label()}
                    autoComplete="off"
                    spellCheck={false}
                    className="min-w-0 flex-1 font-mono text-[12.5px]"
                  />
                  <Button
                    type="button"
                    size="sm"
                    variant="ghost"
                    aria-pressed={revealed}
                    onClick={() => setRevealed((prev) => !prev)}
                  >
                    {revealed ? m.workspace_connect_hide_code() : m.workspace_connect_show_code()}
                  </Button>
                  <CopyButton
                    value={issued.token}
                    copyLabel={m.workspace_connect_copy_code()}
                    copiedLabel={m.common_copied()}
                  />
                </div>
                <p className="text-[12px] leading-relaxed text-ink-3">
                  {m.workspace_connect_command_hint({
                    expiresAt: formatDateTime(issued.expiresAt, locale),
                  })}
                </p>
                <p className="text-[12px] leading-relaxed text-ink-3">{m.workspace_connect_regenerate_hint()}</p>
              </div>
            )}

            {isRegistered && status?.workspaceId && (
              <div className="rounded-[var(--radius-control)] border border-line bg-surface px-3 py-2.5 text-[12.5px]">
                <p className="font-medium text-ink">
                  {status.workspaceName
                    ? m.workspace_connect_registered_named({ name: status.workspaceName })
                    : m.workspace_connect_registered_toast()}
                </p>
                <p className="mt-0.5 font-mono text-[12px] break-all text-ink-2 select-all">{status.workspaceId}</p>
              </div>
            )}
          </section>
        )}

        {errorText && (
          <p role="alert" className="text-[12.5px] text-danger">
            {errorText}
          </p>
        )}
      </DialogBody>
      <DialogFooter>
        <Button
          variant="ghost"
          disabled={generating}
          onClick={() => {
            clearIssuedState();
            onOpenChange(false);
          }}
        >
          {m.common_close()}
        </Button>
      </DialogFooter>
    </Dialog>
  );
}
