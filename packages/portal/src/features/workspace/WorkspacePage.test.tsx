import { create, toBinary, toJson, type MessageInitShape } from '@bufbuild/protobuf';
import { base64Encode } from '@bufbuild/protobuf/wire';
import {
  ConnectTokenStatus,
  CreateConnectTokenResponseSchema,
  EnvironmentAvailability,
  ErrorDetailSchema,
  ExecutionExitKind,
  ExecutionPhase,
  ExecutionTerminationReason,
  GetConnectStatusResponseSchema,
  GetCurrentTenantResponseSchema,
  GetExecutionResponseSchema,
  GetProcessResponseSchema,
  GetSiteMetaResponseSchema,
  GetWorkspaceCredentialResponseSchema,
  GetWorkspaceResponseSchema,
  KillProcessResponseSchema,
  ListExecutionsResponseSchema,
  ListMyTenantsResponseSchema,
  ListWorkspacesResponseSchema,
  MemohApiError,
  OperationOutcome,
  ProcessOutcomeKind,
  ReadOutputResponseSchema,
  RenameWorkspaceResponseSchema,
  RevokeWorkspaceCredentialResponseSchema,
  SendInputResponseSchema,
  SpawnProcessResponseSchema,
  WorkspaceLifecycle,
  WorkspaceOwnerScope,
  DeleteWorkspaceResponseSchema,
  DisableWorkspaceResponseSchema,
  EnableWorkspaceResponseSchema,
  type GetCurrentTenantResponse,
} from '@memoh/api-sdk';
import type { QueryClient } from '@tanstack/react-query';
import { act, cleanup, fireEvent, screen, waitFor } from '@testing-library/react';
import { StrictMode } from 'react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { WorkspacesSection } from '#app/RoutePrimitives';
import { createPortalQueryClient } from '#app/queryClient';
import { siteClient, tenantClient } from '#shared/api/clients';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { renderWithPortalProviders } from '#shared/api/testProviders';
import { TENANT_ID_HEADER } from '#shared/api/transport';
import { getMessages, setActiveLocale } from '#shared/i18n';
import { getActiveTenantId, setActiveTenantId } from '#shared/session/tenantStore';
import { WorkspacePage } from './WorkspacePage';
import {
  isTenantTypeId,
  normalizeServerOrigin,
  validateOptionalWorkdir,
  validateOptionalWorkspaceName,
  validateWorkspaceName,
} from './helpers';
import {
  EMPTY_BACKOFF_MS,
  ERROR_BACKOFF_MS,
  READ_CHUNK_BYTES,
  executionClient,
  machineCredentialClient,
  pairingClient,
  parseEnvText,
  processClient,
  workspaceClient,
} from './pty';

const identity = { tenantId: 'team-a', userId: 'user-a' };
const executionKey = { workspaceId: 'ws-a', executionId: 'exec_01h455vb4pex5vsknk084sn02q' };
const proc = { ...executionKey, canInput: true };
const readOnlyProc = { ...executionKey, canInput: false };
const tenant = { id: identity.tenantId, status: 'ACTIVE' };
const otherExecutionId = 'exec_01h455vb4pex5vsknk084sn02r';
const environment = {
  availability: EnvironmentAvailability.ONLINE,
  process: true,
  processInspection: true,
  pty: true,
};
const machine = {
  id: proc.workspaceId,
  name: 'Local machine',
  lifecycle: WorkspaceLifecycle.REGISTERED,
  environment,
};
const m = getMessages('en-US');
const encode = (text: string) => new TextEncoder().encode(text);
const click = (name: string) => fireEvent.click(screen.getByRole('button', { name }));

function enterScript(value = 'echo hello') {
  fireEvent.change(screen.getByRole('textbox', { name: m.workspace_script() }), { target: { value } });
}

function enterExecutionId(value = proc.executionId) {
  fireEvent.change(screen.getByRole('textbox', { name: m.workspace_execution_id() }), { target: { value } });
}

function readSlice(data: string, byteOffset: bigint, eof = false) {
  const bytes = encode(data);
  return create(ReadOutputResponseSchema, {
    data: bytes,
    byteOffset,
    nextByteOffset: byteOffset + BigInt(bytes.length),
    eof,
  });
}

function expectNoAttachment() {
  expect(processClient.getProcess).not.toHaveBeenCalled();
  expect(processClient.readOutput).not.toHaveBeenCalled();
}

function expectNoControls() {
  for (const name of [m.workspace_resume(), m.workspace_view_output(), m.workspace_stop()]) {
    expect(screen.queryByRole('button', { name })).toBeNull();
  }
}

async function expectDeniedThenOffline(client: QueryClient, denial: string, checkHidden: () => void) {
  await act(() => client.invalidateQueries());
  await screen.findByText(denial);
  checkHidden();
  await act(() => client.invalidateQueries());
  await screen.findByText(m.error_kind_network());
  checkHidden();
}

const statusByKind = {
  permission_denied: 403,
  not_found: 404,
  conflict: 409,
  failed_precondition: 409,
  unauthenticated: 401,
  resource_exhausted: 429,
};

function apiError(code: string, kind: keyof typeof statusByKind) {
  return new MemohApiError({
    kind,
    code,
    status: statusByKind[kind],
    message: 'private detail',
    requestId: null,
    traceId: null,
    fieldViolations: [],
    retryable: false,
    retryAfterMs: null,
    metadata: {},
    cause: undefined,
  });
}

function mockSpawnFetch() {
  vi.mocked(processClient.spawnProcess).mockReset();
  return vi.spyOn(globalThis, 'fetch');
}

function rpcError(code: string, kind: 'failed_precondition' | 'unauthenticated' = 'failed_precondition') {
  const detail = create(ErrorDetailSchema, { code, kind, httpStatus: statusByKind[kind] });
  return Response.json(
    {
      code: kind,
      message: 'private detail',
      details: [{ type: ErrorDetailSchema.typeName, value: base64Encode(toBinary(ErrorDetailSchema, detail)) }],
    },
    { status: kind === 'unauthenticated' ? 401 : 400 },
  );
}

function mockWorkspaceSession(current: GetCurrentTenantResponse) {
  vi.spyOn(siteClient, 'getSiteMeta').mockResolvedValue(
    create(GetSiteMetaResponseSchema, { capabilities: { features: ['workspace'] } }),
  );
  vi.spyOn(tenantClient, 'listMyTenants').mockResolvedValue(
    create(ListMyTenantsResponseSchema, { items: [{ tenant, member: { ...identity, role: 'MEMBER' } }] }),
  );
  vi.spyOn(tenantClient, 'getCurrentTenant').mockResolvedValue(current);
}

function workspaceRoute() {
  return <WorkspacesSection />;
}

async function selectMachine(ui = <WorkspacePage {...identity} />, queryClient?: QueryClient) {
  const page = renderWithPortalProviders(<StrictMode>{ui}</StrictMode>, queryClient);
  fireEvent.click(await screen.findByRole('button', { name: m.workspace_select() }));
  await screen.findByRole('button', { name: m.workspace_start() });
  return page;
}

function stubHttpsOrigin(origin = 'https://memoh.example.com') {
  const original = window.location;
  vi.stubGlobal('location', {
    origin,
    search: original.search,
    href: `${origin}${original.pathname}${original.search}`,
    pathname: original.pathname,
    hash: original.hash,
  });
}

