import {
  useContext,
  useEffect,
  useId,
  useRef,
  useState,
  type ChangeEvent,
  type DragEvent,
  type KeyboardEvent,
  type MouseEvent,
  type ReactNode,
} from 'react'
import { useQueryClient } from '@tanstack/react-query'
import { basenameOfPath, formatFileSize } from '@memohai/core/sidebar'
import {
  ArchiveRestore,
  ArrowLeft,
  ArrowUp,
  CheckSquare,
  ChevronRight,
  Copy,
  Download,
  Ellipsis,
  FilePlus,
  FileText,
  FolderPlus,
  FolderUp,
  Pencil,
  RefreshCw,
  Trash2,
  Upload,
} from 'lucide-react'
import { toast } from 'sonner'
import {
  ActionMenu,
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
  Button,
  Checkbox,
  ConfirmDialog,
  ContextMenu,
  ContextMenuContent,
  ContextMenuItem,
  ContextMenuSeparator,
  ContextMenuTrigger,
  IconButton,
  InlineInput,
  InlineLoadingRow,
  Progress,
  Spinner,
  cn,
  copyTextToClipboard,
  type MenuAction,
} from '@memohai/ui'
import {
  UserFacingError,
  canExtractWorkspaceFile,
  containerKeys,
  currentWorkspaceSessionKey,
  defaultFsBeaconBus,
  prepareWorkspaceWrites,
  useContainerFsListQueries,
  useContainerFsMkdirMutation,
  useContainerFsRenameMutation,
  useCreateEmptyFileMutation,
  useDeleteWorkspaceItems,
  useFileComputer,
  useWorkspaceSessionKey,
  useWorkspaceTransfer,
  type WorkspaceDeleteTarget,
  type WorkspaceTransfer,
} from '@/data'
import { FileEditGuard } from '@/embeds/file-preview/file-edit'
import { carriesFiles } from '@/infra/file-drop-guard'
import { getMessages, useMessages } from '@/infra/i18n'
import { toastApiError } from '@/shared/feedback/toast-error'
import { useTheme } from '@/shared/theme'
import { targetDisplayName } from '../../shared/workspace-targets'
import { resolveFileIcon } from './file-icon'
import {
  collectUploadBatchFromDrop,
  invalidFileName,
  joinFsPath,
  joinRelativePath,
  parentFsPath,
  performWorkspaceBatchUpload,
  type CollectedUploadBatch,
  type PendingReplacements,
  type UploadFileItem,
  type UploadProgressState,
} from './workspace-upload'

export interface WorkspaceFileTreeProps {
  readonly botId: string
  readonly teamId: string
  readonly computer: ReturnType<typeof useFileComputer>
  /** Directory whose children form the top level of the tree. */
  readonly rootDir: string
  /** Starting directory when opened from the launcher; back returns there instead of climbing above it. */
  readonly homeDir?: string
  readonly onRootDirChange: (dir: string) => void
  /** Filters the top level by name or path. */
  readonly query: string
  readonly onBack?: () => void
  readonly canWrite: boolean
  readonly onOpenFile: (path: string, title: string) => void
  readonly onFileRenamed?: (botId: string, computerId: string, oldPath: string, newPath: string) => void
  readonly onFileDeleted?: (botId: string, computerId: string, paths: readonly string[]) => void
}

type FsEntry = NonNullable<ReturnType<typeof useContainerFsListQueries>[number]['data']>['entries'][number]

type TreeRow =
  | {
      readonly kind: 'entry'
      readonly entry: FsEntry
      readonly depth: number
      readonly open: boolean
      readonly loading: boolean
    }
  | { readonly kind: 'draft'; readonly parent: string; readonly isDir: boolean; readonly depth: number }
  | { readonly kind: 'error'; readonly dir: string; readonly depth: number }

interface PendingRemoval {
  readonly botId: string
  readonly scope: string
  readonly items: readonly WorkspaceDeleteTarget[]
  readonly singleName?: string
  readonly fromSelection: boolean
}

const ROW_INDENT_PX = 12
const ICON_SIZE = 15
const ICON_STROKE = 1.65

function isWithinDir(dir: string, path: string): boolean {
  return dir === '/' ? path.startsWith('/') && path !== '/' : path.startsWith(dir + '/')
}

// A nested folder is only listed while every folder between it and the root
// is open. Collapsing a parent keeps the children's open state for later.
function isReachable(rootDir: string, dir: string, expanded: ReadonlySet<string>): boolean {
  if (!isWithinDir(rootDir, dir)) return false
  for (let parent = parentFsPath(dir); parent !== rootDir; parent = parentFsPath(parent)) {
    if (parent === '/' || !expanded.has(parent)) return false
  }
  return true
}

function sortEntries(entries: readonly FsEntry[]): FsEntry[] {
  return [...entries].sort((a, b) => {
    if (a.isDir !== b.isDir) return a.isDir ? -1 : 1
    return a.name.localeCompare(b.name)
  })
}

// Deleting or archiving a folder already covers anything selected inside it.
function withoutNested<T extends { readonly path: string }>(items: readonly T[]): T[] {
  return items.filter((item) => !items.some((other) => other !== item && isWithinDir(other.path, item.path)))
}

function renamePathPrefix(path: string, oldPath: string, newPath: string): string {
  if (path === oldPath) return newPath
  return isWithinDir(oldPath, path) ? newPath + path.slice(oldPath.length) : path
}

function FileGlyph({ name }: { readonly name: string }) {
  const { isDark } = useTheme()
  const icon = resolveFileIcon(name, isDark)
  return (
    <span
      aria-hidden="true"
      className="text-[19px] leading-none antialiased [font-family:seti]"
      style={{ color: icon.color }}
    >
      {icon.char}
    </span>
  )
}

