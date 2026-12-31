import { useQueries, useQuery, type QueryClient } from '@tanstack/react-query'
import {
  deleteBotsByBotIdContainer,
  deleteBotsByBotIdContainerBrowserSessionsBySessionId,
  deleteBotsByBotIdContainerDisplaySessionsBySessionId,
  deleteBotsByBotIdContainerSkills,
  deleteBotsByBotIdWorkdirsByWorkdirId,
  getBotsByBotIdContainer,
  getBotsByBotIdContainerDisplay,
  getBotsByBotIdContainerDisplaySessions,
  getBotsByBotIdContainerFs,
  getBotsByBotIdContainerFsDownload,
  getBotsByBotIdContainerFsList,
  getBotsByBotIdContainerFsRead,
  getBotsByBotIdContainerMetrics,
  getBotsByBotIdContainerRebuild,
  getBotsByBotIdContainerRebuildOptions,
  getBotsByBotIdContainerSkills,
  getBotsByBotIdContainerSnapshots,
  getBotsByBotIdContainerTerminal,
  getBotsByBotIdSkillsCatalog,
  getBotsByBotIdWorkdirs,
  getBotsByBotIdWorkdirsByWorkdirIdGitBranch,
  getBotsByBotIdWorkdirsDirectories,
  getBotsByBotIdWorkspaceTargets,
  getWorkspaceClasses,
  getWorkspaceResourceUsage,
  patchBotsByBotIdWorkdirsByWorkdirId,
  postBotsByBotIdContainerBrowserSessions,
  postBotsByBotIdContainerBrowserSessionsBySessionIdKeepalive,
  postBotsByBotIdContainerDataRestore,
  postBotsByBotIdContainerDisplayPrepare,
  postBotsByBotIdContainerDisplayRuntimeSession,
  postBotsByBotIdContainerDisplayWebrtcOffer,
  postBotsByBotIdContainerFsMkdir,
  postBotsByBotIdContainerFsRename,
  postBotsByBotIdContainerFsWrite,
  postBotsByBotIdContainerRebuild,
  postBotsByBotIdContainerRebuildActions,
  postBotsByBotIdContainerRemovalCancel,
  postBotsByBotIdContainerSkills,
  postBotsByBotIdContainerSkillsActions,
  postBotsByBotIdContainerSnapshots,
  postBotsByBotIdContainerSnapshotsRollback,
  postBotsByBotIdContainerStart,
  postBotsByBotIdContainerStop,
  postBotsByBotIdWorkdirs,
  postBotsByBotIdWorkdirsByWorkdirIdGitBranch,
  putBotsByBotIdContainerMetrics,
  putBotsByBotIdWorkspaceTargetsByTargetIdToolApproval,
  putBotsByBotIdWorkspaceTargetsPrimary,
  type ContainerResourceClass,
  type DeleteBotsByBotIdContainerData,
  type DeleteBotsByBotIdContainerSkillsData,
  type GetBotsByBotIdContainerFsData,
  type GetBotsByBotIdContainerFsDownloadData,
  type GetBotsByBotIdContainerFsListData,
  type GetBotsByBotIdContainerFsReadData,
  type GetBotsByBotIdSkillsCatalogData,
  type GetBotsByBotIdWorkdirsData,
  type GetBotsByBotIdWorkdirsDirectoriesData,
  type HandlersCreateContainerResponse,
  type HandlersFsOpResponse,
  type HandlersFsUploadResponse,
  type PatchBotsByBotIdWorkdirsByWorkdirIdData,
  type PostBotsByBotIdContainerBrowserSessionsData,
  type PostBotsByBotIdContainerData,
  type PostBotsByBotIdContainerDataRestoreData,
  type PostBotsByBotIdContainerDisplayPrepareData,
  type PostBotsByBotIdContainerDisplayWebrtcOfferData,
  type PostBotsByBotIdContainerFsMkdirData,
  type PostBotsByBotIdContainerFsRenameData,
  type PostBotsByBotIdContainerFsWriteData,
  type GetBotsByBotIdContainerFsReadResponse,
  type PostBotsByBotIdContainerRebuildActionsData,
  type PostBotsByBotIdContainerRebuildData,
  type PostBotsByBotIdContainerSkillsActionsData,
  type PostBotsByBotIdContainerSkillsData,
  type PostBotsByBotIdContainerSnapshotsData,
  type PostBotsByBotIdContainerSnapshotsRollbackData,
  type PostBotsByBotIdWorkdirsByWorkdirIdGitBranchData,
  type PostBotsByBotIdWorkdirsData,
  type PostBotsByBotIdWorkdirsResponse,
  type PutBotsByBotIdContainerMetricsData,
  type PutBotsByBotIdWorkspaceTargetsByTargetIdToolApprovalData,
  type PutBotsByBotIdWorkspaceTargetsPrimaryData,
} from '@memohai/sdk'
import { getBrowserHost } from '@/infra/browser-host'
import { getMessages } from '@/infra/i18n'
import { appQueryClient } from '../sync/query-client'
import { uploadWithProgress, type UploadProgress } from '../transport/binary'
import {
  dataPlaneTeamHeaders,
  getCurrentTeamId,
  getPublicOrigin,
  hasWorkspaceScope,
  platformApiUrl,
  requestWsTicket,
  sdkClient,
  sdkWebSocketUrl,
  useCurrentTeamId,
  withWsTicket,
} from '../transport/client'
import { currentWorkspaceSessionKey, verifyWorkspaceActor } from '../account/workspace-session'
import { apiErrorCorrelation, apiErrorStatus, resolveApiErrorMessage, UserFacingError } from '../transport/errors'
import { pollUntil, type PollUntilOutcome } from '../sync/polling'
import { QUERY_KEY_HEADS } from '../sync/query-keys'
import { createScopedMutation } from '../sync/scoped-mutation'
import { isSSEErrorEvent, openJsonSseStream, type SSEErrorEvent } from '../transport/sse'

export interface ContainerSseEvent {
  type: string
  [key: string]: unknown
}

export interface ContainerCreateLayerStatus {
  ref: string
  offset: number
  total: number
}

export type ContainerCreateStreamEvent =
  | { type: 'pulling'; image: string }
  | { type: 'pull_progress'; layers: ContainerCreateLayerStatus[] }
  | { type: 'pull_skipped'; image: string; message?: string }
  | { type: 'pull_delegated'; image: string; message?: string }
  | { type: 'creating' }
  | { type: 'restoring' }
  | { type: 'complete'; container: HandlersCreateContainerResponse }
  | SSEErrorEvent

function isLayerStatus(value: unknown): value is ContainerCreateLayerStatus {
  return (
    Boolean(value)
    && typeof value === 'object'
    && typeof (value as { ref?: unknown }).ref === 'string'
    && typeof (value as { offset?: unknown }).offset === 'number'
    && typeof (value as { total?: unknown }).total === 'number'
  )
}

export function containerLayerProgressPercent(
  layers: ContainerCreateLayerStatus[] | null | undefined,
): number {
  if (!layers || layers.length === 0) return 0
  let totalOffset = 0
  let totalSize = 0
  for (const layer of layers) {
    totalOffset += layer.offset
    totalSize += layer.total
  }
  return totalSize > 0 ? Math.round((totalOffset / totalSize) * 100) : 0
}

export function isContainerCreateStreamEvent(value: unknown): value is ContainerCreateStreamEvent {
  if (!value || typeof value !== 'object') return false
  const event = value as Record<string, unknown>
  switch (event.type) {
    case 'pulling':
      return typeof event.image === 'string'
    case 'pull_progress':
      return Array.isArray(event.layers) && event.layers.every(isLayerStatus)
    case 'pull_skipped':
    case 'pull_delegated':
      return (
        typeof event.image === 'string'
        && (event.message === undefined || typeof event.message === 'string')
      )
    case 'creating':
    case 'restoring':
      return true
    case 'complete':
      return Boolean(event.container) && typeof event.container === 'object'
    case 'error':
      return isSSEErrorEvent(event)
    default:
      return false
  }
}

function isContainerSseEvent(value: unknown): value is ContainerSseEvent {
  return Boolean(value && typeof value === 'object' && typeof (value as Record<string, unknown>).type === 'string')
}

export type ComputerClass = Required<ContainerResourceClass>

