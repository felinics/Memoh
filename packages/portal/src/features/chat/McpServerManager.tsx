import {
  AlertDialog,
  Badge,
  Button,
  Dialog,
  DialogBody,
  DialogFooter,
  FieldStack,
  Input,
  SettingsSection,
  Skeleton,
  Textarea,
} from '@memoh/ui';
import { useQueryClient } from '@tanstack/react-query';
import { Plus, RefreshCw, Wrench } from 'lucide-react';
import { Fragment, useId, useRef, useState } from 'react';
import { useForm } from 'react-hook-form';
import { toast } from 'sonner';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { useCurrentTenantQuery } from '#shared/auth/useAuth';
import { useMessages, type PortalMessages } from '#shared/i18n';
import { useActiveTenantId, useActiveTenantUserId } from '#shared/session/tenantStore';
import {
  mcpClient,
  McpOwnerScope,
  mcpServerDetailKey,
  mcpServersKey,
  McpServerStatus,
  McpTransport,
  parseArgLines,
  useMcpServerDetail,
  useMcpServers,
  type McpServer,
} from './mcpApi';
import { queryError } from './ModelPicker';
import { useChatMutation } from './providerApi';

type Panel =
  | { kind: 'create' }
  | { kind: 'tools'; server: McpServer }
  | { kind: 'delete' | 'transfer'; server: McpServer };

const selectClass = 'w-full rounded-lg border border-card-border bg-surface px-3 py-2 text-sm text-ink';

function statusBadgeTone(status: McpServerStatus): 'ok' | 'danger' | 'neutral' {
  switch (status) {
    case McpServerStatus.HEALTHY:
      return 'ok';
    case McpServerStatus.FAILED:
      return 'danger';
    default:
      return 'neutral';
  }
}

function statusLabel(m: PortalMessages, status: McpServerStatus): string {
  switch (status) {
    case McpServerStatus.HEALTHY:
      return m.mcp_status_healthy();
    case McpServerStatus.FAILED:
      return m.mcp_status_failed();
    case McpServerStatus.DISABLED:
      return m.mcp_status_disabled();
    default:
      return m.mcp_status_idle();
  }
}

function scopeLabel(m: PortalMessages, scope: McpOwnerScope): string {
  return scope === McpOwnerScope.TENANT ? m.mcp_scope_tenant() : m.mcp_scope_user();
}

function transportLabel(m: PortalMessages, transport: McpTransport): string {
  return transport === McpTransport.STDIO ? m.mcp_transport_stdio() : m.mcp_transport_http();
}

export function McpServerManager() {
  const m = useMessages();
  const tenantId = useActiveTenantId();
  const userId = useActiveTenantUserId();
  if (!tenantId || !userId) return <p>{m.tenant_noTenantTitle()}</p>;
  return <McpServerList key={`${userId}:${tenantId}`} tenantId={tenantId} userId={userId} />;
}

