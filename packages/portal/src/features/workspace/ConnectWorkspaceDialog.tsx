import {
  ConnectTokenStatus,
  parseApiError,
  WorkspaceLifecycle,
  WorkspaceOwnerScope,
  type CreateConnectTokenResponse,
  type GetConnectStatusResponse,
} from '@memoh/api-sdk';
import {
  Badge,
  Button,
  CopyButton,
  DialogBody,
  DialogClose,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogRoot,
  DialogTitle,
  FieldStack,
  Input,
  Select,
  Spinner,
} from '@memoh/ui';
import { useQuery } from '@tanstack/react-query';
import { Check, CircleAlert, Laptop } from 'lucide-react';
import { useCallback, useEffect, useEffectEvent, useLayoutEffect, useRef, useState } from 'react';
import memohLogoUrl from '#assets/memoh-logo.svg';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { useLocale, useMessages } from '#shared/i18n';
import { formatDateTime } from '#shared/lib/format';
import {
  normalizeServerOrigin,
  validateOptionalWorkdir,
  validateOptionalWorkspaceName,
  workspaceConnectionState,
} from './helpers';
import { accessLost, isCurrent, options, pairingClient, workspaceClient, type SessionIdentity } from './pty';

const CONNECT_STATUS_POLL_MS = 2_000;

type ConnectWorkspaceDialogProps = {
  open: boolean;
  identity: SessionIdentity;
  canManageTenant?: boolean;
  onOpenChange: (open: boolean) => void;
  onRegistered: () => void;
  onAccessLost: () => void;
};

export function ConnectWorkspaceDialog({ open, onOpenChange, ...rest }: ConnectWorkspaceDialogProps) {
  if (!open) return null;
  return (
    <DialogRoot open onOpenChange={onOpenChange}>
      <DialogContent showClose>
        <ConnectWorkspaceContent {...rest} />
      </DialogContent>
    </DialogRoot>
  );
}

function ConnectWorkspaceContent({
  identity,
  canManageTenant = false,
  onRegistered,
  onAccessLost,
}: Omit<ConnectWorkspaceDialogProps, 'open' | 'onOpenChange'>) {
  const m = useMessages();
  const { locale } = useLocale();
  const { formatError } = usePortalErrorFormatter();
  const requestRef = useRef<AbortController | null>(null);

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
  const canGenerate = !generating && !nameCheck.invalid && !workdirCheck.invalid;

  const abortInFlight = useCallback(() => {
    requestRef.current?.abort();
    requestRef.current = null;
  }, []);

  const clearIssuedState = useCallback(() => {
    abortInFlight();
    setIssued(null);
    setRevealed(false);
    setStatus(null);
    setErrorText(null);
  }, [abortInFlight]);

  useLayoutEffect(() => abortInFlight, [abortInFlight]);

  async function generateCode(requestedName: string, requestedWorkdir: string, requestedScope: 'user' | 'tenant') {
    if (!isCurrent(identity)) return;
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

  const activeEnrollmentId = issued?.enrollmentId ?? '';
  const currentStatus = status?.status ?? ConnectTokenStatus.PENDING;
  const shouldPoll = !generating && currentStatus === ConnectTokenStatus.PENDING;

  useEffect(() => {
    if (!shouldPoll || !activeEnrollmentId) return undefined;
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
        if (cancelled || !isCurrent(identity) || requestRef.current) return;
        if (next.enrollmentId === activeEnrollmentId && next.status === ConnectTokenStatus.REDEEMED) {
          setRevealed(false);
          setIssued(null);
          if (!next.workspaceId) {
            onAccessLost();
            return;
          }
          setStatus(next);
          onRegistered();
          return;
        }
        if (next.enrollmentId === activeEnrollmentId && next.status === ConnectTokenStatus.EXPIRED) {
          setRevealed(false);
          setIssued((prev) => (prev ? { ...prev, token: '' } : prev));
          setStatus(next);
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
  }, [activeEnrollmentId, clearIssuedState, identity, onAccessLost, onRegistered, shouldPoll]);

  if (status?.status === ConnectTokenStatus.REDEEMED) {
    return (
      <ConnectionResult
        identity={identity}
        registration={status}
        onAccessLost={onAccessLost}
        onRegistered={onRegistered}
      />
    );
  }

  const command = windows && issued?.powershellCommand ? issued.powershellCommand : issued?.command;
  const expired = currentStatus === ConnectTokenStatus.EXPIRED;

  return (
    <>
      <DialogHeader>
        <DialogTitle>{m.workspace_connect_title()}</DialogTitle>
        <DialogDescription>{m.workspace_connect_description()}</DialogDescription>
      </DialogHeader>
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
                disabled={generating}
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
                disabled={generating}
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
                disabled={generating}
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
                <Badge tone={expired ? 'neutral' : 'warning'}>
                  {expired ? m.workspace_connect_status_expired() : m.workspace_connect_status_waiting()}
                </Badge>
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
          </section>
        )}

        {errorText && (
          <p role="alert" className="text-[12.5px] text-danger">
            {errorText}
          </p>
        )}
      </DialogBody>
      <DialogFooter>
        <DialogClose render={<Button variant="ghost" />} disabled={generating}>
          {m.common_close()}
        </DialogClose>
      </DialogFooter>
    </>
  );
}