export function filterValidComputerClasses(
  items: readonly ContainerResourceClass[] | null | undefined,
): ComputerClass[] {
  return (items ?? []).filter(
    (item): item is ComputerClass =>
      typeof item.code === 'string'
      && Boolean(item.code)
      && typeof item.name === 'string'
      && typeof item.cpu_millicores === 'number'
      && item.cpu_millicores > 0
      && item.cpu_millicores <= 8000
      && typeof item.memory_bytes === 'number'
      && item.memory_bytes > 0
      && item.memory_bytes <= 16 * 1024 ** 3,
  )
}

export const containerKeys = {
  all: [QUERY_KEY_HEADS.container] as const,
  detail: (teamId: string, botId: string) => [QUERY_KEY_HEADS.container, 'detail', teamId, botId] as const,
  snapshots: (teamId: string, botId: string) => [QUERY_KEY_HEADS.container, 'snapshots', teamId, botId] as const,
  metrics: (teamId: string, botId: string) => [QUERY_KEY_HEADS.container, 'metrics', teamId, botId] as const,
  display: (teamId: string, botId: string) => [QUERY_KEY_HEADS.container, 'display', teamId, botId] as const,
  displaySessions: (teamId: string, botId: string) =>
    [QUERY_KEY_HEADS.container, 'display-sessions', teamId, botId] as const,
  terminal: (teamId: string, botId: string) =>
    [QUERY_KEY_HEADS.container, 'terminal', teamId, botId] as const,
  rebuild: (teamId: string, botId: string) => [QUERY_KEY_HEADS.container, 'rebuild', teamId, botId] as const,
  rebuildOptions: (teamId: string, botId: string) => [QUERY_KEY_HEADS.container, 'rebuild-options', teamId, botId] as const,
  fsAll: (teamId: string, botId: string) =>
    [QUERY_KEY_HEADS.container, 'fs-list', teamId, botId] as const,
  fsStat: (teamId: string, botId: string, path: string, computerId?: string) =>
    [QUERY_KEY_HEADS.container, 'fs-stat', teamId, botId, path, ...(computerId ? [computerId] : [])] as const,
  fsList: (teamId: string, botId: string, path: string, computerId: string) =>
    [QUERY_KEY_HEADS.container, 'fs-list', teamId, botId, path, computerId] as const,
  fsRead: (teamId: string, botId: string, path: string, computerId?: string) =>
    [QUERY_KEY_HEADS.containerFsText, teamId, botId, path, ...(computerId ? [computerId] : [])] as const,
  fsBlob: (teamId: string, botId: string, path: string, computerId: string) =>
    [QUERY_KEY_HEADS.containerFsBlob, teamId, botId, path, computerId] as const,
  skills: (teamId: string, botId: string) =>
    [QUERY_KEY_HEADS.container, 'skills', teamId, botId] as const,
  skillsCatalog: (teamId: string, botId: string, query?: GetBotsByBotIdSkillsCatalogData['query']) =>
    [QUERY_KEY_HEADS.container, 'skills-catalog', teamId, botId, query ?? {}] as const,
  workdirs: (teamId: string, botId: string, query?: GetBotsByBotIdWorkdirsData['query']) =>
    [QUERY_KEY_HEADS.container, 'workdirs', teamId, botId, query ?? {}] as const,
  workdirsAll: (teamId: string, botId: string) =>
    [QUERY_KEY_HEADS.container, 'workdirs', teamId, botId] as const,
  workdirDirectories: (
    teamId: string,
    botId: string,
    query?: GetBotsByBotIdWorkdirsDirectoriesData['query'],
  ) => [QUERY_KEY_HEADS.container, 'workdir-directories', teamId, botId, query ?? {}] as const,
  workdirGitBranch: (teamId: string, botId: string, workdirId: string) =>
    [QUERY_KEY_HEADS.container, 'workdir-git-branch', teamId, botId, workdirId] as const,
  workspaceTargets: (teamId: string, botId: string) =>
    [QUERY_KEY_HEADS.botWorkspaceTargets, teamId, botId] as const,
  workspaceClasses: (teamId: string) =>
    [QUERY_KEY_HEADS.container, 'workspace-classes', teamId] as const,
  workspaceResourceUsage: (teamId: string) =>
    [QUERY_KEY_HEADS.container, 'workspace-resource-usage', teamId] as const,
}

export function openContainerCreateStream(
  botId: string,
  body: PostBotsByBotIdContainerData['body'],
  options: { signal?: AbortSignal; teamId?: string } = {},
) {
  return openJsonSseStream<ContainerSseEvent>({
    signal: options.signal,
    invalidEventMessage: 'Invalid container stream event',
    failureMessage: 'Container creation stream failed',
    isEvent: isContainerSseEvent,
    open: (request) =>
      sdkClient.sse.post<ContainerSseEvent>({
        url: '/bots/{bot_id}/container',
        path: { bot_id: botId },
        body,
        headers: {
          ...dataPlaneTeamHeaders(options.teamId),
          ...request.headers,
          'Content-Type': 'application/json',
        },
        signal: request.signal,
        fetch: request.fetch,
        onSseError: request.onSseError,
        responseValidator: request.responseValidator,
        sseMaxRetryAttempts: request.sseMaxRetryAttempts,
      }),
  })
}

export function openDisplayPrepareStream(
  botId: string,
  body?: PostBotsByBotIdContainerDisplayPrepareData['body'],
  options: { signal?: AbortSignal; teamId?: string } = {},
) {
  return openJsonSseStream<ContainerSseEvent>({
    signal: options.signal,
    invalidEventMessage: 'Invalid display prepare event',
    failureMessage: 'Display preparation stream failed',
    isEvent: isContainerSseEvent,
    open: (request) =>
      postBotsByBotIdContainerDisplayPrepare({
        path: { bot_id: botId },
        body,
        headers: {
          ...dataPlaneTeamHeaders(options.teamId),
          ...request.headers,
        },
        signal: request.signal,
        fetch: request.fetch,
        onSseError: request.onSseError,
        responseValidator: request.responseValidator,
        sseMaxRetryAttempts: request.sseMaxRetryAttempts,
      }) as Promise<{ stream: unknown }>,
  })
}

export async function validateWorkspaceDownload(response: Response, blob: unknown, archive: boolean): Promise<Blob> {
  // A login page can also be HTTP 200. A regular file, including HTML, can
  // legitimately be empty. The file service marks every download as attachment.
  if (response.status !== 200 || !(blob instanceof Blob)
    || !/^attachment\b/i.test(response.headers.get('Content-Disposition') ?? '')) {
    throw new Error('Invalid workspace download response')
  }
  if (archive) {
    const header = new Uint8Array(await blob.slice(0, 3).arrayBuffer())
    if (blob.size < 18 || header[0] !== 0x1f || header[1] !== 0x8b || header[2] !== 8) {
      throw new Error('Invalid workspace archive')
    }
  }
  return blob
}

export async function downloadContainerFile(
  botId: string,
  query: GetBotsByBotIdContainerFsDownloadData['query'],
  options: { signal?: AbortSignal; teamId?: string } = {},
): Promise<Blob> {
  const { data, response } = await getBotsByBotIdContainerFsDownload({
    path: { bot_id: botId },
    query,
    parseAs: 'blob',
    headers: dataPlaneTeamHeaders(options.teamId),
    signal: options.signal,
    throwOnError: true,
  })
  return validateWorkspaceDownload(response, data, false)
}

