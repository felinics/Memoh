import { useQueryClient } from '@tanstack/react-query'
import { Archive, FolderGit2, GitBranch, Pencil, Plus } from 'lucide-react'
import { useState, type FormEvent } from 'react'
import { toast } from 'sonner'
import {
  Badge,
  Button,
  ConfirmPopover,
  Dialog,
  DialogBody,
  DialogClose,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  FieldStack,
  FormStack,
  IconButton,
  InlineLoadingRow,
  Input,
  Menu,
  MenuContent,
  MenuItem,
  MenuLabel,
  MenuTrigger,
  RowLabel,
  Select,
  SelectChevron,
  cn,
  quietSelectClass,
  toolbarSelectClass,
  SettingsRow,
  SettingsSection,
  TargetScope,
} from '@memohai/ui'
import {
  containerKeys,
  useBotWorkdirGitBranchQuery,
  useBotWorkdirsQuery,
  useContainerFsMkdirMutation,
  useCreateBotWorkdirMutation,
  useCurrentTeamId,
  useDeleteBotWorkdirMutation,
  useSwitchBotWorkdirGitBranchMutation,
  useUpdateBotWorkdirMutation,
  useWorkspaceTargetsQuery,
} from '@/data'
import { useMessages } from '@/infra/i18n'
import { toastApiError } from '@/shared/feedback/toast-error'
import { targetDisplayName } from '../../shared/workspace-targets'
import { DirectoryPicker } from './DirectoryPicker'
import { parentPath } from './container-helpers'

const WORKSPACE_ROOT = '/data'

export interface WorkdirsSectionProps {
  readonly botId: string
  readonly teamId?: string
}

interface WorkdirRowItem {
  readonly id?: string
  readonly name?: string
  readonly path?: string
  readonly target_kind?: string
  readonly workspace_target_id?: string
  readonly archived?: boolean
}

interface WorkspaceTargetLike {
  readonly target_id?: string
  readonly kind?: string
  readonly name?: string
  readonly online?: boolean
}

interface WorkdirGitBranchMenuProps {
  readonly composer?: boolean
  readonly disabled?: boolean
  readonly botId: string
  readonly workdirId: string
  readonly teamId?: string
}

export function useWorkdirBranches({ botId, workdirId, teamId }: WorkdirGitBranchMenuProps) {
  const m = useMessages()
  const queryClient = useQueryClient()
  const { teamId: activeTeamId } = useCurrentTeamId()
  const resolvedTeamId = teamId ?? activeTeamId

  const branchQuery = useBotWorkdirGitBranchQuery(botId, workdirId, { teamId })
  const switchBranchMutation = useSwitchBotWorkdirGitBranchMutation()

  const branchState = branchQuery.data
  if (!branchState || (!branchState.branch && !branchState.branches?.length)) {
    return null
  }

  const currentBranch = branchState.branch?.trim() || m.chat_runtimeProject_detachedHead()
  const branches = branchState.branches ?? []
  const isBusy = Boolean(branchState.busy) || switchBranchMutation.isPending

  async function handleSwitchBranch(branch: string) {
    if (isBusy || branch === branchState?.branch) return
    try {
      await switchBranchMutation.mutateAsync({
        botId,
        workdirId,
        teamId,
        body: { branch },
      })
      void queryClient.invalidateQueries({
        queryKey: containerKeys.workdirsAll(resolvedTeamId, botId),
      })
    } catch (error) {
      toastApiError(error, m.errors_workdir_git_switch_failed())
    }
  }

  return { branchQuery, branchState, currentBranch, branches, isBusy, handleSwitchBranch }
}

