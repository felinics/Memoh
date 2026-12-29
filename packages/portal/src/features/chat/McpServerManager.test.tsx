import { create } from '@bufbuild/protobuf';
import { McpOwnerScope, McpServerSchema, McpServerStatus, McpService, McpTransport } from '@memoh/api-sdk';
import { QueryClient } from '@tanstack/react-query';
import { cleanup, fireEvent, screen, waitFor, within } from '@testing-library/react';
import { toast } from 'sonner';
import { afterEach, expect, it, vi } from 'vitest';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { renderWithPortalProviders } from '#shared/api/testProviders';
import { getMessages } from '#shared/i18n';
import { setActiveTenantId } from '#shared/session/tenantStore';
import { McpServerManager } from './McpServerManager';
import { mcpClient, mcpServersKey } from './mcpApi';

const m = getMessages();
const methods = McpService.method;
const teamKey = portalQueryKeys.currentTenant('team');
const permissions = ['agentsession:chat:use', 'llmrequests:providers:write'];
const server = create(McpServerSchema, {
  id: 'server-1',
  name: 'docs',
  enabled: true,
  ownerScope: McpOwnerScope.USER,
  transport: McpTransport.STREAMABLE_HTTP,
  transportConfig: { case: 'streamableHttp', value: { url: 'https://example.org/private?key=hidden' } },
  status: McpServerStatus.FAILED,
  lastError: 'upstream secret',
});

function manager(items = [server], myRole = 'ADMIN', grants = permissions) {
  setActiveTenantId('team', { userId: 'user' });
  const client = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity, retry: false } } });
  client.setQueryData(portalQueryKeys.me, { user: { id: 'user' } });
  client.setQueryData(teamKey, { myRole, permissions: grants });
  client.setQueryData(mcpServersKey('team', 'user'), items);
  vi.spyOn(mcpClient, 'listMcpServers').mockResolvedValue(create(methods.listMcpServers.output, { items }));
  renderWithPortalProviders(<McpServerManager />, client);
  return client;
}

afterEach(() => {
  cleanup();
  setActiveTenantId(null);
  vi.restoreAllMocks();
});

function click(name: string) {
  fireEvent.click(screen.getByRole('button', { name }));
}

function fill(label: string, value: string) {
  fireEvent.change(screen.getByLabelText(label), { target: { value } });
}

async function addServer() {
  click(m.mcp_add());
  await screen.findByRole('dialog');
  fill(m.mcp_field_name(), 'docs');
}

it('lets members inspect shared tools without exposing credentials, raw errors or write actions', async () => {
  const get = vi.spyOn(mcpClient, 'getMcpServer').mockResolvedValue(
    create(methods.getMcpServer.output, {
      tools: [{ name: 'lookup', description: 'Find documents' }],
    }),
  );
  manager([{ ...server, ownerScope: McpOwnerScope.TENANT, readOnly: true }], 'MEMBER', []);
  expect(screen.getByText(m.mcp_status_failed())).toBeTruthy();
  expect(screen.getByText('https://example.org')).toBeTruthy();
  expect(document.body.textContent).not.toMatch(/hidden|private|upstream secret/);
  for (const name of [m.mcp_reconnect(), m.mcp_disable(), m.mcp_moveToPersonal(), m.common_delete()]) {
    expect(screen.queryByRole('button', { name })).toBeNull();
  }
  click(m.mcp_tools());
  expect(await screen.findByText('lookup')).toBeTruthy();
  expect(get).toHaveBeenCalledWith({ target: { serverId: server.id } }, expect.anything());
});

it('allows personal management but not team writes without the provider permission', async () => {
  manager([server, { ...server, id: 'team-server', ownerScope: McpOwnerScope.TENANT }], 'ADMIN', []);
  expect(screen.getAllByRole('button', { name: m.common_delete() })).toHaveLength(1);
  expect(screen.queryByText(m.mcp_shareToTeam())).toBeNull();
  expect(screen.queryByText(m.mcp_moveToPersonal())).toBeNull();
  await addServer();
  expect(screen.getByLabelText(m.mcp_field_scope()).hasAttribute('disabled')).toBe(true);
  expect(screen.queryByRole('option', { name: m.mcp_scope_tenant() })).toBeNull();
});

