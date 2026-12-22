import { basenameOfPath } from '@memohai/core/sidebar'
import type { QueryClient } from '@tanstack/react-query'
import { toast } from 'sonner'
import {
  UserFacingError,
  containerKeys,
  createUploadDirectory,
  currentWorkspaceSessionKey,
  prepareWorkspaceWrites,
  resetWorkspaceFileReads,
  uploadContainerFile,
  type WorkspaceFileStamp,
} from '@/data'
import { collectDroppedFiles } from '@/infra/file-drop-guard'
import { getMessages } from '@/infra/i18n'
import { toastApiError } from '@/shared/feedback/toast-error'

const UPLOAD_CONCURRENCY = 3

interface FileSystemEntryLike {
  readonly isFile: boolean
  readonly isDirectory: boolean
  readonly name: string
}

interface FileSystemFileEntryLike extends FileSystemEntryLike {
  readonly isFile: true
  file: (
    successCallback: (file: File) => void,
    errorCallback?: (error: DOMException) => void,
  ) => void
}

interface FileSystemDirectoryReaderLike {
  readEntries: (
    successCallback: (entries: FileSystemEntryLike[]) => void,
    errorCallback?: (error: DOMException) => void,
  ) => void
}

interface FileSystemDirectoryEntryLike extends FileSystemEntryLike {
  readonly isDirectory: true
  createReader: () => FileSystemDirectoryReaderLike
}

export interface UploadFileItem {
  readonly relativePath: string
  readonly replace?: WorkspaceFileStamp
  readonly file: File
}

export interface CollectedUploadBatch {
  readonly files: readonly UploadFileItem[]
  readonly directories: readonly string[]
  readonly hasFolder: boolean
}

interface MutableUploadBatch {
  files: UploadFileItem[]
  directories: string[]
  hasFolder: boolean
}

export interface UploadProgressState {
  readonly done: number
  readonly total: number
  readonly currentFile: string
  readonly percent: number | null
}

function isFileEntry(entry: FileSystemEntryLike): entry is FileSystemFileEntryLike {
  return entry.isFile && typeof (entry as Partial<FileSystemFileEntryLike>).file === 'function'
}

function isDirectoryEntry(entry: FileSystemEntryLike): entry is FileSystemDirectoryEntryLike {
  return (
    entry.isDirectory
    && typeof (entry as Partial<FileSystemDirectoryEntryLike>).createReader === 'function'
  )
}

function sanitizeRelativeSegments(rawPath: string): string[] {
  return rawPath
    .replace(/\\/g, '/')
    .split('/')
    .map((segment) => segment.trim())
    .filter((segment) => Boolean(segment) && segment !== '.' && segment !== '..')
}

export function joinRelativePath(prefix: string, name: string): string {
  const segments = [...sanitizeRelativeSegments(prefix), ...sanitizeRelativeSegments(name)]
  return segments.join('/')
}

function readFileFromEntry(entry: FileSystemFileEntryLike): Promise<File> {
  return new Promise<File>((resolve, reject) => {
    entry.file(resolve, reject)
  })
}

async function readAllDirectoryEntries(
  reader: FileSystemDirectoryReaderLike,
): Promise<FileSystemEntryLike[]> {
  const collected: FileSystemEntryLike[] = []
  while (true) {
    const chunk = await new Promise<FileSystemEntryLike[]>((resolve, reject) => {
      reader.readEntries(resolve, reject)
    })
    if (chunk.length === 0) break
    collected.push(...chunk)
  }
  return collected
}

async function collectFileSystemEntry(
  entry: FileSystemEntryLike,
  parentPrefix: string,
  batch: MutableUploadBatch,
): Promise<void> {
  if (isFileEntry(entry)) {
    const file = await readFileFromEntry(entry)
    const relativePath = joinRelativePath(parentPrefix, entry.name || file.name)
    if (relativePath) {
      batch.files.push({ relativePath, file })
    }
    return
  }
  if (isDirectoryEntry(entry)) {
    batch.hasFolder = true
    const dirRel = joinRelativePath(parentPrefix, entry.name)
    if (dirRel) {
      batch.directories.push(dirRel)
    }
    const children = await readAllDirectoryEntries(entry.createReader())
    for (const child of children) {
      await collectFileSystemEntry(child, dirRel, batch)
    }
  }
}