describe('Workspace terminal', () => {
  beforeEach(() => {
    setActiveLocale('en-US');
    setActiveTenantId(identity.tenantId, { userId: identity.userId });
    vi.spyOn(workspaceClient, 'listWorkspaces').mockResolvedValue(
      create(ListWorkspacesResponseSchema, {
        items: [
          machine,
          { ...machine, id: 'off', environment: { availability: EnvironmentAvailability.OFFLINE } },
          { ...machine, id: 'unsupported', environment: { ...environment, pty: false } },
          { ...machine, id: 'disabled', lifecycle: WorkspaceLifecycle.DISABLED },
        ],
      }),
    );
    vi.spyOn(processClient, 'spawnProcess').mockResolvedValue(
      create(SpawnProcessResponseSchema, { process: proc, outcome: OperationOutcome.OK }),
    );
    vi.spyOn(processClient, 'getProcess').mockResolvedValue(create(GetProcessResponseSchema, { process: proc }));
    vi.spyOn(processClient, 'readOutput').mockImplementation(
      () => new Promise<ReturnType<typeof readSlice>>(() => undefined),
    );
    vi.spyOn(processClient, 'sendInput').mockResolvedValue(
      create(SendInputResponseSchema, { outcome: OperationOutcome.OK }),
    );
    vi.spyOn(processClient, 'killProcess').mockResolvedValue(create(KillProcessResponseSchema, { process: proc }));
  });

  afterEach(async () => {
    await act(async () => cleanup());
    setActiveTenantId(null);
    vi.useRealTimers();
    vi.restoreAllMocks();
  });

  it('parses KEY=VALUE env text strictly and preserves values containing =', () => {
    expect(parseEnvText('')).toEqual({ invalid: false });
    expect(parseEnvText('  \nFOO=bar=baz\nEMPTY=\n')).toEqual({
      invalid: false,
      env: { FOO: 'bar=baz', EMPTY: '' },
    });
    for (const bad of ['NO_EQUALS', '=noname', 'BAD KEY=val', 'DUP=1\nDUP=2', 'NUL=a\0b']) {
      expect(parseEnvText(bad)).toEqual({ invalid: true });
    }
  });

  it('does not require ptyViewers capability to open a terminal', async () => {
    vi.mocked(workspaceClient.listWorkspaces).mockResolvedValue(
      create(ListWorkspacesResponseSchema, {
        items: [{ ...machine, environment: { ...environment, ptyViewers: false } }],
      }),
    );
    await selectMachine();
    expect(screen.getByRole('textbox', { name: m.workspace_script() })).toBeTruthy();
  });

  describe('workspace list refresh', () => {
    type Listing = MessageInitShape<typeof ListWorkspacesResponseSchema>;

    function delayListing(result: Listing | Error) {
      let release!: () => void;
      const pending = new Promise<void>((resolve) => {
        release = resolve;
      });
      vi.mocked(workspaceClient.listWorkspaces).mockImplementationOnce(async () => {
        await pending;
        if (result instanceof Error) throw result;
        return create(ListWorkspacesResponseSchema, result);
      });
      return release;
    }

    it('blocks cached selection from the refresh click until the new page arrives', async () => {
      renderWithPortalProviders(<WorkspacePage {...identity} />);
      const select = await screen.findByRole('button', { name: m.workspace_select() });
      const release = delayListing({ items: [] });
      click(m.common_refresh());
      fireEvent.click(select);
      await waitFor(() => expect(select.hasAttribute('disabled')).toBe(true));
      fireEvent.click(select);
      expect(screen.getByText(machine.id)).toBeTruthy();
      expect(screen.queryByRole('button', { name: m.workspace_start() })).toBeNull();
      await act(async () => release());
      await screen.findByText(m.workspace_empty());
      expect(screen.queryByRole('button', { name: m.workspace_select() })).toBeNull();
      expect(workspaceClient.listWorkspaces).toHaveBeenCalledTimes(2);
      expect(processClient.spawnProcess).not.toHaveBeenCalled();
      expectNoAttachment();
    });

    it('does not show the cached workspace on return while its access is being checked', async () => {
      const { queryClient } = await selectMachine(undefined, createPortalQueryClient());
      const release = delayListing({ items: [] });
      const before = vi.mocked(workspaceClient.listWorkspaces).mock.calls.length;
      click(m.common_back());
      await waitFor(() => expect(workspaceClient.listWorkspaces).toHaveBeenCalledTimes(before + 1));
      expect(screen.queryByText(machine.id)).toBeNull();
      expect(screen.queryByText(machine.name)).toBeNull();
      expect(screen.queryByRole('button', { name: m.workspace_history() })).toBeNull();
      await act(async () => release());
      await screen.findByText(m.workspace_empty());
      expect(processClient.spawnProcess).not.toHaveBeenCalled();
      queryClient.clear();
    });

    it('discards a denied listing even if the next background refresh is offline', async () => {
      const { queryClient } = renderWithPortalProviders(<WorkspacePage {...identity} />);
      await screen.findByText(machine.id);
      vi.mocked(workspaceClient.listWorkspaces)
        .mockRejectedValueOnce(apiError('rpc.permission_denied', 'permission_denied'))
        .mockRejectedValueOnce(new TypeError('network lost'));
      await expectDeniedThenOffline(queryClient, m.error_kind_permission_denied(), () => {
        expect(screen.queryByText(machine.id)).toBeNull();
        expect(screen.queryAllByText(machine.name)).toHaveLength(0);
        expect(screen.queryByRole('button', { name: m.workspace_history() })).toBeNull();
        expect(screen.queryByRole('button', { name: m.workspace_select() })).toBeNull();
      });
      click(m.common_retry());
      await screen.findByText(machine.id);
      expect(workspaceClient.listWorkspaces).toHaveBeenCalledTimes(4);
    });

    async function startWithLateListing(result: Listing | Error) {
      const { queryClient } = renderWithPortalProviders(<WorkspacePage {...identity} />);
      const select = await screen.findByRole('button', { name: m.workspace_select() });
      const release = delayListing(result);
      let refresh!: Promise<void>;
      act(() => {
        fireEvent.click(select);
        refresh = queryClient.invalidateQueries();
      });
      expect(workspaceClient.listWorkspaces).toHaveBeenCalledTimes(2);
      enterScript('ls');
      click(m.workspace_start());
      await screen.findByText(m.workspace_running());
      await act(async () => {
        release();
        await refresh;
      });
    }

    it.each([
      { reason: 'offline', items: [{ ...machine, environment: { availability: EnvironmentAvailability.OFFLINE } }] },
      { reason: 'on another page', items: [{ ...machine, id: 'ws-b' }] },
    ])('keeps the active terminal when a late listing shows the target $reason', async ({ items }) => {
      await startWithLateListing({ items, nextPageToken: 'next' });
      expect(screen.getByText(proc.executionId)).toBeTruthy();
      expect(screen.getByRole('textbox', { name: m.workspace_input() })).toBeTruthy();
      expect(workspaceClient.listWorkspaces).toHaveBeenCalledTimes(2);
      expect(processClient.spawnProcess).toHaveBeenCalledTimes(1);
    });

    it('closes the terminal on a late denial and retries only the list', async () => {
      await startWithLateListing(apiError('rpc.permission_denied', 'permission_denied'));
      await screen.findByText(m.error_kind_permission_denied());
      expect(screen.queryByText(proc.executionId)).toBeNull();
      expect(screen.queryByRole('log')).toBeNull();
      click(m.common_retry());
      await screen.findByRole('button', { name: m.workspace_select() });
      expect(workspaceClient.listWorkspaces).toHaveBeenCalledTimes(3);
      expect(processClient.spawnProcess).toHaveBeenCalledTimes(1);
    });

    it('closes the terminal when a late listing reports a disabled registration', async () => {
      await startWithLateListing({ items: [{ ...machine, lifecycle: WorkspaceLifecycle.DISABLED }] });
      await screen.findByText(m.workspace_invalid());
      expect(screen.queryByText(proc.executionId)).toBeNull();
      expect(screen.queryByRole('log')).toBeNull();
      expect(screen.queryByRole('button', { name: m.workspace_reconnect() })).toBeNull();
      expect(processClient.spawnProcess).toHaveBeenCalledTimes(1);
    });
  });

  describe('workspace route access', () => {
    const current = create(GetCurrentTenantResponseSchema, {
      tenant,
      myRole: 'MEMBER',
      permissions: ['workspace:use'],
    });
    const accessQuery = { queryKey: portalQueryKeys.currentTenant(identity.tenantId), exact: true };
    const warning = m.error_refreshFailedPrefix({ message: m.error_kind_network() });

    beforeEach(() => {
      mockWorkspaceSession(current);
    });

    it('keeps the terminal across a failed tenant refresh and requires a manual reconnect after recovery', async () => {
      const { queryClient } = await selectMachine(workspaceRoute());
      vi.mocked(processClient.readOutput)
        .mockResolvedValueOnce(readSlice('first line\n', 0n))
        .mockImplementation(() => new Promise<ReturnType<typeof readSlice>>(() => undefined));
      enterScript('echo first line');
      click(m.workspace_start());
      await screen.findByText(m.workspace_running());
      await waitFor(() => expect(screen.getByRole('log').textContent).toBe('first line\n'));

      vi.mocked(tenantClient.getCurrentTenant).mockRejectedValueOnce(new TypeError('network lost'));
      await act(() => queryClient.refetchQueries(accessQuery));
      await screen.findByText(warning);
      expect(screen.getByText(m.workspace_paused())).toBeTruthy();
      expect(screen.getByRole('button', { name: m.workspace_reconnect() }).hasAttribute('disabled')).toBe(true);
      expect(screen.queryByRole('textbox', { name: m.workspace_input() })).toBeNull();

      await act(() => queryClient.refetchQueries(accessQuery));
      await waitFor(() => expect(screen.queryByText(warning)).toBeNull());
      expect(processClient.getProcess).not.toHaveBeenCalled();

      vi.mocked(processClient.readOutput)
        .mockResolvedValueOnce(readSlice('second line\n', 11n))
        .mockImplementation(() => new Promise<ReturnType<typeof readSlice>>(() => undefined));
      click(m.workspace_reconnect());
      await waitFor(() => expect(screen.getByRole('log').textContent).toBe('first line\nsecond line\n'));
      expect(processClient.getProcess).toHaveBeenCalledWith(executionKey, expect.anything());
      expect(processClient.readOutput).toHaveBeenCalledWith(
        { ...executionKey, byteOffset: 11n, maxBytes: READ_CHUNK_BYTES },
        expect.anything(),
      );
      expect(processClient.spawnProcess).toHaveBeenCalledTimes(1);
    });

    it('blocks the initial query and does not keep a cached list selectable on refresh failure', async () => {
      vi.mocked(tenantClient.getCurrentTenant).mockRejectedValueOnce(new TypeError('network lost'));
      const { queryClient } = renderWithPortalProviders(workspaceRoute());
      await screen.findByText(m.error_kind_network());
      expect(workspaceClient.listWorkspaces).not.toHaveBeenCalled();
      click(m.common_retry());
      await screen.findByText(machine.id);
      vi.mocked(tenantClient.getCurrentTenant).mockRejectedValueOnce(new TypeError('network lost'));
      await act(() => queryClient.refetchQueries(accessQuery));
      await screen.findByText(m.error_kind_network());
      expect(screen.queryByText(machine.id)).toBeNull();
      expect(screen.queryAllByText(machine.name)).toHaveLength(0);
      expect(screen.queryByRole('button', { name: m.workspace_select() })).toBeNull();
      expect(processClient.spawnProcess).not.toHaveBeenCalled();
    });

    it('discards a cached workspace page when its cursor expires before a network error', async () => {
      const shared = { ...machine, id: 'ws-b', name: 'Shared machine' };
      vi.mocked(workspaceClient.listWorkspaces)
        .mockResolvedValueOnce(create(ListWorkspacesResponseSchema, { items: [shared], nextPageToken: 'team' }))
        .mockResolvedValueOnce(create(ListWorkspacesResponseSchema, { items: [machine], prevPageToken: 'prev' }))
        .mockRejectedValueOnce(apiError('pagination.invalid_page_token', 'failed_precondition'))
        .mockRejectedValueOnce(new TypeError('network lost'))
        .mockResolvedValue(
          create(ListWorkspacesResponseSchema, { items: [{ ...shared, lifecycle: WorkspaceLifecycle.DISABLED }] }),
        );
      const { queryClient } = renderWithPortalProviders(workspaceRoute());
      fireEvent.click(await screen.findByRole('button', { name: m.common_next() }));
      await screen.findByText(machine.id);
      expect(screen.getByRole('button', { name: m.workspace_select() })).toBeTruthy();
      await expectDeniedThenOffline(queryClient, m.error_code_pagination_invalid_page_token(), () => {
        expect(screen.queryByText(machine.name)).toBeNull();
        expect(screen.queryByText(machine.id)).toBeNull();
        expect(screen.queryByRole('button', { name: m.workspace_history() })).toBeNull();
        expect(screen.queryByRole('button', { name: m.workspace_select() })).toBeNull();
        expect(screen.getByRole('button', { name: m.error_backToFirstPage() })).toBeTruthy();
      });
      click(m.error_backToFirstPage());
      await screen.findByText(shared.id);
      expect(workspaceClient.listWorkspaces).toHaveBeenLastCalledWith(
        { pageToken: '', pageSize: 20 },
        expect.objectContaining({ headers: { [TENANT_ID_HEADER]: identity.tenantId } }),
      );
      expect(screen.queryByRole('button', { name: m.workspace_select() })).toBeNull();
    });

    it('locks script, dir, env, name, start, resume and back when the refresh fails before launch', async () => {
      const { queryClient } = await selectMachine(workspaceRoute());
      vi.mocked(tenantClient.getCurrentTenant).mockRejectedValueOnce(new TypeError('network lost'));
      await act(() => queryClient.refetchQueries(accessQuery));
      await screen.findByText(warning);
      for (const name of [
        m.workspace_script(),
        m.workspace_dir(),
        m.workspace_env(),
        m.workspace_display_name(),
        m.workspace_execution_id(),
      ]) {
        expect(screen.getByRole('textbox', { name }).hasAttribute('disabled')).toBe(true);
      }
      for (const name of [m.workspace_start(), m.workspace_resume(), m.common_back()]) {
        expect(screen.getByRole('button', { name }).hasAttribute('disabled')).toBe(true);
        click(name);
      }
      expect(processClient.spawnProcess).not.toHaveBeenCalled();
      expectNoAttachment();
    });

    it.each([
      'denied',
      'missing workspace scope',
      'membership removed',
      'user suspended',
      'suspended',
      'user changed',
      'tenant changed',
    ])('destroys the active terminal when access is lost: %s', async (reason) => {
      const { queryClient } = await selectMachine(workspaceRoute());
      enterScript('ls');
      click(m.workspace_start());
      await screen.findByText(m.workspace_running());
      if (reason === 'denied') {
        vi.mocked(tenantClient.getCurrentTenant).mockRejectedValueOnce(
          apiError('rpc.permission_denied', 'permission_denied'),
        );
        await act(() => queryClient.refetchQueries(accessQuery));
        await screen.findByText(m.error_kind_permission_denied());
      } else {
        vi.mocked(tenantClient.getCurrentTenant).mockRejectedValueOnce(new TypeError('network lost'));
        await act(() => queryClient.refetchQueries(accessQuery));
        await screen.findByText(warning);
        if (reason === 'membership removed' || reason === 'user suspended') {
          const member = { ...identity, role: 'MEMBER', userStatus: 'SUSPENDED' };
          vi.mocked(tenantClient.listMyTenants).mockResolvedValue(
            create(ListMyTenantsResponseSchema, { items: reason === 'membership removed' ? [] : [{ tenant, member }] }),
          );
          await act(() => queryClient.refetchQueries({ queryKey: portalQueryKeys.myTenants }));
          await screen.findByText(m.settings_accessDeniedTitle());
        } else if (reason === 'user changed' || reason === 'tenant changed') {
          act(() =>
            setActiveTenantId(reason === 'tenant changed' ? 'team-b' : identity.tenantId, {
              userId: reason === 'user changed' ? 'user-b' : identity.userId,
            }),
          );
          await screen.findByText(m.settings_accessDeniedTitle());
        } else {
          vi.mocked(tenantClient.getCurrentTenant).mockResolvedValue(
            create(GetCurrentTenantResponseSchema, {
              tenant: { ...tenant, suspended: reason === 'suspended' },
              permissions: reason === 'missing workspace scope' ? [] : current.permissions,
            }),
          );
          click(m.common_retry());
          await screen.findByText(m.settings_accessDeniedTitle());
        }
      }
      expect(screen.queryByText(proc.executionId)).toBeNull();
      expect(screen.queryByRole('log')).toBeNull();
      expect(screen.queryByRole('button', { name: m.workspace_reconnect() })).toBeNull();
      expect(processClient.spawnProcess).toHaveBeenCalledTimes(1);
    });
  });

  describe('execution history', () => {
    const row = { ...executionKey, displayName: 'Nightly check', phase: ExecutionPhase.RUNNING };
    const result = { ...row, phase: ExecutionPhase.FINISHED, exitKind: ExecutionExitKind.EXIT, exitCode: 0 };
    const membership = create(GetCurrentTenantResponseSchema, {
      tenant,
      myRole: 'MEMBER',
      permissions: ['workspace:use'],
    });
    const expectedCall = expect.objectContaining({ headers: { [TENANT_ID_HEADER]: identity.tenantId } });

    beforeEach(() => {
      vi.mocked(workspaceClient.listWorkspaces).mockResolvedValue(
        create(ListWorkspacesResponseSchema, { items: [machine] }),
      );
      vi.spyOn(executionClient, 'listExecutions').mockResolvedValue(
        create(ListExecutionsResponseSchema, { items: [row] }),
      );
      vi.spyOn(executionClient, 'getExecution').mockResolvedValue(
        create(GetExecutionResponseSchema, { execution: row }),
      );
    });

    async function openHistory(ui = <WorkspacePage {...identity} />) {
      const page = renderWithPortalProviders(ui);
      fireEvent.click(await screen.findByRole('button', { name: m.workspace_history() }));
      await screen.findByText(row.displayName);
      return page;
    }

    async function openDetail(ui = <WorkspacePage {...identity} />) {
      const page = await openHistory(ui);
      click(m.workspace_details());
      await screen.findByText(row.executionId);
      return page;
    }

    async function requestStop() {
      const page = await openDetail();
      click(m.workspace_stop());
      fireEvent.click(await screen.findByRole('button', { name: m.workspace_confirm_stop() }));
      return page;
    }

    it('renders recent execution summaries without legacy mode or kill badges', async () => {
      await openHistory();
      expect(screen.getByText(row.executionId)).toBeTruthy();
      expect(screen.getByText(m.workspace_started())).toBeTruthy();
      expect(screen.queryByText(m.workspace_stop_requested())).toBeNull();
      expect(screen.queryByText('·', { exact: false })).toBeNull();
      expectNoAttachment();
    });

    it('resets an invalid cursor and keeps rows only for a transient refresh failure', async () => {
      const { queryClient } = await openHistory();
      vi.mocked(executionClient.listExecutions).mockRejectedValueOnce(new TypeError('network lost'));
      await act(() => queryClient.invalidateQueries());
      await screen.findByText(m.error_refreshFailedPrefix({ message: m.error_kind_network() }));
      expect(screen.getByText(row.displayName)).toBeTruthy();
      expect(screen.getByRole('button', { name: m.workspace_details() }).hasAttribute('disabled')).toBe(true);
      vi.mocked(executionClient.listExecutions).mockRejectedValueOnce(
        apiError('pagination.invalid_page_token', 'failed_precondition'),
      );
      await act(() => queryClient.invalidateQueries());
      await screen.findByText(m.error_code_pagination_invalid_page_token());
      expect(screen.queryByText(row.displayName)).toBeNull();
    });

    it('discards a cached execution page when its cursor expires before a network error', async () => {
      const page1 = { items: [row], nextPageToken: 'next' };
      const page2 = {
        items: [{ ...row, executionId: otherExecutionId, displayName: 'Page two' }],
        prevPageToken: 'prev',
      };
      vi.mocked(executionClient.listExecutions)
        .mockResolvedValueOnce(create(ListExecutionsResponseSchema, page1))
        .mockResolvedValueOnce(create(ListExecutionsResponseSchema, page2))
        .mockRejectedValueOnce(apiError('pagination.invalid_page_token', 'failed_precondition'))
        .mockRejectedValueOnce(new TypeError('network lost'))
        .mockResolvedValue(create(ListExecutionsResponseSchema, { items: [row] }));
      const { queryClient } = await openHistory();
      fireEvent.click(screen.getByRole('button', { name: m.common_next() }));
      await screen.findByText('Page two');
      await expectDeniedThenOffline(queryClient, m.error_code_pagination_invalid_page_token(), () => {
        expect(screen.queryByText('Page two')).toBeNull();
        expect(screen.getByRole('button', { name: m.error_backToFirstPage() })).toBeTruthy();
      });
      click(m.error_backToFirstPage());
      await screen.findByText(row.displayName);
      expect(executionClient.listExecutions).toHaveBeenLastCalledWith(
        { workspaceId: machine.id, pageSize: 20, pageToken: '' },
        expectedCall,
      );
    });

    it('discards a late detail after changing teams', async () => {
      let finish!: () => void;
      vi.mocked(executionClient.getExecution).mockReturnValueOnce(
        new Promise((resolve) => {
          finish = () => resolve(create(GetExecutionResponseSchema, { execution: row }));
        }),
      );
      await openHistory();
      click(m.workspace_details());
      await waitFor(() => expect(executionClient.getExecution).toHaveBeenCalledTimes(1));
      act(() => setActiveTenantId('team-b', { userId: identity.userId }));
      await act(async () => finish());
      expect(screen.queryByText(row.displayName)).toBeNull();
      expect(screen.queryByText(row.executionId)).toBeNull();
    });

    it('sends a stop request once and refreshes the summary without claiming an exit', async () => {
      const pendingExec = { ...row, phase: ExecutionPhase.START_UNCONFIRMED };
      vi.mocked(executionClient.getExecution)
        .mockResolvedValueOnce(create(GetExecutionResponseSchema, { execution: pendingExec }))
        .mockResolvedValue(create(GetExecutionResponseSchema, { execution: pendingExec }));
      await openDetail();
      await screen.findByText(m.workspace_unconfirmed());
      click(m.workspace_stop());
      const dialog = await screen.findByRole('alertdialog');
      expect(dialog.textContent).toContain(executionKey.executionId);
      click(m.common_cancel());
      await waitFor(() => expect(screen.queryByRole('alertdialog')).toBeNull());
      expect(processClient.killProcess).not.toHaveBeenCalled();

      click(m.workspace_stop());
      const confirm = await screen.findByRole('button', { name: m.workspace_confirm_stop() });
      fireEvent.click(confirm);
      fireEvent.click(confirm);
      await waitFor(() => expect(executionClient.getExecution).toHaveBeenCalledTimes(2));
      expect(screen.getByText(m.workspace_unconfirmed())).toBeTruthy();
      expect(screen.queryByText(m.workspace_stopped())).toBeNull();
      expect(screen.queryByRole('button', { name: m.workspace_stop() })).toBeNull();
      expect(processClient.killProcess).toHaveBeenCalledTimes(1);
      expect(processClient.killProcess).toHaveBeenCalledWith(executionKey, expectedCall);
      expectNoAttachment();
    });

    it('never replays a stop after a lost reply, shows no prompt, and does not fake exit', async () => {
      vi.mocked(processClient.killProcess).mockRejectedValue(new TypeError('private detail'));
      const { container } = await requestStop();
      await waitFor(() => expect(processClient.killProcess).toHaveBeenCalledTimes(1));
      expect(screen.queryByRole('alert')).toBeNull();
      expect(screen.queryByText(m.workspace_check_stop())).toBeNull();
      expect(screen.queryByText(m.workspace_stopped())).toBeNull();
      expect(screen.getByText(m.workspace_started())).toBeTruthy();
      expect(container.textContent).not.toContain('private detail');
      expect(screen.queryByRole('button', { name: m.workspace_stop() })).toBeNull();
      fireEvent(window, new Event('online'));
      click(m.common_refresh());
      await waitFor(() => expect(executionClient.getExecution).toHaveBeenCalledTimes(2));
      expect(processClient.killProcess).toHaveBeenCalledTimes(1);
    });

    it('clears protected summary and retries only summary after a denied stop', async () => {
      vi.mocked(processClient.killProcess).mockRejectedValue(apiError('workspace.access_revoked', 'permission_denied'));
      await requestStop();
      await screen.findByText(m.error_kind_permission_denied());
      expect(screen.queryByText(row.displayName)).toBeNull();
      expect(screen.queryByText(executionKey.executionId)).toBeNull();
      expect(screen.queryByText(machine.name, { exact: false })).toBeNull();
      vi.mocked(executionClient.getExecution).mockResolvedValue(
        create(GetExecutionResponseSchema, { execution: { ...result, accessRevoked: true } }),
      );
      click(m.common_retry());
      await screen.findByText(m.workspace_revoked());
      expect(screen.getByText(m.workspace_exit({ code: '0' }))).toBeTruthy();
      expectNoControls();
      expect(processClient.killProcess).toHaveBeenCalledTimes(1);
      expectNoAttachment();
    });

    it('clears summary when a stop reply reports revoked access', async () => {
      vi.mocked(processClient.killProcess).mockResolvedValueOnce(
        create(KillProcessResponseSchema, { process: { ...proc, accessRevokedAt: { seconds: 1n } } }),
      );
      await requestStop();
      await waitFor(() => expect(screen.queryByText(row.displayName)).toBeNull());
      expect(screen.queryByText(executionKey.executionId)).toBeNull();
      expect(processClient.killProcess).toHaveBeenCalledTimes(1);
    });

    it('ignores a late stop receipt after switching teams', async () => {
      let finish!: () => void;
      vi.mocked(processClient.killProcess).mockReturnValueOnce(
        new Promise((resolve) => {
          finish = () => resolve(create(KillProcessResponseSchema, { process: proc }));
        }),
      );
      await requestStop();
      await waitFor(() => expect(processClient.killProcess).toHaveBeenCalledTimes(1));
      act(() => setActiveTenantId('team-b', { userId: identity.userId }));
      expect(vi.mocked(processClient.killProcess).mock.calls[0][1]?.signal?.aborted).toBe(true);
      await act(async () => finish());
      expect(screen.queryByText(row.displayName)).toBeNull();
      expect(executionClient.getExecution).toHaveBeenCalledTimes(1);
      expect(processClient.killProcess).toHaveBeenCalledTimes(1);
    });

    it('closes an outstanding confirmation and clears private content when the detail is denied', async () => {
      const { queryClient } = await openDetail();
      click(m.workspace_stop());
      const confirm = await screen.findByRole('button', { name: m.workspace_confirm_stop() });
      vi.mocked(executionClient.getExecution).mockRejectedValue(apiError('workspace.not_found', 'not_found'));
      await act(() => queryClient.invalidateQueries());
      await screen.findByRole('alert');
      expect(screen.queryByText(row.displayName)).toBeNull();
      expect(screen.queryByRole('alertdialog')).toBeNull();
      fireEvent.click(confirm);
      expect(processClient.killProcess).not.toHaveBeenCalled();
    });

    it.each([
      { execution: { ...row, accessRevoked: true }, label: m.workspace_revoked() },
      { execution: { ...row, phase: ExecutionPhase.OUTCOME_UNKNOWN }, label: m.workspace_outcome_unknown() },
      {
        execution: {
          ...result,
          exitKind: ExecutionExitKind.NOT_STARTED,
          exitCode: undefined,
          terminationReason: ExecutionTerminationReason.START_FAILED,
        },
        label: m.workspace_launch_failed(),
      },
    ])('offers no process actions for $label', async ({ execution, label }) => {
      vi.mocked(executionClient.getExecution).mockResolvedValue(create(GetExecutionResponseSchema, { execution }));
      await openDetail();
      expect(await screen.findByText(label)).toBeTruthy();
      expectNoControls();
      expectNoAttachment();
    });

    it('opens a running execution only on demand and hides input when canInput is false', async () => {
      mockWorkspaceSession(membership);
      vi.mocked(processClient.getProcess).mockResolvedValueOnce(
        create(GetProcessResponseSchema, { process: readOnlyProc }),
      );
      vi.mocked(processClient.readOutput).mockResolvedValueOnce(readSlice('hello', 0n));
      await openDetail();
      expectNoAttachment();
      click(m.workspace_resume());
      await waitFor(() => expect(screen.getByRole('log').textContent).toBe('hello'));
      expect(screen.queryByRole('textbox', { name: m.workspace_input() })).toBeNull();
      expect(processClient.getProcess).toHaveBeenCalledWith(executionKey, expectedCall);
      expect(processClient.spawnProcess).not.toHaveBeenCalled();
    });

    it('keeps a confirmed summary across missing output but clears it on revocation', async () => {
      vi.mocked(executionClient.getExecution).mockResolvedValue(
        create(GetExecutionResponseSchema, { execution: result }),
      );
      await openDetail();
      await screen.findByText(m.workspace_exit({ code: '0' }));
      expectNoAttachment();
      expect(screen.queryByRole('button', { name: m.workspace_resume() })).toBeNull();
      expect(screen.queryByRole('button', { name: m.workspace_stop() })).toBeNull();

      vi.mocked(processClient.readOutput).mockRejectedValueOnce(
        apiError('workspace.output_lost', 'failed_precondition'),
      );
      click(m.workspace_view_output());
      await screen.findByText(m.workspace_gap());
      expect(screen.getByText(m.workspace_exit({ code: '0' }))).toBeTruthy();

      vi.mocked(processClient.getProcess).mockRejectedValueOnce(
        apiError('workspace.access_revoked', 'permission_denied'),
      );
      click(m.workspace_reconnect());
      await screen.findByText(m.workspace_invalid());
      expect(screen.queryByText(m.workspace_exit({ code: '0' }))).toBeNull();
      expect(screen.queryByText(executionKey.executionId)).toBeNull();
      expect(screen.queryByRole('log')).toBeNull();
      click(m.workspace_details());
      await screen.findByText(row.displayName);
      expect(screen.getByText(m.workspace_exit({ code: '0' }))).toBeTruthy();
      expectNoControls();
      expect(processClient.spawnProcess).not.toHaveBeenCalled();
    });
  });

  it.each(['', '  ', '  Check build  ', '\u{1f680}'.repeat(120)])(
    'sends script, optional dir/env, and validated display names verbatim: %#',
    async (name) => {
      await selectMachine();
      const nameInput = screen.getByRole('textbox', { name: m.workspace_display_name() });
      const envInput = screen.getByRole('textbox', { name: m.workspace_env() });
      const dirInput = screen.getByRole('textbox', { name: m.workspace_dir() });

      fireEvent.change(nameInput, { target: { value: 'x'.repeat(121) } });
      enterScript('echo ok');
      click(m.workspace_start());
      expect(screen.getByText(m.workspace_name_invalid())).toBeTruthy();
      expect(processClient.spawnProcess).not.toHaveBeenCalled();

      fireEvent.change(nameInput, { target: { value: name } });
      fireEvent.change(envInput, { target: { value: 'MALFORMED' } });
      expect(screen.getByText(m.workspace_env_invalid())).toBeTruthy();
      expect(screen.getByRole('button', { name: m.workspace_start() }).hasAttribute('disabled')).toBe(true);

      fireEvent.change(envInput, { target: { value: 'FOO=bar=baz\nEMPTY=' } });
      fireEvent.change(dirInput, { target: { value: '  src/app  ' } });
      click(m.workspace_start());
      await screen.findByText(m.workspace_running());
      expect(processClient.spawnProcess).toHaveBeenCalledTimes(1);
      expect(processClient.spawnProcess).toHaveBeenCalledWith(
        {
          workspaceId: machine.id,
          script: 'echo ok',
          tty: true,
          dir: 'src/app',
          env: { FOO: 'bar=baz', EMPTY: '' },
          ...(name.trim() ? { displayName: name.trim() } : {}),
        },
        expect.objectContaining({ headers: { [TENANT_ID_HEADER]: identity.tenantId } }),
      );
      expect(document.activeElement).toBe(screen.getByRole('textbox', { name: m.workspace_input() }));
    },
  );

  it('focuses the output log after startup when canInput is false', async () => {
    vi.mocked(processClient.spawnProcess).mockResolvedValueOnce(
      create(SpawnProcessResponseSchema, { process: readOnlyProc, outcome: OperationOutcome.OK }),
    );
    await selectMachine();
    enterScript('echo hi');
    click(m.workspace_start());
    await screen.findByText(m.workspace_running());
    expect(document.activeElement).toBe(screen.getByRole('log'));
    expect(screen.queryByRole('textbox', { name: m.workspace_input() })).toBeNull();
  });

  it('accepts only a nonzero execution TypeID to attach to a terminal', async () => {
    await selectMachine();
    const input = screen.getByRole('textbox', { name: m.workspace_execution_id() });
    for (const value of [
      'exec_01890a5d-ac96-774b-bcce-b302099a8057',
      'wks_01h455vb4pex5vsknk084sn02q',
      'exec_00000000000000000000000000',
      'exec_81h455vb4pex5vsknk084sn02q',
      proc.executionId.toUpperCase(),
    ]) {
      fireEvent.change(input, { target: { value } });
      expect(input.getAttribute('aria-invalid')).toBe('true');
      for (const name of [m.workspace_start(), m.workspace_resume()]) {
        expect(screen.getByRole('button', { name }).hasAttribute('disabled')).toBe(true);
        click(name);
      }
    }
    expect(processClient.spawnProcess).not.toHaveBeenCalled();
    expectNoAttachment();
    enterExecutionId(` ${proc.executionId} `);
    click(m.workspace_resume());
    await screen.findByText(m.workspace_running());
    expect(processClient.getProcess).toHaveBeenCalledWith(executionKey, expect.anything());
  });

  it.each([{ executionId: otherExecutionId }, { workspaceId: 'ws-b' }])(
    'rejects a different target on manual reconnect: %o',
    async (changed) => {
      await selectMachine();
      vi.useFakeTimers();
      try {
        vi.mocked(processClient.readOutput).mockRejectedValueOnce(new TypeError('network lost'));
        enterScript('echo hi');
        click(m.workspace_start());
        await act(() => vi.advanceTimersByTimeAsync(0));
        expect(screen.getByRole('alert')).toBeTruthy();
        await ERROR_BACKOFF_MS.slice(0, -1).reduce<Promise<void>>(
          (chain, delay) =>
            chain.then(async () => {
              vi.mocked(processClient.readOutput).mockRejectedValueOnce(new TypeError('network lost'));
              await act(() => vi.advanceTimersByTimeAsync(delay));
            }),
          Promise.resolve(),
        );
      } finally {
        vi.useRealTimers();
      }
      expect(screen.getByText(m.workspace_paused())).toBeTruthy();
      vi.mocked(processClient.getProcess).mockResolvedValueOnce(
        create(GetProcessResponseSchema, { process: { ...proc, ...changed } }),
      );
      click(m.workspace_reconnect());
      await screen.findByText(m.workspace_invalid());
      expect(screen.queryByRole('log')).toBeNull();
      expect(screen.queryByRole('button', { name: m.workspace_reconnect() })).toBeNull();
      expect(processClient.spawnProcess).toHaveBeenCalledTimes(1);
    },
  );

  it('does not launch on selection and never repeats an unconfirmed start', async () => {
    const response = create(SpawnProcessResponseSchema, { process: proc, outcome: OperationOutcome.UNKNOWN });
    const dispatch = mockSpawnFetch().mockResolvedValue(Response.json(toJson(SpawnProcessResponseSchema, response)));
    await selectMachine();
    expect(processClient.spawnProcess).not.toHaveBeenCalled();
    enterScript('echo hi');
    click(m.workspace_start());
    expect(await screen.findByText(m.workspace_uncertain())).toBeTruthy();
    expect(screen.getByText(proc.executionId)).toBeTruthy();
    expectNoAttachment();
    click(m.workspace_reconnect());
    await screen.findByText(m.workspace_running());
    expect(dispatch).toHaveBeenCalledTimes(1);
    expect(processClient.getProcess).toHaveBeenCalledWith(executionKey, expect.anything());
  });

  it('does not offer recovery for a revoked execution in an uncertain start reply', async () => {
    vi.mocked(processClient.spawnProcess).mockResolvedValueOnce(
      create(SpawnProcessResponseSchema, {
        process: { ...proc, accessRevokedAt: { seconds: 1n } },
        outcome: OperationOutcome.UNKNOWN,
      }),
    );
    await selectMachine();
    enterScript('echo hi');
    click(m.workspace_start());
    await screen.findByText(m.workspace_invalid());
    expect(screen.queryByRole('button', { name: m.workspace_reconnect() })).toBeNull();
    expect(screen.queryByRole('log')).toBeNull();
    expectNoAttachment();
  });

  it.each([
    { code: 'workspace.start_failed', message: m.workspace_start_failed(), alert: undefined },
    { code: 'workspace.offline', message: m.workspace_start_failed(), alert: m.workspace_offline() },
    { code: 'workspace.protocol_unsupported', message: m.workspace_start_failed(), alert: m.workspace_unsupported() },
    { code: 'workspace.outcome_unknown', message: m.workspace_uncertain(), alert: m.error_kind_failed_precondition() },
    { code: 'workspace.access_revoked', message: m.workspace_invalid(), alert: m.error_kind_permission_denied() },
    { code: null, message: m.workspace_uncertain(), alert: m.error_kind_network() },
  ])('reports startup RPC errors or a lost reply without retrying ($code)', async ({ code, message, alert }) => {
    const dispatch = mockSpawnFetch();
    if (code) dispatch.mockResolvedValue(rpcError(code));
    else dispatch.mockRejectedValue(new TypeError('private detail'));
    const { container } = await selectMachine();
    enterScript('echo hi');
    click(m.workspace_start());
    await screen.findByText(message);
    expect(screen.queryByRole('alert')?.textContent).toBe(alert);
    expect(container.textContent).not.toContain('private detail');
    expect(screen.queryByText(proc.executionId)).toBeNull();
    expect(screen.queryByRole('button', { name: m.workspace_reconnect() })).toBeNull();
    expect(dispatch).toHaveBeenCalledTimes(1);
    expect(dispatch).toHaveBeenCalledWith(
      `${window.location.origin}/memoh.workspace.v1.ProcessControlService/SpawnProcess`,
      expect.objectContaining({ method: 'POST' }),
    );
    expectNoAttachment();
  });

  it('does not dispatch a script when offline before launch', async () => {
    await selectMachine();
    const online = vi.spyOn(navigator, 'onLine', 'get').mockReturnValue(false);
    enterScript('echo hi');
    click(m.workspace_start());
    await screen.findByText(m.workspace_start_failed());
    online.mockReturnValue(true);
    await act(async () => {
      window.dispatchEvent(new Event('online'));
    });
    expect(processClient.spawnProcess).not.toHaveBeenCalled();
    expectNoAttachment();
  });

  it('passes a startup 401 to session handling without replaying the script after login', async () => {
    const dispatch = mockSpawnFetch().mockResolvedValue(rpcError('iam.unauthenticated', 'unauthenticated'));
    const navigate = vi.fn<(url: string) => void>();
    const client = createPortalQueryClient({ onUnauthenticatedNavigate: navigate });
    const { unmount } = await selectMachine(undefined, client);
    enterScript('echo hi');
    click(m.workspace_start());
    await waitFor(() => expect(navigate).toHaveBeenCalledTimes(1));
    expect(navigate).toHaveBeenCalledWith(expect.stringMatching(/^\/login(?:\?|$)/));
    expect(getActiveTenantId()).toBeNull();
    unmount();
    setActiveTenantId(identity.tenantId, { userId: identity.userId });
    await selectMachine(undefined, client);
    expect(dispatch).toHaveBeenCalledTimes(1);
    expectNoAttachment();
  });

  it('pulls output serially with controlled backoff, never treating empty reads or transient errors as EOF', async () => {
    await selectMachine();
    vi.useFakeTimers();
    let inFlight = 0;
    let maxInFlight = 0;
    const offsets: bigint[] = [];
    const responses = [
      readSlice('', 0n, false),
      readSlice('', 0n, false),
      new TypeError('transient blip'),
      readSlice('chunk-1 ', 0n, false),
      readSlice('chunk-2', 8n, true),
    ];
    vi.mocked(processClient.readOutput).mockImplementation(async (req) => {
      inFlight += 1;
      maxInFlight = Math.max(maxInFlight, inFlight);
      offsets.push(req.byteOffset ?? -1n);
      const next = responses.shift();
      inFlight -= 1;
      if (!next) throw new Error('Unexpected extra ReadOutput');
      if (next instanceof Error) throw next;
      return next;
    });
    vi.mocked(processClient.getProcess).mockResolvedValueOnce(
      create(GetProcessResponseSchema, {
        process: { ...readOnlyProc, outcome: { kind: ProcessOutcomeKind.EXITED, exitCode: 0 } },
      }),
    );

    enterScript('echo chunks');
    click(m.workspace_start());
    await act(async () => {
      await vi.advanceTimersByTimeAsync(0);
    });
    expect(offsets).toEqual([0n]);
    expect(screen.queryByText(m.workspace_result_unknown())).toBeNull();
    expect(screen.getByText(m.workspace_running())).toBeTruthy();

    await act(async () => {
      await vi.advanceTimersByTimeAsync(EMPTY_BACKOFF_MS[0] - 1);
    });
    expect(offsets).toEqual([0n]);
    await act(async () => {
      await vi.advanceTimersByTimeAsync(1);
    });
    expect(offsets).toEqual([0n, 0n]);

    await act(async () => {
      await vi.advanceTimersByTimeAsync(EMPTY_BACKOFF_MS[1]);
    });
    expect(offsets).toEqual([0n, 0n, 0n]);
    expect(screen.getByRole('alert')).toBeTruthy();
    expect(screen.queryByText(m.workspace_result_unknown())).toBeNull();

    await act(async () => {
      await vi.advanceTimersByTimeAsync(ERROR_BACKOFF_MS[0]);
    });
    expect(offsets).toEqual([0n, 0n, 0n, 0n]);
    // Fake timers clamp zero-delay timeouts scheduled during a tick to 1 ms.
    await act(async () => {
      await vi.advanceTimersByTimeAsync(1);
    });
    expect(offsets).toEqual([0n, 0n, 0n, 0n, 8n]);
    expect(maxInFlight).toBe(1);
    expect(screen.getByRole('log').textContent).toBe('chunk-1 chunk-2');
    expect(screen.getByText(m.workspace_exit({ code: '0' }))).toBeTruthy();
    expect(screen.queryByRole('textbox', { name: m.workspace_input() })).toBeNull();
  });

  it('flags an output gap explicitly and continues showing only the available tail', async () => {
    vi.mocked(processClient.readOutput)
      .mockResolvedValueOnce(readSlice('prefix-', 0n, false))
      .mockResolvedValueOnce(readSlice('tail-1', 50n, false))
      .mockResolvedValueOnce(readSlice('-tail-2', 56n, true));
    vi.mocked(processClient.getProcess).mockResolvedValueOnce(
      create(GetProcessResponseSchema, { process: readOnlyProc }),
    );
    await selectMachine();
    enterScript('seq 1 1000');
    click(m.workspace_start());
    await screen.findByText(m.workspace_gap());
    await waitFor(() => expect(screen.getByRole('log').textContent).toBe('tail-1-tail-2'));
    expect(screen.getByText(m.workspace_result_unknown())).toBeTruthy();
    expect(screen.queryByText(m.workspace_exit({ code: '0' }))).toBeNull();
    expect(vi.mocked(processClient.readOutput).mock.calls.map(([req]) => req.byteOffset)).toEqual([0n, 7n, 56n]);
  });

  it('keeps existing output when the final GetProcess after EOF fails', async () => {
    vi.mocked(processClient.readOutput).mockResolvedValueOnce(readSlice('final bytes', 0n, true));
    vi.mocked(processClient.getProcess).mockRejectedValueOnce(new TypeError('network lost'));
    await selectMachine();
    enterScript('echo final');
    click(m.workspace_start());
    await waitFor(() => expect(screen.getByRole('log').textContent).toBe('final bytes'));
    expect(screen.getByText(m.workspace_result_unknown())).toBeTruthy();
    expect(screen.getByRole('alert').textContent).toBe(m.error_kind_network());
  });

  it('sends raw UTF-8 stdin serially without adding a newline or resending on failure/unknown', async () => {
    await selectMachine();
    enterScript('cat');
    click(m.workspace_start());
    const input = await screen.findByRole('textbox', { name: m.workspace_input() });
    if (!(input instanceof HTMLTextAreaElement)) throw new Error('Expected textarea input');

    let releaseFirst!: () => void;
    vi.mocked(processClient.sendInput).mockReturnValueOnce(
      new Promise((resolve) => {
        releaseFirst = () => resolve(create(SendInputResponseSchema, { outcome: OperationOutcome.OK }));
      }),
    );
    fireEvent.change(input, { target: { value: 'raw text  ' } });
    click(m.workspace_send());
    expect(screen.getByRole('button', { name: m.workspace_send() }).hasAttribute('disabled')).toBe(true);
    click(m.workspace_send());
    expect(processClient.sendInput).toHaveBeenCalledTimes(1);
    expect(vi.mocked(processClient.sendInput).mock.calls[0][0]).toEqual({
      ...executionKey,
      data: encode('raw text  '),
    });
    await act(async () => releaseFirst());
    await waitFor(() => expect(input.value).toBe(''));

    vi.mocked(processClient.sendInput).mockResolvedValueOnce(
      create(SendInputResponseSchema, { outcome: OperationOutcome.FAILED }),
    );
    fireEvent.change(input, { target: { value: 'second' } });
    click(m.workspace_send());
    await screen.findByText(m.workspace_input_failed());
    expect(input.value).toBe('second');
    expect(processClient.sendInput).toHaveBeenCalledTimes(2);

    vi.mocked(processClient.sendInput).mockRejectedValueOnce(new TypeError('lost reply'));
    click(m.workspace_send());
    await screen.findByText(m.workspace_input_unknown());
    expect(screen.queryByRole('textbox', { name: m.workspace_input() })).toBeNull();
    expect(processClient.sendInput).toHaveBeenCalledTimes(3);
  });

  it('sends a single silent stop from the active terminal without faking exit on lost reply', async () => {
    vi.mocked(processClient.killProcess).mockRejectedValueOnce(new TypeError('lost reply'));
    await selectMachine();
    enterScript('sleep 60');
    click(m.workspace_start());
    await screen.findByText(m.workspace_running());
    click(m.workspace_stop());
    fireEvent.click(await screen.findByRole('button', { name: m.workspace_confirm_stop() }));
    await waitFor(() => expect(processClient.killProcess).toHaveBeenCalledTimes(1));
    expect(screen.queryByRole('alert')).toBeNull();
    expect(screen.queryByText(m.workspace_stopped())).toBeNull();
    expect(screen.getByText(m.workspace_running())).toBeTruthy();
    expect(screen.queryByRole('textbox', { name: m.workspace_input() })).toBeNull();
    expect(screen.queryByRole('button', { name: m.workspace_stop() })).toBeNull();
  });

  it('aborts polling and isolates late output on unmount and team switch', async () => {
    let finishRead!: () => void;
    vi.mocked(processClient.readOutput).mockReturnValueOnce(
      new Promise((resolve) => {
        finishRead = () => resolve(readSlice('stale output', 0n, false));
      }),
    );
    await selectMachine();
    enterScript('echo late');
    click(m.workspace_start());
    await waitFor(() => expect(processClient.readOutput).toHaveBeenCalledTimes(1));
    const signal = vi.mocked(processClient.readOutput).mock.calls[0][1]?.signal;
    act(() => setActiveTenantId('team-b', { userId: identity.userId }));
    expect(signal?.aborted).toBe(true);
    await act(async () => finishRead());
    expect(screen.queryByText('stale output')).toBeNull();
    expect(screen.queryByRole('log')).toBeNull();
  });

  it('clears screen and isolates late output when switching user within the same tenant', async () => {
    let finishRead!: () => void;
    vi.mocked(processClient.readOutput).mockReturnValueOnce(
      new Promise((resolve) => {
        finishRead = () => resolve(readSlice('user-a secret', 0n, false));
      }),
    );
    await selectMachine();
    enterScript('echo private');
    click(m.workspace_start());
    await waitFor(() => expect(processClient.readOutput).toHaveBeenCalledTimes(1));
    const signal = vi.mocked(processClient.readOutput).mock.calls[0][1]?.signal;
    act(() => setActiveTenantId(identity.tenantId, { userId: 'user-b' }));
    expect(signal?.aborted).toBe(true);
    await act(async () => finishRead());
    expect(screen.queryByText('user-a secret')).toBeNull();
    expect(screen.queryByRole('log')).toBeNull();
  });

  it('reassembles split multi-byte UTF-8 output chunks cleanly and drops incomplete prefix on gap', async () => {
    const text = '\u20ac\u2603\u{1f680}';
    const full = encode(text);
    const slice1 = full.subarray(0, 2);
    const slice2 = full.subarray(2, 8);
    const slice3 = full.subarray(8);
    let releaseGap!: () => void;
    vi.mocked(processClient.readOutput)
      .mockResolvedValueOnce(
        create(ReadOutputResponseSchema, { data: slice1, byteOffset: 0n, nextByteOffset: BigInt(slice1.length) }),
      )
      .mockResolvedValueOnce(
        create(ReadOutputResponseSchema, {
          data: slice2,
          byteOffset: BigInt(slice1.length),
          nextByteOffset: BigInt(slice1.length + slice2.length),
        }),
      )
      .mockResolvedValueOnce(
        create(ReadOutputResponseSchema, {
          data: slice3,
          byteOffset: BigInt(slice1.length + slice2.length),
          nextByteOffset: BigInt(full.length),
        }),
      )
      .mockReturnValueOnce(
        new Promise((resolve) => {
          releaseGap = () =>
            resolve(
              create(ReadOutputResponseSchema, {
                data: full.subarray(0, 1),
                byteOffset: BigInt(full.length),
                nextByteOffset: BigInt(full.length + 1),
              }),
            );
        }),
      )
      .mockResolvedValueOnce(readSlice('clean-tail', BigInt(full.length + 20), true));
    vi.mocked(processClient.getProcess).mockResolvedValueOnce(
      create(GetProcessResponseSchema, { process: readOnlyProc }),
    );
    await selectMachine();
    enterScript('printf');
    click(m.workspace_start());
    await waitFor(() => expect(screen.getByRole('log').textContent).toBe(text));
    expect(screen.getByRole('log').textContent).not.toContain('\uFFFD');
    await act(async () => releaseGap());
    await screen.findByText(m.workspace_gap());
    await waitFor(() => expect(screen.getByRole('log').textContent).toBe('clean-tail'));
    expect(screen.getByRole('log').textContent).not.toContain('\uFFFD');
  });

  it('never sends terminal control sequence auto-replies via SendInput', async () => {
    vi.mocked(processClient.readOutput)
      .mockResolvedValueOnce(readSlice('hi\x1b[6n\x1b[c\x1b]11;?\x07\x1b[>0q', 0n, false))
      .mockImplementation(() => new Promise<ReturnType<typeof readSlice>>(() => undefined));
    await selectMachine();
    enterScript('cat');
    click(m.workspace_start());
    await waitFor(() => expect(screen.getByRole('log').textContent).toContain('hi'));
    expect(processClient.sendInput).not.toHaveBeenCalled();
  });

  it('never attaches browser Authorization or wt_ headers or calls ToolService on terminal RPCs', async () => {
    const fetchSpy = mockSpawnFetch().mockResolvedValue(
      Response.json(
        toJson(
          SpawnProcessResponseSchema,
          create(SpawnProcessResponseSchema, { process: proc, outcome: OperationOutcome.OK }),
        ),
      ),
    );
    await selectMachine();
    enterScript('echo auth-check');
    click(m.workspace_start());
    await screen.findByText(m.workspace_running());
    expect(fetchSpy).toHaveBeenCalledTimes(1);
    const [url, init] = fetchSpy.mock.calls[0];
    expect(url).toBe(`${window.location.origin}/memoh.workspace.v1.ProcessControlService/SpawnProcess`);
    const targetUrl = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
    expect(targetUrl).not.toContain('ToolService');
    const headers = new Headers(init?.headers);
    expect(headers.get('Authorization')).toBeNull();
    expect(headers.get(TENANT_ID_HEADER)).toBe(identity.tenantId);
  });

  it('renders only one workspace name heading when opening the terminal', async () => {
    await selectMachine();
    expect(screen.getAllByRole('heading', { name: machine.name })).toHaveLength(1);
  });

  it('omits duplicate list heading and repeated disabled/offline labels while keeping reasons accessible', async () => {
    renderWithPortalProviders(<WorkspacePage {...identity} />);
    await screen.findByText(machine.id);
    expect(screen.queryByRole('heading', { name: m.workspace_page_title() })).toBeNull();
    expect(screen.queryByText(m.workspace_page_description())).toBeNull();
    expect(screen.queryByText(m.workspace_choose())).toBeNull();
    expect(screen.getAllByText(m.workspace_disabled())).toHaveLength(1);
    expect(screen.getByText(m.workspace_status_offline())).toBeTruthy();
    expect(screen.getByText(m.workspace_offline()).className).toContain('sr-only');
    expect(screen.getByText(m.workspace_unsupported()).className).not.toContain('sr-only');
  });
});