function TreeRowFrame({
  depth,
  className,
  children,
  ...rest
}: {
  readonly depth: number
  readonly className?: string
  readonly children: ReactNode
  readonly 'data-fs-path'?: string
}) {
  return (
    <div
      {...rest}
      className={cn('group/fsrow flex h-7 items-center gap-1.5 rounded-lg pr-1 text-[13px]', className)}
      style={{ paddingLeft: 6 + depth * ROW_INDENT_PX }}
    >
      {children}
    </div>
  )
}

export function WorkspaceFileTree({
  botId,
  teamId,
  computer,
  rootDir,
  homeDir = '/data',
  onRootDirChange,
  query,
  onBack,
  canWrite,
  onOpenFile,
  onFileRenamed,
  onFileDeleted,
}: WorkspaceFileTreeProps) {
  const m = useMessages()
  const queryClient = useQueryClient()
  const { hasOpenPath } = useContext(FileEditGuard)
  const { id: computerId } = computer
  const locationReady = Boolean(computerId) && !computer.unavailable
  const scope = useWorkspaceSessionKey()
  const queryLower = query.trim().toLowerCase()

  const [expanded, setExpanded] = useState<ReadonlySet<string>>(() => new Set())
  const [creating, setCreating] = useState<{ readonly parent: string; readonly isDir: boolean } | null>(null)
  const [renamingPath, setRenamingPath] = useState<string | null>(null)
  // The right-clicked row outlives the menu so its items do not change while it fades out.
  const [menuPath, setMenuPath] = useState<string | null>(null)
  const [contextMenuOpen, setContextMenuOpen] = useState(false)
  const [rowMenuPath, setRowMenuPath] = useState<string | null>(null)
  const [pendingRemoval, setPendingRemoval] = useState<PendingRemoval | null>(null)
  const [selection, setSelection] = useState<{
    readonly root: string
    readonly active: boolean
    readonly paths: ReadonlySet<string>
  }>({ root: rootDir, active: false, paths: new Set() })
  const [uploading, setUploading] = useState(false)
  const [uploadProgress, setUploadProgress] = useState<UploadProgressState | null>(null)
  const uploadAbortRef = useRef<AbortController | null>(null)
  const [pendingReplacements, setPendingReplacements] = useState<PendingReplacements | null>(null)
  const replacements = pendingReplacements?.scope === scope && pendingReplacements.botId === botId
    ? pendingReplacements
    : null
  const [isDraggingFiles, setIsDraggingFiles] = useState(false)
  // Menus may ask for an upload into any folder; the picker reports back later.
  const [uploadDir, setUploadDir] = useState(rootDir)
  const fileInputId = useId()
  const folderInputId = useId()
  const dragDepthRef = useRef(0)

  function attachFolderInput(node: HTMLInputElement | null) {
    if (node) {
      node.webkitdirectory = true
      node.setAttribute('directory', '')
    }
  }

  const listedDirs = [rootDir, ...Array.from(expanded).filter((dir) => isReachable(rootDir, dir, expanded))]
  const listings = useContainerFsListQueries(botId, listedDirs, {
    enabled: locationReady,
    teamId,
    computerId,
  })
  const listingByDir = new Map(listedDirs.map((dir, index) => [dir, listings[index]!]))
  const rootListing = listingByDir.get(rootDir)!

  const mkdirMutation = useContainerFsMkdirMutation()
  const createEmptyFile = useCreateEmptyFileMutation()
  const renameMutation = useContainerFsRenameMutation()
  const deleteMutation = useDeleteWorkspaceItems(botId, teamId, scope, computerId)
  const deleting = deleteMutation.isPending
  const removal = canWrite && pendingRemoval?.scope === scope && pendingRemoval.botId === botId
    ? pendingRemoval
    : null
  const deleteFolder = removal?.singleName !== undefined && removal.items[0]?.isDir
  const transfer = useWorkspaceTransfer(botId, teamId, scope, computerId)
  const transferBusy = transfer.isPending || deleting || uploading

  useEffect(() => {
    return () => {
      uploadAbortRef.current?.abort()
    }
  }, [])

  useEffect(() => {
    return defaultFsBeaconBus.subscribe(botId, () => {
      void queryClient.invalidateQueries({
        queryKey: containerKeys.fsAll(teamId, botId),
      })
    })
  }, [botId, teamId, queryClient])

  const rows: TreeRow[] = []
  function appendChildren(dir: string, depth: number) {
    if (creating?.parent === dir) rows.push({ kind: 'draft', parent: dir, isDir: creating.isDir, depth })
    const listing = listingByDir.get(dir)
    if (!listing?.data) {
      if (listing?.isError && depth > 0) rows.push({ kind: 'error', dir, depth })
      return
    }
    const entries = sortEntries(listing.data.entries)
    const visible = depth === 0 && queryLower
      ? entries.filter((entry) =>
          entry.name.toLowerCase().includes(queryLower) || entry.path.toLowerCase().includes(queryLower))
      : entries
    for (const entry of visible) {
      const wantsOpen = entry.isDir && entry.addressable && expanded.has(entry.path)
      const child = wantsOpen ? listingByDir.get(entry.path) : undefined
      // The chevron turns only once the children are known, so a fast
      // listing goes straight from closed to open without a loading frame.
      const settled = Boolean(child?.data) || Boolean(child?.isError)
      rows.push({ kind: 'entry', entry, depth, open: wantsOpen && settled, loading: wantsOpen && !settled })
      if (wantsOpen) appendChildren(entry.path, depth + 1)
    }
  }
  if (locationReady) appendChildren(rootDir, 0)

  const entryRows = rows.flatMap((row) => (row.kind === 'entry' ? [row.entry] : []))
  const selectMode = selection.active && selection.root === rootDir
  const selectable = entryRows.filter((entry) => entry.addressable)
  const selectedEntries = selectMode ? selectable.filter((entry) => selection.paths.has(entry.path)) : []
  const allVisibleSelected = selectable.length > 0 && selectedEntries.length === selectable.length
  const someVisibleSelected = selectedEntries.length > 0
  const menuEntry = menuPath ? entryRows.find((entry) => entry.path === menuPath) : undefined

  function startTransfer(action: WorkspaceTransfer) {
    if (!locationReady || transferBusy || (action.kind === 'extract' && !canWrite)) return
    const extract = action.kind === 'extract'
    const id = `workspace-transfer:${botId}`
    transfer.mutate(action, {
      onSuccess: () => {
        if (currentWorkspaceSessionKey() !== scope) return
        if (extract) toast.success(m.bots_files_extractSuccess(), { id })
        else toast.dismiss(id)
      },
      onError: (error) => {
        if (currentWorkspaceSessionKey() === scope) {
          toastApiError(error, extract ? m.bots_files_extractFailed() : m.bots_files_downloadFailed(), {
            toastOptions: { id },
          })
        }
      },
    })
  }

  function toggleDir(path: string, open?: boolean) {
    setExpanded((prev) => {
      const next = new Set(prev)
      if (open ?? !next.has(path)) next.add(path)
      else next.delete(path)
      return next
    })
  }

  function refresh() {
    void queryClient.invalidateQueries({ queryKey: containerKeys.fsAll(teamId, botId) })
  }

  function changeRoot(dir: string) {
    setPendingRemoval(null)
    setCreating(null)
    setRenamingPath(null)
    onRootDirChange(dir)
  }

  function startCreate(parent: string, isDir: boolean) {
    if (!canWrite) return
    setRenamingPath(null)
    if (parent !== rootDir) toggleDir(parent, true)
    setCreating({ parent, isDir })
  }

  async function handleCreateDir(parent: string, dirName: string) {
    if (!canWrite || mkdirMutation.isPending) return
    if (invalidFileName(dirName)) {
      toast.error(m.bots_files_invalidName())
      return
    }
    const path = joinFsPath(parent, dirName)
    try {
      const write = await prepareWorkspaceWrites(botId, teamId, scope, computerId)
      const existing = await write(path, () => mkdirMutation.mutateAsync({
        botId,
        teamId,
        body: { path, workspace_target_id: computerId },
      }))
      if (currentWorkspaceSessionKey() !== scope) return
      if (existing) {
        toast.error(m.errors_workspace_file_already_exists())
        return
      }
      toast.success(getMessages().bots_files_mkdirSuccess())
    } catch (error) {
      if (currentWorkspaceSessionKey() === scope) toastApiError(error)
    }
  }

  async function handleCreateFile(parent: string, fileName: string) {
    if (!canWrite || createEmptyFile.isPending) return
    if (invalidFileName(fileName)) {
      toast.error(m.bots_files_invalidName())
      return
    }
    const targetPath = joinFsPath(parent, fileName)
    try {
      const result = await createEmptyFile.mutateAsync({ botId, teamId, scope, path: targetPath, computerId })
      if (currentWorkspaceSessionKey() !== scope) return
      if (result === 'exists') {
        toast.error(m.errors_workspace_file_already_exists())
        return
      }
      await queryClient.invalidateQueries({
        queryKey: containerKeys.fsAll(teamId, botId),
      })
      if (currentWorkspaceSessionKey() !== scope) return
      toast.success(getMessages().bots_files_newFileSuccess())
      onOpenFile(targetPath, basenameOfPath(targetPath) || fileName)
    } catch (error) {
      if (currentWorkspaceSessionKey() === scope) toastApiError(error, getMessages().bots_files_newFileFailed())
    }
  }

  function commitDraft(parent: string, isDir: boolean, name: string) {
    setCreating(null)
    if (isDir) void handleCreateDir(parent, name)
    else void handleCreateFile(parent, name)
  }

  async function handleRename(oldPath: string, nextName: string) {
    setRenamingPath(null)
    if (!canWrite) return
    if (invalidFileName(nextName)) {
      toast.error(m.bots_files_invalidName())
      return
    }
    const newPath = joinFsPath(parentFsPath(oldPath), nextName)
    if (newPath === oldPath) return
    try {
      const write = await prepareWorkspaceWrites(botId, teamId, scope, computerId)
      const existing = await write(newPath, () => {
        // A deleted destination may still be open with its own draft in another session.
        if (hasOpenPath(botId, newPath)) throw new UserFacingError(m.bots_files_renameTargetOpen({ path: newPath }))
        return renameMutation.mutateAsync({
          botId,
          teamId,
          computerId,
          body: { oldPath, newPath },
        })
      })
      if (currentWorkspaceSessionKey() !== scope) return
      if (existing) {
        toast.error(m.errors_workspace_file_already_exists())
        return
      }
      setExpanded((prev) => new Set(Array.from(prev, (path) => renamePathPrefix(path, oldPath, newPath))))
      onFileRenamed?.(botId, computerId, oldPath, newPath)
    } catch (error) {
      if (currentWorkspaceSessionKey() === scope) toastApiError(error)
    }
  }

  function requestRemoval(targets: readonly FsEntry[], singleName?: string) {
    if (!canWrite || transferBusy || targets.length === 0) return
    // Freeze the names and stamps at confirmation time. A directory refresh
    // must not change what the pending dialog authorizes.
    setPendingRemoval({
      scope,
      botId,
      singleName,
      fromSelection: singleName === undefined,
      items: withoutNested(targets).map(({ path, isDir, size, modTime }) => ({ path, isDir, size, modTime })),
    })
  }

  function confirmRemoval() {
    if (!removal || deleting) return
    // Prune open folders under deleted paths before mutating so onSettled invalidation
    // does not refetch removed directories and trigger transient 404 requests.
    const removedDirs = removal.items.filter((item) => item.isDir).map((item) => item.path)
    const previousExpanded = removedDirs.length > 0 ? expanded : null
    if (removedDirs.length > 0) {
      setExpanded((prev) => new Set(Array.from(prev).filter((path) =>
        !removedDirs.some((dir) => path === dir || isWithinDir(dir, path)))))
    }
    deleteMutation.mutate(removal.items, {
      onSuccess: ({ changed, failed, firstError }) => {
        if (scope !== currentWorkspaceSessionKey()) return
        setPendingRemoval(null)
        const failedSet = new Set(failed)
        if (previousExpanded && failedSet.size > 0) {
          const failedDirs = removedDirs.filter((dir) => failedSet.has(dir))
          if (failedDirs.length > 0) {
            setExpanded((prev) => {
              const next = new Set(prev)
              for (const path of previousExpanded) {
                if (failedDirs.some((dir) => path === dir || isWithinDir(dir, path))) {
                  next.add(path)
                }
              }
              return next
            })
          }
        }
        const deletedPaths = removal.items
          .map((item) => item.path)
          .filter((path) => !failedSet.has(path))
        if (deletedPaths.length > 0) {
          onFileDeleted?.(botId, computerId, deletedPaths)
        }
        const total = removal.items.length
        const count = changed + failed.length
        if (removal.fromSelection) {
          setSelection({ root: rootDir, active: failed.length > 0, paths: new Set(failed) })
          if (count === 0) toast.success(m.bots_files_deleteSuccess())
          else {
            const message = m.bots_files_batchDeletePartialFailed({ failed: count, total })
            toast.error(changed ? message + ' ' + m.bots_files_deleteChanged() : message)
          }
        } else if (changed) {
          toast.error(m.bots_files_deleteChanged())
        } else if (count) {
          toastApiError(firstError, m.bots_files_deleteFailed())
        }
      },
      onError: (error) => {
        if (scope !== currentWorkspaceSessionKey()) return
        if (previousExpanded) {
          setExpanded((prev) => new Set([...prev, ...previousExpanded]))
        }
        setPendingRemoval(null)
        toastApiError(error, m.bots_files_deleteFailed())
      },
    })
  }

  function startSelection(initialPath?: string) {
    if (deleting) return
    setPendingRemoval(null)
    setCreating(null)
    setRenamingPath(null)
    setSelection({ root: rootDir, active: true, paths: new Set(initialPath ? [initialPath] : []) })
  }

  function exitSelection() {
    if (deleting) return
    setPendingRemoval(null)
    setSelection({ root: rootDir, active: false, paths: new Set() })
  }

  function toggleSelected(path: string) {
    if (deleting) return
    setSelection((prev) => {
      const paths = new Set(prev.root === rootDir ? prev.paths : [])
      if (paths.has(path)) paths.delete(path)
      else paths.add(path)
      return { root: rootDir, active: true, paths }
    })
  }

  function toggleSelectAll() {
    if (deleting || selectable.length === 0) return
    setSelection({
      root: rootDir,
      active: true,
      paths: allVisibleSelected ? new Set() : new Set(selectable.map((entry) => entry.path)),
    })
  }

  function uploadBatch(batch: CollectedUploadBatch | Promise<CollectedUploadBatch>, baseDir: string) {
    if (!canWrite || uploading) return
    if (baseDir !== rootDir) toggleDir(baseDir, true)
    const controller = new AbortController()
    uploadAbortRef.current = controller
    void performWorkspaceBatchUpload({
      botId,
      teamId,
      scope,
      computerId,
      baseDir,
      batch,
      signal: controller.signal,
      queryClient,
      setUploading,
      setUploadProgress,
      setPendingReplacements,
    }).finally(() => {
      if (uploadAbortRef.current === controller) {
        uploadAbortRef.current = null
      }
    })
  }

  function handleCancelUpload() {
    uploadAbortRef.current?.abort()
  }

  function pickUpload(dir: string, folder: boolean) {
    if (!canWrite || uploading) return
    setUploadDir(dir)
    document.getElementById(folder ? folderInputId : fileInputId)?.click()
  }

  function handleFileUpload(event: ChangeEvent<HTMLInputElement>) {
    const selectedFiles = Array.from(event.target.files ?? [])
    event.target.value = ''
    if (selectedFiles.length === 0 || !canWrite || uploading) return
    const items: UploadFileItem[] = selectedFiles
      .map((file) => ({
        relativePath: joinRelativePath('', file.name),
        file,
      }))
      .filter((item) => Boolean(item.relativePath))
    if (items.length === 0) return
    uploadBatch({ files: items, directories: [], hasFolder: false }, uploadDir)
  }

  function handleFolderUpload(event: ChangeEvent<HTMLInputElement>) {
    const selectedFiles = Array.from(event.target.files ?? [])
    event.target.value = ''
    if (selectedFiles.length === 0 || !canWrite || uploading) return
    const fallbackRoot = m.bots_files_uploadedFolderFallbackName()
    const items: UploadFileItem[] = selectedFiles
      .map((file) => ({
        relativePath: joinRelativePath(
          '',
          file.webkitRelativePath || joinRelativePath(fallbackRoot, file.name),
        ),
        file,
      }))
      .filter((item) => Boolean(item.relativePath))
    if (items.length === 0) return
    uploadBatch({ files: items, directories: [], hasFolder: true }, uploadDir)
  }

  function handleFilesDragEnter(event: DragEvent<HTMLDivElement>) {
    if (!canWrite || !carriesFiles(event.dataTransfer)) return
    event.preventDefault()
    dragDepthRef.current += 1
    if (dragDepthRef.current === 1) {
      setIsDraggingFiles(true)
    }
  }

  function handleFilesDragOver(event: DragEvent<HTMLDivElement>) {
    if (!canWrite || !carriesFiles(event.dataTransfer)) return
    event.preventDefault()
    event.dataTransfer.dropEffect = 'copy'
  }

  function handleFilesDragLeave(event: DragEvent<HTMLDivElement>) {
    if (!canWrite || !carriesFiles(event.dataTransfer)) return
    dragDepthRef.current = Math.max(0, dragDepthRef.current - 1)
    if (dragDepthRef.current === 0) {
      setIsDraggingFiles(false)
    }
  }

  function handleFilesDrop(event: DragEvent<HTMLDivElement>) {
    if (!canWrite || !carriesFiles(event.dataTransfer)) return
    event.preventDefault()
    dragDepthRef.current = 0
    setIsDraggingFiles(false)
    if (uploading) return
    uploadBatch(collectUploadBatchFromDrop(event.dataTransfer), rootDir)
  }

  // One menu serves every row: remember which row was right-clicked.
  function handleContextMenuCapture(event: MouseEvent<HTMLDivElement>) {
    const row = (event.target as HTMLElement).closest<HTMLElement>('[data-fs-path]')
    setMenuPath(row?.dataset.fsPath ?? null)
  }

  async function copyEntryPath(path: string) {
    if (await copyTextToClipboard(path)) toast.success(m.common_copied())
    else toast.error(m.common_copyFailed())
  }

  function entryActions(entry: FsEntry): MenuAction[] {
    const name = entry.name || basenameOfPath(entry.path)
    const actions: MenuAction[] = []
    if (!entry.isDir) {
      actions.push({ id: 'open', label: m.common_open(), icon: <FileText size={ICON_SIZE} strokeWidth={ICON_STROKE} />, onSelect: () => onOpenFile(entry.path, name) })
    } else if (canWrite) {
      actions.push(
        { id: 'new-file', label: m.bots_files_newFile(), icon: <FilePlus size={ICON_SIZE} strokeWidth={ICON_STROKE} />, onSelect: () => startCreate(entry.path, false) },
        { id: 'new-folder', label: m.bots_files_newFolder(), icon: <FolderPlus size={ICON_SIZE} strokeWidth={ICON_STROKE} />, onSelect: () => startCreate(entry.path, true) },
        { id: 'upload', label: m.bots_files_upload(), icon: <Upload size={ICON_SIZE} strokeWidth={ICON_STROKE} />, disabled: uploading, onSelect: () => pickUpload(entry.path, false) },
        { id: 'upload-folder', label: m.bots_files_uploadFolder(), icon: <FolderUp size={ICON_SIZE} strokeWidth={ICON_STROKE} />, disabled: uploading, onSelect: () => pickUpload(entry.path, true) },
      )
    }
    actions.push({
      id: 'download',
      label: m.bots_files_download(),
      icon: <Download size={ICON_SIZE} strokeWidth={ICON_STROKE} />,
      separate: actions.length > 0,
      disabled: transferBusy,
      onSelect: () => startTransfer({ kind: 'download', path: entry.path, name, isDir: entry.isDir }),
    })
    actions.push({
      id: 'copy-path',
      label: m.chat_tabMenu_copyFilePath(),
      icon: <Copy size={ICON_SIZE} strokeWidth={ICON_STROKE} />,
      onSelect: () => void copyEntryPath(entry.path),
    })
    if (canWrite && !entry.isDir && canExtractWorkspaceFile(entry.name)) {
      actions.push({ id: 'extract', label: m.bots_files_extract(), icon: <ArchiveRestore size={ICON_SIZE} strokeWidth={ICON_STROKE} />, disabled: transferBusy, onSelect: () => startTransfer({ kind: 'extract', path: entry.path }) })
    }
    actions.push({ id: 'select', label: m.bots_files_selectMode(), icon: <CheckSquare size={ICON_SIZE} strokeWidth={ICON_STROKE} />, onSelect: () => startSelection(entry.path) })
    if (canWrite) {
      actions.push(
        { id: 'rename', label: m.bots_files_rename(), icon: <Pencil size={ICON_SIZE} strokeWidth={ICON_STROKE} />, separate: true, disabled: transferBusy, onSelect: () => setRenamingPath(entry.path) },
        { id: 'delete', label: m.bots_files_delete(), icon: <Trash2 size={ICON_SIZE} strokeWidth={ICON_STROKE} />, destructive: true, disabled: transferBusy, onSelect: () => requestRemoval([entry], name) },
      )
    }
    return actions
  }

  const rootActions: MenuAction[] = [
    ...(canWrite
      ? [
          { id: 'new-file', label: m.bots_files_newFile(), icon: <FilePlus size={ICON_SIZE} strokeWidth={ICON_STROKE} />, onSelect: () => startCreate(rootDir, false) },
          { id: 'new-folder', label: m.bots_files_newFolder(), icon: <FolderPlus size={ICON_SIZE} strokeWidth={ICON_STROKE} />, onSelect: () => startCreate(rootDir, true) },
          { id: 'upload', label: m.bots_files_upload(), icon: <Upload size={ICON_SIZE} strokeWidth={ICON_STROKE} />, disabled: uploading, onSelect: () => pickUpload(rootDir, false) },
          { id: 'upload-folder', label: m.bots_files_uploadFolder(), icon: <FolderUp size={ICON_SIZE} strokeWidth={ICON_STROKE} />, disabled: uploading, onSelect: () => pickUpload(rootDir, true) },
        ]
      : []),
    ...(selectable.length > 0
      ? [{ id: 'select', label: m.bots_files_selectMode(), icon: <CheckSquare size={ICON_SIZE} strokeWidth={ICON_STROKE} />, separate: canWrite, onSelect: () => startSelection() }]
      : []),
    { id: 'refresh', label: m.common_refresh(), icon: <RefreshCw size={ICON_SIZE} strokeWidth={ICON_STROKE} />, separate: true, onSelect: refresh },
  ]
  const contextActions = menuEntry && !selectMode && menuEntry.addressable ? entryActions(menuEntry) : rootActions

  function handleRowKeyDown(event: KeyboardEvent<HTMLButtonElement>, entry: FsEntry, open: boolean) {
    if (!entry.isDir || selectMode) return
    if (event.key === 'ArrowRight' && !open) {
      event.preventDefault()
      toggleDir(entry.path, true)
    } else if (event.key === 'ArrowLeft' && open) {
      event.preventDefault()
      toggleDir(entry.path, false)
    }
  }

  function renderRow(row: TreeRow) {
    if (row.kind === 'draft') {
      return (
        <TreeRowFrame key={`draft:${row.parent}`} depth={row.depth} className="bg-hover-soft">
          <span className="flex w-4 shrink-0 justify-center text-ink-3">
            {row.isDir
              ? <ChevronRight size={16} strokeWidth={1.6} aria-hidden="true" />
              : <FileGlyph name="" />}
          </span>
          <InlineInput
            defaultValue=""
            aria-label={row.isDir ? m.bots_files_folderNamePlaceholder() : m.bots_files_fileNamePlaceholder()}
            placeholder={row.isDir ? m.bots_files_folderNamePlaceholder() : m.bots_files_fileNamePlaceholder()}
            className="text-[13px]"
            onCommit={(name) => commitDraft(row.parent, row.isDir, name)}
            onCancel={() => setCreating(null)}
          />
        </TreeRowFrame>
      )
    }

    if (row.kind === 'error') {
      const listing = listingByDir.get(row.dir)
      return (
        <TreeRowFrame key={`error:${row.dir}`} depth={row.depth} className="text-ink-3">
          <span className="w-4 shrink-0" aria-hidden="true" />
          <span className="min-w-0 flex-1 truncate">{m.bots_files_loadFailed()}</span>
          <Button size="xs" variant="ghost" onClick={() => void listing?.refetch()}>
            {m.common_retry()}
          </Button>
        </TreeRowFrame>
      )
    }

    const { entry, depth, open, loading } = row
    const name = entry.name || entry.path
    if (!entry.addressable) {
      return (
        <TreeRowFrame key={entry.path} depth={depth} className="text-ink-3">
          <span title={m.bots_files_unsupportedNameHint()} className="flex min-w-0 flex-1 items-center gap-1.5">
            <span className="w-4 shrink-0" aria-hidden="true" />
            <span className="min-w-0 flex-1 truncate whitespace-pre">“{name}”</span>
            <span className="shrink-0 text-[12px]">{m.bots_files_unsupportedName()}</span>
          </span>
        </TreeRowFrame>
      )
    }

    const selected = selectMode && selection.paths.has(entry.path)
    const renaming = !selectMode && renamingPath === entry.path
    const rowMenuOpen = rowMenuPath === entry.path
    return (
      <TreeRowFrame
        key={entry.path}
        data-fs-path={entry.path}
        depth={depth}
        className={cn(
          'text-ink',
          selected
            ? 'bg-selected'
            : rowMenuOpen || (contextMenuOpen && menuPath === entry.path)
              ? 'bg-hover-soft'
              : 'hover:bg-hover-soft has-[:focus-visible]:bg-hover-soft',
        )}
      >
        {selectMode && (
          <Checkbox
            checked={selected}
            disabled={deleting}
            aria-label={m.bots_files_selectItem({ name })}
            onCheckedChange={() => toggleSelected(entry.path)}
          />
        )}
        {renaming ? (
          <>
            <span className="flex w-4 shrink-0 justify-center text-ink-3">
              {entry.isDir ? <ChevronRight size={16} strokeWidth={1.6} aria-hidden="true" /> : <FileGlyph name={entry.name} />}
            </span>
            <InlineInput
              defaultValue={entry.name}
              aria-label={m.bots_files_rename()}
              className="text-[13px]"
              onCommit={(next) => {
                void handleRename(entry.path, next)
              }}
              onCancel={() => setRenamingPath(null)}
            />
          </>
        ) : (
          <>
            <button
              type="button"
              aria-expanded={entry.isDir && !selectMode ? open : undefined}
              disabled={selectMode && deleting}
              onClick={() => {
                if (selectMode) toggleSelected(entry.path)
                else if (entry.isDir) toggleDir(entry.path)
                else onOpenFile(entry.path, name)
              }}
              onKeyDown={(event) => handleRowKeyDown(event, entry, open)}
              className="flex h-full min-w-0 flex-1 items-center gap-1.5 text-left outline-none"
            >
              <span className="flex w-4 shrink-0 justify-center text-ink-3">
                {entry.isDir ? (
                  <ChevronRight
                    size={16}
                    strokeWidth={1.6}
                    aria-hidden="true"
                    className={cn('transition-[rotate] duration-150', open && 'rotate-90')}
                  />
                ) : (
                  <FileGlyph name={entry.name} />
                )}
              </span>
              <span className="min-w-0 flex-1 truncate">{name}</span>
              {loading && <Spinner size="xs" className="text-ink-3" />}
              {!entry.isDir && typeof entry.size === 'number' && (
                <span
                  className={cn(
                    'shrink-0 text-[11.5px] text-ink-3 tabular-nums',
                    !selectMode && 'group-hover/fsrow:hidden group-has-[:focus-visible]/fsrow:hidden [@media(hover:none)]:hidden',
                    rowMenuOpen && 'hidden',
                  )}
                >
                  {formatFileSize(entry.size)}
                </span>
              )}
            </button>
            {!selectMode && (
              <span
                className={cn(
                  'shrink-0',
                  rowMenuOpen
                    ? 'flex'
                    : 'hidden group-hover/fsrow:flex group-has-[:focus-visible]/fsrow:flex [@media(hover:none)]:flex',
                )}
              >
                <ActionMenu
                  items={entryActions(entry)}
                  onOpenChange={(nextOpen) => setRowMenuPath(nextOpen ? entry.path : null)}
                  content={{ align: 'end', width: 'w-[180px]' }}
                  trigger={
                    <IconButton
                      label={m.common_actions()}
                      tip={false}
                      size="xs"
                      quiet
                      active={rowMenuOpen}
                      className="[@media(hover:none)]:size-7"
                    >
                      <Ellipsis size={14} strokeWidth={1.8} aria-hidden="true" />
                    </IconButton>
                  }
                />
              </span>
            )}
          </>
        )}
      </TreeRowFrame>
    )
  }

  const locationName = computer.target ? targetDisplayName(computer.target, { m }) : ''
  const locationLabel = locationName ? `${locationName}: ${rootDir}` : rootDir
  const quietIcon = { size: 14, strokeWidth: 1.7, 'aria-hidden': true } as const

  return (
    <div
      onDragEnter={handleFilesDragEnter}
      onDragOver={handleFilesDragOver}
      onDragLeave={handleFilesDragLeave}
      onDrop={handleFilesDrop}
      className={cn(
        'group/files relative -mx-1 mt-3 rounded-xl border border-transparent p-1',
        canWrite && isDraggingFiles && 'border-accent bg-accent/5',
      )}
    >
      {canWrite && isDraggingFiles && (
        <div
          aria-hidden="true"
          className="pointer-events-none absolute inset-0 z-10 flex flex-col items-center justify-center gap-1.5 rounded-xl border border-dashed border-accent bg-page/85 px-4 text-center"
        >
          <Upload size={18} strokeWidth={1.7} className="text-accent" aria-hidden="true" />
          <span className="text-[12.5px] font-medium text-ink">
            {m.bots_files_dropToUpload()}
          </span>
        </div>
      )}

      <div className="flex h-7 items-center gap-0.5 pl-0.5">
        {rootDir !== '/' && (!onBack || rootDir !== homeDir) ? (
          <IconButton
            label={m.common_back()}
            size="xs"
            quiet
            disabled={deleting}
            onClick={() => changeRoot(parentFsPath(rootDir))}
          >
            <ArrowUp {...quietIcon} />
          </IconButton>
        ) : onBack ? (
          <IconButton
            label={m.common_back()}
            size="xs"
            quiet
            disabled={deleting}
            onClick={onBack}
          >
            <ArrowLeft {...quietIcon} />
          </IconButton>
        ) : null}

        <span
          className="min-w-0 flex-1 truncate px-1.5 text-[12px] font-medium text-ink-3"
          title={locationLabel}
        >
          {locationLabel}
        </span>

        <div
          className={cn(
            'flex shrink-0 items-center gap-0.5 transition-opacity duration-150',
            'opacity-0 group-hover/files:opacity-100 group-focus-within/files:opacity-100 [@media(hover:none)]:opacity-100',
          )}
        >
          {canWrite && (
            <>
              <IconButton
                label={m.bots_files_newFile()}
                size="xs"
                quiet
                onClick={() => startCreate(rootDir, false)}
              >
                <FilePlus {...quietIcon} />
              </IconButton>
              <IconButton
                label={m.bots_files_newFolder()}
                size="xs"
                quiet
                onClick={() => startCreate(rootDir, true)}
              >
                <FolderPlus {...quietIcon} />
              </IconButton>
              <ActionMenu
                items={[
                  { id: 'upload', label: m.bots_files_upload(), icon: <Upload size={ICON_SIZE} strokeWidth={ICON_STROKE} />, onSelect: () => pickUpload(rootDir, false) },
                  { id: 'upload-folder', label: m.bots_files_uploadFolder(), icon: <FolderUp size={ICON_SIZE} strokeWidth={ICON_STROKE} />, onSelect: () => pickUpload(rootDir, true) },
                ]}
                disabled={uploading}
                content={{ align: 'end', width: 'w-[180px]' }}
                trigger={
                  <IconButton label={m.bots_files_upload()} size="xs" quiet disabled={uploading}>
                    <Upload {...quietIcon} />
                  </IconButton>
                }
              />
            </>
          )}
          <IconButton label={m.common_refresh()} size="xs" quiet onClick={refresh}>
            <RefreshCw {...quietIcon} />
          </IconButton>
        </div>
      </div>

      {canWrite && (
        <>
          <input id={fileInputId} type="file" multiple className="hidden" onChange={handleFileUpload} />
          <input id={folderInputId} ref={attachFolderInput} type="file" multiple className="hidden" onChange={handleFolderUpload} />
        </>
      )}

      {uploading && (
        <div
          role="status"
          aria-live="polite"
          className="mt-1.5 flex flex-col gap-1.5 rounded-xl border border-line bg-surface px-2.5 py-2"
        >
          <div className="flex items-center justify-between gap-2 text-[12px]">
            <span
              className="min-w-0 flex-1 truncate text-ink-2"
              title={uploadProgress?.currentFile || undefined}
            >
              {uploadProgress && uploadProgress.total > 1
                ? `${m.bots_files_uploadProgress({ done: uploadProgress.done, total: uploadProgress.total })}${uploadProgress.currentFile ? `: ${uploadProgress.currentFile}` : ''}`
                : uploadProgress?.currentFile || m.chat_uploadingAttachments()}
            </span>
            {uploadProgress && uploadProgress.percent !== null && (
              <span className="shrink-0 font-mono text-[11.5px] text-ink-3 tabular-nums">
                {uploadProgress.percent}%
              </span>
            )}
            <Button
              type="button"
              size="xs"
              variant="ghost"
              onClick={handleCancelUpload}
            >
              {m.common_cancel()}
            </Button>
          </div>
          <Progress
            value={uploadProgress?.percent ?? null}
            aria-label={m.bots_files_upload()}
          />
        </div>
      )}

      {selectMode && (
        <div className="mt-1.5 flex flex-wrap items-center justify-between gap-2 rounded-xl border border-line bg-surface px-2.5 py-1.5">
          <div className="flex min-w-0 items-center gap-2">
            <Checkbox
              checked={allVisibleSelected}
              indeterminate={someVisibleSelected && !allVisibleSelected}
              disabled={selectable.length === 0 || deleting}
              aria-label={m.bots_files_selectAll()}
              onCheckedChange={() => toggleSelectAll()}
            />
            <button
              type="button"
              disabled={selectable.length === 0 || deleting}
              onClick={toggleSelectAll}
              className="shrink-0 text-[12px] font-medium text-ink-2 outline-none hover:text-ink disabled:pointer-events-none disabled:opacity-40"
            >
              {m.bots_files_selectAll()}
            </button>
            <span className="truncate text-[12px] text-ink-3 tabular-nums">
              {m.bots_files_selectedCount({ count: selectedEntries.length })}
            </span>
          </div>
          <div className="ml-auto flex shrink-0 items-center gap-1">
            <Button size="xs" variant="ghost" disabled={deleting} onClick={exitSelection}>
              {m.common_cancel()}
            </Button>
            <IconButton
              size="xs"
              label={m.bots_files_download()}
              disabled={selectedEntries.length === 0 || transferBusy}
              onClick={() => startTransfer({ kind: 'archive', paths: withoutNested(selectedEntries).map((entry) => entry.path) })}
            >
              <Download size={13} strokeWidth={1.75} aria-hidden="true" />
            </IconButton>
            {canWrite && (
              <Button
                size="xs"
                variant="danger"
                leadingIcon={<Trash2 size={12} strokeWidth={1.75} aria-hidden="true" />}
                disabled={selectedEntries.length === 0 || transferBusy}
                loading={deleting}
                onClick={() => requestRemoval(selectedEntries)}
              >
                {m.bots_files_delete()}
              </Button>
            )}
          </div>
        </div>
      )}

      <ContextMenu onOpenChange={setContextMenuOpen}>
        <ContextMenuTrigger
          onContextMenuCapture={handleContextMenuCapture}
          className="mt-1 block min-h-24 pb-6"
        >
          {!locationReady && !computer.unavailable ? (
            <InlineLoadingRow className="px-2 py-1.5">{m.common_loading()}</InlineLoadingRow>
          ) : computer.unavailable || rootListing.isError ? (
            <div className="flex items-center justify-between gap-2 rounded-xl border border-line bg-surface px-2.5 py-2 text-[13px] text-ink-2">
              <span className="min-w-0 flex-1 truncate">
                {computer.unavailable ? m.chat_computerLookupFailed() : m.bots_files_loadFailed()}
              </span>
              <Button
                type="button"
                variant="secondary"
                size="xs"
                onClick={() => {
                  void (computer.unavailable ? computer.retry() : rootListing.refetch())
                }}
              >
                {m.common_retry()}
              </Button>
            </div>
          ) : rootListing.isPending ? (
            <InlineLoadingRow className="px-2 py-1.5">{m.common_loading()}</InlineLoadingRow>
          ) : rows.length === 0 ? (
            <div className="px-2 py-1.5 text-[13px] text-ink-3">
              {queryLower ? m.supermarket_noResults() : m.bots_files_empty()}
            </div>
          ) : (
            <div className="space-y-px">{rows.map(renderRow)}</div>
          )}
        </ContextMenuTrigger>
        <ContextMenuContent width="w-[180px]">
          {contextActions.map((action) => (
            <ContextMenuActionItem key={action.id} action={action} />
          ))}
        </ContextMenuContent>
      </ContextMenu>

      <AlertDialog
        open={Boolean(replacements)}
        onOpenChange={(open) => {
          if (!open) setPendingReplacements(null)
        }}
      >
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>{m.bots_files_replaceTitle()}</AlertDialogTitle>
            <AlertDialogDescription>
              {m.bots_files_replaceDescription({ count: replacements?.batch.files.length ?? 0 })}
            </AlertDialogDescription>
          </AlertDialogHeader>
          <ul className="max-h-48 overflow-auto text-sm text-ink-2">
            {replacements?.batch.files.map(({ relativePath }) => (
              <li key={relativePath} className="break-all">{joinFsPath(replacements.baseDir, relativePath)}</li>
            ))}
          </ul>
          <AlertDialogFooter>
            <AlertDialogCancel size="md">{m.bots_files_skip()}</AlertDialogCancel>
            <AlertDialogAction
              size="md"
              disabled={!canWrite || uploading}
              onClick={() => {
                if (replacements) uploadBatch(replacements.batch, replacements.baseDir)
                setPendingReplacements(null)
              }}
            >
              {m.bots_files_replace()}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>

      <ConfirmDialog
        open={removal !== null}
        onOpenChange={(open) => {
          if (!open && !deleting) setPendingRemoval(null)
        }}
        title={deleteFolder ? m.bots_files_confirmDeleteFolderTitle() : m.bots_files_confirmDelete()}
        description={removal?.singleName === undefined
          ? m.bots_files_confirmBatchDeleteMessage({ count: removal?.items.length ?? 0 })
          : deleteFolder
            ? m.bots_files_confirmDeleteFolderMessage({ name: removal.singleName })
            : m.bots_files_confirmDeleteMessage({ name: removal.singleName })}
        cancelLabel={m.common_cancel()}
        confirmLabel={removal?.singleName === undefined ? m.bots_files_delete() : m.common_delete()}
        cancelDisabled={deleting}
        disabled={deleting || !removal}
        loading={deleting}
        onConfirm={confirmRemoval}
      />
    </div>
  )
}

function ContextMenuActionItem({ action }: { readonly action: MenuAction }) {
  return (
    <>
      {action.separate && <ContextMenuSeparator />}
      <ContextMenuItem
        icon={action.icon}
        danger={action.destructive}
        disabled={action.disabled}
        onClick={action.onSelect}
      >
        {action.label}
      </ContextMenuItem>
    </>
  )
}

export default WorkspaceFileTree