export function WorkdirGitBranchMenu({ botId, workdirId, teamId, composer, disabled }: WorkdirGitBranchMenuProps) {
  const m = useMessages()
  const choices = useWorkdirBranches({ botId, workdirId, teamId })
  if (!choices) return null
  const { branchQuery, branchState, currentBranch, branches, isBusy, handleSwitchBranch } = choices

  return (
    <div className={composer ? 'shrink-0' : 'basis-full pl-7 @[420px]/settings-card:order-2 @[420px]/settings-card:basis-auto @[420px]/settings-card:pl-0'}>
      <Menu
        onOpenChange={(open) => {
        if (open) {
          void branchQuery.refetch()
        }
      }}
    >
      <MenuTrigger
        render={
          <button
            type="button"
            disabled={disabled}
            className={composer
              ? cn(toolbarSelectClass(), 'max-w-[148px]')
              : cn(quietSelectClass, 'max-w-[132px]')}
            title={m.chat_runtimeProject_chooseBranch()}
          >
            <GitBranch size={14} strokeWidth={1.65} className="shrink-0 text-ink-3" aria-hidden="true" />
            <span className="truncate font-mono">{currentBranch}</span>
            <SelectChevron />
          </button>
        }
      />
      <MenuContent align="end" side={composer ? 'top' : 'bottom'} width="w-56">
        <MenuLabel>{m.chat_runtimeProject_chooseBranch()}</MenuLabel>
        {branchState.busy && (
          <MenuItem disabled>{m.errors_workdir_git_busy()}</MenuItem>
        )}
        {branches.length === 0 ? (
          <MenuItem disabled>{m.chat_runtimeProject_noBranches()}</MenuItem>
        ) : (
          branches.map((branchName) => (
            <MenuItem
              key={branchName}
              icon={<GitBranch size={13} strokeWidth={1.7} aria-hidden="true" />}
              checked={branchName === branchState.branch}
              disabled={isBusy || branchName === branchState.branch}
              onClick={() => {
                void handleSwitchBranch(branchName)
              }}
            >
              <span className="truncate font-mono text-[12.5px]">{branchName}</span>
            </MenuItem>
          ))
        )}
      </MenuContent>
      </Menu>
    </div>
  )
}

interface FolderOptions {
  readonly nativeOnly?: boolean
  readonly initialTargetId?: string
  readonly onCreated?: (id: string, targetId: string) => void
}

interface FolderCreateDialogProps extends FolderOptions {
  readonly open: boolean
  readonly onOpenChange: (open: boolean) => void
  readonly botId: string
  readonly teamId?: string
}

interface FolderCreateDialogBodyProps extends FolderOptions {
  readonly botId: string
  readonly teamId?: string
  readonly onClose: () => void
}

