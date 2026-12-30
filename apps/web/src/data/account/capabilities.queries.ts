import { workspaceExtensions } from '../edition-extensions'
import { useQuery } from '@tanstack/react-query'
import { getPing, type GetPingResponse } from '@memohai/sdk'
import { dataPlaneTeamHeaders, useCurrentTeamId } from '../transport/client'
import { QUERY_KEY_HEADS } from '../sync/query-keys'

export interface ServerCapabilities {
  readonly snapshotSupported: boolean
  readonly cloudRuntime: boolean
  readonly connectors: boolean
  readonly managedTitleModel: boolean
  readonly defaultChatModel: string
  readonly defaultChatEffort: string
  readonly serverVersion: string
  readonly commitHash: string
  readonly containerBackend: string
  readonly raw: GetPingResponse | undefined
}

export const DEFAULT_SERVER_CAPABILITIES: ServerCapabilities = {
  snapshotSupported: true,
  cloudRuntime: false,
  connectors: false,
  managedTitleModel: false,
  defaultChatModel: '',
  defaultChatEffort: '',
  serverVersion: '',
  commitHash: '',
  containerBackend: '',
  raw: undefined,
}

export const capabilitiesKeys = {
  all: [QUERY_KEY_HEADS.capabilities] as const,
  ping: (teamId: string) => [QUERY_KEY_HEADS.capabilities, 'ping', teamId] as const,
}

export function normalizeServerCapabilities(data: GetPingResponse | undefined): ServerCapabilities {
  if (!data) return DEFAULT_SERVER_CAPABILITIES
  return {
    snapshotSupported: data.snapshot_supported !== false,
    cloudRuntime: false,
    connectors: data.connectors === true,
    managedTitleModel: false,
    defaultChatModel: '',
    defaultChatEffort: '',
    ...workspaceExtensions().capabilities?.(data),
    serverVersion: data.version ?? '',
    commitHash: data.commit_hash ?? '',
    containerBackend: data.container_backend ?? '',
    raw: data,
  }
}

export async function fetchServerCapabilities(
  signal?: AbortSignal,
  teamId?: string,
): Promise<ServerCapabilities> {
  const { data } = await getPing({
    headers: dataPlaneTeamHeaders(teamId),
    signal,
    throwOnError: true,
  })
  return normalizeServerCapabilities(data)
}

export function useServerCapabilitiesQuery(options: { enabled?: boolean; teamId?: string } = {}) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: capabilitiesKeys.ping(teamId),
    queryFn: ({ signal }) => fetchServerCapabilities(signal, teamId),
    enabled: options.enabled ?? true,
    staleTime: 5 * 60_000,
    placeholderData: (previous) => previous,
  })
}
