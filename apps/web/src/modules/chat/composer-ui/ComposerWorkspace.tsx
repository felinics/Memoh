import { useState } from 'react'
import { useRouter } from '@tanstack/react-router'
import { basenameOfPath } from '@memohai/core/sidebar'
import { Folder, Monitor, Plus, Settings } from 'lucide-react'
import {
  MenuLabel, MenuSeparator, useIsMobileViewport,
} from '@memohai/ui'
import { useBotWorkdirsQuery, useWorkspaceTargetsQuery, type BotSummary, type WorkspaceTarget } from '@/data'
import { useMessages } from '@/infra/i18n'
import { FolderCreateDialog, WorkdirGitBranchMenu } from '@/modules/bots/settings/container/WorkdirsSection'
import { canManageBotPermissions, hasBotPermission } from '@/modules/bots/shared/permissions'
import { targetDisplayName } from '@/modules/bots/shared/workspace-targets'
import { BotComputerAccessDialog, useComputerConnection } from '@/shared/computer-access'
import { openSettingsOverlay } from '@/shared/routing'
import { useChatPicker } from '@/shared/routing/mobile-layer'
import { ComposerTool, ToolItem } from './ComposerMenu'
import { changeDraftLocation, type DraftLocation } from '../composer/useComposerDrafts'
import { useChatRuntimeStore, type ComposerSelection } from '../runtime/chat-runtime-store'

function workspaceTargetStatus(target: WorkspaceTarget): string {
  if (target.kind === 'native') return 'online'
  return target.status || (target.online ? 'online' : 'offline')
}

function workspaceTargetAvailable(target: WorkspaceTarget): boolean {
  return target.kind === 'native'
    || (workspaceTargetStatus(target) === 'online' && target.online !== false)
}

interface WorkspaceOptions {
  scope: string
  stored?: DraftLocation
  selection: ComposerSelection | null
  bot: BotSummary | null
  botId: string
  teamId?: string
  sessionId: string | null
  isDraft: boolean
  boundFolderId?: string | null
  locked: boolean
}

export function useComposerWorkspace(options: WorkspaceOptions) {
  const m = useMessages()
  const { bot, botId, teamId, sessionId, isDraft, boundFolderId } = options
  const { scope, selection } = options
  const update = useChatRuntimeStore(state => state.updateComposerSelection)

  const permissions = bot?.current_user_permissions
  const canManage = Boolean(bot && canManageBotPermissions(permissions))
  const canRead = canManage || hasBotPermission(permissions, 'workspace_read')
  const canExecute = canManage || hasBotPermission(permissions, 'workspace_exec')
  const pickable = isDraft && !sessionId
  const foldersQuery = useBotWorkdirsQuery(botId, boundFolderId ? { include_archived: true } : undefined, {
    enabled: canRead && Boolean(pickable || boundFolderId), teamId,
  })
  const targetsQuery = useWorkspaceTargetsQuery(botId, { enabled: canRead, teamId })
  const folders = (foldersQuery.data?.workdirs ?? []).filter(item => item.id && !item.archived)
  const targets = (targetsQuery.data?.targets ?? []).filter(item => item.target_id)
  const folderId = pickable ? selection?.folderId : boundFolderId
  const folder = foldersQuery.data?.workdirs?.find(item => item.id && item.id === folderId)
  const targetId = folderId ? folder?.workspace_target_id || 'native' : selection?.targetId
  const target = targetId
    ? targets.find(item => item.target_id === targetId)
    : targets.find(item => item.primary) ?? targets[0]

  return {
    ...options, canManage, canExecute, canRead, pickable,
    foldersQuery, targetsQuery, folders, targets, folderId, folder, target,
    selectFolder(folderId?: string, folderTargetId?: string) {
      // A newly created folder may not be in the list yet. Bind the computer
      // the user picked so a later refresh cannot silently change it.
      update(scope, { folderId, folderTargetId, targetId: undefined })
      changeDraftLocation(scope, { folderId, folderTargetId })
    },
    selectTarget(targetId: string) {
      update(scope, { targetId, folderId: undefined, folderTargetId: undefined })
      changeDraftLocation(scope, { targetId })
    },
    // Workdir binding is authoritative. The server rejects conflicting target overrides.
    sendOptions: (external: boolean) => ({
      workdirId: pickable ? folderId : undefined,
      workspaceTargetId: !external && !folderId ? selection?.targetId : undefined,
    }),
    sendError(external: boolean) {
      if (pickable && folderId && (!folder || folder.archived)) return m.chat_folderUnavailable()
      if (external && folder?.target_kind === 'remote') return m.chat_agentNativeFolderOnly()
      if (pickable && !external && (selection?.targetId || folder?.target_kind === 'remote')) {
        if (!target) return m.errors_workspace_target_not_found()
        if (!workspaceTargetAvailable(target)) return m.errors_workspace_target_offline()
      }
      return null
    },
  }
}

