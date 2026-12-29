import { AlertDialog, Badge, Button, CalloutBanner, FieldStack, Input, SettingsRow, SettingsSection } from '@memoh/ui';
import { useLayoutEffect, useRef, useState } from 'react';
import { toast } from 'sonner';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { useLocale, useMessages } from '#shared/i18n';
import { formatDateTime } from '#shared/lib/format';
import { isUncertainReply, validateWorkspaceName, workspaceConnectionState } from './helpers';
import { accessLost, isCurrent, machineCredentialClient, options, workspaceClient, type SessionIdentity } from './pty';

type WorkspaceDetailProps = {
  identity: SessionIdentity;
  workspace: Workspace;
  canManageTenant?: boolean;
  disabled: boolean;
  terminalUnavailable: string | null;
  onUpdated: (workspace: Workspace) => void;
  onDeleted: () => void;
  onAccessLost: () => void;
  onOpenHistory: () => void;
  onOpenTerminal: () => void;
};

export function WorkspaceDetail({
  identity,
  workspace,
  canManageTenant = false,
  disabled,
  terminalUnavailable,
  onUpdated,
  onDeleted,
  onAccessLost,
  onOpenHistory,
  onOpenTerminal,
}: WorkspaceDetailProps) {
  const m = useMessages();
  const { locale } = useLocale();
  const { formatError } = usePortalErrorFormatter();
  const requestRef = useRef<AbortController | null>(null);

  const [renameDraft, setRenameDraft] = useState(workspace.name);
  const [pendingAction, setPendingAction] = useState<
    'rename' | 'disable' | 'enable' | 'delete' | 'transfer-scope' | 'cred-get' | 'cred-revoke' | null
  >(null);
  const [confirmDialog, setConfirmDialog] = useState<
    'disable' | 'enable' | 'delete' | 'transfer-to-tenant' | 'transfer-to-user' | 'revoke' | null
  >(null);
  const [actionError, setActionError] = useState<string | null>(null);

  const [credential, setCredential] = useState<WorkspaceCredential | null>(null);
  const [credentialNone, setCredentialNone] = useState(false);
  const [credentialError, setCredentialError] = useState<string | null>(null);
  const [pendingRevokeId, setPendingRevokeId] = useState<string | null>(null);
  const currentCredentialIdRef = useRef<string | null>(null);

  useLayoutEffect(
    () => () => {
      requestRef.current?.abort();
      requestRef.current = null;
    },
    [],
  );

  const env = workspace.environment;
  const isRegistered = workspace.lifecycle === WorkspaceLifecycle.REGISTERED;
  const isTenantShared = workspace.ownerScope === WorkspaceOwnerScope.TENANT;
  const canManageWorkspace = !isTenantShared || canManageTenant;
  const connection = workspaceConnectionState(workspace);
  const nameCheck = validateWorkspaceName(renameDraft);
  const busy = pendingAction !== null;
  const canSaveRename =
    !disabled && canManageWorkspace && !busy && !nameCheck.invalid && nameCheck.value !== workspace.name;

  function startRequest() {
    requestRef.current?.abort();
    const controller = new AbortController();
    requestRef.current = controller;
    return controller;
  }

  async function runRename() {
    if (!canSaveRename || !isCurrent(identity)) return;
    const controller = startRequest();
    setPendingAction('rename');
    setActionError(null);
    try {
      const { workspace: updated } = await workspaceClient.renameWorkspace(
        { workspaceId: workspace.id, name: nameCheck.value },
        options(identity, controller.signal),
      );
      if (controller.signal.aborted || !isCurrent(identity)) return;
      if (updated) {
        setRenameDraft(updated.name);
        onUpdated(updated);
      }
      toast.success(m.workspace_rename_saved());
    } catch (error) {
      if (controller.signal.aborted || !isCurrent(identity)) return;
      if (accessLost(parseApiError(error))) {
        onAccessLost();
        return;
      }
      setActionError(formatError(error));
    } finally {
      if (requestRef.current === controller) {
        requestRef.current = null;
        setPendingAction(null);
      }
    }
  }

  async function runToggle(next: 'disable' | 'enable') {
    if (disabled || busy || !isCurrent(identity)) return;
    setConfirmDialog(null);
    const controller = startRequest();
    setPendingAction(next);
    setActionError(null);
    try {
      const call = options(identity, controller.signal);
      const res =
        next === 'disable'
          ? await workspaceClient.disableWorkspace({ workspaceId: workspace.id }, call)
          : await workspaceClient.enableWorkspace({ workspaceId: workspace.id }, call);
      if (controller.signal.aborted || !isCurrent(identity)) return;
      if (res.workspace) onUpdated(res.workspace);
      toast.success(next === 'disable' ? m.workspace_disable_done() : m.workspace_enable_done());
    } catch (error) {
      if (controller.signal.aborted || !isCurrent(identity)) return;
      if (accessLost(parseApiError(error))) {
        onAccessLost();
        return;
      }
      setActionError(formatError(error));
    } finally {
      if (requestRef.current === controller) {
        requestRef.current = null;
        setPendingAction(null);
      }
    }
  }

  async function runDelete() {
    if (disabled || busy || !isCurrent(identity)) return;
    setConfirmDialog(null);
    const controller = startRequest();
    setPendingAction('delete');
    setActionError(null);
    try {
      await workspaceClient.deleteWorkspace({ workspaceId: workspace.id }, options(identity, controller.signal));
      if (controller.signal.aborted || !isCurrent(identity)) return;
      toast.success(m.workspace_delete_done());
      onDeleted();
    } catch (error) {
      if (controller.signal.aborted || !isCurrent(identity)) return;
      if (accessLost(parseApiError(error))) {
        onAccessLost();
        return;
      }
      setActionError(formatError(error));
    } finally {
      if (requestRef.current === controller) {
        requestRef.current = null;
        setPendingAction(null);
      }
    }
  }

  async function runTransferScope(targetScope: WorkspaceOwnerScope) {
    if (disabled || !canManageTenant || busy || !isCurrent(identity)) return;
    setConfirmDialog(null);
    const controller = startRequest();
    setPendingAction('transfer-scope');
    setActionError(null);
    try {
      const { workspace: updated } = await workspaceClient.transferWorkspaceScope(
        { workspaceId: workspace.id, targetScope },
        options(identity, controller.signal),
      );
      if (controller.signal.aborted || !isCurrent(identity)) return;
      if (updated) onUpdated(updated);
      toast.success(m.workspace_scope_transfer_done());
    } catch (error) {
      if (controller.signal.aborted || !isCurrent(identity)) return;
      if (accessLost(parseApiError(error))) {
        onAccessLost();
        return;
      }
      setActionError(formatError(error));
    } finally {
      if (requestRef.current === controller) {
        requestRef.current = null;
        setPendingAction(null);
      }
    }
  }

  async function checkCredential() {
    if (disabled || !canManageWorkspace || busy || !isCurrent(identity)) return;
    const controller = startRequest();
    setPendingAction('cred-get');
    setCredentialError(null);
    setCredentialNone(false);
    try {
      const { credential: found } = await machineCredentialClient.getWorkspaceCredential(
        { workspaceId: workspace.id },
        options(identity, controller.signal),
      );
      if (controller.signal.aborted || !isCurrent(identity)) return;
      if (!found) {
        currentCredentialIdRef.current = null;
        setCredential(null);
        setCredentialNone(true);
      } else {
        currentCredentialIdRef.current = found.id;
        setCredential(found);
      }
    } catch (error) {
      if (controller.signal.aborted || !isCurrent(identity)) return;
      const api = parseApiError(error);
      if (api.kind === 'not_found' || api.code === 'workspace.not_found') {
        currentCredentialIdRef.current = null;
        setCredential(null);
        setCredentialNone(true);
        return;
      }
      if (accessLost(api)) {
        currentCredentialIdRef.current = null;
        setCredential(null);
        setPendingRevokeId(null);
        onAccessLost();
        return;
      }
      setCredentialError(formatError(error));
    } finally {
      if (requestRef.current === controller) {
        requestRef.current = null;
        setPendingAction(null);
      }
    }
  }

  async function revokeCredential(targetCredentialId: string) {
    if (disabled || busy || !isCurrent(identity) || !targetCredentialId) return;
    setConfirmDialog(null);
    const controller = startRequest();
    setPendingAction('cred-revoke');
    setCredentialError(null);
    try {
      const { credential: revoked } = await machineCredentialClient.revokeWorkspaceCredential(
        { credentialId: targetCredentialId },
        options(identity, controller.signal),
      );
      if (controller.signal.aborted || !isCurrent(identity)) return;
      setPendingRevokeId((prev) => (prev === targetCredentialId ? null : prev));
      if (currentCredentialIdRef.current === targetCredentialId && (!revoked || revoked.id === targetCredentialId)) {
        currentCredentialIdRef.current = revoked?.id ?? null;
        setCredential(revoked ?? null);
      }
      toast.success(m.workspace_cred_revoked_done());
    } catch (error) {
      if (controller.signal.aborted || !isCurrent(identity)) return;
      const { uncertain, api } = isUncertainReply(error);
      if (accessLost(api)) {
        currentCredentialIdRef.current = null;
        setCredential(null);
        setPendingRevokeId(null);
        onAccessLost();
        return;
      }
      if (uncertain) {
        setPendingRevokeId(targetCredentialId);
      }
      setCredentialError(formatError(error));
    } finally {
      if (requestRef.current === controller) {
        requestRef.current = null;
        setPendingAction(null);
      }
    }
  }

  const capabilities = [
    { label: m.workspace_cap_files(), ok: Boolean(env?.files) },
    { label: m.workspace_cap_process(), ok: Boolean(env?.process) },
    { label: m.workspace_cap_inspection(), ok: Boolean(env?.processInspection) },
    { label: m.workspace_cap_history(), ok: Boolean(env?.outputHistory) },
    { label: m.workspace_cap_pty(), ok: Boolean(env?.pty) },
  ];
  const platform = [env?.os, env?.arch].filter(Boolean).join(' / ');
  const connectionBadgeLabel =
    connection === 'online'
      ? m.workspace_status_online()
      : connection === 'offline'
        ? m.workspace_status_offline()
        : m.workspace_status_unknown();
  const connectionBadgeTone = connection === 'online' ? 'ok' : connection === 'offline' ? 'neutral' : 'warning';

  return (
    <div className="flex flex-col gap-5" data-sentry-block="">
      <SettingsSection
        title={m.workspace_env_details()}
        action={
          <div className="flex flex-wrap gap-2">
            <Button size="sm" disabled={disabled || busy} onClick={onOpenHistory}>
              {m.workspace_history()}
            </Button>
            {!terminalUnavailable && (
              <Button size="sm" variant="primary" disabled={disabled || busy} onClick={onOpenTerminal}>
                {m.workspace_select()}
              </Button>
            )}
          </div>
        }
      >
        <SettingsRow label={m.workspace_os_arch()}>
          <span className="text-[13px] text-ink-2">{platform || '—'}</span>
        </SettingsRow>
        <SettingsRow label={m.workspace_created()}>
          <span className="text-[13px] text-ink-2">{formatDateTime(workspace.createdAt, locale)}</span>
        </SettingsRow>
        <SettingsRow label="ID">
          <code className="break-all font-mono text-[12.5px] text-ink-2 select-all">{workspace.id}</code>
        </SettingsRow>
        <SettingsRow label={m.workspace_scope_label()}>
          <div className="flex flex-wrap items-center gap-2">
            <Badge tone={isTenantShared ? 'accent' : 'surface'}>
              {isTenantShared ? m.workspace_scope_tenant() : m.workspace_scope_user()}
            </Badge>
            {canManageTenant &&
              (isTenantShared ? (
                <Button
                  size="xs"
                  disabled={disabled || busy}
                  loading={pendingAction === 'transfer-scope'}
                  onClick={() => setConfirmDialog('transfer-to-user')}
                >
                  {m.workspace_scope_transfer_to_user()}
                </Button>
              ) : (
                <Button
                  size="xs"
                  disabled={disabled || busy}
                  loading={pendingAction === 'transfer-scope'}
                  onClick={() => setConfirmDialog('transfer-to-tenant')}
                >
                  {m.workspace_scope_transfer_to_tenant()}
                </Button>
              ))}
          </div>
        </SettingsRow>
        {!canManageWorkspace && (
          <SettingsRow stack="always" align="start">
            <p className="text-[12.5px] leading-relaxed text-ink-3">{m.workspace_tenant_manage_readonly()}</p>
          </SettingsRow>
        )}
        <SettingsRow stack="always" align="start" label={m.workspace_capabilities()}>
          <div className="flex w-full min-w-0 flex-wrap gap-1.5">
            <Badge tone={isRegistered ? 'ok' : 'warning'}>
              {isRegistered ? m.workspace_registered() : m.workspace_disabled()}
            </Badge>
            <Badge tone={connectionBadgeTone}>{connectionBadgeLabel}</Badge>
            {connection === 'online' &&
              capabilities.map((cap) => (
                <Badge
                  key={cap.label}
                  tone={cap.ok ? 'surface' : 'neutral'}
                  className="h-auto min-h-5 py-0.5 text-left whitespace-normal"
                >
                  {cap.label}: {cap.ok ? m.workspace_cap_supported() : m.workspace_cap_unavailable()}
                </Badge>
              ))}
          </div>
        </SettingsRow>
        <SettingsRow stack="always" align="start">
          <form
            className="flex w-full flex-col gap-2 sm:flex-row sm:items-end"
            onSubmit={(event) => {
              event.preventDefault();
              void runRename();
            }}
          >
            <FieldStack
              className="flex-1"
              label={m.workspace_rename_label()}
              htmlFor="workspace-rename-input"
              hint={m.workspace_rename_help()}
              error={nameCheck.invalid ? m.workspace_name_invalid() : undefined}
            >
              <Input
                id="workspace-rename-input"
                autoComplete="off"
                disabled={disabled || !canManageWorkspace || busy}
                aria-invalid={nameCheck.invalid}
                value={renameDraft}
                onChange={(event) => setRenameDraft(event.target.value)}
              />
            </FieldStack>
            <Button type="submit" size="sm" loading={pendingAction === 'rename'} disabled={!canSaveRename}>
              {m.workspace_rename()}
            </Button>
          </form>
        </SettingsRow>
        <SettingsRow stack="sm">
          <div className="flex flex-wrap gap-2">
            {isRegistered ? (
              <Button
                size="sm"
                disabled={disabled || !canManageWorkspace || busy}
                loading={pendingAction === 'disable'}
                onClick={() => setConfirmDialog('disable')}
              >
                {m.workspace_disable()}
              </Button>
            ) : (
              <Button
                size="sm"
                variant="primary"
                disabled={disabled || !canManageWorkspace || busy}
                loading={pendingAction === 'enable'}
                onClick={() => setConfirmDialog('enable')}
              >
                {m.workspace_enable()}
              </Button>
            )}
            <Button
              size="sm"
              variant="danger"
              disabled={disabled || !canManageWorkspace || busy}
              loading={pendingAction === 'delete'}
              onClick={() => setConfirmDialog('delete')}
            >
              {m.workspace_delete()}
            </Button>
          </div>
        </SettingsRow>
      </SettingsSection>

      {actionError && (
        <p role="alert" className="text-sm text-danger">
          {actionError}
        </p>
      )}

      <SettingsSection
        title={m.workspace_cred_section()}
        description={m.workspace_cred_description()}
        action={
          <Button
            size="sm"
            loading={pendingAction === 'cred-get'}
            disabled={disabled || !canManageWorkspace || busy}
            onClick={() => void checkCredential()}
          >
            {m.workspace_cred_check()}
          </Button>
        }
      >
        {pendingRevokeId && (
          <SettingsRow stack="always" align="start">
            <CalloutBanner tone="warning">
              <div className="space-y-2">
                <p>{m.workspace_cred_revoke_uncertain()}</p>
                <p className="break-all font-mono text-[12px]">
                  {m.workspace_cred_revoke_retry_hint({ id: pendingRevokeId })}
                </p>
                <Button
                  size="sm"
                  variant="primary"
                  loading={pendingAction === 'cred-revoke'}
                  disabled={disabled || busy}
                  onClick={() => void revokeCredential(pendingRevokeId)}
                >
                  {m.workspace_cred_revoke_retry()}
                </Button>
              </div>
            </CalloutBanner>
          </SettingsRow>
        )}
        {credentialError && (
          <SettingsRow stack="always" align="start">
            <p role="alert" className="text-sm text-danger">
              {credentialError}
            </p>
          </SettingsRow>
        )}
        {credential ? (
          <>
            <SettingsRow label={m.workspace_cred_id()}>
              <code className="break-all font-mono text-[12.5px] text-ink-2 select-all">{credential.id}</code>
            </SettingsRow>
            <SettingsRow label={m.workspace_cred_prefix()}>
              <code className="font-mono text-[13px] text-ink">{credential.tokenPrefix}</code>
            </SettingsRow>
            <SettingsRow label={m.workspace_cred_created()}>
              <span className="text-[13px] text-ink-2">{formatDateTime(credential.createdAt, locale)}</span>
            </SettingsRow>
            {credential.revokedAt ? (
              <SettingsRow label={m.workspace_cred_revoked_at()}>
                <Badge tone="danger">{formatDateTime(credential.revokedAt, locale)}</Badge>
              </SettingsRow>
            ) : pendingRevokeId !== credential.id ? (
              <SettingsRow label={m.workspace_cred_revoke()}>
                <Button
                  size="sm"
                  variant="danger"
                  disabled={disabled || busy}
                  loading={pendingAction === 'cred-revoke'}
                  onClick={() => setConfirmDialog('revoke')}
                >
                  {m.workspace_cred_revoke()}
                </Button>
              </SettingsRow>
            ) : null}
          </>
        ) : credentialNone ? (
          <SettingsRow>
            <p className="text-sm text-ink-2">{m.workspace_cred_none()}</p>
          </SettingsRow>
        ) : null}
        <SettingsRow>
          <p className="text-[12.5px] leading-relaxed text-ink-3">{m.workspace_cred_lost_notice()}</p>
        </SettingsRow>
      </SettingsSection>

      <AlertDialog
        open={confirmDialog === 'disable' && !disabled}
        onOpenChange={(open) => !open && setConfirmDialog(null)}
        title={m.workspace_disable_title()}
        description={m.workspace_disable_description()}
        detail={<code>{workspace.name}</code>}
        confirmLabel={m.workspace_disable_confirm()}
        cancelLabel={m.common_cancel()}
        loading={pendingAction === 'disable'}
        onConfirm={() => void runToggle('disable')}
      />

      <AlertDialog
        open={confirmDialog === 'enable' && !disabled}
        onOpenChange={(open) => !open && setConfirmDialog(null)}
        title={m.workspace_enable()}
        description={m.workspace_enable_description()}
        detail={<code>{workspace.name}</code>}
        tone="primary"
        confirmLabel={m.workspace_enable_confirm()}
        cancelLabel={m.common_cancel()}
        loading={pendingAction === 'enable'}
        onConfirm={() => void runToggle('enable')}
      />

      <AlertDialog
        open={confirmDialog === 'delete' && !disabled}
        onOpenChange={(open) => !open && setConfirmDialog(null)}
        title={m.workspace_delete_title()}
        description={m.workspace_delete_description()}
        detail={<code>{workspace.name}</code>}
        confirmLabel={m.workspace_delete_confirm()}
        cancelLabel={m.common_cancel()}
        loading={pendingAction === 'delete'}
        onConfirm={() => void runDelete()}
      />

      <AlertDialog
        open={confirmDialog === 'transfer-to-tenant' && !disabled && canManageTenant}
        onOpenChange={(open) => !open && setConfirmDialog(null)}
        title={m.workspace_scope_transfer_to_tenant_title()}
        description={m.workspace_scope_transfer_to_tenant_description()}
        detail={<code>{workspace.name}</code>}
        tone="primary"
        confirmLabel={m.workspace_scope_transfer_confirm()}
        cancelLabel={m.common_cancel()}
        loading={pendingAction === 'transfer-scope'}
        onConfirm={() => void runTransferScope(WorkspaceOwnerScope.TENANT)}
      />

      <AlertDialog
        open={confirmDialog === 'transfer-to-user' && !disabled && canManageTenant}
        onOpenChange={(open) => !open && setConfirmDialog(null)}
        title={m.workspace_scope_transfer_to_user_title()}
        description={m.workspace_scope_transfer_to_user_description()}
        detail={<code>{workspace.name}</code>}
        confirmLabel={m.workspace_scope_transfer_confirm()}
        cancelLabel={m.common_cancel()}
        loading={pendingAction === 'transfer-scope'}
        onConfirm={() => void runTransferScope(WorkspaceOwnerScope.USER)}
      />

      <AlertDialog
        open={confirmDialog === 'revoke' && !disabled && Boolean(credential)}
        onOpenChange={(open) => !open && setConfirmDialog(null)}
        title={m.workspace_cred_revoke_title()}
        description={m.workspace_cred_revoke_description()}
        detail={credential ? <code data-sentry-block="">{credential.id}</code> : undefined}
        confirmLabel={m.workspace_cred_revoke_confirm()}
        cancelLabel={m.common_cancel()}
        loading={pendingAction === 'cred-revoke'}
        onConfirm={() => {
          if (credential) void revokeCredential(credential.id);
        }}
      />
    </div>
  );
}
import {
  parseApiError,
  WorkspaceLifecycle,
  WorkspaceOwnerScope,
  type Workspace,
  type WorkspaceCredential,
} from '@memoh/api-sdk';