describe('Workspace helpers', () => {
  const validTenantId = 'tnt_01h455vb4pex5vsknk084sn02q';

  it('validates workspace display names strictly', () => {
    expect(validateWorkspaceName('  Build node  ')).toEqual({ value: 'Build node', invalid: false });
    expect(validateWorkspaceName('   ').invalid).toBe(true);
    expect(validateWorkspaceName('a'.repeat(121)).invalid).toBe(true);
    expect(validateWorkspaceName('bad\nname').invalid).toBe(true);
  });

  it('validates optional connect display names and workdirs', () => {
    expect(validateOptionalWorkspaceName('')).toEqual({ value: '', invalid: false });
    expect(validateOptionalWorkspaceName('  Lab Mac  ')).toEqual({ value: 'Lab Mac', invalid: false });
    expect(validateOptionalWorkspaceName('bad\nname').invalid).toBe(true);
    expect(validateOptionalWorkdir('')).toEqual({ value: '', invalid: false });
    expect(validateOptionalWorkdir('/work/repo')).toEqual({ value: '/work/repo', invalid: false });
    expect(validateOptionalWorkdir('bad\x00path').invalid).toBe(true);
  });

  it('normalizes both HTTP and HTTPS server origins and rejects unsafe origins', () => {
    expect(normalizeServerOrigin('https://memoh.example.com')).toBe('https://memoh.example.com');
    expect(normalizeServerOrigin('https://MEMOH.EXAMPLE.COM:443/')).toBe('https://memoh.example.com');
    expect(normalizeServerOrigin('https://127.0.0.1:8443')).toBe('https://127.0.0.1:8443');
    expect(normalizeServerOrigin('https://[::1]:8443')).toBe('https://[::1]:8443');
    expect(normalizeServerOrigin('https://[2001:db8::1]:443')).toBe('https://[2001:db8::1]');
    expect(normalizeServerOrigin('http://localhost:3029')).toBe('http://localhost:3029');
    expect(normalizeServerOrigin('HTTP://LOCALHOST:80/')).toBe('http://localhost');
    expect(normalizeServerOrigin('http://127.0.0.1:18080/')).toBe('http://127.0.0.1:18080');
    expect(normalizeServerOrigin('http://192.168.1.50:3029')).toBe('http://192.168.1.50:3029');
    expect(normalizeServerOrigin('http://memoh.example.com')).toBe('http://memoh.example.com');
    expect(normalizeServerOrigin('https://user:pass@memoh.example.com')).toBeNull();
    expect(normalizeServerOrigin('https://memoh.example.com/path')).toBeNull();
    for (const bad of [
      'https://memoh.example.com;id',
      'https://$(whoami).example.com',
      'https://`id`.example.com',
      "https://a'b.example.com",
      'https://a b.example.com',
      'https://memoh.example.com?x=1',
      'https://memoh.example.com#frag',
      'https://memoh.example.com.',
      'https://memoh.example.com:0',
      'https://memoh.example.com:0443',
      'https://memoh.example.com:70000',
      'https://0.0.0.0',
      'https://0177.0.0.1',
      'https://[::]',
      'https://[0:0:0:0:0:0:0:0]',
      'https://[::ffff:0.0.0.0]',
      'https://[::ffff:0:0]',
      'https://[0:0:0:0:0:ffff:0.0.0.0]',
      'https://[fe80::1%25eth0]',
      'https://café.example.com',
      'ftp://memoh.example.com',
    ]) {
      expect(normalizeServerOrigin(bad)).toBeNull();
    }
    expect(isTenantTypeId(validTenantId)).toBe(true);
    expect(isTenantTypeId('team-a')).toBe(false);
  });
});