export function useContainerQuery(
  botId: string,
  options: {
    enabled?: boolean
    teamId?: string
    refetchInterval?: number | false
    refetchIntervalInBackground?: boolean
  } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: containerKeys.detail(teamId, botId),
    queryFn: async ({ signal }) =>
      (await getBotsByBotIdContainer({ path: { bot_id: botId }, headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    enabled: (options.enabled ?? true) && Boolean(botId) && hasWorkspaceScope(teamId),
    refetchInterval: options.refetchInterval,
    refetchIntervalInBackground: options.refetchIntervalInBackground,
  })
}

export function useContainerSnapshotsQuery(botId: string, options: { enabled?: boolean; teamId?: string } = {}) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: containerKeys.snapshots(teamId, botId),
    queryFn: async ({ signal }) =>
      (await getBotsByBotIdContainerSnapshots({ path: { bot_id: botId }, headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    enabled: (options.enabled ?? true) && Boolean(botId) && hasWorkspaceScope(teamId),
  })
}

export function useContainerMetricsQuery(
  botId: string,
  options: {
    enabled?: boolean
    teamId?: string
    refetchInterval?: number | false
    refetchIntervalInBackground?: boolean
  } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: containerKeys.metrics(teamId, botId),
    queryFn: async ({ signal }) =>
      (await getBotsByBotIdContainerMetrics({ path: { bot_id: botId }, headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    enabled: (options.enabled ?? true) && Boolean(botId) && hasWorkspaceScope(teamId),
    refetchInterval: options.refetchInterval,
    refetchIntervalInBackground: options.refetchIntervalInBackground,
  })
}

export function useContainerDisplayQuery(
  botId: string,
  options: {
    enabled?: boolean
    teamId?: string
    refetchInterval?: number | false
    refetchIntervalInBackground?: boolean
  } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: containerKeys.display(teamId, botId),
    queryFn: async ({ signal }) =>
      (await getBotsByBotIdContainerDisplay({ path: { bot_id: botId }, headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    enabled: (options.enabled ?? true) && Boolean(botId) && hasWorkspaceScope(teamId),
    refetchInterval: options.refetchInterval,
    refetchIntervalInBackground: options.refetchIntervalInBackground,
  })
}

export function useContainerRebuildQuery(
  botId: string,
  options: {
    enabled?: boolean
    teamId?: string
    refetchInterval?: number | false
    refetchIntervalInBackground?: boolean
  } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: containerKeys.rebuild(teamId, botId),
    queryFn: async ({ signal }) =>
      (await getBotsByBotIdContainerRebuild({ path: { bot_id: botId }, headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    enabled: (options.enabled ?? true) && Boolean(botId) && hasWorkspaceScope(teamId),
    refetchInterval: options.refetchInterval,
    refetchIntervalInBackground: options.refetchIntervalInBackground,
  })
}

export function useContainerRebuildOptionsQuery(botId: string, options: { enabled?: boolean; teamId?: string } = {}) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: containerKeys.rebuildOptions(teamId, botId),
    queryFn: async ({ signal }) =>
      (await getBotsByBotIdContainerRebuildOptions({ path: { bot_id: botId }, headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    enabled: (options.enabled ?? true) && Boolean(botId) && hasWorkspaceScope(teamId),
  })
}

// Match resolveContainerPath in the file manager. Requests can be relative
// or use backslashes, but the server returns cleaned, absolute POSIX paths.
function resolveContainerPath(raw: string): string {
  const parts: string[] = []
  for (const part of raw.replace(/^\p{White_Space}+|\p{White_Space}+$/gu, '').split(/[/\\]/)) {
    if (!part || part === '.') continue
    if (part === '..') parts.pop()
    else parts.push(part)
  }
  return '/' + parts.join('/')
}

// Invalidating a query leaves the previous occupant's bytes and revision
// readable until the refetch finishes. Reset them before a tab can reopen.
export function resetWorkspaceFileReads(
  client: QueryClient,
  teamId: string,
  botId: string,
  computerId: string,
  paths: readonly string[],
) {
  if (!paths.length) return
  const roots = new Set(paths.map(resolveContainerPath))
  void client.resetQueries({
    predicate: ({ queryKey }) => {
      let team: unknown
      let bot: unknown
      let rawPath: unknown
      let computer: unknown
      const [head, second] = queryKey
      if (head === QUERY_KEY_HEADS.containerFsText || head === QUERY_KEY_HEADS.containerFsBlob) {
        [, team, bot, rawPath, computer] = queryKey
      } else if (head === QUERY_KEY_HEADS.container && second === 'fs-stat') {
        [, , team, bot, rawPath, computer] = queryKey
      } else {
        return false
      }
      if (team !== teamId || bot !== botId || computer !== computerId || typeof rawPath !== 'string') return false
      // A directory operation also replaces its children. Walk ancestors
      // instead of scanning a large upload batch for every cached file.
      if (roots.has('/')) return true
      let path = resolveContainerPath(rawPath)
      while (path) {
        if (roots.has(path)) return true
        path = path.slice(0, path.lastIndexOf('/'))
      }
      return false
    },
  })
}

function containerFsListQuery(botId: string, teamId: string, dirPath: string, computerId: string) {
  return {
    queryKey: containerKeys.fsList(teamId, botId, dirPath, computerId),
    queryFn: async ({ signal }: { signal: AbortSignal }) => {
      const [result] = await Promise.all([
        getBotsByBotIdContainerFsList({ path: { bot_id: botId }, query: { path: dirPath }, headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true }),
        verifyFileComputer(botId, teamId, computerId),
      ])
      const directory = resolveContainerPath(dirPath)
      if (result.response.status !== 200 || result.data?.path !== directory || !Array.isArray(result.data.entries)) {
        throw new UserFacingError(getMessages().bots_files_loadFailed())
      }
      // The tree displays the name but performs actions on the path. Each
      // entry must identify exactly one direct child of the requested directory.
      const prefix = directory === '/' ? '/' : directory + '/'
      const names = new Set<string>()
      const entries = result.data.entries.map((entry) => {
        const name = entry?.name
        const path = entry?.path
        if (typeof name !== 'string' || !name || name === '.' || name === '..'
          || name.includes('/') || name.includes('\0') || names.has(name)
          || typeof path !== 'string' || path !== prefix + name || typeof entry.isDir !== 'boolean'
          || (entry.size !== undefined && !Number.isFinite(entry.size))
          || (entry.modTime !== undefined && typeof entry.modTime !== 'string')) {
          throw new UserFacingError(getMessages().bots_files_loadFailed())
        }
        names.add(name)
        // A literal backslash or trailing whitespace is legal on disk but
        // would refer to a different path on the next request.
        return { ...entry, name, path, isDir: entry.isDir, addressable: resolveContainerPath(path) === path }
      })
      return { path: directory, entries }
    },
  }
}

export function useContainerFsListQuery(
  botId: string,
  query: GetBotsByBotIdContainerFsListData['query'],
  options: { computerId: string; enabled?: boolean; teamId?: string },
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    ...containerFsListQuery(botId, teamId, query?.path ?? '', options.computerId),
    enabled: (options.enabled ?? true) && Boolean(botId) && hasWorkspaceScope(teamId),
  })
}

/** Lists several directories of one computer at once, in the order given. */
export function useContainerFsListQueries(
  botId: string,
  dirPaths: readonly string[],
  options: { computerId: string; enabled?: boolean; teamId?: string },
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  const enabled = (options.enabled ?? true) && Boolean(botId) && hasWorkspaceScope(teamId)
  return useQueries({
    queries: dirPaths.map((dirPath) => ({
      ...containerFsListQuery(botId, teamId, dirPath, options.computerId),
      enabled,
    })),
  })
}

export function useContainerFsReadQuery(
  botId: string,
  query: GetBotsByBotIdContainerFsReadData['query'],
  options: { enabled?: boolean; teamId?: string; computerId: string },
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  const path = query?.path ?? ''
  return useQuery({
    queryKey: containerKeys.fsRead(teamId, botId, path, options.computerId),
    queryFn: async ({ signal }) => {
      const [result] = await Promise.all([
        getBotsByBotIdContainerFsRead({ path: { bot_id: botId }, query, headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true }),
        verifyFileComputer(botId, teamId, options.computerId),
      ])
      // An unrecognized response must never become an empty editor baseline.
      if (result.response.status !== 200 || result.data?.path !== resolveContainerPath(path)
        || typeof result.data.content !== 'string'
        || typeof result.data.revision !== 'string' || !result.data.revision.trim()) {
        throw new UserFacingError(getMessages().bots_files_readFailed())
      }
      return result.data
    },
    enabled: (options.enabled ?? true) && Boolean(botId) && Boolean(path) && hasWorkspaceScope(teamId),
  })
}

export type { WorkspaceWorkspaceTarget as WorkspaceTarget } from '@memohai/sdk'

async function fetchWorkspaceTargets(teamId: string, botId: string, signal: AbortSignal) {
  const { data } = await getBotsByBotIdWorkspaceTargets({
    path: { bot_id: botId },
    headers: dataPlaneTeamHeaders(teamId),
    signal,
    throwOnError: true,
  })
  if (!Array.isArray(data?.targets)
    || data.targets.some(item => typeof item?.target_id !== 'string' || !item.target_id.trim()
      || (item.name != null && typeof item.name !== 'string'))
    || new Set(data.targets.map(item => item.target_id)).size !== data.targets.length) {
    throw new UserFacingError(getMessages().chat_computerLookupFailed())
  }
  return data
}

export function primaryComputer(targets?: ReadonlyArray<{ primary?: boolean; target_id?: string }>) {
  const selected = targets?.filter(target => target.primary === true)
  return selected?.length === 1 ? selected[0]?.target_id?.trim() : undefined
}

// A file revision identifies its bytes. Two computers can have an identical
// file at the same path. Recheck the default separately before operating on it.
export async function verifyFileComputer(botId: string, teamId: string, expected: string) {
  if (!expected) throw new UserFacingError(getMessages().chat_computerLookupFailed())
  const data = await fetchWorkspaceTargets(teamId, botId, AbortSignal.timeout(10_000))
  const current = primaryComputer(data.targets)
  if (current !== expected) {
    void appQueryClient.invalidateQueries({ queryKey: containerKeys.workspaceTargets(teamId, botId) })
    throw new UserFacingError(current ? getMessages().bots_files_computerChanged() : getMessages().chat_computerLookupFailed())
  }
}

export function useWorkspaceTargetsQuery(
  botId: string,
  options: { enabled?: boolean; teamId?: string; refetchOnWindowFocus?: 'always' } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: containerKeys.workspaceTargets(teamId, botId),
    queryFn: ({ signal }) => fetchWorkspaceTargets(teamId, botId, signal),
    refetchOnWindowFocus: options.refetchOnWindowFocus ?? false,
    enabled: (options.enabled ?? true) && Boolean(botId) && hasWorkspaceScope(teamId),
  })
}