function McpServerList({ tenantId, userId }: { tenantId: string; userId: string }) {
  const m = useMessages();
  const queryClient = useQueryClient();
  const servers = useMcpServers();
  const tenant = useCurrentTenantQuery();
  const role = tenant.data?.myRole;
  const canWriteTenant =
    tenant.isSuccess &&
    (role === 'OWNER' || role === 'ADMIN') &&
    tenant.data.permissions.includes('llmrequests:providers:write');
  const { formatError } = usePortalErrorFormatter();
  const [panel, setPanel] = useState<Panel | null>(null);
  function writable(server: McpServer) {
    return (
      !server.readOnly &&
      (server.ownerScope === McpOwnerScope.USER || (server.ownerScope === McpOwnerScope.TENANT && canWriteTenant))
    );
  }
  const selected =
    panel && panel.kind !== 'create' ? servers.data?.find((server) => server.id === panel.server.id) : undefined;
  const sharing = selected?.ownerScope === McpOwnerScope.USER;
  if (
    panel &&
    panel.kind !== 'create' &&
    (!selected ||
      selected.ownerScope !== panel.server.ownerScope ||
      (panel.kind !== 'tools' && !writable(selected)) ||
      (panel.kind === 'transfer' && !canWriteTenant))
  ) {
    setPanel(null);
  }

  const listKey = mcpServersKey(tenantId, userId);
  const invalidateAll = (serverId?: string) => {
    void queryClient.invalidateQueries({ queryKey: listKey, exact: true });
    if (serverId) {
      void queryClient.invalidateQueries({ queryKey: mcpServerDetailKey(tenantId, userId, serverId), exact: true });
    }
  };

  const actionMutation = useChatMutation<
    | { kind: 'toggle'; server: McpServer }
    | { kind: 'reconnect'; server: McpServer }
    | { kind: 'transfer'; server: McpServer; targetScope: McpOwnerScope }
    | { kind: 'delete'; server: McpServer },
    string | null
  >(
    tenantId,
    [...listKey, 'action'],
    async (input, options) => {
      switch (input.kind) {
        case 'toggle':
          await mcpClient.setMcpServerEnabled(
            { target: { serverId: input.server.id }, enabled: !input.server.enabled },
            options,
          );
          return input.server.enabled ? m.mcp_toast_disabled() : m.mcp_toast_enabled();
        case 'reconnect': {
          const resp = await mcpClient.reconnectMcpServer({ target: { serverId: input.server.id } }, options);
          if (resp.server?.status !== McpServerStatus.HEALTHY) return null;
          return m.mcp_toast_reconnected({ count: String(resp.tools.length) });
        }
        case 'transfer':
          await mcpClient.transferMcpServerScope(
            { target: { serverId: input.server.id }, targetScope: input.targetScope },
            options,
          );
          return m.mcp_toast_transferred();
        case 'delete':
          await mcpClient.deleteMcpServer({ target: { serverId: input.server.id } }, options);
          return m.mcp_toast_deleted();
        default:
          return input satisfies never;
      }
    },
    {
      onSuccess: (message, input) => {
        if (message === null) toast.error(m.mcp_toast_reconnectFailed());
        else toast.success(message);
        invalidateAll(input.server.id);
        if (input.kind === 'delete' || input.kind === 'transfer') setPanel(null);
      },
      onError: (err) => {
        toast.error(formatError(err));
      },
    },
  );

  return (
    <div className="space-y-6">
      {queryError(tenant)}
      {queryError(servers)}
      <SettingsSection
        title={m.mcp_title()}
        description={m.mcp_description()}
        action={
          <Button size="sm" onClick={() => setPanel({ kind: 'create' })}>
            <Plus className="mr-1.5 size-4" />
            {m.mcp_add()}
          </Button>
        }
      >
        {servers.isPending ? (
          <div className="space-y-2.5 p-4">
            <Skeleton className="h-14 w-full" />
            <Skeleton className="h-14 w-full" />
          </div>
        ) : !servers.data ? null : !servers.data.length ? (
          <div className="p-4 text-sm text-ink-3">{m.mcp_empty()}</div>
        ) : (
          <div className="divide-y divide-card-border">
            {servers.data.map((srv) => {
              const endpoint =
                srv.transportConfig.case === 'streamableHttp'
                  ? URL.parse(srv.transportConfig.value.url)?.origin
                  : srv.transportConfig.case === 'stdio'
                    ? `${srv.transportConfig.value.workspaceId}: ${srv.transportConfig.value.command}`
                    : '';
              const nextScope = srv.ownerScope === McpOwnerScope.USER ? McpOwnerScope.TENANT : McpOwnerScope.USER;
              return (
                <div key={srv.id} className="flex flex-col gap-3 p-4 sm:flex-row sm:items-start sm:justify-between">
                  <div className="min-w-0 space-y-1">
                    <div className="flex flex-wrap items-center gap-2">
                      <span className="font-medium text-ink">{srv.name}</span>
                      <Badge tone={statusBadgeTone(srv.status)}>{statusLabel(m, srv.status)}</Badge>
                      <Badge>{scopeLabel(m, srv.ownerScope)}</Badge>
                      <Badge>{transportLabel(m, srv.transport)}</Badge>
                      <Badge>{m.mcp_toolCount({ count: String(srv.toolCount) })}</Badge>
                    </div>
                    {srv.description ? <p className="text-xs text-ink-3">{srv.description}</p> : null}
                    {endpoint ? <p className="truncate font-mono text-xs text-ink-3">{endpoint}</p> : null}
                  </div>
                  <div className="flex flex-wrap items-center gap-2">
                    <Button size="sm" variant="secondary" onClick={() => setPanel({ kind: 'tools', server: srv })}>
                      <Wrench className="mr-1 size-3.5" />
                      {m.mcp_tools()}
                    </Button>
                    {writable(srv) ? (
                      <>
                        <Button
                          size="sm"
                          variant="secondary"
                          disabled={actionMutation.isPending || !srv.enabled}
                          onClick={() => void actionMutation.submit({ kind: 'reconnect', server: srv })}
                        >
                          <RefreshCw className="mr-1 size-3.5" />
                          {m.mcp_reconnect()}
                        </Button>
                        <Button
                          size="sm"
                          variant="secondary"
                          disabled={actionMutation.isPending}
                          onClick={() => void actionMutation.submit({ kind: 'toggle', server: srv })}
                        >
                          {srv.enabled ? m.mcp_disable() : m.mcp_enable()}
                        </Button>
                        {canWriteTenant ? (
                          <Button
                            size="sm"
                            variant="secondary"
                            disabled={actionMutation.isPending}
                            onClick={() => setPanel({ kind: 'transfer', server: srv })}
                          >
                            {nextScope === McpOwnerScope.TENANT ? m.mcp_shareToTeam() : m.mcp_moveToPersonal()}
                          </Button>
                        ) : null}
                        <Button
                          size="sm"
                          variant="danger"
                          disabled={actionMutation.isPending}
                          onClick={() => setPanel({ kind: 'delete', server: srv })}
                        >
                          {m.common_delete()}
                        </Button>
                      </>
                    ) : null}
                  </div>
                </div>
              );
            })}
          </div>
        )}
      </SettingsSection>

      {panel?.kind === 'create' ? (
        <CreateMcpServerDialog
          tenantId={tenantId}
          userId={userId}
          canWriteTenant={canWriteTenant}
          onClose={() => setPanel(null)}
          onCreated={() => {
            invalidateAll();
            setPanel(null);
          }}
        />
      ) : null}

      {panel?.kind === 'tools' ? <McpToolsDialog server={panel.server} onClose={() => setPanel(null)} /> : null}

      {panel?.kind === 'transfer' && selected ? (
        <AlertDialog
          open
          onOpenChange={(open) => {
            if (!open) setPanel(null);
          }}
          title={sharing ? m.mcp_shareTitle({ name: selected.name }) : m.mcp_personalTitle({ name: selected.name })}
          description={sharing ? m.mcp_shareDesc() : m.mcp_personalDesc()}
          confirmLabel={sharing ? m.mcp_shareToTeam() : m.mcp_moveToPersonal()}
          cancelLabel={m.common_cancel()}
          tone="primary"
          loading={actionMutation.isPending}
          onConfirm={() =>
            actionMutation.submit({
              kind: 'transfer',
              server: selected,
              targetScope: sharing ? McpOwnerScope.TENANT : McpOwnerScope.USER,
            })
          }
        />
      ) : null}
      {panel?.kind === 'delete' ? (
        <AlertDialog
          open
          onOpenChange={(open) => {
            if (!open) setPanel(null);
          }}
          title={m.mcp_deleteTitle({ name: panel.server.name })}
          description={m.mcp_deleteDesc()}
          confirmLabel={m.common_delete()}
          cancelLabel={m.common_cancel()}
          tone="danger"
          loading={actionMutation.isPending}
          onConfirm={() => void actionMutation.submit({ kind: 'delete', server: panel.server })}
        />
      ) : null}
    </div>
  );
}