function ConnectionResult({
  identity,
  registration,
  onAccessLost,
  onRegistered,
}: Pick<ConnectWorkspaceDialogProps, 'identity' | 'onAccessLost' | 'onRegistered'> & {
  registration: GetConnectStatusResponse;
}) {
  const m = useMessages();
  const { formatError } = usePortalErrorFormatter();
  const closeRef = useRef<HTMLButtonElement>(null);
  const { workspaceId, enrollmentId } = registration;
  const query = useQuery({
    queryKey: [
      ...portalQueryKeys.currentTenant(identity.tenantId),
      'workspace-connection',
      identity.userId,
      enrollmentId,
      workspaceId,
    ],
    gcTime: 0,
    retry: false,
    refetchOnWindowFocus: false,
    queryFn: async ({ signal }) => {
      if (!isCurrent(identity)) return null;
      const { workspace } = await workspaceClient.getWorkspace({ workspaceId }, options(identity, signal));
      if (
        signal.aborted ||
        !isCurrent(identity) ||
        workspace?.id !== workspaceId ||
        workspace.lifecycle !== WorkspaceLifecycle.REGISTERED
      )
        return null;
      return workspaceConnectionState(workspace) === 'online' ? 'online' : 'waiting';
    },
    refetchInterval: ({ state }) => {
      if (state.data !== 'waiting' || state.error) return false;
      return state.dataUpdateCount < 15 ? CONNECT_STATUS_POLL_MS : 10_000;
    },
  });
  const online = query.isSuccess && query.data === 'online';
  const lost = query.data === null || (query.isError && accessLost(parseApiError(query.error)));
  const updateList = useEffectEvent(() => {
    if (!isCurrent(identity)) return;
    if (lost) onAccessLost();
    else onRegistered();
  });
  useEffect(() => {
    if (lost || online) updateList();
  }, [lost, online]);
  useLayoutEffect(() => {
    // The code field or retry button may have held focus when it disappeared.
    if (!query.isError && document.activeElement === document.body) closeRef.current?.focus({ preventScroll: true });
  }, [query.isError]);
  if (lost || !isCurrent(identity)) return null;

  return (
    <>
      <DialogBody className="mt-0 flex flex-col items-center pt-2 text-center">
        <div aria-hidden="true" className="relative size-24 shrink-0">
          <Laptop className="size-full text-ink-2" strokeWidth={0.7} />
          <img src={memohLogoUrl} alt="" className="absolute top-[44%] left-1/2 w-7 -translate-1/2" />
          <span className="absolute right-0 bottom-3 grid size-7 place-items-center rounded-full bg-dialog ring-3 ring-dialog">
            {online ? (
              <Check className="size-full rounded-full bg-status-ok p-1.5 text-dialog" strokeWidth={3} />
            ) : query.isError ? (
              <CircleAlert className="size-6 text-danger" />
            ) : (
              <Spinner className="size-5 text-ink-2" />
            )}
          </span>
        </div>
        <DialogTitle className="mt-1 text-xl font-semibold tracking-tight max-md:text-lg">
          <output>
            {online
              ? m.workspace_connect_success()
              : query.isError
                ? m.workspace_status_unknown()
                : m.workspace_connect_connecting()}
          </output>
        </DialogTitle>
        <DialogDescription className="mt-1.5 max-w-full text-sm wrap-anywhere" data-sentry-block="">
          <bdi>{registration.workspaceName}</bdi>
        </DialogDescription>
        {query.isError && (
          <p role="alert" className="mt-3 text-sm text-danger">
            {formatError(query.error)}
          </p>
        )}
      </DialogBody>
      <DialogFooter>
        <DialogClose
          ref={closeRef}
          render={<Button className="h-10 flex-1" variant={online ? 'primary' : 'secondary'} />}
        >
          {online ? m.common_done() : m.common_close()}
        </DialogClose>
        {query.isError && (
          <Button
            variant="primary"
            className="h-10 flex-1"
            onClick={() => void query.refetch()}
            loading={query.isFetching}
          >
            {m.common_retry()}
          </Button>
        )}
      </DialogFooter>
    </>
  );
}