export function useFileComputer(botId: string, teamId: string, enabled = true) {
  const query = useWorkspaceTargetsQuery(botId, { teamId, enabled, refetchOnWindowFocus: 'always' })
  const id = primaryComputer(query.data?.targets) ?? ''
  const target = query.data?.targets?.find(item => item.target_id === id)
  return { id, target, unavailable: query.isError || (!id && !query.isPending), retry: query.refetch }
}

export function useWorkspaceClassesQuery(options: { enabled?: boolean; teamId?: string } = {}) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: containerKeys.workspaceClasses(teamId),
    queryFn: async ({ signal }) =>
      (await getWorkspaceClasses({ headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    enabled: (options.enabled ?? true) && hasWorkspaceScope(teamId),
    staleTime: 60_000,
  })
}

export function useWorkspaceResourceUsageQuery(options: { enabled?: boolean; teamId?: string } = {}) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: containerKeys.workspaceResourceUsage(teamId),
    queryFn: async ({ signal }) =>
      (await getWorkspaceResourceUsage({ headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    enabled: (options.enabled ?? true) && hasWorkspaceScope(teamId),
    staleTime: 60_000,
    retry: (failureCount, error) => apiErrorStatus(error) !== 404 && failureCount < 1,
    refetchOnWindowFocus: (query) => apiErrorStatus(query.state.error) !== 404,
  })
}

export const useStartContainerMutation = createScopedMutation<unknown, { botId: string; teamId?: string; scope?: string }>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, scope }, ctx) => {
    if (scope !== undefined) await verifyWorkspaceActor(scope, ctx.capturedTeamId)
    return (await postBotsByBotIdContainerStart({ path: { bot_id: botId }, headers: ctx.dataPlaneHeaders, throwOnError: true })).data
  },
  invalidateKeys: (teamId, _data, { botId }) => [
    containerKeys.detail(teamId, botId),
    containerKeys.metrics(teamId, botId),
    containerKeys.workspaceResourceUsage(teamId),
  ],
})

export const useStopContainerMutation = createScopedMutation<unknown, { botId: string; teamId?: string }>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId }, ctx) =>
    (await postBotsByBotIdContainerStop({ path: { bot_id: botId }, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
  invalidateKeys: (teamId, _data, { botId }) => [
    containerKeys.detail(teamId, botId),
    containerKeys.metrics(teamId, botId),
    containerKeys.workspaceResourceUsage(teamId),
  ],
})

export const useDeleteContainerMutation = createScopedMutation<
  unknown,
  { botId: string; query?: DeleteBotsByBotIdContainerData['query']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, query }, ctx) =>
    (await deleteBotsByBotIdContainer({
      path: { bot_id: botId },
      query,
      headers: ctx.dataPlaneHeaders,
      throwOnError: true,
    })).data,
  invalidateKeys: (teamId, _data, { botId }) => [
    containerKeys.detail(teamId, botId),
    containerKeys.metrics(teamId, botId),
    containerKeys.workspaceResourceUsage(teamId),
  ],
})

export const useCreateContainerSnapshotMutation = createScopedMutation<
  unknown,
  { botId: string; body: PostBotsByBotIdContainerSnapshotsData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, body }, ctx) =>
    (await postBotsByBotIdContainerSnapshots({ path: { bot_id: botId }, body, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
  invalidateKeys: (teamId, _data, { botId }) => [containerKeys.snapshots(teamId, botId)],
})

export const useRollbackContainerSnapshotMutation = createScopedMutation<
  unknown,
  { botId: string; body: PostBotsByBotIdContainerSnapshotsRollbackData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, body }, ctx) =>
    (await postBotsByBotIdContainerSnapshotsRollback({ path: { bot_id: botId }, body, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
  invalidateKeys: (teamId, _data, { botId }) => [
    containerKeys.detail(teamId, botId),
    containerKeys.snapshots(teamId, botId),
  ],
})

export const useRestoreContainerDataMutation = createScopedMutation<
  unknown,
  { botId: string; body: PostBotsByBotIdContainerDataRestoreData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, body }, ctx) =>
    (await postBotsByBotIdContainerDataRestore({ path: { bot_id: botId }, body, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
  invalidateKeys: (teamId, _data, { botId }) => [containerKeys.detail(teamId, botId)],
})

export const useCancelContainerRemovalMutation = createScopedMutation<unknown, { botId: string; teamId?: string }>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId }, ctx) =>
    (await postBotsByBotIdContainerRemovalCancel({ path: { bot_id: botId }, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
  invalidateKeys: (teamId, _data, { botId }) => [containerKeys.detail(teamId, botId)],
})

export const useUpdateContainerMetricsMutation = createScopedMutation<
  unknown,
  { botId: string; body: PutBotsByBotIdContainerMetricsData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, body }, ctx) =>
    (await putBotsByBotIdContainerMetrics({ path: { bot_id: botId }, body, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
  invalidateKeys: (teamId, _data, { botId }) => [containerKeys.metrics(teamId, botId)],
})

// The file service reports completed changes explicitly. A 2xx HTML login
// response, or a receipt without the new revision, cannot confirm a save.
interface FileChangeResult {
  response: Response
  data: HandlersFsOpResponse
}

export function confirmFileChange({ response, data }: FileChangeResult) {
  if (response.status !== 200 || data?.ok !== true) throw new UserFacingError(getMessages().bots_files_saveUnconfirmed())
  return data
}

export function confirmFileSave(result: FileChangeResult) {
  const { revision } = confirmFileChange(result)
  if (typeof revision !== 'string' || !revision.trim()) throw new UserFacingError(getMessages().bots_files_saveUnconfirmed())
  return { revision }
}

export const useWriteContainerFsMutation = createScopedMutation<
  { revision: string },
  { botId: string; body: PostBotsByBotIdContainerFsWriteData['body']; teamId?: string; computerId: string }
>({
  networkMode: 'always',
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, body }, ctx) =>
    confirmFileSave(await postBotsByBotIdContainerFsWrite({ path: { bot_id: botId }, body, headers: ctx.dataPlaneHeaders, throwOnError: true })),
  onCacheWrite: (client, { revision }, { botId, body, computerId }, { capturedTeamId }) => {
    if (!body.path || !revision || body.content === undefined) return
    const key = containerKeys.fsRead(capturedTeamId, botId, body.path, computerId)
    client.setQueryData<GetBotsByBotIdContainerFsReadResponse>(key, (previous) =>
      previous && { ...previous, content: body.content, revision },
    )
  },
  invalidateKeys: (teamId, _data, { botId, body, computerId }) => {
    if (!body.path) return []
    const path = resolveContainerPath(body.path)
    return [
      containerKeys.fsRead(teamId, botId, body.path, computerId),
      containerKeys.fsBlob(teamId, botId, body.path, computerId),
      containerKeys.fsStat(teamId, botId, body.path, computerId),
      containerKeys.fsList(teamId, botId, path.slice(0, path.lastIndexOf('/')) || '/', computerId),
    ]
  },
})