function SecretRows({ label, error }: { label: string; error?: string }) {
  const m = useMessages();
  const nextId = useRef(1);
  const [rows, setRows] = useState([0]);
  return (
    <fieldset className="space-y-2">
      <legend className="text-sm text-ink">{label}</legend>
      {rows.map((id) => (
        <div key={id} className="flex items-center gap-2">
          <Input name="key" aria-label={m.mcp_key()} placeholder={m.mcp_key()} autoComplete="off" spellCheck={false} />
          <Input
            name="value"
            type="password"
            aria-label={m.mcp_value()}
            placeholder={m.mcp_value()}
            autoComplete="new-password"
          />
          <Button type="button" variant="secondary" size="sm" onClick={() => setRows(rows.filter((row) => row !== id))}>
            {m.mcp_removeRow()}
          </Button>
        </div>
      ))}
      {error && (
        <p role="alert" className="text-sm text-danger">
          {error}
        </p>
      )}
      <Button type="button" variant="secondary" size="sm" onClick={() => setRows([...rows, nextId.current++])}>
        {m.mcp_addRow()}
      </Button>
    </fieldset>
  );
}

function readSecrets(form: HTMLFormElement, http: boolean) {
  const keys = form.querySelectorAll<HTMLInputElement>('input[name="key"]');
  const values = form.querySelectorAll<HTMLInputElement>('input[name="value"]');
  const entries = new Map<string, string>();
  for (const [index, input] of keys.entries()) {
    const key = input.value.trim();
    const value = values[index].value;
    if (!key && !value) continue;
    const name = http ? key.toLowerCase() : key;
    if (!key || entries.has(name)) {
      input.focus();
      return null;
    }
    entries.set(name, value);
  }
  return Object.fromEntries(entries);
}