describe('Workspace management and pairing', () => {
  const validTenantId = 'tnt_01h455vb4pex5vsknk084sn02q';
  const managedIdentity = { tenantId: validTenantId, userId: 'user-a' };
  const enrollmentId = 'wen_01h455vb4pex5vsknk084sn02q';
  const credentialId = 'wcr_01h455vb4pex5vsknk084sn02q';
  const oneLineCommand =
    "(set -eu; umask 077; d=$(mktemp -d); trap 'rm -rf \"$d\"' EXIT; curl -q -fsS --proto '=https' --max-redirs 0 'https://releases.example.test/cli/install-2.3.4.sh' -o \"$d/install.sh\"; got=$( (command -v sha256sum >/dev/null 2>&1 && sha256sum \"$d/install.sh\" || shasum -a 256 \"$d/install.sh\") | awk '{print $1}' ); [ \"$got\" = 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa' ] || { echo 'installer verification failed' >&2; exit 1; }; sh \"$d/install.sh\" --server 'http://localhost:3000')";
  const enrollmentToken = 'mc_enr_live_ABCDEFGHIJKLMNOPQRSTUVWXYZ234567AbCdEf';
  const futureExpiresAt = () => ({ seconds: BigInt(Math.floor(Date.now() / 1000) + 900), nanos: 0 });
  const expectedCall = expect.objectContaining({ headers: { [TENANT_ID_HEADER]: validTenantId } });
  const managedMachine = {
    ...machine,
    environment: {
      ...environment,
      os: 'darwin',
      arch: 'arm64',
      files: false,
      outputHistory: true,
    },
  };
  const activeCredential = {
    id: credentialId,
    workspaceId: managedMachine.id,
    tokenPrefix: 'ABCDEF',
    createdAt: { seconds: 1_700_000_000n },
  };

  beforeEach(() => {
    setActiveLocale('en-US');
    setActiveTenantId(managedIdentity.tenantId, { userId: managedIdentity.userId });
    vi.spyOn(workspaceClient, 'listWorkspaces').mockResolvedValue(
      create(ListWorkspacesResponseSchema, { items: [managedMachine] }),
    );
    vi.spyOn(workspaceClient, 'renameWorkspace').mockResolvedValue(
      create(RenameWorkspaceResponseSchema, { workspace: { ...managedMachine, name: 'Renamed node' } }),
    );
    vi.spyOn(workspaceClient, 'disableWorkspace').mockResolvedValue(
      create(DisableWorkspaceResponseSchema, {
        workspace: { ...managedMachine, lifecycle: WorkspaceLifecycle.DISABLED },
      }),
    );
    vi.spyOn(workspaceClient, 'enableWorkspace').mockResolvedValue(
      create(EnableWorkspaceResponseSchema, {
        workspace: { ...managedMachine, lifecycle: WorkspaceLifecycle.REGISTERED },
      }),
    );
    vi.spyOn(workspaceClient, 'deleteWorkspace').mockResolvedValue(create(DeleteWorkspaceResponseSchema, {}));
    vi.spyOn(machineCredentialClient, 'getWorkspaceCredential').mockResolvedValue(
      create(GetWorkspaceCredentialResponseSchema, { credential: activeCredential }),
    );
    vi.spyOn(machineCredentialClient, 'revokeWorkspaceCredential').mockResolvedValue(
      create(RevokeWorkspaceCredentialResponseSchema, {
        credential: { ...activeCredential, revokedAt: { seconds: 1_700_000_100n } },
      }),
    );
    vi.spyOn(pairingClient, 'createConnectToken').mockResolvedValue(
      create(CreateConnectTokenResponseSchema, {
        enrollmentId,
        token: enrollmentToken,
        ownerScope: WorkspaceOwnerScope.USER,
        serverOrigin: 'http://localhost:3000',
        command: oneLineCommand,
        expiresAt: futureExpiresAt(),
      }),
    );
    vi.spyOn(pairingClient, 'getConnectStatus').mockResolvedValue(
      create(GetConnectStatusResponseSchema, {
        enrollmentId,
        status: ConnectTokenStatus.PENDING,
        expiresAt: futureExpiresAt(),
      }),
    );
  });

  afterEach(async () => {
    await act(async () => cleanup());
    setActiveTenantId(null);
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  async function openManage() {
    const rendered = renderWithPortalProviders(<WorkspacePage {...managedIdentity} />);
    fireEvent.click(await screen.findByRole('button', { name: m.workspace_manage() }));
    await screen.findByText(m.workspace_env_details());
    return rendered;
  }

  it('shows lifecycle and connectivity badges and manages rename, disable, enable, and delete with risk confirmations', async () => {
    await openManage();
    expect(screen.getByText('darwin / arm64')).toBeTruthy();
    expect(screen.getByText(m.workspace_registered())).toBeTruthy();
    expect(screen.getByText(m.workspace_status_online())).toBeTruthy();
    expect(screen.getAllByText(m.workspace_disable())).toHaveLength(1);
    const capRow = screen.getByText(m.workspace_capabilities()).closest('[class*="group/row"]');
    expect(capRow?.className).toContain('flex-col');
    expect(capRow?.className).not.toContain('sm:flex-row');
    expect(machineCredentialClient.getWorkspaceCredential).not.toHaveBeenCalled();

    const nameInput = screen.getByRole('textbox', { name: m.workspace_rename_label() });
    fireEvent.change(nameInput, { target: { value: 'Renamed node' } });
    click(m.workspace_rename());
    await screen.findByRole('heading', { name: 'Renamed node' });
    expect(workspaceClient.renameWorkspace).toHaveBeenCalledWith(
      { workspaceId: managedMachine.id, name: 'Renamed node' },
      expectedCall,
    );

    click(m.workspace_disable());
    const disableDialog = await screen.findByRole('alertdialog');
    expect(disableDialog.textContent).toContain(m.workspace_disable_description());
    click(m.workspace_disable_confirm());
    await screen.findByText(m.workspace_disabled());
    expect(workspaceClient.disableWorkspace).toHaveBeenCalledWith({ workspaceId: managedMachine.id }, expectedCall);

    click(m.workspace_enable());
    await screen.findByRole('alertdialog');
    click(m.workspace_enable_confirm());
    await screen.findByText(m.workspace_registered());
    expect(workspaceClient.enableWorkspace).toHaveBeenCalledWith({ workspaceId: managedMachine.id }, expectedCall);

    click(m.workspace_delete());
    const deleteDialog = await screen.findByRole('alertdialog');
    expect(deleteDialog.textContent).toContain(m.workspace_delete_description());
    click(m.workspace_delete_confirm());
    await waitFor(() =>
      expect(workspaceClient.deleteWorkspace).toHaveBeenCalledWith({ workspaceId: managedMachine.id }, expectedCall),
    );
    await screen.findByRole('button', { name: m.workspace_connect_button() });
  });

  it('fetches credentials on demand and keeps the original credential ID for explicit revoke retry on lost reply', async () => {
    await openManage();
    expect(machineCredentialClient.getWorkspaceCredential).not.toHaveBeenCalled();
    click(m.workspace_cred_check());
    await screen.findByText(credentialId);
    expect(screen.getByText('ABCDEF')).toBeTruthy();

    vi.mocked(machineCredentialClient.revokeWorkspaceCredential).mockRejectedValueOnce(new TypeError('lost reply'));
    click(m.workspace_cred_revoke());
    const revokeDialog = await screen.findByRole('alertdialog');
    expect(revokeDialog.textContent).toContain(m.workspace_cred_revoke_description());
    click(m.workspace_cred_revoke_confirm());

    await screen.findByText(m.workspace_cred_revoke_uncertain());
    expect(screen.getByText(m.workspace_cred_revoke_retry_hint({ id: credentialId }))).toBeTruthy();
    expect(machineCredentialClient.revokeWorkspaceCredential).toHaveBeenCalledTimes(1);

    click(m.workspace_cred_revoke_retry());
    await waitFor(() => expect(machineCredentialClient.revokeWorkspaceCredential).toHaveBeenCalledTimes(2));
    expect(machineCredentialClient.revokeWorkspaceCredential).toHaveBeenLastCalledWith({ credentialId }, expectedCall);
    await waitFor(() => expect(screen.queryByText(m.workspace_cred_revoke_uncertain())).toBeNull());
  });

  it('keeps the newly fetched credential when retrying notification for an older revoked credential', async () => {
    const newerCredentialId = 'wcr_01h455vb4pex5vsknk084sn02r';
    await openManage();
    click(m.workspace_cred_check());
    await screen.findByText(credentialId);

    vi.mocked(machineCredentialClient.revokeWorkspaceCredential).mockRejectedValueOnce(new TypeError('lost reply'));
    click(m.workspace_cred_revoke());
    await screen.findByRole('alertdialog');
    click(m.workspace_cred_revoke_confirm());
    await screen.findByText(m.workspace_cred_revoke_uncertain());

    vi.mocked(machineCredentialClient.getWorkspaceCredential).mockResolvedValueOnce(
      create(GetWorkspaceCredentialResponseSchema, {
        credential: { ...activeCredential, id: newerCredentialId, tokenPrefix: 'ZZZZZZ' },
      }),
    );
    click(m.workspace_cred_check());
    await screen.findByText(newerCredentialId);
    expect(screen.getByText('ZZZZZZ')).toBeTruthy();

    click(m.workspace_cred_revoke_retry());
    await waitFor(() =>
      expect(machineCredentialClient.revokeWorkspaceCredential).toHaveBeenLastCalledWith(
        { credentialId },
        expectedCall,
      ),
    );
    await waitFor(() => expect(screen.queryByText(m.workspace_cred_revoke_uncertain())).toBeNull());
    expect(screen.getByText(newerCredentialId)).toBeTruthy();
    expect(screen.getByText('ZZZZZZ')).toBeTruthy();
    expect(screen.queryByText(m.workspace_cred_revoked_at())).toBeNull();
  });

  it('renders unknown connection state instead of offline or unsupported capabilities in list and detail', async () => {
    const unknownMachine = {
      ...managedMachine,
      id: 'ws-unknown',
      name: 'Unknown machine',
      environment: {
        availability: EnvironmentAvailability.UNSPECIFIED,
        process: false,
        processInspection: false,
        pty: false,
      },
    };
    vi.mocked(workspaceClient.listWorkspaces).mockResolvedValueOnce(
      create(ListWorkspacesResponseSchema, { items: [unknownMachine] }),
    );
    renderWithPortalProviders(<WorkspacePage {...managedIdentity} />);
    await screen.findByText(unknownMachine.id);
    expect(screen.getByText(m.workspace_status_unknown())).toBeTruthy();
    expect(screen.queryByText(m.workspace_status_offline())).toBeNull();
    expect(screen.queryByText(m.workspace_offline())).toBeNull();
    expect(screen.queryByText(m.workspace_unsupported())).toBeNull();

    click(m.workspace_manage());
    await screen.findByText(m.workspace_env_details());
    expect(screen.getByText(m.workspace_status_unknown())).toBeTruthy();
    expect(screen.queryByText(m.workspace_status_offline())).toBeNull();
    expect(screen.queryByText(m.workspace_cap_unavailable(), { exact: false })).toBeNull();
  });

  it('waits for explicit click before issuing, never renders the secret in the DOM, and composes the POSIX stdin-pipe command only on copy', async () => {
    const copiedTexts: string[] = [];
    const originalClipboard = navigator.clipboard;
    const originalClipboardItem = globalThis.ClipboardItem;
    Object.defineProperty(globalThis, 'ClipboardItem', { configurable: true, value: undefined });
    Object.defineProperty(navigator, 'clipboard', {
      configurable: true,
      value: {
        writeText: vi.fn<(text: string) => Promise<void>>(async (text) => {
          copiedTexts.push(text);
        }),
      },
    });
    try {
      renderWithPortalProviders(<WorkspacePage {...managedIdentity} />);
      await screen.findByRole('button', { name: m.workspace_manage() });

      click(m.workspace_connect_button());
      const dialog = await screen.findByRole('dialog');
      expect(pairingClient.createConnectToken).not.toHaveBeenCalled();

      click(m.workspace_connect_generate());
      await waitFor(() => {
        expect(pairingClient.createConnectToken).toHaveBeenCalledWith(
          {
            name: '',
            workdir: '',
            ownerScope: WorkspaceOwnerScope.USER,
            serverOrigin: normalizeServerOrigin(window.location.origin) ?? '',
          },
          expectedCall,
        );
      });
      const copyOneShotBtn = await screen.findByRole('button', { name: m.workspace_connect_copy_with_code() });
      expect(dialog.innerHTML).not.toContain(enrollmentToken);
      expect(dialog.querySelector('input[type="password"]')).toBeNull();
      expect(screen.getByText(m.workspace_connect_private_command_warning())).toBeTruthy();
      expect(screen.getByText(m.workspace_connect_status_waiting())).toBeTruthy();
      expect(screen.getByText(m.workspace_connect_regenerate_hint())).toBeTruthy();
      expect(copyOneShotBtn.closest('[data-sentry-block]')).toBeTruthy();

      click(m.workspace_connect_manual_setup());
      const cmdEl = await screen.findByLabelText(m.workspace_connect_command_label());
      expect(cmdEl.textContent).toBe(oneLineCommand);
      expect(cmdEl.textContent).not.toContain(enrollmentToken);
      expect(screen.getByRole('button', { name: m.workspace_connect_copy_command() })).toBeTruthy();
      expect(screen.getByRole('button', { name: m.workspace_connect_copy_code() })).toBeTruthy();

      fireEvent.click(copyOneShotBtn);
      await waitFor(() => expect(copiedTexts).toHaveLength(1));
      expect(copiedTexts[0]).toContain(`\\printf '%s\\n' '${enrollmentToken}' | sh "$d/install.sh"`);
      expect(dialog.innerHTML).not.toContain(enrollmentToken);
      expect(screen.getByRole('button', { name: m.workspace_connect_copy_code() }).hasAttribute('disabled')).toBe(true);
    } finally {
      Object.defineProperty(navigator, 'clipboard', { configurable: true, value: originalClipboard });
      Object.defineProperty(globalThis, 'ClipboardItem', { configurable: true, value: originalClipboardItem });
    }
  });

  it('regenerates the connection code with optional name and workdir on HTTPS and keeps Windows on two-step setup', async () => {
    stubHttpsOrigin();
    const customCmd =
      "(set -eu; umask 077; d=$(mktemp -d); trap 'rm -rf \"$d\"' EXIT; curl -q -fsS --proto '=https' --max-redirs 0 'https://releases.example.test/cli/install-2.3.4.sh' -o \"$d/install.sh\"; got=$( (command -v sha256sum >/dev/null 2>&1 && sha256sum \"$d/install.sh\" || shasum -a 256 \"$d/install.sh\") | awk '{print $1}' ); [ \"$got\" = 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa' ] || { echo 'installer verification failed' >&2; exit 1; }; sh \"$d/install.sh\" --server 'https://memoh.example.com' --workdir '/work/app')";
    const customPsCmd =
      "& { $ErrorActionPreference = 'Stop'; $d = Join-Path ([IO.Path]::GetTempPath()) ('memoh-' + [Guid]::NewGuid().ToString('N')); New-Item -ItemType Directory -Path $d -Force | Out-Null; try { $s = Join-Path $d 'install.ps1'; Invoke-WebRequest -UseBasicParsing -MaximumRedirection 0 -Uri 'https://releases.example.test/cli/install-2.3.4.ps1' -OutFile $s; if ((Get-FileHash -LiteralPath $s -Algorithm SHA256).Hash.ToLowerInvariant() -ne 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa') { throw 'Installer verification failed' }; & $s -Server 'https://memoh.example.com' -Workdir ([Text.Encoding]::UTF8.GetString([Convert]::FromBase64String('L3dvcmsvYXBw'))) } finally { Remove-Item -LiteralPath $d -Recurse -Force -ErrorAction SilentlyContinue } }";
    const secondToken = 'mc_enr_live_234567ABCDEFGHIJKLMNOPQRSTUVWXYZGhIjKl';
    vi.mocked(pairingClient.createConnectToken)
      .mockResolvedValueOnce(
        create(CreateConnectTokenResponseSchema, {
          enrollmentId,
          token: enrollmentToken,
          ownerScope: WorkspaceOwnerScope.USER,
          serverOrigin: 'https://memoh.example.com',
          command:
            "(set -eu; umask 077; d=$(mktemp -d); trap 'rm -rf \"$d\"' EXIT; curl -q -fsS --proto '=https' --max-redirs 0 'https://releases.example.test/cli/install-2.3.4.sh' -o \"$d/install.sh\"; got=$( (command -v sha256sum >/dev/null 2>&1 && sha256sum \"$d/install.sh\" || shasum -a 256 \"$d/install.sh\") | awk '{print $1}' ); [ \"$got\" = 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa' ] || { echo 'installer verification failed' >&2; exit 1; }; sh \"$d/install.sh\" --server 'https://memoh.example.com')",
          expiresAt: futureExpiresAt(),
        }),
      )
      .mockResolvedValueOnce(
        create(CreateConnectTokenResponseSchema, {
          enrollmentId: 'wen_01h455vb4pex5vsknk084sn02r',
          token: secondToken,
          ownerScope: WorkspaceOwnerScope.USER,
          serverOrigin: 'https://memoh.example.com',
          command: customCmd,
          powershellCommand: customPsCmd,
          expiresAt: futureExpiresAt(),
          name: 'Lab Mac',
        }),
      );

    renderWithPortalProviders(<WorkspacePage {...managedIdentity} />);
    await screen.findByRole('button', { name: m.workspace_manage() });

    click(m.workspace_connect_button());
    expect(pairingClient.createConnectToken).not.toHaveBeenCalled();
    click(m.workspace_connect_generate());
    await screen.findByRole('button', { name: m.workspace_connect_copy_with_code() });

    fireEvent.change(screen.getByRole('textbox', { name: m.workspace_connect_name_label() }), {
      target: { value: 'Lab Mac' },
    });
    expect(screen.queryByRole('button', { name: m.workspace_connect_copy_with_code() })).toBeNull();
    fireEvent.change(screen.getByRole('textbox', { name: m.workspace_connect_workdir_label() }), {
      target: { value: '/work/app' },
    });
    click(m.workspace_connect_generate());

    await waitFor(() => {
      expect(pairingClient.createConnectToken).toHaveBeenLastCalledWith(
        {
          name: 'Lab Mac',
          workdir: '/work/app',
          ownerScope: WorkspaceOwnerScope.USER,
          serverOrigin: 'https://memoh.example.com',
        },
        expectedCall,
      );
    });
    await screen.findByRole('button', { name: m.workspace_connect_copy_with_code() });
    click(m.workspace_connect_manual_setup());
    expect(screen.getByLabelText(m.workspace_connect_command_label()).textContent).toBe(customCmd);
    click('Windows PowerShell');
    expect(screen.queryByRole('button', { name: m.workspace_connect_copy_with_code() })).toBeNull();
    expect(screen.getByText(m.workspace_connect_windows_manual_required())).toBeTruthy();
    expect(screen.getByLabelText(m.workspace_connect_command_label()).textContent).toBe(customPsCmd);
    expect(screen.getByRole('dialog').innerHTML).not.toContain(secondToken);
    expect(pairingClient.createConnectToken).toHaveBeenCalledTimes(2);
  });

  it('keeps the setup dialog open through redemption and confirms only when the new workspace is online', async () => {
    vi.mocked(pairingClient.getConnectStatus).mockResolvedValueOnce(
      create(GetConnectStatusResponseSchema, {
        enrollmentId,
        status: ConnectTokenStatus.REDEEMED,
        expiresAt: { seconds: 1_700_000_600n },
        workspaceId: managedMachine.id,
        workspaceName: 'Lab Mac',
      }),
    );

    const getWorkspace = vi
      .spyOn(workspaceClient, 'getWorkspace')
      .mockResolvedValueOnce(
        create(GetWorkspaceResponseSchema, {
          workspace: { ...managedMachine, environment: { availability: EnvironmentAvailability.OFFLINE } },
        }),
      )
      .mockResolvedValue(create(GetWorkspaceResponseSchema, { workspace: managedMachine }));
    renderWithPortalProviders(<WorkspacePage {...managedIdentity} />);
    await screen.findByRole('button', { name: m.workspace_connect_button() });

    const listCallsBefore = vi.mocked(workspaceClient.listWorkspaces).mock.calls.length;
    vi.useFakeTimers();
    try {
      click(m.workspace_connect_button());
      expect(pairingClient.createConnectToken).not.toHaveBeenCalled();
      click(m.workspace_connect_generate());
      await act(async () => {
        await vi.advanceTimersByTimeAsync(0);
      });
      const dialog = screen.getByRole('dialog', { name: m.workspace_connect_title() });
      screen.getByRole('button', { name: m.workspace_connect_copy_with_code() }).focus();

      await act(async () => {
        await vi.advanceTimersByTimeAsync(2_100);
      });

      expect(pairingClient.getConnectStatus).toHaveBeenCalledWith({ enrollmentId }, expectedCall);
      expect(getWorkspace).toHaveBeenCalledWith({ workspaceId: managedMachine.id }, expectedCall);
      expect(screen.getByText(m.workspace_connect_connecting())).toBeTruthy();
      expect(screen.getByRole('dialog', { name: m.workspace_connect_connecting() })).toBe(dialog);
      expect(screen.queryByText(m.workspace_connect_success())).toBeNull();
      expect(screen.queryByRole('button', { name: m.workspace_connect_copy_with_code() })).toBeNull();
      expect(screen.queryByLabelText(m.workspace_connect_command_label())).toBeNull();
      expect(screen.getByRole('dialog').textContent).not.toContain(oneLineCommand);
      expect(screen.getByText('Lab Mac')).toBeTruthy();
      expect(vi.mocked(workspaceClient.listWorkspaces).mock.calls.length).toBeGreaterThan(listCallsBefore);
      await act(async () => {
        await vi.advanceTimersByTimeAsync(2_100);
      });
      expect(screen.getByText(m.workspace_connect_success())).toBeTruthy();
      expect(screen.getByRole('dialog', { name: m.workspace_connect_success() })).toBe(dialog);
      expect(document.activeElement).toBe(screen.getByRole('button', { name: m.common_done() }));
      expect(screen.getByText('Lab Mac')).toBeTruthy();
      expect(screen.queryByText(m.workspace_connect_regenerate())).toBeNull();
      expect(screen.getByRole('dialog').textContent).not.toContain(managedMachine.id);
      await act(async () => {
        await vi.advanceTimersByTimeAsync(4_100);
      });
      expect(pairingClient.getConnectStatus).toHaveBeenCalledTimes(1);
      expect(getWorkspace).toHaveBeenCalledTimes(2);
      click(m.common_done());
      expect(screen.queryByRole('dialog')).toBeNull();
    } finally {
      vi.useRealTimers();
    }
  });

  it('clears the code when status expires', async () => {
    vi.mocked(pairingClient.getConnectStatus).mockResolvedValueOnce(
      create(GetConnectStatusResponseSchema, {
        enrollmentId,
        status: ConnectTokenStatus.EXPIRED,
        expiresAt: { seconds: 1_700_000_600n },
      }),
    );

    renderWithPortalProviders(<WorkspacePage {...managedIdentity} />);
    await screen.findByRole('button', { name: m.workspace_connect_button() });

    vi.useFakeTimers();
    try {
      click(m.workspace_connect_button());
      click(m.workspace_connect_generate());
      await act(async () => {
        await vi.advanceTimersByTimeAsync(0);
      });
      expect(screen.getByRole('button', { name: m.workspace_connect_copy_with_code() }).hasAttribute('disabled')).toBe(
        false,
      );
      await act(async () => {
        await vi.advanceTimersByTimeAsync(2_100);
      });
      expect(screen.getByText(m.workspace_connect_status_expired())).toBeTruthy();
      expect(screen.getByRole('button', { name: m.workspace_connect_copy_with_code() }).hasAttribute('disabled')).toBe(
        true,
      );
    } finally {
      vi.useRealTimers();
    }
  });
});
