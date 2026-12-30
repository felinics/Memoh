import { useMutation, useQueryClient } from '@tanstack/react-query'
import {
  getBotsByBotIdContainerFs,
  getBotsByBotIdContainerFsDownload,
  postBotsByBotIdContainerFsArchive,
  postBotsByBotIdContainerFsDelete,
  postBotsByBotIdContainerFsExtract,
  postBotsByBotIdContainerFsMkdir,
  postBotsByBotIdContainerFsWrite,
} from '@memohai/sdk'
import { currentWorkspaceSessionKey } from '../account/workspace-session'
import { downloadBlob } from '../transport/binary'
import { dataPlaneTeamHeaders } from '../transport/client'
import { apiErrorStatus, isApiErrorCode, PlatformApiError } from '../transport/errors'
import { confirmFileChange, confirmFileSave, containerKeys, resetWorkspaceFileReads } from './container.queries'

interface WorkspacePath { readonly botId: string; readonly teamId: string; readonly path: string }
export interface WorkspaceFileStamp { readonly isDir: boolean; readonly size?: number; readonly modTime?: string }
export interface WorkspaceDeleteTarget extends WorkspaceFileStamp { readonly path: string }

export type WorkspaceTransfer =
  | { kind: 'download'; path: string; name: string; isDir: boolean }
  | { kind: 'archive'; paths: string[] }
  | { kind: 'extract'; path: string }

export async function verifyWorkspaceFileAccess(_botId: string, _teamId: string, scope: string, _computerId: string) {
  if (scope !== currentWorkspaceSessionKey()) throw new PlatformApiError(403, 'Workspace identity changed')
}

async function statWorkspacePath({ botId, teamId, path }: WorkspacePath): Promise<WorkspaceFileStamp | null> {
  try {
    const { data } = await getBotsByBotIdContainerFs({
      path: { bot_id: botId }, query: { path }, headers: dataPlaneTeamHeaders(teamId), signal: AbortSignal.timeout(10_000), throwOnError: true,
    })
    return typeof data?.isDir === 'boolean' ? { isDir: data.isDir, size: data.size, modTime: data.modTime } : null
  } catch (error) {
    if (apiErrorStatus(error) === 404 && isApiErrorCode(error, 'workspace_file.not_found')) return null
    throw error
  }
}

// Check target existence before write so callers can prompt on same-name collisions instead of silently overwriting.
export async function prepareWorkspaceWrites(botId: string, teamId: string, scope: string, _computerId: string) {
  if (scope !== currentWorkspaceSessionKey()) throw new PlatformApiError(403, 'Workspace identity changed')
  return async (path: string, write: () => Promise<unknown>, replace?: WorkspaceFileStamp) => {
    const existing = await statWorkspacePath({ botId, teamId, path })
    if (existing && (!replace || existing.isDir || existing.size !== replace.size || existing.modTime !== replace.modTime)) {
      return existing
    }
    if (!existing && replace) throw new PlatformApiError(404, 'Workspace file no longer exists')
    await write()
    return null
  }
}

export async function createUploadDirectory(botId: string, teamId: string, path: string, computerId: string) {
  confirmFileChange(await postBotsByBotIdContainerFsMkdir({
    path: { bot_id: botId }, body: { path, workspace_target_id: computerId }, headers: dataPlaneTeamHeaders(teamId), throwOnError: true,
  }))
}

export function useDeleteWorkspaceItems(botId: string, teamId: string, scope: string, computerId: string) {
  const queryClient = useQueryClient()
  return useMutation({
    networkMode: 'always',
    mutationFn: async (items: readonly WorkspaceDeleteTarget[]) => {
      const failed: string[] = []
      let firstError: unknown
      let next = 0
      const worker = async () => {
        while (next < items.length) {
          const item = items[next++]!
          try {
            await postBotsByBotIdContainerFsDelete({
              path: { bot_id: botId }, headers: dataPlaneTeamHeaders(teamId), body: { path: item.path, recursive: item.isDir }, throwOnError: true,
            })
          } catch (error) {
            failed.push(item.path)
            firstError ??= error
          }
        }
      }
      await Promise.all(Array.from({ length: Math.min(items.length, 3) }, worker))
      return { failed, changed: 0, firstError }
    },
    onSettled: (_data, _error, items) => {
      if (scope !== currentWorkspaceSessionKey()) return
      resetWorkspaceFileReads(queryClient, teamId, botId, computerId, items.map((item) => item.path))
      return queryClient.invalidateQueries({ queryKey: containerKeys.fsAll(teamId, botId) })
    },
  })
}

const archiveSuffix = /\.(?:tar\.gz|tgz|zip)$/i
export const canExtractWorkspaceFile = (name: string) => archiveSuffix.test(name)

export function useWorkspaceTransfer(botId: string, teamId: string, scope: string, computerId: string) {
  const queryClient = useQueryClient()
  return useMutation({
    networkMode: 'always',
    mutationFn: async (action: WorkspaceTransfer) => {
      const request = { path: { bot_id: botId }, headers: dataPlaneTeamHeaders(teamId), throwOnError: true as const }
      if (action.kind === 'extract') {
        const { data } = await postBotsByBotIdContainerFsExtract({ ...request, body: { path: action.path } })
        return data?.destination || action.path
      }
      const batch = action.kind === 'archive'
      const { data } = batch
        ? await postBotsByBotIdContainerFsArchive({ ...request, parseAs: 'blob', body: { paths: action.paths } })
        : await getBotsByBotIdContainerFsDownload({ ...request, parseAs: 'blob', query: { path: action.path } })
      const blob = data as unknown as Blob
      if (!(blob instanceof Blob)) throw new Error('Invalid workspace download response')
      downloadBlob(blob, batch ? 'workspace-selection.tar.gz' : action.name + (action.isDir ? '.tar.gz' : ''))
    },
    onSuccess: (destination, action) => {
      if (action.kind !== 'extract' || !destination || scope !== currentWorkspaceSessionKey()) return
      resetWorkspaceFileReads(queryClient, teamId, botId, computerId, [destination])
      return queryClient.invalidateQueries({ queryKey: containerKeys.fsAll(teamId, botId) })
    },
  })
}

export function useCreateEmptyFileMutation() {
  const queryClient = useQueryClient()
  return useMutation({
    networkMode: 'always',
    mutationFn: async ({ botId, teamId, path, scope, computerId }: WorkspacePath & { scope: string; computerId: string }) => {
      const write = await prepareWorkspaceWrites(botId, teamId, scope, computerId)
      const existing = await write(path, async () => confirmFileSave(await postBotsByBotIdContainerFsWrite({
        path: { bot_id: botId }, body: { path, content: '' }, headers: dataPlaneTeamHeaders(teamId), throwOnError: true,
      })))
      return existing ? 'exists' : 'created'
    },
    onSuccess: (result, { teamId, botId, computerId, path, scope }) => {
      if (result === 'created' && scope === currentWorkspaceSessionKey()) {
        resetWorkspaceFileReads(queryClient, teamId, botId, computerId, [path])
      }
    },
  })
}