type ServerFields = {
  name: string;
  description: string;
  url: string;
  workspaceId: string;
  command: string;
  args: string;
  workingDirectory: string;
  enabled: boolean;
};

function CreateMcpServerDialog({
  tenantId,
  userId,
  canWriteTenant,
  onClose,
  onCreated,
}: {
  tenantId: string;
  userId: string;
  canWriteTenant: boolean;
  onClose: () => void;
  onCreated: () => void;
}) {
  const m = useMessages();
  const { applyFormError } = usePortalErrorFormatter();
  const formId = useId();
  const form = useRef<HTMLFormElement>(null);
  const bearer = useRef<HTMLInputElement>(null);
  const {
    register,
    handleSubmit,
    setError,
    clearErrors,
    formState: { errors, isSubmitting },
  } = useForm<ServerFields>({ defaultValues: { enabled: true }, shouldUnregister: true });
  const [scope, setScope] = useState<'user' | 'tenant'>('user');
  const [transport, setTransport] = useState<'http' | 'stdio'>('http');
  const [confirmed, setConfirmed] = useState(false);
  const shared = scope === 'tenant';
  if (shared && !canWriteTenant && confirmed) setConfirmed(false);

  const createMutation = useChatMutation(
    tenantId,
    [...mcpServersKey(tenantId, userId), 'create'],
    async (fields: ServerFields, options) => {
      if (!form.current || (shared && (!canWriteTenant || !confirmed))) return null;
      // Read credentials only at dispatch, outside form state and mutation variables.
      const secrets = readSecrets(form.current, transport === 'http');
      if (!secrets) {
        setError('root.secrets', { message: m.mcp_invalidKey() });
        return null;
      }
      return mcpClient.createMcpServer(
        {
          name: fields.name.trim(),
          description: fields.description.trim(),
          ownerScope: shared ? McpOwnerScope.TENANT : McpOwnerScope.USER,
          enabled: fields.enabled,
          transportConfig:
            transport === 'http'
              ? {
                  case: 'streamableHttp',
                  value: {
                    url: fields.url.trim(),
                    bearerToken: bearer.current?.value.trim() || undefined,
                    headers: secrets,
                  },
                }
              : {
                  case: 'stdio',
                  value: {
                    workspaceId: fields.workspaceId.trim(),
                    command: fields.command.trim(),
                    args: parseArgLines(fields.args),
                    workingDirectory: fields.workingDirectory.trim(),
                    env: secrets,
                  },
                },
        },
        options,
      );
    },
    {
      onSuccess: (result) => {
        if (!result) return;
        toast.success(m.mcp_toast_created());
        onCreated();
      },
      onError: (err) => {
        const { summary } = applyFormError<keyof ServerFields | 'root.bearer' | 'root.secrets'>(err, {
          fields: [
            'name',
            'description',
            'url',
            'workspaceId',
            'command',
            'args',
            'workingDirectory',
            'root.bearer',
            'root.secrets',
          ],
          aliases: {
            'streamable_http.url': 'url',
            'streamable_http.bearer_token': 'root.bearer',
            'streamable_http.headers': 'root.secrets',
            'stdio.workspace_id': 'workspaceId',
            'stdio.command': 'command',
            'stdio.args': 'args',
            'stdio.working_directory': 'workingDirectory',
            'stdio.env': 'root.secrets',
          },
          setError(field, error, options) {
            setError(field, error, options);
            if (options?.shouldFocus && field === 'root.bearer') bearer.current?.focus();
            if (options?.shouldFocus && field === 'root.secrets')
              form.current?.querySelector<HTMLInputElement>('input[name="key"]')?.focus();
          },
        });
        if (summary) setError('root.server', { message: summary });
      },
    },
  );

  const busy = isSubmitting || createMutation.isPending;
  const blocked = busy || (shared && (!canWriteTenant || !confirmed));

  return (
    <Dialog
      open
      onOpenChange={(open) => {
        if (!open && !busy) onClose();
      }}
      title={m.mcp_add()}
    >
      <form
        ref={form}
        className="flex min-h-0 flex-col"
        autoComplete="off"
        onSubmit={handleSubmit(async (fields) => {
          if (!blocked) await createMutation.submit(fields);
        })}
      >
        <DialogBody className="space-y-4" inert={busy}>
          <FieldStack label={m.mcp_field_name()} htmlFor={`${formId}-name`} error={errors.name?.message} required>
            <Input id={`${formId}-name`} {...register('name')} placeholder="github" required />
          </FieldStack>
          <FieldStack
            label={m.mcp_field_description()}
            htmlFor={`${formId}-description`}
            error={errors.description?.message}
          >
            <Input id={`${formId}-description`} {...register('description')} />
          </FieldStack>
          <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
            <FieldStack label={m.mcp_field_scope()} htmlFor={`${formId}-scope`}>
              <select
                id={`${formId}-scope`}
                className={selectClass}
                value={scope}
                onChange={(e) => {
                  setScope(e.target.value === 'tenant' ? 'tenant' : 'user');
                  setConfirmed(false);
                }}
                disabled={(!canWriteTenant && !shared) || busy}
              >
                <option value="user">{m.mcp_scope_user()}</option>
                {canWriteTenant || shared ? (
                  <option value="tenant" disabled={!canWriteTenant}>
                    {m.mcp_scope_tenant()}
                  </option>
                ) : null}
              </select>
            </FieldStack>
            <FieldStack label={m.mcp_field_transport()} htmlFor={`${formId}-transport`}>
              <select
                id={`${formId}-transport`}
                className={selectClass}
                value={transport}
                disabled={busy}
                onChange={(e) => {
                  setTransport(e.target.value === 'stdio' ? 'stdio' : 'http');
                  clearErrors();
                  setConfirmed(false);
                }}
              >
                <option value="http">{m.mcp_transport_http()}</option>
                <option value="stdio">{m.mcp_transport_stdio()}</option>
              </select>
            </FieldStack>
          </div>

          <p className="text-xs text-ink-3">{m.mcp_secretHint()}</p>
          {transport === 'http' ? (
            <Fragment key="http">
              <FieldStack label={m.mcp_field_url()} htmlFor={`${formId}-url`} error={errors.url?.message} required>
                <Input
                  type="url"
                  id={`${formId}-url`}
                  {...register('url')}
                  placeholder="https://mcp.example.com/mcp"
                  required
                />
              </FieldStack>
              <FieldStack
                label={m.mcp_field_bearer()}
                htmlFor={`${formId}-bearer`}
                error={errors.root?.bearer?.message}
              >
                <Input id={`${formId}-bearer`} type="password" ref={bearer} autoComplete="new-password" />
              </FieldStack>
            </Fragment>
          ) : (
            <Fragment key="stdio">
              <FieldStack
                label={m.mcp_field_workspaceId()}
                htmlFor={`${formId}-workspace`}
                error={errors.workspaceId?.message}
                required
              >
                <Input id={`${formId}-workspace`} {...register('workspaceId')} required />
              </FieldStack>
              <FieldStack
                label={m.mcp_field_command()}
                htmlFor={`${formId}-command`}
                error={errors.command?.message}
                required
              >
                <Input id={`${formId}-command`} {...register('command')} placeholder="npx" required />
              </FieldStack>
              <FieldStack label={m.mcp_field_args()} htmlFor={`${formId}-args`} error={errors.args?.message}>
                <Textarea
                  rows={3}
                  id={`${formId}-args`}
                  {...register('args')}
                  placeholder={'-y\n@modelcontextprotocol/server-memory'}
                />
              </FieldStack>
              <FieldStack label={m.mcp_field_cwd()} htmlFor={`${formId}-cwd`} error={errors.workingDirectory?.message}>
                <Input id={`${formId}-cwd`} {...register('workingDirectory')} placeholder="." />
              </FieldStack>
            </Fragment>
          )}

          <SecretRows
            key={`secrets-${transport}`}
            label={transport === 'http' ? m.mcp_field_headers() : m.mcp_field_envVars()}
            error={errors.root?.secrets?.message}
          />
          <label className="flex items-center gap-2 text-sm text-ink">
            <input type="checkbox" {...register('enabled')} />
            <span>{m.mcp_field_enabled()}</span>
          </label>
          {shared && (
            <>
              <p className="text-sm text-ink-2">{m.mcp_shareDesc()}</p>
              <label className="flex items-center gap-2 text-sm text-ink">
                <input
                  type="checkbox"
                  required
                  checked={confirmed}
                  disabled={busy || !canWriteTenant}
                  onChange={(event) => setConfirmed(event.target.checked)}
                />
                {m.mcp_confirmShare()}
              </label>
            </>
          )}
          {errors.root?.server?.message && (
            <p role="alert" className="text-sm text-danger">
              {errors.root.server.message}
            </p>
          )}
        </DialogBody>
        <DialogFooter>
          <Button type="button" variant="secondary" disabled={busy} onClick={onClose}>
            {m.common_cancel()}
          </Button>
          <Button type="submit" disabled={blocked}>
            {m.common_save()}
          </Button>
        </DialogFooter>
      </form>
    </Dialog>
  );
}