export const useStartContainerRebuildMutation = createScopedMutation<
  unknown,
  { botId: string; body: PostBotsByBotIdContainerRebuildData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, body }, ctx) =>
    (await postBotsByBotIdContainerRebuild({ path: { bot_id: botId }, body, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
  invalidateKeys: (teamId, _data, { botId }) => [containerKeys.rebuild(teamId, botId)],
})

export const useContainerRebuildActionMutation = createScopedMutation<
  unknown,
  { botId: string; body: PostBotsByBotIdContainerRebuildActionsData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, body }, ctx) =>
    (await postBotsByBotIdContainerRebuildActions({ path: { bot_id: botId }, body, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
  invalidateKeys: (teamId, _data, { botId }) => [containerKeys.rebuild(teamId, botId)],
})

// Offline computers can be defaults. A revoked or reassigned computer cannot.
export function canSetPrimaryTarget(target: { status?: string }): boolean {
  return target.status !== 'owner_mismatch' && target.status !== 'revoked'
}

export const useSetPrimaryWorkspaceTargetMutation = createScopedMutation<
  Awaited<ReturnType<typeof fetchWorkspaceTargets>>,
  {
    botId: string
    body: PutBotsByBotIdWorkspaceTargetsPrimaryData['body']
    teamId?: string
    scope: string
    previousId: string
  }
>({
  networkMode: 'always',
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, body, scope, previousId }, ctx) => {
    const load = () => fetchWorkspaceTargets(ctx.capturedTeamId, botId, AbortSignal.timeout(10_000))
    const failure = () => new UserFacingError(getMessages().bots_remoteRuntime_primarySaveFailed())
    const [before] = await Promise.all([load(), verifyWorkspaceActor(scope, ctx.capturedTeamId)])
    const target = before.targets?.find(item => item.target_id === body.target_id)
    if (currentWorkspaceSessionKey() !== scope || !target || !canSetPrimaryTarget(target)) throw failure()
    const current = primaryComputer(before.targets)
    if (current === body.target_id) return before
    if (current !== previousId) throw new UserFacingError(getMessages().bots_files_computerChanged())
    const { response } = await putBotsByBotIdWorkspaceTargetsPrimary({
      path: { bot_id: botId }, body, headers: ctx.dataPlaneHeaders, throwOnError: true,
    })
    if (response.status !== 204) throw failure()
    const after = await load()
    if (currentWorkspaceSessionKey() !== scope || primaryComputer(after.targets) !== body.target_id) throw failure()
    return after
  },
  onCacheWrite: (client, latest, { botId }, { capturedTeamId }) => {
    client.setQueryData(containerKeys.workspaceTargets(capturedTeamId, botId), latest)
  },
  invalidateKeys: (teamId, latest, { botId }) => [
    ...(!latest ? [containerKeys.workspaceTargets(teamId, botId)] : []),
    [QUERY_KEY_HEADS.computerAccessGrants, teamId] as const,
  ],
})

export const useUpdateWorkspaceTargetToolApprovalMutation = createScopedMutation<
  unknown,
  {
    botId: string
    targetId: string
    body: PutBotsByBotIdWorkspaceTargetsByTargetIdToolApprovalData['body']
    teamId?: string
  }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, targetId, body }, ctx) =>
    (await putBotsByBotIdWorkspaceTargetsByTargetIdToolApproval({
      path: { bot_id: botId, target_id: targetId },
      body,
      headers: ctx.dataPlaneHeaders,
      throwOnError: true,
    })).data,
  invalidateKeys: (teamId, _data, { botId }) => [containerKeys.workspaceTargets(teamId, botId)],
})

// ---------------------------------------------------------------------------
// Workspace Rebuild Idempotent Controller (request_id + generation + 3s poll)
// ---------------------------------------------------------------------------

export const WORKSPACE_REBUILD_POLL_INTERVAL_MS = 3_000

export interface WorkspaceRebuildController {
  readonly botId: string
  readonly generation: number
  getRequestId: () => string
  clearRequestId: () => void
  switchBot: (nextBotId: string) => void
  pollUntilTerminal: <T>(options: {
    fetchState: (signal: AbortSignal) => Promise<T>
    isTerminal: (state: T) => boolean
    timeoutMs?: number
    intervalMs?: number
    signal?: AbortSignal
  }) => Promise<PollUntilOutcome<T>>
}

export function createWorkspaceRebuildController(
  initialBotId: string,
  generateId: () => string = () => crypto.randomUUID(),
): WorkspaceRebuildController {
  let currentBotId = initialBotId
  let currentGeneration = 0
  let pendingRequestId = ''

  return {
    get botId() {
      return currentBotId
    },
    get generation() {
      return currentGeneration
    },
    getRequestId() {
      if (!pendingRequestId) {
        pendingRequestId = generateId()
      }
      return pendingRequestId
    },
    clearRequestId() {
      pendingRequestId = ''
    },
    switchBot(nextBotId: string) {
      if (nextBotId === currentBotId) return
      currentBotId = nextBotId
      currentGeneration += 1
      pendingRequestId = ''
    },
    pollUntilTerminal<T>(options: {
      fetchState: (signal: AbortSignal) => Promise<T>
      isTerminal: (state: T) => boolean
      timeoutMs?: number
      intervalMs?: number
      signal?: AbortSignal
    }) {
      const capturedGeneration = currentGeneration
      return pollUntil<T>({
        timeoutMs: options.timeoutMs ?? 5 * 60_000,
        intervalMs: options.intervalMs ?? WORKSPACE_REBUILD_POLL_INTERVAL_MS,
        signal: options.signal,
        isCurrent: () => capturedGeneration === currentGeneration,
        check: async (signal) => {
          const state = await options.fetchState(signal)
          return { done: options.isTerminal(state), value: state }
        },
      })
    },
  }
}

// ---------------------------------------------------------------------------
// Cloud Runtime Display Independent Gateway
// ---------------------------------------------------------------------------

export type RuntimeDisplayStatus =
  | 'idle'
  | 'connecting'
  | 'connected'
  | 'disconnected'
  | 'unavailable'

const TOKEN_SUBPROTOCOL_PREFIX = 'memoh-runtime-token.'
const RUNTIME_GATEWAY_DISPLAY_PREFIX = '/api/runtime-gateway/v1/display/'
const SOCKET_IDLE_HOLD_MS = 30_000

export interface RuntimeDisplaySession {
  session_id: string
  token: string
  expires_at?: string
}

export interface RuntimeDisplayConnectionOptions {
  teamId?: string
  scope?: string
  fetchDisplaySession?: (botId: string, signal?: AbortSignal) => Promise<RuntimeDisplaySession>
  fetchWsTicket?: () => Promise<string>
  wsAuthMode?: 'cookie' | 'ticket'
  origin?: string
  WebSocketCtor?: typeof WebSocket
  idleHoldMs?: number
}

export interface RuntimeGatewayWsAuth {
  teamId?: string
  wsTicket?: string
}

function base64UrlEncode(input: string): string {
  const bytes = new TextEncoder().encode(input)
  let binary = ''
  for (const byte of bytes) {
    binary += String.fromCharCode(byte)
  }
  const base64 = typeof btoa === 'function'
    ? btoa(binary)
    : Buffer.from(input, 'utf-8').toString('base64')
  return base64.replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '')
}

export function buildTokenSubprotocol(rawToken: string): string {
  return `${TOKEN_SUBPROTOCOL_PREFIX}${base64UrlEncode(rawToken)}`
}