function FolderCreateDialogBody({
  botId,
  teamId,
  onClose,
  initialTargetId,
  nativeOnly,
  onCreated,
}: FolderCreateDialogBodyProps) {
  const m = useMessages()
  const targetsQuery = useWorkspaceTargetsQuery(botId, { enabled: true, teamId })
  const mkdirMutation = useContainerFsMkdirMutation()
  const createWorkdirMutation = useCreateBotWorkdirMutation()

  const [name, setName] = useState('')
  const [selectedTargetId, setSelectedTargetId] = useState<string | null>(initialTargetId ?? null)
  const [remotePath, setRemotePath] = useState('')
  const [browsePath, setBrowsePath] = useState(WORKSPACE_ROOT)

  const selectableTargets = (targetsQuery.data?.targets ?? []).filter(
    (target): target is WorkspaceTargetLike & { target_id: string } =>
      Boolean((target.target_id ?? '').trim()) && (!nativeOnly || target.kind !== 'remote'),
  )
  const targetId =
    selectedTargetId && selectableTargets.some((item) => item.target_id === selectedTargetId)
      ? selectedTargetId
      : (selectableTargets[0]?.target_id ?? 'native')
  const selectedTarget = selectableTargets.find((item) => item.target_id === targetId)
  const targetIsNative = selectedTarget ? selectedTarget.kind !== 'remote' : targetId === 'native'
  const selectedTargetOnline = selectedTarget?.online !== false
  const selectedTargetName = selectedTarget
    ? targetDisplayName(selectedTarget, { m, preferNativeName: true })
    : m.bots_folders_targetNative()

  const trimmedName = name.trim()
  const nameIsDirectorySegment =
    Boolean(trimmedName)
    && trimmedName !== '.'
    && trimmedName !== '..'
    && !/[/\\]/.test(trimmedName)
  const nameInvalid = targetIsNative && Boolean(trimmedName) && !nameIsDirectorySegment
  const nameError = nameInvalid ? m.bots_files_invalidName() : undefined

  const nativeTargetPath = `${browsePath.replace(/\/$/, '')}/${trimmedName}`
  const nativeSelectedPath = nameIsDirectorySegment ? nativeTargetPath : browsePath
  const nativePathHelp = nameIsDirectorySegment
    ? m.bots_folders_form_directoryTarget({ path: nativeTargetPath })
    : m.bots_folders_form_parentHelp({ path: browsePath })
  const remotePathHelp = selectedTargetOnline
    ? m.bots_folders_form_remotePathHelp()
    : m.bots_folders_form_remoteOffline({ name: selectedTargetName })

  const creating = mkdirMutation.isPending || createWorkdirMutation.isPending
  const canSubmit = targetIsNative
    ? nameIsDirectorySegment
    : Boolean(trimmedName) && selectedTargetOnline && Boolean(remotePath.trim())

  function handleSelectNativeDirectory(path: string) {
    if (path === WORKSPACE_ROOT) {
      setBrowsePath(WORKSPACE_ROOT)
      setName('')
      return
    }
    setBrowsePath(parentPath(path))
    setName(path.slice(path.lastIndexOf('/') + 1))
  }

  async function handleSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (!canSubmit || creating) return

    const resolvedPath = targetIsNative ? nativeTargetPath : remotePath.trim()
    try {
      if (targetIsNative) {
        await mkdirMutation.mutateAsync({
          botId,
          teamId,
          body: {
            path: resolvedPath,
            workspace_target_id: targetId,
          },
        })
      }
      const created = await createWorkdirMutation.mutateAsync({
        botId,
        teamId,
        body: {
          name: trimmedName,
          path: resolvedPath,
          workspace_target_id: targetId,
        },
      })
      if (created.id) onCreated?.(created.id, targetId)
      toast.success(m.bots_folders_created())
      onClose()
    } catch (error) {
      toastApiError(error, m.bots_folders_createFailed())
    }
  }

  return (
    <form onSubmit={(event) => { void handleSubmit(event) }}>
      <DialogBody>
        <FormStack>
          <FieldStack
            label={m.bots_folders_form_name()}
            htmlFor="folder-create-name"
            error={nameError}
          >
            <Input
              id="folder-create-name"
              value={name}
              onValueChange={setName}
              invalid={nameInvalid}
              placeholder={m.bots_folders_form_namePlaceholder()}
              disabled={creating}
            />
          </FieldStack>

          {selectableTargets.length > 1 && (
            <FieldStack label={m.bots_folders_form_target()} htmlFor="folder-create-target">
              <Select
                id="folder-create-target"
                variant="field"
                label={m.bots_folders_form_target()}
                value={targetId}
                disabled={creating}
                width="w-[260px]"
                options={selectableTargets.map((target) => ({
                  value: target.target_id,
                  label: targetDisplayName(target, { m, preferNativeName: true }),
                }))}
                onValueChange={(next) => {
                  setSelectedTargetId(next)
                  setRemotePath('')
                }}
              />
            </FieldStack>
          )}

          {targetIsNative ? (
            <FieldStack label={m.bots_folders_form_parent()} help={nativePathHelp}>
              <DirectoryPicker
                botId={botId}
                teamId={teamId}
                targetId={targetId}
                rootPath={WORKSPACE_ROOT}
                rootLabel={selectedTargetName}
                selectedPath={nativeSelectedPath}
                onSelect={handleSelectNativeDirectory}
              />
            </FieldStack>
          ) : (
            <FieldStack
              label={m.bots_folders_form_path()}
              htmlFor="folder-create-remote-path"
              help={remotePathHelp}
            >
              <div className="space-y-2">
                <Input
                  id="folder-create-remote-path"
                  value={remotePath}
                  onValueChange={setRemotePath}
                  placeholder={m.bots_folders_form_remotePathPlaceholder()}
                  disabled={creating}
                />
                {selectedTargetOnline && (
                  <DirectoryPicker
                    key={targetId}
                    botId={botId}
                    teamId={teamId}
                    targetId={targetId}
                    rootLabel={selectedTargetName}
                    selectedPath={remotePath.trim()}
                    onSelect={setRemotePath}
                  />
                )}
              </div>
            </FieldStack>
          )}
        </FormStack>
      </DialogBody>

      <DialogFooter>
        <DialogClose
          render={
            <Button type="button" variant="ghost" size="sm" disabled={creating}>
              {m.common_cancel()}
            </Button>
          }
        />
        <Button
          type="submit"
          variant="primary"
          size="sm"
          disabled={!canSubmit}
          loading={creating}
        >
          {m.bots_folders_create()}
        </Button>
      </DialogFooter>
    </form>
  )
}