export async function collectUploadBatchFromDrop(
  transfer: DataTransfer,
): Promise<CollectedUploadBatch> {
  const { directories, files, unreadable } = collectDroppedFiles(transfer)
  if (unreadable) throw new UserFacingError(getMessages().bots_files_readFailed())
  const batch: MutableUploadBatch = {
    files: [],
    directories: [],
    hasFolder: false,
  }
  for (const entry of directories) {
    await collectFileSystemEntry(entry, '', batch)
  }
  for (const file of files) {
    const rel = joinRelativePath('', file.webkitRelativePath || file.name)
    if (!rel) continue
    if (rel.includes('/')) {
      batch.hasFolder = true
    }
    batch.files.push({ relativePath: rel, file })
  }
  return batch
}

function collectOrderedDirectories(
  files: readonly UploadFileItem[],
  explicitDirectories: readonly string[],
): string[] {
  const unique = new Set<string>()
  const addAncestors = (segments: readonly string[]) => {
    for (let i = 1; i <= segments.length; i += 1) {
      unique.add(segments.slice(0, i).join('/'))
    }
  }
  for (const dir of explicitDirectories) {
    const segments = sanitizeRelativeSegments(dir)
    if (segments.length > 0) {
      addAncestors(segments)
    }
  }
  for (const item of files) {
    const segments = sanitizeRelativeSegments(item.relativePath)
    if (segments.length > 1) {
      addAncestors(segments.slice(0, -1))
    }
  }
  return Array.from(unique).sort((a, b) => {
    const depthDiff = a.split('/').length - b.split('/').length
    return depthDiff !== 0 ? depthDiff : a.localeCompare(b)
  })
}

export function invalidFileName(name: string): boolean {
  return name === '.' || name === '..' || /[/\\]/.test(name)
}

export interface PendingReplacements {
  readonly scope: string
  readonly botId: string
  readonly baseDir: string
  readonly batch: CollectedUploadBatch
}