export function runtimeGatewayWsUrl(
  sessionId: string,
  origin: string,
  { teamId = '', wsTicket = '' }: RuntimeGatewayWsAuth = {},
): string {
  const url = new URL(`${RUNTIME_GATEWAY_DISPLAY_PREFIX}${encodeURIComponent(sessionId)}`, origin)
  url.protocol = url.protocol === 'https:' ? 'wss:' : 'ws:'
  if (wsTicket) {
    url.searchParams.set('ticket', wsTicket)
  } else if (teamId) {
    url.searchParams.set('team_id', teamId)
  }
  return url.toString()
}

async function defaultFetchDisplaySession(
  botId: string,
  teamId: string,
  signal?: AbortSignal,
): Promise<RuntimeDisplaySession> {
  const { data } = await postBotsByBotIdContainerDisplayRuntimeSession({
    path: { bot_id: botId },
    headers: dataPlaneTeamHeaders(teamId),
    signal,
    throwOnError: true,
  })
  const session = data as unknown as RuntimeDisplaySession
  if (!session?.session_id || !session?.token) {
    throw new Error('runtime display session response missing session_id/token')
  }
  return session
}

export class RuntimeDisplayConnection {
  readonly botId: string
  status: RuntimeDisplayStatus = 'idle'
  unavailableReason = ''
  errorDetails: unknown = undefined
  sessionId = ''
  socket: WebSocket | null = null

  private readonly teamId: string
  private readonly scope?: string
  private readonly fetchDisplaySession: (botId: string, signal?: AbortSignal) => Promise<RuntimeDisplaySession>
  private readonly fetchWsTicket: () => Promise<string>
  private readonly wsAuthMode: 'cookie' | 'ticket'
  private readonly origin: string
  private readonly SocketCtor: typeof WebSocket
  private readonly idleHoldMs: number
  private readonly listeners = new Set<() => void>()

  private acquirePromise: Promise<boolean> | null = null
  private refs = 0
  private generation = 0
  private abort: AbortController | null = null
  private retryTimer: ReturnType<typeof setTimeout> | null = null
  private retries = 0
  private idleTimer: ReturnType<typeof setTimeout> | null = null
  private socketCleanup: (() => void) | null = null

  constructor(botId: string, options: RuntimeDisplayConnectionOptions = {}) {
    this.botId = botId
    this.teamId = options.teamId ?? getCurrentTeamId()
    this.scope = options.scope
    this.fetchDisplaySession = options.fetchDisplaySession ?? ((id, signal) => defaultFetchDisplaySession(id, this.teamId, signal))
    this.fetchWsTicket = options.fetchWsTicket ?? requestWsTicket
    this.wsAuthMode = options.wsAuthMode ?? getBrowserHost().getRuntimeConfig().wsAuthMode
    this.origin = options.origin
      ?? (getPublicOrigin() || (typeof window !== 'undefined' ? window.location.origin : 'http://localhost'))
    this.SocketCtor = options.WebSocketCtor ?? WebSocket
    this.idleHoldMs = options.idleHoldMs ?? SOCKET_IDLE_HOLD_MS
  }

  subscribe(listener: () => void): () => void {
    this.listeners.add(listener)
    return () => {
      this.listeners.delete(listener)
    }
  }

  private emit(): void {
    for (const listener of this.listeners) {
      listener()
    }
  }

  addRef(): void {
    this.refs += 1
    this.cancelIdleStop()
  }

  removeRef(): void {
    this.refs = Math.max(0, this.refs - 1)
    if (this.refs <= 0) {
      if (this.status === 'connecting') this.disconnect()
      this.cancelRetry()
      this.scheduleIdleStop()
    }
  }

  async acquireConnection(): Promise<boolean> {
    this.cancelIdleStop()
    if (this.socket && this.status === 'connected') return true
    if (this.acquirePromise) return this.acquirePromise
    this.cleanupSocket()
    const generation = ++this.generation
    const abort = new AbortController()
    this.abort = abort
    const promise = this.doAcquire(generation, abort.signal).finally(() => {
      if (this.acquirePromise === promise) this.acquirePromise = null
    })
    this.acquirePromise = promise
    return promise
  }

  private async doAcquire(generation: number, signal: AbortSignal): Promise<boolean> {
    this.status = 'connecting'
    this.unavailableReason = ''
    this.errorDetails = undefined
    this.emit()

    let session: RuntimeDisplaySession
    try {
      // Automatic reconnects can run after a team switch or a cookie change.
      if (this.scope !== undefined) await verifyWorkspaceActor(this.scope, this.teamId, signal)
      if (generation !== this.generation) return false
      session = await this.fetchDisplaySession(this.botId, signal)
      if (generation !== this.generation) return false
    } catch (error) {
      if (generation !== this.generation) return false
      this.status = 'unavailable'
      this.errorDetails = apiErrorCorrelation(error)
      this.unavailableReason = resolveApiErrorMessage(error, '')
      this.emit()
      return false
    }

    let wsTicket = ''
    if (this.wsAuthMode === 'ticket') {
      try {
        wsTicket = await this.fetchWsTicket()
        if (generation !== this.generation) return false
      } catch (error) {
        if (generation !== this.generation) return false
        this.status = 'unavailable'
        this.errorDetails = apiErrorCorrelation(error)
        this.unavailableReason = resolveApiErrorMessage(error, '')
        this.emit()
        return false
      }
    }

    try {
      if (this.scope !== undefined && this.scope !== currentWorkspaceSessionKey()) return false
      this.openSocket(session, wsTicket)
      return true
    } catch (error) {
      if (generation !== this.generation) return false
      this.cleanupSocket()
      this.status = 'unavailable'
      this.errorDetails = apiErrorCorrelation(error)
      this.unavailableReason = resolveApiErrorMessage(error, '')
      this.emit()
      return false
    }
  }

  private openSocket(session: RuntimeDisplaySession, wsTicket = ''): void {
    const url = runtimeGatewayWsUrl(session.session_id, this.origin, {
      wsTicket,
      teamId: wsTicket ? '' : this.teamId,
    })
    const protocol = buildTokenSubprotocol(session.token)
    const ws = new this.SocketCtor(url, [protocol])
    ws.binaryType = 'arraybuffer'

    const onOpen = () => {
      if (this.socket !== ws) return
      this.retries = 0
      this.status = 'connected'
      this.emit()
    }
    const onClose = () => {
      if (this.socket === ws) {
        this.status = 'disconnected'
        this.socket = null
        this.emit()
        this.scheduleRetry()
      }
    }
    const onError = () => {
      if (this.socket === ws && this.status !== 'connected') {
        this.status = 'unavailable'
        this.emit()
      }
    }

    ws.addEventListener('open', onOpen)
    ws.addEventListener('close', onClose)
    ws.addEventListener('error', onError)
    this.socketCleanup = () => {
      ws.removeEventListener('open', onOpen)
      ws.removeEventListener('close', onClose)
      ws.removeEventListener('error', onError)
    }
    this.sessionId = session.session_id
    this.socket = ws
    this.emit()
  }

  send(data: string | ArrayBufferView<ArrayBuffer> | ArrayBuffer): void {
    const ws = this.socket
    if (!ws || ws.readyState !== this.SocketCtor.OPEN) return
    ws.send(data)
  }

  inputReady(): boolean {
    return this.socket?.readyState === this.SocketCtor.OPEN
  }

  disconnect(): void {
    this.generation += 1
    this.abort?.abort()
    this.abort = null
    this.acquirePromise = null
    this.cancelRetry()
    this.cleanupSocket()
    this.status = 'disconnected'
    this.emit()
  }

  private cancelRetry(): void {
    if (this.retryTimer) {
      clearTimeout(this.retryTimer)
      this.retryTimer = null
    }
  }

  private scheduleRetry(): void {
    if (!this.refs || this.retryTimer) return
    this.retryTimer = setTimeout(() => {
      this.retryTimer = null
      if (this.refs) void this.acquireConnection()
    }, Math.min(1000 * 2 ** this.retries++, 30_000))
  }

  private scheduleIdleStop(): void {
    if (this.idleTimer) return
    this.idleTimer = setTimeout(() => {
      this.idleTimer = null
      if (this.refs > 0) return
      this.disconnect()
    }, this.idleHoldMs)
  }

  private cancelIdleStop(): void {
    if (!this.idleTimer) return
    clearTimeout(this.idleTimer)
    this.idleTimer = null
  }

