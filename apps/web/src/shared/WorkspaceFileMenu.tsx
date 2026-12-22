import { basenameOfPath } from '@memohai/core/sidebar'
import { ContextMenu, ContextMenuContent, ContextMenuItem, ContextMenuTrigger, copyTextToClipboard } from '@memohai/ui'
import type { ReactElement } from 'react'
import { toast } from 'sonner'
import { downloadBlob, downloadContainerFile, useCurrentTeamId, useFileComputer, useWorkspaceSessionKey, verifyWorkspaceActor, verifyWorkspaceFileAccess } from '@/data'
import { useMessages } from '@/infra/i18n'

interface FileTarget {
  botId?: string
  teamId?: string
  path: string
  onOpen?: () => void
  allowed: boolean
}

function FileActions({ botId = '', teamId, path, allowed, onOpen }: FileTarget) {
  const m = useMessages()
  const scope = useWorkspaceSessionKey()
  const current = useCurrentTeamId()
  const team = teamId ?? current.teamId
  const computer = useFileComputer(botId, team, allowed && Boolean(botId))
  function unavailable() {
    toast.error(m.chat_workspaceLinkUnavailable())
  }
  async function download() {
    if (!allowed || !botId || !computer.id || computer.unavailable) return unavailable()
    try {
      await verifyWorkspaceFileAccess(botId, team, scope, computer.id)
      const blob = await downloadContainerFile(botId, { path }, { teamId: team })
      await verifyWorkspaceActor(scope, team)
      downloadBlob(blob, basenameOfPath(path) || 'file')
    } catch {
      toast.error(m.bots_files_downloadFailed())
    }
  }
  async function copy() {
    if (!allowed) return unavailable()
    if (await copyTextToClipboard(path)) toast.success(m.common_copied())
    else toast.error(m.common_copyFailed())
  }
  return (
    <>
      {onOpen && <ContextMenuItem onClick={allowed ? onOpen : unavailable}>{m.common_open()}</ContextMenuItem>}
      <ContextMenuItem onClick={() => void download()}>{m.bots_files_download()}</ContextMenuItem>
      <ContextMenuItem onClick={() => void copy()}>{m.chat_tabMenu_copyFilePath()}</ContextMenuItem>
    </>
  )
}

export function WorkspaceFileMenu({ children, ...target }: FileTarget & { children: ReactElement }) {
  return (
    <ContextMenu>
      <ContextMenuTrigger render={children} />
      <ContextMenuContent><FileActions {...target} /></ContextMenuContent>
    </ContextMenu>
  )
}