export type ComposerWorkspaceState = ReturnType<typeof useComposerWorkspace>

export function useWorkspaceChoices(workspace: ComposerWorkspaceState, external: boolean, disabled: boolean) {
  const m = useMessages()
  const router = useRouter()
  const [dialog, setDialog] = useState<'access' | 'folder' | null>(null)
  const {
    botId, bot, teamId, folders, targets, folderId, folder, target, canRead,
    canManage, pickable, selectFolder, foldersQuery, locked,
  } = workspace
  const { startConnect, connectionDialog, createRuntimeMutation } = useComputerConnection({ teamId })

  const availableFolders = folders.filter(item => !external || item.target_kind !== 'remote')
  const folderLabel = folder?.name || (folder?.path ? basenameOfPath(folder.path) : m.chat_folderUnavailable())
  const computerLabel = target ? targetDisplayName(target, { m }) : m.v15_workspace_computer()
  const addComputer = () => void startConnect()
  const manageComputers = () => openSettingsOverlay(router, 'runtimes')
  const canChooseFolder = pickable && (canManage || availableFolders.length > 0 || foldersQuery.isError || folderId)
  function targetStatus(item: WorkspaceTarget) {
    switch (workspaceTargetStatus(item)) {
      case 'revoked': return m.runtimes_status_revoked()
      case 'owner_mismatch': return m.runtimes_status_owner_mismatch()
      case 'client_update_required': return m.runtimes_status_client_update_required()
      default: return m.runtimes_status_offline()
    }
  }

  const computers = targets.map(item => {
    const available = workspaceTargetAvailable(item)
    return {
      id: item.target_id!,
      label: targetDisplayName(item, { m }),
      detail: !available ? targetStatus(item) : item.primary ? m.bots_remoteRuntime_defaultBadge() : undefined,
      disabled: !available,
      checked: target?.target_id === item.target_id,
      run: () => workspace.selectTarget(item.target_id!),
    }
  })
  const locations = availableFolders.map(item => {
    const host = targets.find(t => t.target_id === (item.workspace_target_id || 'native'))
    const offline = item.target_kind === 'remote' && (!host || !workspaceTargetAvailable(host))
    return {
      id: item.id!,
      label: item.name || basenameOfPath(item.path ?? ''),
      detail: [offline ? m.runtimes_status_offline() : host ? targetDisplayName(host, { m }) : m.bots_folders_targetNative(), item.path].join(', '),
      checked: folderId === item.id,
      disabled: offline,
      run: () => selectFolder(item.id, item.workspace_target_id),
    }
  })
  const dialogs = canRead && (
    <>
      {canManage && pickable && (
        <FolderCreateDialog
          botId={botId}
          teamId={teamId}
          nativeOnly={external}
          initialTargetId={external ? 'native' : target?.target_id}
          open={dialog === 'folder'}
          onOpenChange={open => setDialog(open ? 'folder' : null)}
          onCreated={selectFolder}
        />
      )}
      {connectionDialog}
      {canManage && !external && (
        <BotComputerAccessDialog
          bot={{ id: botId, name: bot?.name || botId }}
          teamId={teamId}
          open={dialog === 'access'}
          onOpenChange={open => setDialog(open ? 'access' : null)}
          onAddComputer={addComputer}
          onManageComputers={manageComputers}
        />
      )}
    </>
  )
  return {
    dialogs, computers, locations, folderLabel, computerLabel, canChooseFolder, addComputer,
    addPending: createRuntimeMutation.isPending, locked: disabled || locked,
    showAccess: () => setDialog('access'), createFolder: () => setDialog('folder'),
  }
}