it.each([McpOwnerScope.USER, McpOwnerScope.TENANT])(
  'confirms transfer from scope %s before sending the stable server ID',
  async (ownerScope) => {
    const transfer = vi
      .spyOn(mcpClient, 'transferMcpServerScope')
      .mockResolvedValue(create(methods.transferMcpServerScope.output));
    manager([{ ...server, ownerScope }]);
    const sharing = ownerScope === McpOwnerScope.USER;
    const label = sharing ? m.mcp_shareToTeam() : m.mcp_moveToPersonal();
    click(label);
    const alert = within(await screen.findByRole('alertdialog'));
    expect(alert.getByText(sharing ? m.mcp_shareDesc() : m.mcp_personalDesc())).toBeTruthy();
    fireEvent.click(alert.getByRole('button', { name: m.common_cancel() }));
    expect(transfer).not.toHaveBeenCalled();
    click(label);
    fireEvent.click(within(await screen.findByRole('alertdialog')).getByRole('button', { name: label }));
    await waitFor(() =>
      expect(transfer).toHaveBeenCalledWith(
        { target: { serverId: server.id }, targetScope: sharing ? McpOwnerScope.TENANT : McpOwnerScope.USER },
        expect.anything(),
      ),
    );
    await waitFor(() => expect(mcpClient.listMcpServers).toHaveBeenCalled());
  },
);

it('dismisses pending confirmation on permission loss and respects server read-only flags even for admins', async () => {
  const client = manager();
  click(m.mcp_shareToTeam());
  await screen.findByRole('alertdialog');
  client.setQueryData(teamKey, { myRole: 'MEMBER', permissions: [] });
  await waitFor(() => expect(screen.queryByRole('alertdialog')).toBeNull());
  expect(screen.queryByText(m.mcp_shareToTeam())).toBeNull();
  client.setQueryData(teamKey, { myRole: 'OWNER', permissions });
  client.setQueryData(mcpServersKey('team', 'user'), [{ ...server, readOnly: true }]);
  await waitFor(() => expect(screen.queryByText(m.common_delete())).toBeNull());
  expect(screen.queryByText(m.mcp_shareToTeam())).toBeNull();
});

it('does not silently create a personal server after team write permission is revoked', async () => {
  const client = manager([]);
  const add = vi.spyOn(mcpClient, 'createMcpServer').mockResolvedValue(create(methods.createMcpServer.output));
  await addServer();
  fill(m.mcp_field_url(), 'https://example.org/mcp');
  fill(m.mcp_field_scope(), 'tenant');
  fireEvent.click(screen.getByLabelText(m.mcp_confirmShare()));
  const save = screen.getByRole('button', { name: m.common_save() });
  expect(save.hasAttribute('disabled')).toBe(false);
  client.setQueryData(teamKey, { myRole: 'MEMBER', permissions: [] });
  await waitFor(() => expect(save.hasAttribute('disabled')).toBe(true));
  expect(screen.getByLabelText(m.mcp_field_scope())).toHaveProperty('value', 'tenant');
  expect(screen.getByLabelText(m.mcp_confirmShare())).toHaveProperty('checked', false);
  expect(add).not.toHaveBeenCalled();
});

it('disables a personal server by ID and waits for confirmation before deleting it', async () => {
  manager([server], 'MEMBER', []);
  const toggle = vi
    .spyOn(mcpClient, 'setMcpServerEnabled')
    .mockResolvedValue(create(methods.setMcpServerEnabled.output));
  const remove = vi.spyOn(mcpClient, 'deleteMcpServer').mockResolvedValue(create(methods.deleteMcpServer.output));
  vi.mocked(mcpClient.listMcpServers).mockResolvedValueOnce(
    create(methods.listMcpServers.output, {
      items: [{ ...server, enabled: false, status: McpServerStatus.DISABLED }],
    }),
  );
  click(m.mcp_disable());
  await screen.findByRole('button', { name: m.mcp_enable() });
  expect(toggle).toHaveBeenCalledWith({ target: { serverId: server.id }, enabled: false }, expect.anything());
  expect(screen.getByRole('button', { name: m.mcp_reconnect() }).hasAttribute('disabled')).toBe(true);
  click(m.common_delete());
  const alert = within(await screen.findByRole('alertdialog'));
  expect(remove).not.toHaveBeenCalled();
  fireEvent.click(alert.getByRole('button', { name: m.common_delete() }));
  await waitFor(() => expect(remove).toHaveBeenCalledWith({ target: { serverId: server.id } }, expect.anything()));
});