export function FolderCreateDialog({
  open,
  onOpenChange,
  botId,
  teamId,
  ...options
}: FolderCreateDialogProps) {
  const m = useMessages()
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent size="lg" showClose>
        <DialogHeader className="pr-8">
          <DialogTitle>{m.bots_folders_createTitle()}</DialogTitle>
          <DialogDescription>{m.bots_folders_createDescription()}</DialogDescription>
        </DialogHeader>

        {open && (
          <FolderCreateDialogBody
            {...options}
            key={`${teamId ?? ''}:${botId}`}
            botId={botId}
            teamId={teamId}
            onClose={() => onOpenChange(false)}
          />
        )}
      </DialogContent>
    </Dialog>
  )
}

export function WorkdirsSection({ botId, teamId }: WorkdirsSectionProps) {
  const m = useMessages()
  const workdirsQuery = useBotWorkdirsQuery(botId, undefined, { teamId })
  const updateWorkdir = useUpdateBotWorkdirMutation()
  const deleteWorkdir = useDeleteBotWorkdirMutation()

  const [createDialogOpen, setCreateDialogOpen] = useState(false)
  const [renameTarget, setRenameTarget] = useState<WorkdirRowItem | null>(null)
  const [renameDraft, setRenameDraft] = useState('')
  const [archivingId, setArchivingId] = useState<string | null>(null)

  const liveWorkdirs = (workdirsQuery.data?.workdirs ?? []).filter(
    (workdir): workdir is WorkdirRowItem & { id: string } =>
      Boolean(workdir.id) && !workdir.archived,
  )

  function openRenameDialog(workdir: WorkdirRowItem) {
    setRenameTarget(workdir)
    setRenameDraft(workdir.name ?? '')
  }

  async function handleRenameSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    const targetId = renameTarget?.id
    const nextName = renameDraft.trim()
    if (!targetId || !nextName || updateWorkdir.isPending) return
    try {
      await updateWorkdir.mutateAsync({
        botId,
        workdirId: targetId,
        teamId,
        body: { name: nextName },
      })
      setRenameTarget(null)
      setRenameDraft('')
    } catch (error) {
      toastApiError(error, m.bots_folders_renameFailed())
    }
  }

  async function handleArchiveWorkdir(workdirId: string) {
    setArchivingId(workdirId)
    try {
      await deleteWorkdir.mutateAsync({ botId, workdirId, teamId })
      toast.success(m.common_deleteSuccess())
    } catch (error) {
      toastApiError(error, m.bots_folders_archiveFailed())
    } finally {
      setArchivingId(null)
    }
  }

  return (
    <TargetScope prefix="bot.container">
      <SettingsSection
        title={m.chat_folders()}
        target="workdirs"
        copyLinkLabel={m.v15_workspace_copyLink()}
        copiedLabel={m.v15_workspace_copied()}
      >
        {workdirsQuery.isPending && !workdirsQuery.data ? (
          <InlineLoadingRow surface="card-row">{m.common_loading()}</InlineLoadingRow>
        ) : workdirsQuery.isError && liveWorkdirs.length === 0 ? (
          <SettingsRow label={m.common_loadFailed()} />
        ) : (
          liveWorkdirs.map((workdir, index) => {
            const isRemote = workdir.target_kind === 'remote'
            return (
              <SettingsRow key={workdir.id} first={index === 0}>
                <div className="flex w-full flex-wrap items-center gap-x-2.5 gap-y-2 @[420px]/settings-card:flex-nowrap">
                  <div className="flex min-w-0 flex-1 items-center gap-3">
                    <FolderGit2
                      size={15}
                      strokeWidth={1.65}
                      className="shrink-0 text-ink-3"
                      aria-hidden="true"
                    />
                    <RowLabel
                      text={
                        <span className="flex flex-wrap items-center gap-1.5">
                          {workdir.name || m.chat_folder()}
                          {isRemote && (
                            <Badge variant="neutral" size="xs">
                              {m.bots_folders_targetRemote()}
                            </Badge>
                          )}
                        </span>
                      }
                      sub={workdir.path && (
                        <span className="block truncate font-mono" title={workdir.path}>
                          {workdir.path}
                        </span>
                      )}
                    />
                  </div>

                  {!isRemote && (
                    <WorkdirGitBranchMenu
                      botId={botId}
                      workdirId={workdir.id}
                      teamId={teamId}
                    />
                  )}

                  <div className="flex shrink-0 items-center gap-1 @[420px]/settings-card:order-3">
                    <IconButton
                      label={m.bots_folders_rename()}
                      size="xs"
                      quiet
                      onClick={() => openRenameDialog(workdir)}
                    >
                      <Pencil size={13} strokeWidth={1.7} aria-hidden="true" />
                    </IconButton>

                    <ConfirmPopover
                      title={m.bots_folders_archiveTitle()}
                      description={m.bots_folders_archiveDescription({
                        name: workdir.name || m.chat_folder(),
                      })}
                      confirmLabel={m.bots_folders_archive()}
                      cancelLabel={m.common_cancel()}
                      destructive
                      loading={archivingId === workdir.id}
                      onConfirm={() => handleArchiveWorkdir(workdir.id)}
                      trigger={
                        <IconButton
                          label={m.bots_folders_archive()}
                          size="xs"
                          quiet
                          disabled={archivingId === workdir.id}
                        >
                          <Archive size={13} strokeWidth={1.7} aria-hidden="true" />
                        </IconButton>
                      }
                    />
                  </div>
                </div>
              </SettingsRow>
            )
          })
        )}
        <SettingsRow
          label={m.bots_folders_create()}
          leading={<Plus size={16} strokeWidth={1.65} aria-hidden="true" />}
          onClick={() => setCreateDialogOpen(true)}
        />
      </SettingsSection>

      <FolderCreateDialog
        open={createDialogOpen}
        onOpenChange={setCreateDialogOpen}
        botId={botId}
        teamId={teamId}
      />

      <Dialog
        open={Boolean(renameTarget)}
        onOpenChange={(open) => {
          if (!open) setRenameTarget(null)
        }}
      >
        <DialogContent size="sm" showClose>
          <DialogHeader className="pr-8">
            <DialogTitle>{m.bots_folders_renameTitle()}</DialogTitle>
          </DialogHeader>
          <form onSubmit={(event) => { void handleRenameSubmit(event) }}>
            <DialogBody>
              <FieldStack label={m.bots_folders_form_name()} htmlFor="workdir-rename-input">
                <Input
                  id="workdir-rename-input"
                  value={renameDraft}
                  placeholder={m.bots_folders_form_namePlaceholder()}
                  onValueChange={setRenameDraft}
                  disabled={updateWorkdir.isPending}
                />
              </FieldStack>
            </DialogBody>
            <DialogFooter>
              <DialogClose
                render={
                  <Button type="button" variant="ghost" size="sm" disabled={updateWorkdir.isPending}>
                    {m.common_cancel()}
                  </Button>
                }
              />
              <Button
                type="submit"
                variant="primary"
                size="sm"
                disabled={!renameDraft.trim()}
                loading={updateWorkdir.isPending}
              >
                {m.common_save()}
              </Button>
            </DialogFooter>
          </form>
        </DialogContent>
      </Dialog>
    </TargetScope>
  )
}