function McpToolsDialog({ server, onClose }: { server: McpServer; onClose: () => void }) {
  const m = useMessages();
  const detail = useMcpServerDetail(server.id);
  const tools = detail.data?.tools ?? [];

  return (
    <Dialog
      open
      onOpenChange={(open) => {
        if (!open) onClose();
      }}
      title={m.mcp_toolsDialogTitle({ name: server.name })}
    >
      <DialogBody className="space-y-3">
        <p className="text-xs text-ink-3">{m.mcp_cliUsageHint({ name: server.name })}</p>
        {queryError(detail, true)}
        {detail.isPending ? (
          <div className="space-y-2">
            <Skeleton className="h-10 w-full" />
            <Skeleton className="h-10 w-full" />
          </div>
        ) : !detail.data ? null : tools.length === 0 ? (
          <p className="text-sm text-ink-3">{m.mcp_toolsEmpty()}</p>
        ) : (
          <div className="max-h-96 divide-y divide-card-border overflow-y-auto rounded-lg border border-card-border">
            {tools.map((tool) => (
              <div key={tool.name} className="space-y-1 p-3">
                <div className="font-mono text-sm font-medium text-ink">{tool.name}</div>
                {tool.description ? <p className="text-xs text-ink-3">{tool.description}</p> : null}
              </div>
            ))}
          </div>
        )}
      </DialogBody>
      <DialogFooter>
        <Button type="button" variant="secondary" onClick={onClose}>
          {m.common_close()}
        </Button>
      </DialogFooter>
    </Dialog>
  );
}
