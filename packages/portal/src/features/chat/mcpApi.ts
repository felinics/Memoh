import {
  createClient,
  McpOwnerScope,
  McpServerStatus,
  McpService,
  McpTransport,
  type McpServer,
  type McpTool,
} from '@memoh/api-sdk';
import { skipToken, useQuery } from '@tanstack/react-query';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { portalTransport } from '#shared/api/transport';
import { useActiveTenantId, useActiveTenantUserId } from '#shared/session/tenantStore';
import { readForTenant } from './chatHistory';

export type { McpServer, McpTool };
export { McpOwnerScope, McpServerStatus, McpTransport };

export const mcpClient = createClient(McpService, portalTransport);

export function mcpServersKey(tenantId: string | null, userId: string | null) {
  return [...portalQueryKeys.currentTenant(tenantId), 'mcpServers', userId] as const;
}

export function mcpServerDetailKey(tenantId: string | null, userId: string | null, serverId: string | undefined) {
  return [...mcpServersKey(tenantId, userId), 'detail', serverId] as const;
}

export function useMcpServers() {
  const tenantId = useActiveTenantId();
  const userId = useActiveTenantUserId();
  return useQuery({
    queryKey: mcpServersKey(tenantId, userId),
    queryFn:
      tenantId && userId
        ? ({ signal }) =>
            readForTenant({ tenantId, userId }, signal, async (options) => {
              const resp = await mcpClient.listMcpServers({}, options);
              return resp.items;
            })
        : skipToken,
  });
}

export function useMcpServerDetail(serverId: string | undefined) {
  const tenantId = useActiveTenantId();
  const userId = useActiveTenantUserId();
  return useQuery({
    queryKey: mcpServerDetailKey(tenantId, userId, serverId),
    queryFn:
      tenantId && userId && serverId
        ? ({ signal }) =>
            readForTenant({ tenantId, userId }, signal, (options) =>
              mcpClient.getMcpServer({ target: { serverId } }, options),
            )
        : skipToken,
  });
}

export function parseArgLines(raw: string): string[] {
  return raw
    .split('\n')
    .map((line) => line.trim())
    .filter(Boolean);
}