  private cleanupSocket(): void {
    this.cancelIdleStop()
    const ws = this.socket
    this.socket = null
    this.sessionId = ''
    this.socketCleanup?.()
    this.socketCleanup = null
    if (ws) {
      try {
        ws.close()
      } catch {
        // Ignore socket close error.
      }
    }
  }
}

// ---------------------------------------------------------------------------
// Extended Workspace FS, Terminal, Browser Proxy, WebRTC Display, Skills & Workdirs
// ---------------------------------------------------------------------------

export function useContainerFsStatQuery(
  botId: string,
  query: GetBotsByBotIdContainerFsData['query'],
  options: { computerId: string; enabled?: boolean; teamId?: string },
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  const path = query?.path ?? ''
  return useQuery({
    queryKey: containerKeys.fsStat(teamId, botId, path, options.computerId),
    queryFn: async ({ signal }) => {
      const [result] = await Promise.all([
        getBotsByBotIdContainerFs({
          path: { bot_id: botId },
          query,
          headers: dataPlaneTeamHeaders(teamId),
          signal,
          throwOnError: true,
        }),
        verifyFileComputer(botId, teamId, options.computerId),
      ])
      return result.data
    },
    enabled: (options.enabled ?? true) && Boolean(botId) && Boolean(path) && Boolean(options.computerId) && hasWorkspaceScope(teamId),
  })
}

export async function uploadContainerFile(options: {
  botId: string
  file: File
  path: string
  teamId: string
  onProgress?: (progress: UploadProgress) => void
  signal?: AbortSignal
}) {
  const formData = new FormData()
  formData.append('file', options.file)
  const result = await uploadWithProgress<HandlersFsUploadResponse>({
    url: '/bots/{bot_id}/container/fs/upload',
    path: { bot_id: options.botId },
    query: { path: options.path },
    formData,
    teamId: options.teamId,
    onProgress: options.onProgress,
    signal: options.signal,
  })
  if (result?.path !== options.path || result.size !== options.file.size) {
    throw new UserFacingError(getMessages().bots_files_saveUnconfirmed())
  }
}

export const useContainerFsMkdirMutation = createScopedMutation<
  unknown,
  { botId: string; body: PostBotsByBotIdContainerFsMkdirData['body']; teamId?: string }
>({
  networkMode: 'always',
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, body }, ctx) =>
    confirmFileChange(await postBotsByBotIdContainerFsMkdir({
      path: { bot_id: botId },
      body,
      headers: ctx.dataPlaneHeaders,
      throwOnError: true,
    })),
  onCacheWrite: (client, _data, { botId, body }, { capturedTeamId }) => {
    if (body.path && body.workspace_target_id) {
      resetWorkspaceFileReads(client, capturedTeamId, botId, body.workspace_target_id, [body.path])
    }
  },
  invalidateKeys: (teamId, _data, { botId }) => [containerKeys.fsAll(teamId, botId)],
})

export const useContainerFsRenameMutation = createScopedMutation<
  unknown,
  { botId: string; body: PostBotsByBotIdContainerFsRenameData['body']; teamId?: string; computerId: string }
>({
  networkMode: 'always',
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, body }, ctx) =>
    confirmFileChange(await postBotsByBotIdContainerFsRename({
      path: { bot_id: botId },
      body,
      headers: ctx.dataPlaneHeaders,
      throwOnError: true,
    })),
  onCacheWrite: (client, _data, { botId, body, computerId }, { capturedTeamId }) => {
    if (body.oldPath && body.newPath) {
      resetWorkspaceFileReads(client, capturedTeamId, botId, computerId, [body.oldPath, body.newPath])
    }
  },
  invalidateKeys: (teamId, _data, { botId }) => [containerKeys.fsAll(teamId, botId)],
})

// Terminal

export function useTerminalInfoQuery(
  botId: string,
  options: { enabled?: boolean; teamId?: string } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: containerKeys.terminal(teamId, botId),
    queryFn: async ({ signal }) =>
      (await getBotsByBotIdContainerTerminal({
        path: { bot_id: botId },
        headers: dataPlaneTeamHeaders(teamId),
        signal,
        throwOnError: true,
      })).data,
    enabled: (options.enabled ?? true) && Boolean(botId) && hasWorkspaceScope(teamId),
  })
}

export interface ContainerTerminalWsOptions {
  readonly cols?: number
  readonly rows?: number
  readonly teamId?: string
  readonly wsAuthMode?: 'cookie' | 'ticket'
}

export function containerTerminalWsUrl(
  botId: string,
  options: Omit<ContainerTerminalWsOptions, 'wsAuthMode'> = {},
): string {
  const query: Record<string, unknown> = {}
  if (typeof options.cols === 'number' && options.cols > 0) query.cols = options.cols
  if (typeof options.rows === 'number' && options.rows > 0) query.rows = options.rows
  const explicitTeam = options.teamId?.trim()
  if (explicitTeam) query.team_id = explicitTeam
  return sdkWebSocketUrl({
    url: '/bots/{bot_id}/container/terminal/ws',
    path: { bot_id: botId.trim() },
    query,
  })
}

export async function connectContainerTerminalWsUrl(
  botId: string,
  options: ContainerTerminalWsOptions = {},
): Promise<string> {
  const baseUrl = containerTerminalWsUrl(botId, options)
  const mode = options.wsAuthMode ?? getBrowserHost().getRuntimeConfig().wsAuthMode
  if (mode === 'ticket') {
    return withWsTicket(baseUrl)
  }
  return baseUrl
}

// Container Web Port Preview (Browser Proxy Sessions)

export function browserSessionLaunchUrl(sessionId: string): string {
  return platformApiUrl(`/browser-sessions/${encodeURIComponent(sessionId.trim())}/launch`)
}

export const useCreateContainerBrowserSessionMutation = createScopedMutation<
  unknown,
  { botId: string; body: PostBotsByBotIdContainerBrowserSessionsData['body']; teamId?: string }
>({
  networkMode: 'always',
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, body }, ctx) =>
    (await postBotsByBotIdContainerBrowserSessions({
      path: { bot_id: botId },
      body,
      headers: ctx.dataPlaneHeaders,
      throwOnError: true,
    })).data,
})

export const useKeepaliveContainerBrowserSessionMutation = createScopedMutation<
  unknown,
  { botId: string; sessionId: string; teamId?: string }
>({
  networkMode: 'always',
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, sessionId }, ctx) =>
    (await postBotsByBotIdContainerBrowserSessionsBySessionIdKeepalive({
      path: { bot_id: botId, session_id: sessionId },
      headers: ctx.dataPlaneHeaders,
      throwOnError: true,
    })).data,
})

export const useDeleteContainerBrowserSessionMutation = createScopedMutation<
  unknown,
  { botId: string; sessionId: string; teamId?: string }
>({
  networkMode: 'always',
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, sessionId }, ctx) =>
    (await deleteBotsByBotIdContainerBrowserSessionsBySessionId({
      path: { bot_id: botId, session_id: sessionId },
      headers: ctx.dataPlaneHeaders,
      throwOnError: true,
    })).data,
})

// OSS WebRTC Display helpers

export function useContainerDisplaySessionsQuery(
  botId: string,
  options: { enabled?: boolean; teamId?: string } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: containerKeys.displaySessions(teamId, botId),
    queryFn: async ({ signal }) =>
      (await getBotsByBotIdContainerDisplaySessions({
        path: { bot_id: botId },
        headers: dataPlaneTeamHeaders(teamId),
        signal,
        throwOnError: true,
      })).data,
    enabled: (options.enabled ?? true) && Boolean(botId) && hasWorkspaceScope(teamId),
  })
}

export const useContainerDisplayWebrtcOfferMutation = createScopedMutation<
  unknown,
  { botId: string; body: PostBotsByBotIdContainerDisplayWebrtcOfferData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, body }, ctx) =>
    (await postBotsByBotIdContainerDisplayWebrtcOffer({
      path: { bot_id: botId },
      body,
      headers: ctx.dataPlaneHeaders,
      throwOnError: true,
    })).data,
  invalidateKeys: (teamId, _data, { botId }) => [containerKeys.displaySessions(teamId, botId)],
})