export async function performWorkspaceBatchUpload(params: {
  botId: string
  teamId: string
  scope: string
  computerId: string
  baseDir: string
  batch: CollectedUploadBatch | Promise<CollectedUploadBatch>
  signal: AbortSignal
  queryClient: QueryClient
  setUploading: (uploading: boolean) => void
  setUploadProgress: (progress: UploadProgressState | null) => void
  setPendingReplacements: (pending: PendingReplacements) => void
}): Promise<void> {
  const { botId, teamId, scope, computerId, baseDir, signal, queryClient, setUploading, setUploadProgress } = params
  setUploading(true)
  const initialBatch = 'files' in params.batch ? params.batch : null
  const initialFile = initialBatch?.files[0]
  setUploadProgress({
    done: 0,
    total: initialBatch?.files.length ?? 0,
    currentFile: initialFile ? (basenameOfPath(initialFile.relativePath) || initialFile.file.name) : '',
    percent: initialBatch && initialBatch.files.length > 0 ? 0 : null,
  })
  try {
    const batch = await params.batch
    if (signal.aborted) return
    // A confirmation applies to the original file, not to re-creating its parents.
    const directories = collectOrderedDirectories(batch.files.filter((item) => !item.replace), batch.directories)
    const totalFiles = batch.files.length
    if (totalFiles === 0 && directories.length === 0) return

    const write = await prepareWorkspaceWrites(botId, teamId, scope, computerId)
    if (signal.aborted) return
    const conflicts: UploadFileItem[] = []
    const uploadedPaths: string[] = []
    const blocked = new Set<string>()
    const collision = () => new UserFacingError(getMessages().errors_workspace_file_already_exists())
    let failedCount = 0
    let firstError: unknown = null
    let doneCount = 0

    // Each parent precedes its children. A failed mkdir must not be treated
    // as evidence that it is safe to write underneath that path.
    for (const relDir of directories) {
      if (signal.aborted) break
      if (blocked.has(parentFsPath(relDir))) {
        blocked.add(relDir)
        continue
      }
      const path = joinFsPath(baseDir, relDir)
      try {
        const existing = await write(path, () => {
          if (signal.aborted) throw new Error('Upload aborted')
          return createUploadDirectory(botId, teamId, path, computerId)
        })
        if (existing && !existing.isDir) throw collision()
        if (!existing) uploadedPaths.push(path)
      } catch (error) {
        if (!signal.aborted) {
          blocked.add(relDir)
          firstError ??= error
        }
      }
    }

    if (totalFiles > 0 && !signal.aborted) {
      const totalBytes = batch.files.reduce((sum, item) => sum + item.file.size, 0)
      const loadedByIndex = new Array<number>(totalFiles).fill(0)
      const publishProgress = (currentFile: string) => {
        if (signal.aborted) return
        const loadedBytes = loadedByIndex.reduce((sum, value) => sum + value, 0)
        const percent = totalBytes > 0
          ? Math.min(100, Math.round((loadedBytes / totalBytes) * 100))
          : Math.round((doneCount / totalFiles) * 100)
        setUploadProgress({
          done: doneCount,
          total: totalFiles,
          currentFile,
          percent,
        })
      }

      const firstItem = batch.files[0]!
      publishProgress(basenameOfPath(firstItem.relativePath) || firstItem.file.name)

      let nextIndex = 0
      const workerCount = Math.min(UPLOAD_CONCURRENCY, totalFiles)
      const seen = new Set<string>()
      const runWorker = async () => {
        while (!signal.aborted && nextIndex < totalFiles) {
          const index = nextIndex++
          const item = batch.files[index]!
          const displayName = basenameOfPath(item.relativePath) || item.file.name
          const targetPath = joinFsPath(baseDir, item.relativePath)
          publishProgress(displayName)
          try {
            if (blocked.has(parentFsPath(item.relativePath)) || seen.has(targetPath)) throw collision()
            seen.add(targetPath)
            const existing = await write(targetPath, () => {
              if (signal.aborted) throw new Error('Upload aborted')
              return uploadContainerFile({
                botId,
                teamId,
                path: targetPath,
                file: item.file,
                signal,
                onProgress: ({ loaded, total }) => {
                  if (signal.aborted) return
                  loadedByIndex[index] =
                    total > 0 && item.file.size > 0
                      ? Math.min(item.file.size, Math.round((loaded / total) * item.file.size))
                      : Math.min(item.file.size, loaded)
                  publishProgress(displayName)
                },
              })
            }, item.replace)
            if (existing?.isDir) throw collision()
            if (existing) conflicts.push({ ...item, replace: existing })
            else uploadedPaths.push(targetPath)
          } catch (error) {
            if (!signal.aborted) {
              failedCount += 1
              firstError ??= error
            }
          } finally {
            if (!signal.aborted) {
              loadedByIndex[index] = item.file.size
              doneCount += 1
              publishProgress(displayName)
            }
          }
        }
      }
      await Promise.all(Array.from({ length: workerCount }, () => runWorker()))
    }

    if (currentWorkspaceSessionKey() !== scope) return
    if (uploadedPaths.length > 0 || !signal.aborted) {
      resetWorkspaceFileReads(queryClient, teamId, botId, computerId, uploadedPaths)
      await queryClient.invalidateQueries({
        queryKey: containerKeys.fsAll(teamId, botId),
      })
    }
    if (signal.aborted || currentWorkspaceSessionKey() !== scope) return
    if (conflicts.length) {
      params.setPendingReplacements({
        botId,
        scope,
        baseDir,
        batch: { files: conflicts, directories: [], hasFolder: batch.hasFolder },
      })
    }

    const messages = getMessages()
    if (failedCount > 1) {
      toast.error(messages.bots_files_uploadPartialFailed({ failed: failedCount, total: totalFiles }))
    } else if (firstError) {
      toastApiError(firstError, totalFiles > 0 ? messages.bots_files_uploadFailed() : messages.bots_files_mkdirFailed())
    } else if (!conflicts.length) {
      toast.success(batch.hasFolder ? messages.bots_files_uploadFolderSuccess() : messages.bots_files_uploadSuccess())
    }
  } catch (error) {
    if (!signal.aborted && currentWorkspaceSessionKey() === scope) {
      toastApiError(error, getMessages().bots_files_uploadFailed())
    }
  } finally {
    setUploading(false)
    setUploadProgress(null)
  }
}

export function joinFsPath(dir: string, name: string): string {
  const cleanDir = dir.replace(/\/+$/, '')
  const cleanName = name.replace(/^\/+/, '')
  if (!cleanDir) return `/${cleanName}`
  return `${cleanDir}/${cleanName}`
}

export function parentFsPath(dir: string): string {
  const clean = dir.replace(/\/+$/, '')
  if (!clean || clean === '/') return '/'
  const idx = clean.lastIndexOf('/')
  return idx <= 0 ? '/' : clean.slice(0, idx)
}
