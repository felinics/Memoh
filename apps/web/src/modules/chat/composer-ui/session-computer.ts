import type { SessionRecord, useBotWorkdirsQuery, useWorkspaceTargetsQuery } from '@/data'
import type { Messages } from '@/infra/i18n'

// A free chat records the computer of its last turn. Older sessions can
// have only the nested snapshot. A workdir pins its own target on the server.
export function sessionComputerId(session?: SessionRecord): string | undefined {
  if (!session || session.workdir_id?.trim()) return
  const saved = session.metadata?.workspace_target_id
  if (typeof saved === 'string' && saved.trim()) return saved.trim()
  const snapshot = session.metadata?.workspace_target
  if (snapshot && typeof snapshot === 'object' && 'target_id' in snapshot) {
    const id = snapshot.target_id
    if (typeof id === 'string' && id.trim()) return id.trim()
  }
}

export function draftFolderError(
  id: string | null | undefined,
  canRead: boolean,
  expectedTargetId: string | undefined,
  folders: ReturnType<typeof useBotWorkdirsQuery>,
  targets: ReturnType<typeof useWorkspaceTargetsQuery>,
  m: Messages,
) {
  if (!id) return null
  if (!canRead) return m.chat_computerAccessRequired()
  if (folders.isPending || folders.isFetching || targets.isFetching) return m.runtimes_loadingComputers()
  const folder = folders.data?.workdirs?.find(item => item.id === id)
  const target = folder?.workspace_target_id
  if (folders.isError || !folder || folder.archived || !target?.trim()) return m.chat_folderUnavailable()
  if (expectedTargetId && expectedTargetId !== target) return m.chat_draftLocationChanged()
  const unavailable = computerSelectionError(target, canRead, targets, m)
  if (unavailable) return unavailable
  return targets.data?.targets?.find(item => item.target_id === target)?.kind === folder.target_kind
    ? null : m.chat_folderUnavailable()
}

export function computerSelectionError(
  id: string | undefined,
  canRead: boolean,
  query: ReturnType<typeof useWorkspaceTargetsQuery>,
  m: Messages,
): string | null {
  if (!id) return null
  if (!canRead) return m.chat_computerAccessRequired()
  if (query.isPending) return m.runtimes_loadingComputers()
  if (query.isError) return m.chat_computerLookupFailed()
  const target = query.data?.targets?.find(item => item.target_id === id)
  if (!target) return m.errors_workspace_target_not_found()
  if (target.kind === 'native') return id === 'native' ? null : m.chat_draftLocationChanged()
  if (id === 'native' || target.kind !== 'remote') return m.chat_draftLocationChanged()
  switch (target.status) {
    case 'revoked': return m.errors_workspace_target_revoked()
    case 'owner_mismatch': return m.errors_workspace_target_owner_mismatch()
    case 'client_update_required': return m.errors_workspace_target_client_update_required()
  }
  if (target.status ? target.status !== 'online' || target.online === false : !target.online) {
    return m.errors_workspace_target_offline()
  }
  return null
}