export const useDeleteContainerDisplaySessionMutation = createScopedMutation<
  unknown,
  { botId: string; sessionId: string; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, sessionId }, ctx) =>
    (await deleteBotsByBotIdContainerDisplaySessionsBySessionId({
      path: { bot_id: botId, session_id: sessionId },
      headers: ctx.dataPlaneHeaders,
      throwOnError: true,
    })).data,
  invalidateKeys: (teamId, _data, { botId }) => [containerKeys.displaySessions(teamId, botId)],
})

// Container Skills & Catalog

export function useContainerSkillsQuery(
  botId: string,
  options: { enabled?: boolean; teamId?: string } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: containerKeys.skills(teamId, botId),
    queryFn: async ({ signal }) =>
      (await getBotsByBotIdContainerSkills({
        path: { bot_id: botId },
        headers: dataPlaneTeamHeaders(teamId),
        signal,
        throwOnError: true,
      })).data,
    enabled: (options.enabled ?? true) && Boolean(botId) && hasWorkspaceScope(teamId),
  })
}

export function useBotSkillsCatalogQuery(
  botId: string,
  query?: GetBotsByBotIdSkillsCatalogData['query'],
  options: { enabled?: boolean; teamId?: string } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: containerKeys.skillsCatalog(teamId, botId, query),
    queryFn: async ({ signal }) =>
      (await getBotsByBotIdSkillsCatalog({
        path: { bot_id: botId },
        query,
        headers: dataPlaneTeamHeaders(teamId),
        signal,
        throwOnError: true,
      })).data,
    enabled: (options.enabled ?? true) && Boolean(botId) && hasWorkspaceScope(teamId),
  })
}

export const useAddContainerSkillMutation = createScopedMutation<
  unknown,
  { botId: string; body: PostBotsByBotIdContainerSkillsData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, body }, ctx) =>
    (await postBotsByBotIdContainerSkills({
      path: { bot_id: botId },
      body,
      headers: ctx.dataPlaneHeaders,
      throwOnError: true,
    })).data,
  invalidateKeys: (teamId, _data, { botId }) => [containerKeys.skills(teamId, botId)],
})

export const useDeleteContainerSkillMutation = createScopedMutation<
  unknown,
  { botId: string; body: DeleteBotsByBotIdContainerSkillsData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, body }, ctx) =>
    (await deleteBotsByBotIdContainerSkills({
      path: { bot_id: botId },
      body,
      headers: ctx.dataPlaneHeaders,
      throwOnError: true,
    })).data,
  invalidateKeys: (teamId, _data, { botId }) => [containerKeys.skills(teamId, botId)],
})

export const useContainerSkillActionMutation = createScopedMutation<
  unknown,
  { botId: string; body: PostBotsByBotIdContainerSkillsActionsData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, body }, ctx) =>
    (await postBotsByBotIdContainerSkillsActions({
      path: { bot_id: botId },
      body,
      headers: ctx.dataPlaneHeaders,
      throwOnError: true,
    })).data,
  invalidateKeys: (teamId, _data, { botId }) => [containerKeys.skills(teamId, botId)],
})

// Bot Workdirs CRUD

// The sidebar and the composer share a cache. Validate both sources
// before a stored folder can be resolved to a computer.
export async function fetchBotWorkdirs(
  teamId: string,
  botId: string,
  signal: AbortSignal,
  query?: GetBotsByBotIdWorkdirsData['query'],
) {
  const { data } = await getBotsByBotIdWorkdirs({
    path: { bot_id: botId },
    query,
    headers: dataPlaneTeamHeaders(teamId),
    signal,
    throwOnError: true,
  })
  const rows = data?.workdirs
  if (!Array.isArray(rows) || rows.some(row =>
    !row || typeof row.id !== 'string' || !row.id.trim() || row.bot_id !== botId
    || typeof row.name !== 'string' || typeof row.path !== 'string'
    || (row.archived !== undefined && typeof row.archived !== 'boolean')
    || (row.target_kind !== 'native' && row.target_kind !== 'remote')
    || typeof row.workspace_target_id !== 'string'
    || (row.target_kind === 'native') !== (row.workspace_target_id === 'native'),
  ) || new Set(rows.map(row => row.id)).size !== rows.length) {
    throw new UserFacingError(getMessages().chat_folderUnavailable())
  }
  return data
}

export function useBotWorkdirsQuery(
  botId: string,
  query?: GetBotsByBotIdWorkdirsData['query'],
  options: { enabled?: boolean; teamId?: string } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: containerKeys.workdirs(teamId, botId, query),
    queryFn: ({ signal }) => fetchBotWorkdirs(teamId, botId, signal, query),
    enabled: (options.enabled ?? true) && Boolean(botId) && hasWorkspaceScope(teamId),
  })
}

export function useBotWorkdirDirectoriesQuery(
  botId: string,
  query?: GetBotsByBotIdWorkdirsDirectoriesData['query'],
  options: { enabled?: boolean; teamId?: string } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: containerKeys.workdirDirectories(teamId, botId, query),
    queryFn: async ({ signal }) =>
      (await getBotsByBotIdWorkdirsDirectories({
        path: { bot_id: botId },
        query,
        headers: dataPlaneTeamHeaders(teamId),
        signal,
        throwOnError: true,
      })).data,
    enabled: (options.enabled ?? true) && Boolean(botId) && hasWorkspaceScope(teamId),
  })
}

export function useBotWorkdirGitBranchQuery(
  botId: string,
  workdirId: string,
  options: { enabled?: boolean; teamId?: string } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: containerKeys.workdirGitBranch(teamId, botId, workdirId),
    queryFn: async ({ signal }) =>
      (await getBotsByBotIdWorkdirsByWorkdirIdGitBranch({
        path: { bot_id: botId, workdir_id: workdirId },
        headers: dataPlaneTeamHeaders(teamId),
        signal,
        throwOnError: true,
      })).data,
    enabled: (options.enabled ?? true) && Boolean(botId) && Boolean(workdirId) && hasWorkspaceScope(teamId),
  })
}

export const useCreateBotWorkdirMutation = createScopedMutation<
  PostBotsByBotIdWorkdirsResponse,
  { botId: string; body: PostBotsByBotIdWorkdirsData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, body }, ctx) =>
    (await postBotsByBotIdWorkdirs({
      path: { bot_id: botId },
      body,
      headers: ctx.dataPlaneHeaders,
      throwOnError: true,
    })).data,
  invalidateKeys: (teamId, _data, { botId }) => [containerKeys.workdirsAll(teamId, botId)],
})

export const useUpdateBotWorkdirMutation = createScopedMutation<
  unknown,
  { botId: string; workdirId: string; body: PatchBotsByBotIdWorkdirsByWorkdirIdData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, workdirId, body }, ctx) =>
    (await patchBotsByBotIdWorkdirsByWorkdirId({
      path: { bot_id: botId, workdir_id: workdirId },
      body,
      headers: ctx.dataPlaneHeaders,
      throwOnError: true,
    })).data,
  invalidateKeys: (teamId, _data, { botId }) => [containerKeys.workdirsAll(teamId, botId)],
})

export const useDeleteBotWorkdirMutation = createScopedMutation<
  unknown,
  { botId: string; workdirId: string; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, workdirId }, ctx) =>
    (await deleteBotsByBotIdWorkdirsByWorkdirId({
      path: { bot_id: botId, workdir_id: workdirId },
      headers: ctx.dataPlaneHeaders,
      throwOnError: true,
    })).data,
  invalidateKeys: (teamId, _data, { botId }) => [containerKeys.workdirsAll(teamId, botId)],
})

export const useSwitchBotWorkdirGitBranchMutation = createScopedMutation<
  unknown,
  {
    botId: string
    workdirId: string
    body: PostBotsByBotIdWorkdirsByWorkdirIdGitBranchData['body']
    teamId?: string
  }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, workdirId, body }, ctx) =>
    (await postBotsByBotIdWorkdirsByWorkdirIdGitBranch({
      path: { bot_id: botId, workdir_id: workdirId },
      body,
      headers: ctx.dataPlaneHeaders,
      throwOnError: true,
    })).data,
  invalidateKeys: (teamId, _data, { botId, workdirId }) => [
    containerKeys.workdirsAll(teamId, botId),
    containerKeys.workdirGitBranch(teamId, botId, workdirId),
  ],
})
