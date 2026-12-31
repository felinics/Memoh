import { Suspense, useEffect, useEffectEvent, useLayoutEffect, useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { useStore } from 'zustand'
import { basenameOfPath, formatFileSize } from '@memohai/core/sidebar'
import {
  AlertTriangle,
  Check,
  Code2,
  Download,
  Eye,
  GitCompareArrows,
  Pencil,
  RefreshCw,
  X,
} from 'lucide-react'
import {
  ConfirmDialog,
  Button,
  FileSheetIcon,
  IconButton,
  ScrollArea,
  cn,
} from '@memohai/ui'
import {
  apiErrorStatus,
  containerKeys,
  downloadBlob,
  downloadContainerFile,
  hasWorkspaceScope,
  parseMemohError,
  prepareWorkspaceWrites,
  UserFacingError,
  resolveApiErrorMessage,
  useContainerFsReadQuery,
  useContainerFsStatQuery,
  useCurrentTeamId,
  useFileComputer,
  useObjectUrl,
  useVisiblePoll,
  useWorkspaceSessionKey,
  useWriteContainerFsMutation,
  verifyFileComputer,
  verifyWorkspaceActor,
  verifyWorkspaceFileAccess,
} from '@/data'
import { getMessages, useMessages } from '@/infra/i18n'
import { formatLocalizedApiError } from '@/shared/feedback/toast-error'
import { MarkdownBody } from '@/shared/markdown'
import { DOCX_PREVIEW_MAX_BYTES, PDF_PREVIEW_MAX_BYTES } from './docx-sandbox'
import { isRevisionConflictError, type FileEditor } from './file-edit'
import { lazyPanel } from '../lazy-panel'
import { inferMonacoLanguage, isHtmlFilePath } from './monaco-lazy'

const LazyMonacoFileEditor = lazyPanel(() => import('./MonacoFileEditor'))

const LazyMonacoDiffViewer = lazyPanel(() => import('./MonacoDiffViewer'))

const LazyDocumentPreview = lazyPanel(() => import('./DocumentPreview'))

const EXTERNAL_CHANGE_POLL_INTERVAL_MS = 8000
const TEXT_PREVIEW_MAX_BYTES = 2 * 1024 * 1024
const IMAGE_PREVIEW_MAX_BYTES = 20 * 1024 * 1024
const BLOB_PREVIEW_GC_TIME_MS = 30_000

type SaveIntent = 'save' | 'replace' | 'restore'

export type FilePreviewKind =
  | 'markdown'
  | 'code'
  | 'text'
  | 'image'
  | 'pdf'
  | 'docx'
  | 'binary'

export interface FilePreviewEmbedProps {
  botId: string
  path: string
  teamId?: string
  isActive?: boolean
  readOnly?: boolean
  className?: string
  editor: FileEditor
}

const MARKDOWN_EXTENSIONS = new Set(['md', 'mdx', 'markdown'])
const IMAGE_EXTENSIONS = new Set([
  'png',
  'jpg',
  'jpeg',
  'gif',
  'webp',
  'svg',
  'bmp',
  'ico',
  'avif',
])
const BINARY_EXTENSIONS = new Set([
  'zip',
  'tar',
  'gz',
  'tgz',
  'bz2',
  'xz',
  '7z',
  'rar',
  'wasm',
  'bin',
  'exe',
  'dll',
  'so',
  'dylib',
  'dmg',
  'pkg',
  'deb',
  'rpm',
  'mp4',
  'mov',
  'webm',
  'mkv',
  'avi',
  'mp3',
  'wav',
  'flac',
  'ogg',
  'm4a',
  'woff',
  'woff2',
  'ttf',
  'otf',
  'eot',
  'doc',
  'xls',
  'xlsx',
  'ppt',
  'pptx',
  'sqlite',
  'db',
])

function extractExtension(filePath: string): string {
  const filename = basenameOfPath(filePath).toLowerCase()
  const dot = filename.lastIndexOf('.')
  if (dot <= 0 || dot === filename.length - 1) return ''
  return filename.slice(dot + 1)
}

export function detectFilePreviewKind(filePath: string): FilePreviewKind {
  const ext = extractExtension(filePath)
  if (MARKDOWN_EXTENSIONS.has(ext)) return 'markdown'
  if (IMAGE_EXTENSIONS.has(ext)) return 'image'
  if (ext === 'pdf') return 'pdf'
  if (ext === 'docx') return 'docx'
  if (BINARY_EXTENSIONS.has(ext)) return 'binary'
  return inferMonacoLanguage(filePath) === 'plaintext' ? 'text' : 'code'
}

function getPreviewMaxBytes(kind: FilePreviewKind): number | null {
  switch (kind) {
    case 'markdown':
    case 'code':
    case 'text':
      return TEXT_PREVIEW_MAX_BYTES
    case 'image':
      return IMAGE_PREVIEW_MAX_BYTES
    case 'docx':
      return DOCX_PREVIEW_MAX_BYTES
    case 'pdf':
      return PDF_PREVIEW_MAX_BYTES
    case 'binary':
      return null
  }
}

function PreviewLoadingFallback() {
  const m = useMessages()
  return (
    <div className="flex min-h-0 flex-1 items-center justify-center bg-page">
      <p className="text-[13px] text-ink-3">{m.common_loading()}</p>
    </div>
  )
}

async function performContainerFileDownload(params: {
  botId: string
  path: string
  filename: string
  teamId: string
  computerId: string
  scope: string
  cachedBlob?: Blob
  setDownloading: (downloading: boolean) => void
  setDownloadError: (message: string) => void
}): Promise<void> {
  const { botId, path, filename, teamId, cachedBlob, setDownloading, setDownloadError } = params
  setDownloadError('')
  setDownloading(true)
  try {
    await verifyWorkspaceFileAccess(botId, teamId, params.scope, params.computerId)
    const blob =
      cachedBlob
      ?? (await downloadContainerFile(botId, { path }, { teamId }))
    if (!cachedBlob) await verifyWorkspaceActor(params.scope, teamId)
    downloadBlob(blob, filename)
  } catch (error) {
    setDownloadError(resolveApiErrorMessage(error, getMessages().bots_files_downloadFailed()))
  } finally {
    setDownloading(false)
  }
}

export function FilePreviewEmbed({
  botId,
  path,
  teamId,
  isActive = true,
  readOnly = false,
  className,
  editor,
}: FilePreviewEmbedProps) {
  const m = useMessages()
  const { teamId: activeTeamId } = useCurrentTeamId()
  const resolvedTeamId = teamId ?? activeTeamId

  const { editing, draft, baseRevision, computerId: editComputer, saving: isSaving, conflict, error: saveError } = useStore(editor)
  // Renaming a text file to a non-text extension must not hide an open draft.
  const previewKind = detectFilePreviewKind(path)
  const kind = editing && !readOnly && previewKind !== 'markdown' && previewKind !== 'code' ? 'text' : previewKind
  const filename = basenameOfPath(path) || 'file'
  const isTextKind = kind === 'markdown' || kind === 'code' || kind === 'text'
  const isDocumentKind = kind === 'pdf' || kind === 'docx'
  const isBlobPreviewKind = kind === 'image' || isDocumentKind
  const canToggleHtmlPreview = kind === 'code' && isHtmlFilePath(path)

  const isEditing = !readOnly && isTextKind && editing
  const [htmlPreview, setHtmlPreview] = useState(false)
  const [compareOpen, setCompareOpen] = useState(false)
  const [downloadError, setDownloadError] = useState('')
  const [isDownloading, setIsDownloading] = useState(false)
  const [pendingDiscard, setPendingDiscard] = useState<'reload' | 'discard' | null>(null)
  const [failedImageUrl, setFailedImageUrl] = useState<string | null>(null)

  // A draft belongs to the computer on which editing began. Keep its cache
  // and editor intact if the Bot switches to a different default computer.
  const computer = useFileComputer(botId, resolvedTeamId)
  const computerId = isEditing ? editComputer ?? '' : computer.id
  const locationChanged = isEditing && Boolean(computer.id) && computerId !== computer.id
  const locationBlocked = computer.unavailable || !computer.id || !computerId || locationChanged
  const previewMaxBytes = getPreviewMaxBytes(kind)
  const needsSizeCheck = !isEditing && !locationBlocked && previewMaxBytes !== null && Boolean(path)
  const statQuery = useContainerFsStatQuery(
    botId,
    { path },
    { enabled: needsSizeCheck, teamId: resolvedTeamId, computerId },
  )
  const statSize =
    typeof statQuery.data?.size === 'number' && Number.isFinite(statQuery.data.size)
      ? statQuery.data.size
      : undefined
  const isStatOversized = previewMaxBytes !== null && statSize !== undefined && statSize > previewMaxBytes
  const sizeCheckPassed = !needsSizeCheck || (statQuery.isSuccess && !isStatOversized)

  const readQuery = useContainerFsReadQuery(
    botId,
    { path },
    { enabled: isTextKind && Boolean(path) && !locationBlocked && sizeCheckPassed, teamId: resolvedTeamId, computerId },
  )

  const blobQuery = useQuery({
    queryKey: containerKeys.fsBlob(resolvedTeamId, botId, path, computerId),
    queryFn: async ({ signal }) => {
      const [blob] = await Promise.all([
        downloadContainerFile(botId, { path }, { signal, teamId: resolvedTeamId }),
        verifyFileComputer(botId, resolvedTeamId, computerId),
      ])
      return blob
    },
    gcTime: BLOB_PREVIEW_GC_TIME_MS,
    enabled: !locationBlocked && isBlobPreviewKind && Boolean(botId) && Boolean(path) && hasWorkspaceScope(resolvedTeamId) && sizeCheckPassed,
  })

  const serverContent = readQuery.data?.content ?? ''
  const serverRevision = readQuery.data?.revision
  const isFetchedOversized =
    !isEditing
    && previewMaxBytes !== null
    && (
      (isTextKind && ((readQuery.data?.size ?? 0) > previewMaxBytes || serverContent.length > previewMaxBytes))
      || (isBlobPreviewKind && (blobQuery.data?.size ?? 0) > previewMaxBytes)
    )
  const isPreviewTooLarge = !isEditing && (isStatOversized || isFetchedOversized)

  const imageObjectUrl = useObjectUrl(kind === 'image' && !isPreviewTooLarge ? blobQuery.data : null)
  const scope = useWorkspaceSessionKey()
  const writeMutation = useWriteContainerFsMutation()
  const hasCurrentRead = !locationBlocked && readQuery.isSuccess && readQuery.fetchStatus === 'idle'
  const canReplace = hasCurrentRead && Boolean(serverRevision)
  const currentDraft = draft ?? serverContent
  const hasChanges = draft !== null
  const isDirty = isEditing && hasChanges
  const effectiveBaseRevision = hasChanges ? baseRevision : serverRevision
  const hasExternalConflict = isDirty && !isSaving && Boolean(
    serverRevision && serverRevision !== effectiveBaseRevision,
  )
  const recoveringDraft = (isEditing && locationBlocked) || (isDirty && (readQuery.isPending || readQuery.isError))
  const missingFile = !locationBlocked && recoveringDraft && apiErrorStatus(readQuery.error) === 404
    && parseMemohError(readQuery.error)?.code === 'workspace_file.not_found'
  const showConflictBar = !recoveringDraft && (hasExternalConflict || (isDirty && conflict))
  const isComparing = showConflictBar && compareOpen
  const isHtmlPreview =
    canToggleHtmlPreview
    && !isEditing
    && !isPreviewTooLarge
    && sizeCheckPassed
    && !readQuery.isPending
    && !readQuery.isError
    && htmlPreview

  // The tab's editor outlives this preview. Retire its draft only when a
  // successful server read confirms it, including reads triggered by other views.
  useLayoutEffect(() => {
    if (!isEditing || !hasCurrentRead || !readQuery.isFetchedAfterMount || isSaving) return
    if (editor.getState().draft === serverContent) {
      editor.setState({ draft: null, baseRevision: serverRevision, conflict: false, error: '' })
    }
  }, [editor, hasCurrentRead, isEditing, isSaving, readQuery.isFetchedAfterMount, serverContent, serverRevision])

  const submitDraft = (expectedRevision?: string) => writeMutation.mutateAsync({
    botId,
    teamId: resolvedTeamId,
    computerId,
    body: { path, content: currentDraft, expectedRevision },
  })

  const writeDraft = async (intent: SaveIntent) => {
    if (intent === 'restore') {
      const write = await prepareWorkspaceWrites(botId, resolvedTeamId, scope, computerId)
      let saved: { revision: string } | undefined
      const existing = await write(path, async () => {
        saved = await submitDraft()
      })
      if (existing || !saved) {
        await readQuery.refetch()
        throw new UserFacingError(m.errors_workspace_file_already_exists())
      }
      return saved
    }
    await verifyWorkspaceFileAccess(botId, resolvedTeamId, scope, computerId)
    // Consent to replace the displayed version does not cover a later edit.
    const expectedRevision = intent === 'replace' ? serverRevision : effectiveBaseRevision
    if (!expectedRevision) {
      // Fetch a comparison baseline without rebasing an unversioned draft.
      await readQuery.refetch()
      throw new UserFacingError(m.bots_files_unverifiedRevision())
    }
    return submitDraft(expectedRevision)
  }

  const handleEnterEdit = () => {
    if (readOnly || !isTextKind || locationBlocked || isPreviewTooLarge || !sizeCheckPassed) return
    editor.setState({ editing: true, computerId, baseRevision: serverRevision, error: '', conflict: false })
    setCompareOpen(false)
  }

  const discardDraft = () => {
    if (editor.getState().saving) return
    editor.setState({ editing: false, draft: null, computerId: undefined, baseRevision: undefined, error: '', conflict: false })
    setCompareOpen(false)
  }

  const handleCancelEdit = () => {
    if (isSaving) return
    if (isDirty) setPendingDiscard('discard')
    else discardDraft()
  }

  const handleDraftChange = (value: string) => {
    editor.setState((prev) => {
      // Reverting to the old content during a save is still a new edit.
      if (!prev.saving && hasCurrentRead && value === serverContent) {
        return { draft: null, baseRevision: serverRevision, conflict: false, error: '' }
      }
      return { draft: value, baseRevision: prev.draft === null ? serverRevision : prev.baseRevision }
    })
  }

  const runSave = async (intent: SaveIntent): Promise<boolean> => {
    if (!isEditing || editor.getState().saving) return false
    if (!isDirty) return true
    if (intent === 'replace' && !canReplace) return false
    if (intent === 'restore' ? !missingFile || readQuery.isFetching : recoveringDraft) return false
    editor.setState({ saving: true, error: '' })
    try {
      const { revision } = await writeDraft(intent)
      // Only the submitted snapshot was saved. Later keystrokes build on its revision.
      editor.setState((latest) => {
        const changed = latest.draft !== null && latest.draft !== currentDraft
        return {
          editing: changed,
          draft: changed ? latest.draft : null,
          baseRevision: revision,
          conflict: false,
          saving: false,
        }
      })
      setCompareOpen(false)
      return true
    } catch (error) {
      const stale = isRevisionConflictError(error)
      editor.setState({
        conflict: stale,
        error: stale ? '' : formatLocalizedApiError(error, m.bots_files_saveFailed()).message,
        saving: false,
      })
      return false
    }
  }

  const handleSave = () => {
    void runSave('save')
  }

  const handleSaveAnyway = () => {
    void runSave('replace')
  }

  const executeReloadAfterError = async () => {
    if (locationBlocked) return
    const previous = editor.getState()
    const refetched = await readQuery.refetch()
    if (editor.getState() !== previous) return
    if (refetched.error || !refetched.data) {
      editor.setState({
        error: resolveApiErrorMessage(refetched.error, m.bots_files_externalChange_reloadFailed()),
      })
      return
    }
    editor.setState({ conflict: false, error: '', draft: null, baseRevision: refetched.data.revision })
    setCompareOpen(false)
  }

  const handleReloadAfterError = () => {
    if (hasChanges) {
      setPendingDiscard('reload')
      return
    }
    void executeReloadAfterError()
  }

  useVisiblePoll(
    () => readQuery.refetch(),
    EXTERNAL_CHANGE_POLL_INTERVAL_MS,
    { enabled: isActive && isEditing && !isSaving && !locationBlocked && Boolean(path) },
  )

  const saveActiveFile = useEffectEvent((event: Event) => {
    event.preventDefault()
    handleSave()
  })
  useEffect(() => {
    if (!isActive || !isDirty) return
    window.addEventListener('memoh:save-active-file', saveActiveFile)
    return () => window.removeEventListener('memoh:save-active-file', saveActiveFile)
  }, [isActive, isDirty])

  const handleDownload = () => {
    if (isDownloading) return
    void performContainerFileDownload({
      botId,
      path,
      filename,
      teamId: resolvedTeamId,
      computerId,
      scope,
      cachedBlob: isBlobPreviewKind ? blobQuery.data : undefined,
      setDownloading: setIsDownloading,
      setDownloadError,
    })
  }

  if (!isEditing && locationBlocked) {
    if (!computer.unavailable) return <PreviewLoadingFallback />
    return (
      <div className="flex h-full flex-col items-center justify-center gap-3 px-6 text-center">
        <p className="text-[13px] text-ink-2">{m.chat_computerLookupFailed()}</p>
        <Button size="sm" variant="secondary" onClick={() => void computer.retry()}>{m.common_retry()}</Button>
      </div>
    )
  }

  return (
    <div
      className={cn(
        'group/file-preview relative flex h-full w-full flex-col overflow-hidden bg-page text-ink',
        className,
      )}
    >
      {recoveringDraft ? (
        <div className="flex flex-wrap items-center justify-between gap-2 border-b border-line bg-surface px-3 py-1.5 text-xs">
          <span className="min-w-0 text-ink">
            {locationChanged ? m.bots_files_draftComputerChanged()
              : locationBlocked ? m.chat_computerLookupFailed()
              : missingFile ? m.bots_files_externalChange_deleted()
              : formatLocalizedApiError(readQuery.error, m.bots_files_readFailed()).message}
          </span>
          <div className="flex shrink-0 items-center gap-1.5">
            <Button
              size="xs"
              variant="secondary"
              disabled={isSaving || readQuery.isFetching}
              onClick={() => void (locationBlocked ? computer.retry() : readQuery.refetch())}
            >
              {m.common_retry()}
            </Button>
            {missingFile ? (
              <Button
                size="xs"
                variant="primary"
                disabled={isSaving || readQuery.isFetching}
                loading={isSaving}
                onClick={() => void runSave('restore')}
              >
                {m.bots_files_externalChange_saveToRestore()}
              </Button>
            ) : null}
          </div>
        </div>
      ) : null}
      {/* External change conflict bar */}
      {showConflictBar ? (
        <div className="flex flex-wrap items-center justify-between gap-2 border-b border-line bg-surface px-3 py-1.5 text-xs">
          <div className="flex min-w-0 items-center gap-1.5 text-ink">
            <AlertTriangle
              size={13}
              className="shrink-0 text-status-warning"
              aria-hidden="true"
            />
            <span className="truncate">{m.bots_files_externalChange_saveConflict()}</span>
          </div>
          <div className="flex shrink-0 items-center gap-1.5">
            <Button
              size="xs"
              variant={isComparing ? 'primary' : 'secondary'}
              leadingIcon={<GitCompareArrows size={12} aria-hidden="true" />}
              onClick={() => setCompareOpen((open) => !open)}
            >
              {m.bots_files_externalChange_compare()}
            </Button>
            <Button
              size="xs"
              variant="secondary"
              disabled={isSaving}
              onClick={handleReloadAfterError}
            >
              {m.bots_files_externalChange_reload()}
            </Button>
            <Button
              size="xs"
              variant="danger"
              disabled={isSaving || !canReplace}
              loading={isSaving}
              onClick={handleSaveAnyway}
            >
              {m.bots_files_externalChange_saveAnyway()}
            </Button>
          </div>
        </div>
      ) : null}

      {/* Diff viewer sub-header */}
      {isComparing ? (
        <div className="flex items-center justify-between gap-2 border-b border-line bg-rail px-3 py-1 text-[11.5px] text-ink-2">
          <div className="flex min-w-0 items-center gap-2">
            <span className="font-medium text-ink">{m.bots_files_compare_disk()}</span>
            <span className="text-ink-3" aria-hidden="true">→</span>
            <span className="font-medium text-ink">{m.bots_files_compare_yours()}</span>
          </div>
          <Button
            size="xs"
            variant="ghost"
            leadingIcon={<X size={12} aria-hidden="true" />}
            onClick={() => setCompareOpen(false)}
          >
            {m.bots_files_compare_close()}
          </Button>
        </div>
      ) : null}

      {/* Inline save/download error notice */}
      {saveError || downloadError ? (
        <div className="flex items-center justify-between gap-2 border-b border-line bg-rail px-3 py-1.5 text-xs text-danger">
          <span className="truncate">{saveError || downloadError}</span>
          <div className="flex items-center gap-1.5">
            {saveError && !recoveringDraft ? (
              <Button
                size="xs"
                variant="secondary"
                onClick={handleReloadAfterError}
              >
                {m.bots_files_externalChange_reload()}
              </Button>
            ) : null}
            <IconButton
              label={m.chat_tabMenu_close()}
              size="xs"
              onClick={() => {
                editor.setState({ error: '' })
                setDownloadError('')
              }}
            >
              <X size={12} aria-hidden="true" />
            </IconButton>
          </div>
        </div>
      ) : null}

      {/* Non-overlapping top toolbar + content viewport */}
      <div className="relative flex min-h-0 flex-1 flex-col overflow-hidden">
        {!isComparing ? (
          <div className="flex shrink-0 items-center justify-between gap-2 border-b border-line bg-page px-3 py-1.5">
            <span
              className="min-w-0 flex-1 truncate font-mono text-[11.5px] text-ink-3"
              title={path}
            >
              {path}
            </span>
            <div className="flex shrink-0 items-center gap-0.5">
              {canToggleHtmlPreview && !isEditing && !isPreviewTooLarge && sizeCheckPassed && !readQuery.isPending && !readQuery.isError ? (
                <IconButton
                  label={m.common_preview()}
                  size="sm"
                  active={isHtmlPreview}
                  aria-pressed={isHtmlPreview}
                  onClick={() => setHtmlPreview((active) => !active)}
                >
                  {isHtmlPreview ? (
                    <Code2 size={13} aria-hidden="true" />
                  ) : (
                    <Eye size={13} aria-hidden="true" />
                  )}
                </IconButton>
              ) : null}

              {isTextKind && !readOnly && !isPreviewTooLarge && (recoveringDraft || (sizeCheckPassed && readQuery.isSuccess)) ? (
                isEditing ? (
                  <>
                    <Button
                      size="xs"
                      variant="primary"
                      leadingIcon={<Check size={12} aria-hidden="true" />}
                      disabled={isSaving || !isDirty || recoveringDraft}
                      onClick={handleSave}
                    >
                      {m.bots_files_save()}
                    </Button>
                    <IconButton
                      label={m.common_cancel()}
                      size="sm"
                      disabled={isSaving}
                      onClick={handleCancelEdit}
                    >
                      <X size={13} aria-hidden="true" />
                    </IconButton>
                  </>
                ) : (
                  <IconButton
                    label={m.common_edit()}
                    size="sm"
                    onClick={handleEnterEdit}
                  >
                    <Pencil size={13} aria-hidden="true" />
                  </IconButton>
                )
              ) : null}

              <IconButton
                label={m.bots_files_download()}
                size="sm"
                disabled={isDownloading}
                onClick={handleDownload}
              >
                <Download size={13} aria-hidden="true" />
              </IconButton>
            </div>
          </div>
        ) : null}

        {/* Content area */}
        {kind === 'binary' ? (
          <div className="flex min-h-0 flex-1 flex-col items-center justify-center gap-3 px-6 text-center">
            <FileSheetIcon name={filename} />
            <div className="space-y-0.5">
              <p className="text-[14px] font-medium text-ink">{filename}</p>
              <p className="text-[12.5px] text-ink-3">{m.bots_files_previewNotAvailable()}</p>
            </div>
            <Button
              size="sm"
              variant="secondary"
              leadingIcon={<Download size={13} aria-hidden="true" />}
              disabled={isDownloading}
              onClick={handleDownload}
            >
              {isDownloading ? m.common_loading() : m.bots_files_download()}
            </Button>
          </div>
        ) : isPreviewTooLarge && previewMaxBytes !== null ? (
          <div className="flex min-h-0 flex-1 flex-col items-center justify-center gap-3 px-6 text-center">
            <FileSheetIcon name={filename} />
            <div className="space-y-0.5">
              <p className="text-[14px] font-medium text-ink">{filename}</p>
              <p className="text-[12.5px] text-ink-3">
                {m.bots_files_previewTooLarge({ size: formatFileSize(previewMaxBytes) })}
              </p>
            </div>
            <Button
              size="sm"
              variant="secondary"
              leadingIcon={<Download size={13} aria-hidden="true" />}
              disabled={isDownloading}
              onClick={handleDownload}
            >
              {isDownloading ? m.common_loading() : m.bots_files_download()}
            </Button>
          </div>
        ) : needsSizeCheck && statQuery.isPending ? (
          <PreviewLoadingFallback />
        ) : needsSizeCheck && statQuery.isError ? (
          <div className="flex min-h-0 flex-1 flex-col items-center justify-center gap-3 px-6 text-center">
            <FileSheetIcon name={filename} />
            <p className="max-w-xs text-[13px] text-ink-2">
              {resolveApiErrorMessage(
                statQuery.error,
                isTextKind ? m.bots_files_readFailed() : m.bots_files_previewFailed(),
              )}
            </p>
            <div className="flex items-center gap-2">
              <Button
                size="xs"
                variant="secondary"
                leadingIcon={<RefreshCw size={12} aria-hidden="true" />}
                onClick={() => void statQuery.refetch()}
              >
                {m.common_retry()}
              </Button>
              <Button
                size="xs"
                variant="ghost"
                leadingIcon={<Download size={12} aria-hidden="true" />}
                disabled={isDownloading}
                onClick={handleDownload}
              >
                {m.bots_files_download()}
              </Button>
            </div>
          </div>
        ) : kind === 'image' ? (
          <div className="flex min-h-0 flex-1 items-center justify-center overflow-auto p-6">
            {blobQuery.isPending || (!blobQuery.isError && !imageObjectUrl) ? (
              <p className="text-[13px] text-ink-3">{m.common_loading()}</p>
            ) : blobQuery.isError || imageObjectUrl === failedImageUrl ? (
              <div className="flex flex-col items-center gap-3 text-center">
                <p className="text-[13px] text-ink-2">
                  {resolveApiErrorMessage(blobQuery.error, m.bots_files_previewFailed())}
                </p>
                <Button
                  size="xs"
                  variant="secondary"
                  leadingIcon={<RefreshCw size={12} aria-hidden="true" />}
                  onClick={() => void blobQuery.refetch()}
                >
                  {m.common_retry()}
                </Button>
              </div>
            ) : (
              <img
                src={imageObjectUrl ?? undefined}
                onError={() => setFailedImageUrl(imageObjectUrl)}
                alt={filename}
                className="max-h-full max-w-full rounded-[var(--radius-sm)] object-contain"
              />
            )}
          </div>
        ) : isDocumentKind ? (
          blobQuery.isPending ? (
            <PreviewLoadingFallback />
          ) : blobQuery.isError || !blobQuery.data ? (
            <div className="flex min-h-0 flex-1 flex-col items-center justify-center gap-3 px-6 text-center">
              <FileSheetIcon name={filename} />
              <p className="max-w-xs text-[13px] text-ink-2">
                {resolveApiErrorMessage(blobQuery.error, m.bots_files_previewFailed())}
              </p>
              <div className="flex items-center gap-2">
                <Button
                  size="xs"
                  variant="secondary"
                  leadingIcon={<RefreshCw size={12} aria-hidden="true" />}
                  onClick={() => void blobQuery.refetch()}
                >
                  {m.common_retry()}
                </Button>
                <Button
                  size="xs"
                  variant="ghost"
                  leadingIcon={<Download size={12} aria-hidden="true" />}
                  disabled={isDownloading}
                  onClick={handleDownload}
                >
                  {m.bots_files_download()}
                </Button>
              </div>
            </div>
          ) : (
            <Suspense fallback={<PreviewLoadingFallback />}>
              <LazyDocumentPreview
                blob={blobQuery.data}
                kind={kind}
                filename={filename}
                isDownloading={isDownloading}
                onDownload={handleDownload}
              />
            </Suspense>
          )
        ) : readQuery.isPending && !recoveringDraft ? (
          <PreviewLoadingFallback />
        ) : readQuery.isError && !recoveringDraft ? (
          <div className="flex min-h-0 flex-1 flex-col items-center justify-center gap-3 px-6 text-center">
            <FileSheetIcon name={filename} />
            <p className="max-w-xs text-[13px] text-ink-2">
              {resolveApiErrorMessage(readQuery.error, m.bots_files_readFailed())}
            </p>
            <div className="flex items-center gap-2">
              <Button
                size="xs"
                variant="secondary"
                leadingIcon={<RefreshCw size={12} aria-hidden="true" />}
                onClick={() => void readQuery.refetch()}
              >
                {m.common_retry()}
              </Button>
              <Button
                size="xs"
                variant="ghost"
                leadingIcon={<Download size={12} aria-hidden="true" />}
                disabled={isDownloading}
                onClick={handleDownload}
              >
                {m.bots_files_download()}
              </Button>
            </div>
          </div>
        ) : isComparing ? (
          <Suspense fallback={<PreviewLoadingFallback />}>
            <LazyMonacoDiffViewer
              originalValue={serverContent}
              modifiedValue={currentDraft}
              path={path}
            />
          </Suspense>
        ) : kind === 'markdown' ? (
          isEditing ? (
            <Suspense fallback={<PreviewLoadingFallback />}>
              <LazyMonacoFileEditor
                value={currentDraft}
                path={path}
                readOnly={false}
                isDirty={isDirty}
                onChange={handleDraftChange}
                onSave={handleSave}
                onCancel={handleCancelEdit}
              />
            </Suspense>
          ) : (
            <ScrollArea className="min-h-0 flex-1" viewportClassName="h-full">
              <div className="px-5 py-4">
                <MarkdownBody content={serverContent} dense />
              </div>
            </ScrollArea>
          )
        ) : isHtmlPreview ? (
          <iframe
            srcDoc={serverContent}
            title={filename}
            sandbox="allow-scripts"
            referrerPolicy="no-referrer"
            className="h-full min-h-0 w-full flex-1 border-0 bg-page"
          />
        ) : (
          <Suspense fallback={<PreviewLoadingFallback />}>
            <LazyMonacoFileEditor
              value={isEditing ? currentDraft : serverContent}
              path={path}
              readOnly={!isEditing}
              isDirty={isDirty}
              onChange={handleDraftChange}
              onSave={handleSave}
              onCancel={handleCancelEdit}
            />
          </Suspense>
        )}
      </div>

      <ConfirmDialog
        open={pendingDiscard !== null && isDirty}
        onOpenChange={(open) => {
          if (!open) setPendingDiscard(null)
        }}
        title={m.mcp_unsavedChangesTitle()}
        description={m.mcp_unsavedChangesDesc()}
        cancelLabel={m.common_cancel()}
        confirmLabel={pendingDiscard === 'discard' ? m.mcp_discard() : m.bots_files_externalChange_reload()}
        size="sm"
        disabled={isSaving}
        onConfirm={() => {
          setPendingDiscard(null)
          if (pendingDiscard === 'discard') discardDraft()
          else void executeReloadAfterError()
        }}
      />
    </div>
  )
}

export default FilePreviewEmbed