export function ComposerWorkspace({ workspace, external, disabled }: {
  workspace: ComposerWorkspaceState
  external: boolean
  disabled: boolean
}) {
  const m = useMessages()
  const isMobile = useIsMobileViewport()
  const [computersOpen, setComputersOpen] = useChatPicker('computer', isMobile)
  const [foldersOpen, setFoldersOpen] = useChatPicker('folder', isMobile)
  const choices = useWorkspaceChoices(workspace, external, disabled)
  const { botId, teamId, canRead, folder, canExecute, folderId, foldersQuery, targetsQuery, selectFolder, canManage } = workspace
  const { computerLabel, folderLabel, computers, locations, canChooseFolder, locked } = choices
  if (!canRead) return null
  const folderContent = (
    <>
      <Folder size={14} strokeWidth={1.7} className="shrink-0" />
      <span className="truncate">{folderLabel}</span>
    </>
  )

  return (
    <>
      {!external && (
        <ComposerTool
          label={m.chat_continueOn_label()}
          value={computerLabel}
          title={computerLabel}
          icon={<Monitor size={isMobile ? 18 : 14} strokeWidth={1.7} className="shrink-0" aria-hidden />}
          disabled={locked || Boolean(folderId)}
          open={computersOpen}
          onOpenChange={open => {
            setComputersOpen(open)
            if (open) void targetsQuery.refetch()
          }}
          width="w-[244px]"
          className="max-w-[min(220px,100%)] shrink-0"
        >
          {!isMobile && <MenuLabel>{m.chat_continueOn_label()}</MenuLabel>}
          {targetsQuery.isError && (
            <ToolItem onClick={() => void targetsQuery.refetch()}>{m.common_retry()}</ToolItem>
          )}
          {computers.map(item => (
            <ToolItem key={item.id} checked={item.checked} disabled={item.disabled} onClick={item.run} trailing={item.detail}>
              <span className="truncate">{item.label}</span>
            </ToolItem>
          ))}
          {canManage && (
            <>
              <MenuSeparator />
              <ToolItem icon={<Plus size={14} />} disabled={choices.addPending} closeOnClick={!isMobile} onClick={choices.addComputer}>{m.chat_continueOn_addComputer()}</ToolItem>
              <ToolItem icon={<Settings size={14} />} closeOnClick={!isMobile} onClick={choices.showAccess}>{m.chat_continueOn_manageAccess()}</ToolItem>
            </>
          )}
        </ComposerTool>
      )}
      {canChooseFolder ? (
        <ComposerTool
          label={m.chat_folder()}
          value={folderId ? folderLabel : undefined}
          title={folder?.path}
          icon={<Folder size={isMobile ? 18 : 14} strokeWidth={1.7} className="shrink-0" aria-hidden />}
          disabled={locked}
          open={foldersOpen}
          onOpenChange={open => {
            setFoldersOpen(open)
            if (open) {
              void foldersQuery.refetch()
              void targetsQuery.refetch()
            }
          }}
          width="w-[264px]"
          className="max-w-[min(220px,100%)] shrink-0"
        >
          {!isMobile && <MenuLabel>{m.chat_folders()}</MenuLabel>}
          {foldersQuery.isError && (
            <ToolItem onClick={() => void foldersQuery.refetch()}>{m.common_retry()}</ToolItem>
          )}
          {folderId && (
            <ToolItem onClick={() => selectFolder()}>{m.chat_folderDetachDraft()}</ToolItem>
          )}
          {locations.map(item => (
            <ToolItem key={item.id} className="h-auto py-2" checked={item.checked} disabled={item.disabled} onClick={item.run}>
              <span className="flex min-w-0 flex-col">
                <span className="truncate">{item.label}</span>
                <span className="truncate text-[12px] text-ink-3">{item.detail}</span>
              </span>
            </ToolItem>
          ))}
          {canManage && (
            <>
              {Boolean(locations.length || folderId) && <MenuSeparator />}
              <ToolItem icon={<Plus size={14} />} closeOnClick={!isMobile} onClick={choices.createFolder}>{m.bots_folders_create()}</ToolItem>
            </>
          )}
        </ComposerTool>
      ) : folderId ? (
        <span title={folder?.path} className="flex max-w-[min(220px,100%)] shrink-0 max-md:shrink max-md:min-w-24 items-center gap-1.5 px-2 text-[13px] text-ink-2">
          {folderContent}
        </span>
      ) : null}
      {folderId && folder && !folder.archived && folder.target_kind !== 'remote' && canExecute && (
        <WorkdirGitBranchMenu composer botId={botId} teamId={teamId} workdirId={folderId} disabled={locked} />
      )}
      {choices.dialogs}
    </>
  )
}