it('requires team consent and sends masked credentials only in the HTTP request', async () => {
  const client = manager([]);
  const add = vi.spyOn(mcpClient, 'createMcpServer').mockResolvedValue(create(methods.createMcpServer.output));
  await addServer();
  fill(m.mcp_field_scope(), 'tenant');
  fill(m.mcp_field_url(), 'https://example.org/mcp');
  for (const label of [m.mcp_field_bearer(), m.mcp_value()]) {
    const input = screen.getByLabelText(label);
    expect(input.getAttribute('type')).toBe('password');
    expect(input.getAttribute('autocomplete')).toBe('new-password');
  }
  fill(m.mcp_field_bearer(), 'private-token');
  fill(m.mcp_key(), 'X-Api-Key');
  fill(m.mcp_value(), 'private-header==');
  expect(screen.getByRole('button', { name: m.common_save() }).hasAttribute('disabled')).toBe(true);
  fireEvent.click(screen.getByLabelText(m.mcp_confirmShare()));
  click(m.common_save());
  await waitFor(() =>
    expect(add).toHaveBeenCalledWith(
      {
        name: 'docs',
        description: '',
        enabled: true,
        ownerScope: McpOwnerScope.TENANT,
        transportConfig: {
          case: 'streamableHttp',
          value: {
            url: 'https://example.org/mcp',
            bearerToken: 'private-token',
            headers: { 'x-api-key': 'private-header==' },
          },
        },
      },
      expect.anything(),
    ),
  );
  expect(
    JSON.stringify(
      client
        .getMutationCache()
        .getAll()
        .map((entry) => entry.state.variables),
    ),
  ).not.toMatch(/private-token|private-header/);
  await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
});

it('clears HTTP secrets on transport changes and preserves stdio arguments and environment values', async () => {
  manager([], 'MEMBER', []);
  const add = vi.spyOn(mcpClient, 'createMcpServer').mockResolvedValue(create(methods.createMcpServer.output));
  await addServer();
  fill(m.mcp_field_bearer(), 'must-not-leak');
  fill(m.mcp_value(), 'must-not-leak');
  fill(m.mcp_field_transport(), 'stdio');
  expect(screen.queryByDisplayValue('must-not-leak')).toBeNull();
  fill(m.mcp_field_workspaceId(), 'workspace');
  fill(m.mcp_field_command(), 'node');
  fill(m.mcp_field_args(), 'server.js\n\n--path=two words');
  fill(m.mcp_field_cwd(), 'tools');
  fill(m.mcp_key(), 'API_KEY');
  fill(m.mcp_value(), ' abc== ');
  fireEvent.click(screen.getByLabelText(m.mcp_field_enabled()));
  click(m.common_save());
  await waitFor(() =>
    expect(add).toHaveBeenCalledWith(
      {
        name: 'docs',
        description: '',
        enabled: false,
        ownerScope: McpOwnerScope.USER,
        transportConfig: {
          case: 'stdio',
          value: {
            workspaceId: 'workspace',
            command: 'node',
            args: ['server.js', '--path=two words'],
            workingDirectory: 'tools',
            env: { API_KEY: ' abc== ' },
          },
        },
      },
      expect.anything(),
    ),
  );
});

it('rejects duplicate HTTP names and localizes submission failures without leaking backend text', async () => {
  manager([]);
  const add = vi.spyOn(mcpClient, 'createMcpServer').mockRejectedValue(new Error('sensitive response'));
  await addServer();
  fill(m.mcp_field_url(), 'https://example.org/mcp');
  fill(m.mcp_key(), 'Header');
  click(m.mcp_addRow());
  fireEvent.change(screen.getAllByLabelText(m.mcp_key())[1], { target: { value: 'header' } });
  click(m.common_save());
  expect(await screen.findByText(m.mcp_invalidKey())).toBeTruthy();
  expect(add).not.toHaveBeenCalled();
  fireEvent.click(screen.getAllByRole('button', { name: m.mcp_removeRow() })[1]);
  click(m.common_save());
  await waitFor(() => expect(add).toHaveBeenCalledTimes(1));
  await waitFor(() => expect(screen.getByRole('alert').textContent).not.toBe(m.mcp_invalidKey()));
  expect(document.body.textContent).not.toContain('sensitive response');
});

it('reports a failed reconnect even when the RPC succeeded, then reloads server status', async () => {
  manager();
  const failure = vi.spyOn(toast, 'error');
  const success = vi.spyOn(toast, 'success');
  vi.spyOn(mcpClient, 'reconnectMcpServer').mockResolvedValue(create(methods.reconnectMcpServer.output, { server }));
  click(m.mcp_reconnect());
  await waitFor(() => expect(failure).toHaveBeenCalledWith(m.mcp_toast_reconnectFailed()));
  expect(success).not.toHaveBeenCalled();
  expect(mcpClient.listMcpServers).toHaveBeenCalledTimes(1);
});
