import { useQuery } from '@tanstack/react-query'
import {
  getBotsByBotIdBackupSummary,
  postBotsBackupImportPreview,
  postBotsByBotIdBackupExport,
  type BotbackupExportRequest,
  type BotbackupImportResult,
  type BotbackupSection,
  type BotbackupSectionSummary,
} from '@memohai/sdk'
import { currentWorkspaceSessionKey } from '../account/workspace-session'
import { appQueryClient } from '../sync/query-client'
import { uploadWithProgress, type UploadProgress } from '../transport/binary'
import { dataPlaneTeamHeaders, hasWorkspaceScope } from '../transport/client'
import { PlatformApiError } from '../transport/errors'
import { botKeys, fetchBot } from './bots.queries'

interface BackupTarget { scope: string; teamId: string; botId: string }

export const BOT_BACKUP_SECTIONS = [
  'settings', 'models', 'acl', 'channels', 'mcp', 'schedules', 'history', 'assets', 'workspace',
] as const satisfies readonly BotbackupSection[]

export type BackupSectionKey = (typeof BOT_BACKUP_SECTIONS)[number]
export type BackupSectionState = 'skip' | 'merge' | 'replace'

type ImportSelection = Partial<Record<BotbackupSection, BackupSectionState>>

interface ImportSource {
  teamId: string
  scope: string
  file: File
  passphrase: string
  overwrite?: { botId: string; name: string }
}

function isBackupSection(key: unknown): key is BackupSectionKey {
  return BOT_BACKUP_SECTIONS.some((section) => section === key)
}

export function supportsBackupReplace(key: BackupSectionKey) {
  return key === 'acl' || key === 'channels' || key === 'mcp' || key === 'schedules' || key === 'history'
}

export function useBotBackupSummaryQuery(target: BackupTarget, expectedName?: string) {
  const { teamId, botId, scope } = target
  return useQuery({
    queryKey: [...botKeys.backupSummary(teamId, botId), scope, expectedName],
    enabled: Boolean(scope && botId && hasWorkspaceScope(teamId)),
    gcTime: 0,
    refetchOnMount: 'always',
    retry: false,
    refetchOnWindowFocus: false,
    queryFn: async ({ signal }) => {
      const { data } = await getBotsByBotIdBackupSummary({
        path: { bot_id: botId }, headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true,
      })
      return {
        sections: data?.sections ?? [],
        name: data?.profile?.display_name || expectedName || botId,
        active: Boolean(data?.profile?.is_active),
      }
    },
  })
}

export async function exportBotBackup(
  target: BackupTarget,
  _summary: NonNullable<ReturnType<typeof useBotBackupSummaryQuery>['data']>,
  body: BotbackupExportRequest,
  signal: AbortSignal,
) {
  if (!body.sections?.length) throw new PlatformApiError(400, 'No backup sections selected')
  const { data } = await postBotsByBotIdBackupExport({
    path: { bot_id: target.botId }, body, parseAs: 'blob', headers: dataPlaneTeamHeaders(target.teamId), signal, throwOnError: true,
  })
  const blob = data as unknown as Blob
  if (!(blob instanceof Blob)) throw new PlatformApiError(502, 'Invalid bot backup archive')
  return { blob, unchanged: true, missingWorkspace: false }
}

export async function previewBotBackup(source: ImportSource, signal: AbortSignal) {
  const { file, teamId, overwrite, passphrase } = source
  const { data } = await postBotsBackupImportPreview({
    body: { file, mode: overwrite ? 'overwrite' : 'create', target_bot_id: overwrite?.botId, passphrase: passphrase || undefined },
    headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true,
  })
  if (data?.requires_passphrase) {
    return { locked: true, rejected: Boolean(passphrase || data.conflicts?.length) } as const
  }
  const sections = (data?.sections ?? []).filter(
    (row): row is BotbackupSectionSummary & { key: BackupSectionKey } => isBackupSection(row?.key),
  )
  return {
    locked: false,
    name: data?.profile?.display_name || data?.manifest?.source_bot_id || '',
    timezone: data?.profile?.timezone ?? '',
    active: Boolean(data?.profile?.is_active),
    sections,
    warnings: Math.max(data?.warnings?.length ?? 0, data?.manifest?.warnings?.length ?? 0),
    missingWorkspace: !data?.restore_plan?.will_restore_workspace && Boolean(
      data?.manifest?.options?.sections?.includes('workspace') || data?.warnings?.includes('workspace export failed'),
    ),
    source,
    destination: overwrite ? { id: overwrite.botId, name: overwrite.name } : null,
  } as const
}

export type BackupPreview = Awaited<ReturnType<typeof previewBotBackup>>
type ReviewedBackup = Extract<BackupPreview, { locked: false }>

export async function importBotBackup(
  review: ReviewedBackup,
  selection: ImportSelection,
  signal: AbortSignal,
  onProgress: (progress: UploadProgress) => void,
) {
  const { source, destination } = review
  const { teamId, scope, file, passphrase, overwrite } = source
  const formData = new FormData()
  formData.append('file', file)
  formData.append('mode', overwrite ? 'overwrite' : 'create')
  if (overwrite) formData.append('target_bot_id', overwrite.botId)
  if (passphrase) formData.append('passphrase', passphrase)
  formData.append('sections', JSON.stringify(selection))

  try {
    const receipt = await uploadWithProgress<BotbackupImportResult>({
      url: '/bots/backup/import', formData, teamId, onProgress, signal, expectedStatus: 200,
    })
    const id = receipt?.bot_id?.trim()
    if (!id) throw new PlatformApiError(502, 'Unconfirmed bot backup import')
    const bot = await fetchBot(id, signal, teamId)
    return {
      id,
      counts: receipt.imported,
      partial: Boolean(receipt.warnings?.length || review.warnings || review.missingWorkspace),
      workspaceFailed: Boolean(receipt.warnings?.includes('workspace restore failed')),
      bot,
    }
  } finally {
    if (currentWorkspaceSessionKey() === scope) {
      void appQueryClient.invalidateQueries({ queryKey: botKeys.list(teamId) })
      if (destination?.id) void appQueryClient.invalidateQueries({ queryKey: botKeys.detail(teamId, destination.id) })
    }
  }
}
