import { ConnectTokenStatus, parseApiError, WorkspaceLifecycle, type GetConnectStatusResponse } from '@memoh/api-sdk';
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
import { Check, CircleAlert, Copy, Laptop } from 'lucide-react';
import { useEffect, useEffectEvent, useLayoutEffect, useRef, useState } from 'react';
import memohLogoUrl from '#assets/memoh-logo.svg';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { useLocale, useMessages } from '#shared/i18n';
import { formatDateTime } from '#shared/lib/format';
import type { ConnectPlatform, ConnectScope } from './connectCommand';
import { validateOptionalWorkdir, validateOptionalWorkspaceName, workspaceConnectionState } from './helpers';
import { accessLost, isCurrent, options, workspaceClient, type SessionIdentity } from './pty';
import { CONNECT_STATUS_POLL_MS, useWorkspaceEnrollment, type EnrollmentIssueKind } from './useWorkspaceEnrollment';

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

  const [workspaceName, setWorkspaceName] = useState('');
  const [workdir, setWorkdir] = useState('');
  const [ownerScope, setOwnerScope] = useState<ConnectScope>('user');
  const [platform, setPlatform] = useState<ConnectPlatform>('posix');
  const [manualOpen, setManualOpen] = useState(false);

  const effectiveScope: ConnectScope = canManageTenant && ownerScope === 'tenant' ? 'tenant' : 'user';
  const nameCheck = validateOptionalWorkspaceName(workspaceName);
  const workdirCheck = validateOptionalWorkdir(workdir);

  const enrollment = useWorkspaceEnrollment({
    identity,
    canManageTenant,
    formatError,
    onRegistered,
    onAccessLost,
  });
  const {
    issued,
    status,
    currentStatus,
    secretAvailable,
    copiedKind,
    generating,
    copying,
    errorText,
    issueError,
    invalidateAll,
    generateCode,
    copyEnrollment,
  } = enrollment;

  const canGenerate = !generating && !copying && !nameCheck.invalid && !workdirCheck.invalid;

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

  const expired = currentStatus === ConnectTokenStatus.EXPIRED;
  const canShowIssued = Boolean(issued && (canManageTenant || issued.ownerScope !== 'tenant'));
  const activePlatform: ConnectPlatform = platform === 'powershell' && issued?.powershell ? 'powershell' : 'posix';
  const selectedPlatformCommand =
    activePlatform === 'powershell' ? (issued?.powershell?.command ?? null) : (issued?.posix.command ?? null);
  const supportsOneCopy = activePlatform === 'posix' && Boolean(issued?.posix.supportsSetupPipe);
  const issueErrorMessage = formatIssueError(issueError, m);
  const displayError = errorText ?? issueErrorMessage;
  const showManualDetails = !supportsOneCopy || manualOpen;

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
            setManualOpen(false);
            void generateCode(workspaceName, workdir, effectiveScope);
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
                disabled={generating || copying}
                aria-invalid={Boolean(workspaceName) && nameCheck.invalid}
                value={workspaceName}
                onChange={(event) => {
                  if (issued || errorText || issueError) invalidateAll();
                  setWorkspaceName(event.target.value);
                }}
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
                disabled={generating || copying}
                aria-invalid={Boolean(workdir) && workdirCheck.invalid}
                value={workdir}
                onChange={(event) => {
                  if (issued || errorText || issueError) invalidateAll();
                  setWorkdir(event.target.value);
                }}
              />
            </FieldStack>
          </div>

          <FieldStack
            label={m.workspace_scope_label()}
            htmlFor="workspace-connect-scope"
            hint={effectiveScope === 'tenant' ? m.workspace_scope_tenant_hint() : m.workspace_scope_user_hint()}
          >
            {canManageTenant ? (
              <Select
                id="workspace-connect-scope"
                variant="field"
                aria-label={m.workspace_scope_label()}
                disabled={generating || copying}
                value={effectiveScope}
                onValueChange={(next: ConnectScope) => {
                  invalidateAll();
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

        {canShowIssued && issued && (
          <section className="space-y-4 border-t border-line pt-4" data-sentry-block="">
            <div className="space-y-2.5">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <Badge tone={expired ? 'neutral' : 'warning'}>
                  {expired ? m.workspace_connect_status_expired() : m.workspace_connect_status_waiting()}
                </Badge>
                {issued.powershell && (
                  <div className="flex items-center gap-3 text-[13px]">
                    <button
                      type="button"
                      aria-pressed={activePlatform === 'posix'}
                      disabled={copying}
                      className="aria-pressed:font-semibold aria-pressed:underline"
                      onClick={() => setPlatform('posix')}
                    >
                      macOS / Linux
                    </button>
                    <button
                      type="button"
                      aria-pressed={activePlatform === 'powershell'}
                      disabled={copying}
                      className="aria-pressed:font-semibold aria-pressed:underline"
                      onClick={() => setPlatform('powershell')}
                    >
                      Windows PowerShell
                    </button>
                  </div>
                )}
              </div>

              {supportsOneCopy ? (
                <div className="space-y-2.5">
                  <p className="text-[12px] leading-relaxed text-ink-3">
                    {m.workspace_connect_private_command_warning()}
                  </p>
                  <div className="flex flex-wrap items-center gap-2">
                    <Button
                      type="button"
                      size="sm"
                      variant="primary"
                      loading={copying}
                      disabled={!secretAvailable || expired || copying}
                      onClick={() => void copyEnrollment('setup-command', 'posix')}
                    >
                      {copiedKind === 'setup-command' ? (
                        <Check className="size-3.5" aria-hidden="true" />
                      ) : (
                        <Copy className="size-3.5" aria-hidden="true" />
                      )}
                      <span>
                        {copiedKind === 'setup-command' ? m.common_copied() : m.workspace_connect_copy_with_code()}
                      </span>
                    </Button>
                    <Button
                      type="button"
                      size="sm"
                      variant="ghost"
                      aria-expanded={manualOpen}
                      onClick={() => setManualOpen((prev) => !prev)}
                    >
                      {m.workspace_connect_manual_setup()}
                    </Button>
                  </div>
                  {copiedKind !== null && !expired && (
                    <p className="text-[12px] leading-relaxed text-ink-2">{m.workspace_connect_code_copied_hint()}</p>
                  )}
                </div>
              ) : (
                <p className="text-[12px] leading-relaxed text-ink-3">
                  {m.workspace_connect_windows_manual_required()}
                </p>
              )}

              {showManualDetails && selectedPlatformCommand && (
                <div className="space-y-3 border-t border-line pt-3">
                  <div className="space-y-2">
                    <h4 className="text-[13px] font-medium text-ink">{m.workspace_connect_step1_title()}</h4>
                    <p className="text-[12px] leading-relaxed text-ink-3">{m.workspace_connect_step1_hint()}</p>
                    <div className="flex items-start gap-2 rounded-[var(--radius-control)] border border-line bg-surface px-3 py-2">
                      <code
                        aria-label={m.workspace_connect_command_label()}
                        className="min-w-0 flex-1 font-mono text-[12.5px] break-all whitespace-pre-wrap text-ink select-all"
                      >
                        {selectedPlatformCommand}
                      </code>
                      <CopyButton
                        value={selectedPlatformCommand}
                        copyLabel={m.workspace_connect_copy_command()}
                        copiedLabel={m.common_copied()}
                      />
                    </div>
                  </div>

                  <div className="space-y-2 border-t border-line pt-3">
                    <h4 className="text-[13px] font-medium text-ink">{m.workspace_connect_step2_title()}</h4>
                    <p className="text-[12px] leading-relaxed text-ink-3">{m.workspace_connect_step2_hint()}</p>
                    <div className="flex flex-wrap items-center gap-2">
                      <Button
                        type="button"
                        size="sm"
                        variant="secondary"
                        loading={copying}
                        disabled={!secretAvailable || expired || copying}
                        onClick={() => void copyEnrollment('code-only', activePlatform)}
                      >
                        {copiedKind === 'code-only' ? (
                          <Check className="size-3.5" aria-hidden="true" />
                        ) : (
                          <Copy className="size-3.5" aria-hidden="true" />
                        )}
                        <span>{copiedKind === 'code-only' ? m.common_copied() : m.workspace_connect_copy_code()}</span>
                      </Button>
                    </div>
                    {!supportsOneCopy && copiedKind === 'code-only' && !expired && (
                      <p className="text-[12px] leading-relaxed text-ink-2">{m.workspace_connect_code_copied_hint()}</p>
                    )}
                  </div>
                </div>
              )}

              <p className="text-[12px] leading-relaxed text-ink-3">
                {m.workspace_connect_command_hint({
                  expiresAt: formatDateTime(issued.expiresAt, locale),
                })}
              </p>
              <p className="text-[12px] leading-relaxed text-ink-3">{m.workspace_connect_regenerate_hint()}</p>
            </div>
          </section>
        )}

        {displayError && (
          <p role="alert" className="text-[12.5px] text-danger">
            {displayError}
          </p>
        )}
      </DialogBody>
      <DialogFooter>
        <DialogClose render={<Button variant="ghost" />} disabled={generating || copying}>
          {m.common_close()}
        </DialogClose>
      </DialogFooter>
    </>
  );
}

function formatIssueError(kind: EnrollmentIssueKind | null, m: ReturnType<typeof useMessages>): string | null {
  switch (kind) {
    case 'code_unavailable':
      return m.workspace_connect_code_unavailable();
    case 'copy_failed':
      return m.workspace_connect_copy_failed();
    case 'clipboard_unavailable':
      return m.workspace_connect_clipboard_unavailable();
    case 'invalid_response':
      return m.workspace_connect_invalid_response();
    default:
      return null;
  }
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
