import { useEffect, useRef, useState, type ChangeEvent, type DragEvent } from 'react'
import { Check, FileArchive, Lock, Upload, X } from 'lucide-react'
import { toast } from 'sonner'
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
  Avatar,
  Button,
  CalloutBanner,
  Dialog,
  DialogBody,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  IconButton,
  InlineLoadingRow,
  MobileTopBar,
  MobileTopBarButton,
  Progress,
  ScrollArea,
  SecretInput,
  Tabs,
  TabsList,
  TabsTrigger,
  cn,
  useIsMobileViewport,
} from '@memohai/ui'
import {
  apiErrorCorrelation,
  currentWorkspaceSessionKey,
  importBotBackup,
  previewBotBackup,
  useCurrentTeamId,
  useWorkspaceSessionKey,
  type BackupPreview,
  type BotDetailResult,
} from '@/data'
import { getMessages, useMessages, type Messages } from '@/infra/i18n'
import { ErrorCorrelation } from '@/shared/errors'
import { BackupSectionCards } from './BackupSectionCards'
import {
  BACKUP_SECTIONS,
  formatBackupFileSize,
  getBackupSectionLabel,
  getBackupStrategyLabel,
  type BackupSectionItem,
  type BackupSectionState,
} from './backup-types'

export interface BotImportDialogProps {
  readonly targetBotId?: string
  readonly targetBotName?: string
  readonly teamId?: string
  readonly open: boolean
  readonly onOpenChange: (open: boolean) => void
  readonly onImported?: (bot: BotDetailResult) => void
}

function buildImportedSummary(
  imported: Record<string, number> | undefined,
  m: Messages,
): string {
  if (!imported) return ''
  return BACKUP_SECTIONS.filter((key) => (imported[key] ?? 0) > 0)
    .map((key) => `${imported[key]} ${getBackupSectionLabel(key, m)}`)
    .join(', ')
}

export function BotImportDialog(props: BotImportDialogProps) {
  const scope = useWorkspaceSessionKey()
  const { teamId } = useCurrentTeamId()
  if (!props.open) return null
  return (
    <ImportSession
      key={JSON.stringify([scope, props.teamId, props.targetBotId, props.targetBotName])}
      {...props}
      teamId={props.teamId ?? teamId}
      scope={scope}
    />
  )
}

function ImportSession({
  targetBotId,
  targetBotName,
  teamId,
  scope,
  onOpenChange,
  onImported,
}: BotImportDialogProps & { teamId: string; scope: string }) {
  const m = useMessages()
  const isMobile = useIsMobileViewport()
  const fileInputRef = useRef<HTMLInputElement | null>(null)
  const request = useRef<AbortController | null>(null)
  useEffect(() => () => request.current?.abort(), [])

  const [dragActive, setDragActive] = useState(false)
  const [selectedFile, setSelectedFile] = useState<File | null>(null)
  const [preview, setPreview] = useState<BackupPreview | null>(null)
  const [previewError, setPreviewError] = useState<ReturnType<typeof apiErrorCorrelation> | null>(null)
  const [previewing, setPreviewing] = useState(false)
  const [passphrase, setPassphrase] = useState('')
  const [importMode, setImportMode] = useState<'create' | 'overwrite'>('create')
  const [overwriteProfile, setOverwriteProfile] = useState(false)
  const [sectionStates, setSectionStates] = useState<Record<string, BackupSectionState>>({})
  const [importing, setImporting] = useState(false)
  const [uploadPercent, setUploadPercent] = useState(0)

  const allowOverwrite = Boolean(targetBotId && targetBotName)
  const isOverwrite = importMode === 'overwrite'
  const [confirming, setConfirming] = useState(false)
  const busy = previewing || importing
  const reviewed = preview && !preview.locked ? preview : null
  const byKey = new Map(reviewed?.sections.map(section => [section.key, section]))
  const sectionItems: BackupSectionItem[] = BACKUP_SECTIONS.map(key => {
    const raw = byKey.get(key)
    const needsHistory = key === 'assets' && raw?.count && (!sectionStates.history || sectionStates.history === 'skip')
    return {
      key,
      count: raw?.count ?? 0,
      targetCount: raw?.target_count ?? 0,
      conflict: raw?.conflict,
      sensitive: raw?.sensitive,
      items: raw?.items,
      available: Boolean(raw?.count) && !needsHistory,
      unavailableReason: needsHistory ? m.bots_backup_needsHistory() : undefined,
    }
  })
  const canImport = !busy && reviewed && reviewed.source.file === selectedFile
    && reviewed.source.passphrase === passphrase && Boolean(reviewed.destination) === isOverwrite
    && (!isOverwrite || overwriteProfile || Object.values(sectionStates).some(state => state !== 'skip'))

  function clearPreview() {
    request.current?.abort()
    request.current = null
    setPreviewing(false)
    setPreview(null)
    setPreviewError(null)
    setOverwriteProfile(false)
    setSectionStates({})
  }

  async function runPreview(file: File, mode: 'create' | 'overwrite', pass: string) {
    if (busy || request.current) return
    if (mode === 'overwrite' && (!targetBotId || !targetBotName)) return
    clearPreview()
    const controller = new AbortController()
    request.current = controller
    setPreviewing(true)
    try {
      const result = await previewBotBackup({
        scope, teamId, file, passphrase: pass,
        overwrite: mode === 'overwrite' && targetBotId && targetBotName
          ? { botId: targetBotId, name: targetBotName } : undefined,
      }, controller.signal)
      if (controller.signal.aborted) return
      setPreview(result)
      if (!result.locked) {
        const selected: Record<string, BackupSectionState> = {}
        for (const section of result.sections) {
          if (section.count) selected[section.key] = 'merge'
        }
        changeSections(selected)
      }
    } catch (error) {
      if (!controller.signal.aborted) setPreviewError(apiErrorCorrelation(error))
    } finally {
      if (request.current === controller) {
        request.current = null
        setPreviewing(false)
      }
    }
  }

  function applyFile(file: File | null) {
    clearPreview()
    setSelectedFile(file)
    setImportMode('create')
    setPassphrase('')
    setUploadPercent(0)
    if (file) void runPreview(file, 'create', '')
  }

  function handleFileChange(event: ChangeEvent<HTMLInputElement>) {
    if (!busy) applyFile(event.target.files?.[0] ?? null)
  }

  function handleDrop(event: DragEvent<HTMLButtonElement>) {
    event.preventDefault()
    setDragActive(false)
    const file = event.dataTransfer?.files?.[0]
    if (!busy && file) applyFile(file)
  }

  function handleClearFile() {
    applyFile(null)
    if (fileInputRef.current) fileInputRef.current.value = ''
  }

  function handleModeChange(nextValue: string) {
    if (!selectedFile || busy || nextValue === importMode) return
    const nextMode = nextValue === 'overwrite' ? 'overwrite' : 'create'
    setImportMode(nextMode)
    void runPreview(selectedFile, nextMode, passphrase)
  }

  function close() {
    if (importing) return
    request.current?.abort()
    onOpenChange(false)
  }

  function changeSections(next: Record<string, BackupSectionState>) {
    // The service restores attachments inside the history import.
    if (next.assets && (!next.history || next.history === 'skip')) next = { ...next, assets: 'skip' }
    setSectionStates(next)
  }

  function requestImport() {
    if (!canImport || request.current) return
    if (isOverwrite) setConfirming(true)
    else void handleImport()
  }

  async function handleImport() {
    if (!canImport || !reviewed || request.current) return
    const controller = new AbortController()
    request.current = controller
    setConfirming(false)
    setImporting(true)
    setUploadPercent(0)
    let result: Awaited<ReturnType<typeof importBotBackup>>
    try {
      const selection = { ...sectionStates }
      if (isOverwrite && overwriteProfile) selection.profile = 'merge'
      result = await importBotBackup(reviewed, selection, controller.signal, progress => {
        if (!controller.signal.aborted) setUploadPercent(progress.percent)
      })
    } catch (error) {
      if (controller.signal.aborted) return
      setPreview(null)
      setPreviewError(apiErrorCorrelation(error))
      return
    } finally {
      if (!controller.signal.aborted) setImporting(false)
      request.current = null
    }
    if (controller.signal.aborted || currentWorkspaceSessionKey() !== scope) return
    const messages = getMessages()
    // Import can return 200 after creating the bot even if provisioning failed.
    if (!reviewed.destination && result.bot.status === 'failed') {
      toast.warning(messages.bots_backup_setupFailed(), { duration: 10_000 })
    } else if (result.partial) {
      toast.warning(result.workspaceFailed ? messages.bots_backup_restoreFilesFailed() : messages.bots_backup_partialImport())
    } else if (!reviewed.destination && result.bot.status !== 'ready') {
      toast.warning(messages.bots_backup_setupPending())
    } else {
      const summary = buildImportedSummary(result.counts, messages)
      toast.success(summary ? messages.bots_backup_importedSummary({ summary }) : messages.bots_backup_importSuccess())
    }
    onOpenChange(false)
    onImported?.(result.bot)
  }

  const profileName = reviewed?.name ?? ''
  const previewNotice = previewError ? (
    <CalloutBanner
      tone="danger"
      title={m.bots_backup_previewFailed()}
      description={m.bots_backup_checkPreview()}
      details={<ErrorCorrelation error={previewError} compact />}
      action={selectedFile && (
        <Button size="xs" variant="secondary" onClick={() => void runPreview(selectedFile, importMode, passphrase)}>
          {m.common_retry()}
        </Button>
      )}
    />
  ) : preview?.locked && preview.rejected ? (
    <CalloutBanner tone="warning" description={m.bots_backup_checkPassphrase()} />
  ) : reviewed?.missingWorkspace ? (
    <CalloutBanner tone="warning" description={m.bots_backup_incompleteWorkspace()} />
  ) : reviewed?.warnings ? (
    <CalloutBanner tone="warning" description={m.bots_backup_incompletePreview()} />
  ) : null

  const importProgress = importing && (
    <div className="space-y-1.5">
      <div className="flex items-center justify-between text-[12px] text-ink-2 tabular-nums">
        <span>
          {uploadPercent < 100
            ? m.bots_backup_uploading({ percent: uploadPercent })
            : m.bots_backup_importingProgress()}
        </span>
      </div>
      <Progress
        value={uploadPercent >= 100 ? 100 : Math.max(uploadPercent, 4)}
        tone="accent"
      />
    </div>
  )

  return (
    <Dialog open onOpenChange={value => { if (!value) close() }}>
      <DialogContent
        size="xl"
        showClose={!isMobile && !importing}
        mobilePresentation="fullscreen"
      >
        {isMobile ? (
          <>
            <MobileTopBar
              surface="modal"
              leading={
                <MobileTopBarButton
                  label={m.common_cancel()}
                  disabled={importing}
                  onClick={close}
                >
                  <X size={20} strokeWidth={1.85} aria-hidden="true" />
                </MobileTopBarButton>
              }
              renderTitle={(titleClass) => (
                <DialogTitle className={titleClass}>{m.bots_backup_importTitle()}</DialogTitle>
              )}
            />
            <DialogDescription className="sr-only">
              {m.bots_backup_importDescription()}
            </DialogDescription>
          </>
        ) : (
          <DialogHeader>
            <DialogTitle>{m.bots_backup_importTitle()}</DialogTitle>
            <DialogDescription>{m.bots_backup_importDescription()}</DialogDescription>
          </DialogHeader>
        )}

        <input
          ref={fileInputRef}
          type="file"
          accept=".zip,.memoh.zip,application/zip"
          className="hidden"
          onChange={handleFileChange}
        />

        {isMobile ? (
          <ScrollArea
            overscroll="y"
            className="min-h-0 flex-1"
            viewportClassName="px-4 pt-3 pb-6"
          >
            <p className="mb-3.5 text-[13.5px] leading-relaxed text-ink-3">
              {m.bots_backup_importDescription()}
            </p>
            <div className="space-y-3.5">
              {!selectedFile ? (
                <button
                  type="button"
                  disabled={busy}
                  onClick={() => fileInputRef.current?.click()}
                  className={cn(
                    'flex min-h-[140px] w-full flex-col items-center justify-center gap-2 rounded-2xl border border-dashed border-line-strong bg-surface/60 px-4 py-7 text-center outline-none active:bg-press-layer',
                    busy && 'pointer-events-none opacity-50',
                  )}
                >
                  <span className="grid size-10 place-items-center rounded-full bg-rail text-ink-2">
                    <Upload size={18} strokeWidth={1.75} aria-hidden="true" />
                  </span>
                  <p className="text-[14px] font-medium text-ink">
                    {m.bots_backup_dropzoneTitle()}
                  </p>
                  <p className="text-[12.5px] text-ink-3">{m.bots_backup_dropzoneHint()}</p>
                </button>
              ) : (
                <div className="flex min-h-[56px] items-center gap-3 rounded-xl border border-card-border bg-surface px-3 py-2.5">
                  <div className="grid size-9 shrink-0 place-items-center rounded-lg bg-accent/12 text-accent">
                    <FileArchive size={17} strokeWidth={1.75} aria-hidden="true" />
                  </div>
                  <div className="min-w-0 flex-1">
                    <p className="truncate text-[14px] font-medium text-ink">
                      {selectedFile.name}
                    </p>
                    <p className="text-[12px] text-ink-3 tabular-nums">
                      {formatBackupFileSize(selectedFile.size)}
                    </p>
                  </div>
                  <IconButton
                    label={m.bots_backup_removeFile()}
                    size="md"
                    quiet
                    disabled={importing}
                    onClick={handleClearFile}
                  >
                    <X size={16} strokeWidth={1.75} aria-hidden="true" />
                  </IconButton>
                </div>
              )}

              {reviewed && allowOverwrite && (
                <Tabs value={importMode} onValueChange={handleModeChange}>
                  <TabsList variant="pill" className="grid w-full grid-cols-2 p-1">
                    <TabsTrigger value="create" className="h-9 text-[13.5px]">
                      {m.bots_backup_modeCreate()}
                    </TabsTrigger>
                    <TabsTrigger value="overwrite" className="h-9 text-[13.5px]">
                      {m.bots_backup_modeOverwrite()}
                    </TabsTrigger>
                  </TabsList>
                </Tabs>
              )}

              {previewing && (
                <InlineLoadingRow>{m.bots_backup_reading()}</InlineLoadingRow>
              )}

              {previewNotice}

              {preview && !previewing && (
                <>
                  {preview.locked && (
                    <div className="space-y-3 rounded-2xl border border-card-border bg-surface p-4">
                      <div className="flex items-start gap-2.5">
                        <Lock
                          size={16}
                          className="mt-0.5 shrink-0 text-ink-2"
                          aria-hidden="true"
                        />
                        <div className="min-w-0">
                          <p className="text-[14px] font-medium text-ink">
                            {m.bots_backup_encryptedTitle()}
                          </p>
                          <p className="mt-0.5 text-[12.5px] text-ink-3">
                            {m.bots_backup_encryptedHint()}
                          </p>
                        </div>
                      </div>

                      <form
                        className="flex flex-col gap-2.5"
                        onSubmit={(event) => {
                          event.preventDefault()
                          if (selectedFile && passphrase) {
                            void runPreview(selectedFile, importMode, passphrase)
                          }
                        }}
                      >
                        <SecretInput
                          value={passphrase}
                          onChange={setPassphrase}
                          placeholder={m.bots_backup_passphraseImportPlaceholder()}
                          disabled={previewing}
                          aria-label={m.bots_backup_passphraseLabel()}
                        />
                        <Button
                          type="submit"
                          variant="primary"
                          size="md"
                          className="h-11 w-full"
                          disabled={!passphrase || previewing}
                          loading={previewing}
                        >
                          {previewing
                            ? m.bots_backup_unlocking()
                            : m.bots_backup_unlock()}
                        </Button>
                      </form>
                    </div>
                  )}

                  {reviewed && (
                    <div className="space-y-2.5">
                      <p className="text-[12.5px] font-medium text-ink-3">
                        {m.bots_backup_selectSections()}
                      </p>

                      <div
                        role={isOverwrite && !busy ? 'button' : undefined}
                        aria-pressed={isOverwrite && !busy ? overwriteProfile : undefined}
                        tabIndex={isOverwrite && !busy ? 0 : undefined}
                        onClick={() => {
                          if (isOverwrite && !busy) {
                            setOverwriteProfile((prev) => !prev)
                          }
                        }}
                        onKeyDown={(event) => {
                          if (
                            isOverwrite &&
                            !busy &&
                            (event.key === 'Enter' || event.key === ' ')
                          ) {
                            event.preventDefault()
                            setOverwriteProfile((prev) => !prev)
                          }
                        }}
                        className={cn(
                          'flex min-h-[56px] items-center gap-3 rounded-xl border px-3.5 py-3 outline-none',
                          isOverwrite
                            ? overwriteProfile
                              ? 'cursor-pointer border-ink/40 bg-surface'
                              : 'cursor-pointer border-card-border bg-surface/60 active:bg-press-layer'
                            : 'border-card-border bg-surface/60',
                        )}
                      >
                        <Avatar
                          src={null}
                          name={profileName}
                          alt={profileName}
                          size="md"
                          shape="circle"
                        />
                        <div className="min-w-0 flex-1">
                          <p className="truncate text-[14px] font-medium text-ink">
                            {profileName}
                          </p>
                          <p className="text-[12px] text-ink-3">
                            {isOverwrite
                              ? m.bots_backup_overwriteProfileHint()
                              : m.bots_backup_profileHint()}
                            {reviewed.timezone && <> ({reviewed.timezone})</>}
                          </p>
                        </div>
                        {isOverwrite && (
                          <span
                            className={cn(
                              'grid size-5 shrink-0 place-items-center rounded-full border',
                              overwriteProfile
                                ? 'border-ink bg-ink text-page'
                                : 'border-line-strong',
                            )}
                          >
                            {overwriteProfile && (
                              <Check size={12} strokeWidth={2.5} aria-hidden="true" />
                            )}
                          </span>
                        )}
                      </div>

                      <BackupSectionCards
                        sections={sectionItems}
                        mode={isOverwrite ? 'strategy' : 'include'}
                        value={sectionStates}
                        onChange={changeSections}
                        disabled={busy}
                      />
                    </div>
                  )}
                </>
              )}
            </div>
          </ScrollArea>
        ) : (
          <DialogBody divided>
            <div className="space-y-3.5">
              {!selectedFile ? (
                <button
                  type="button"
                  disabled={busy}
                  onClick={() => fileInputRef.current?.click()}
                  onDragOver={(event) => {
                    event.preventDefault()
                    setDragActive(true)
                  }}
                  onDragEnter={(event) => {
                    event.preventDefault()
                    setDragActive(true)
                  }}
                  onDragLeave={() => setDragActive(false)}
                  onDrop={handleDrop}
                  className={cn(
                    'flex w-full flex-col items-center justify-center gap-1.5 rounded-2xl border border-dashed px-4 py-7 text-center outline-none focus-visible:ring-2 focus-visible:ring-accent',
                    dragActive
                      ? 'border-accent bg-accent/8'
                      : 'border-line-strong bg-surface/50 hover:border-ink-3 hover:bg-hover-layer',
                    busy && 'pointer-events-none opacity-50',
                  )}
                >
                  <span className="grid size-9 place-items-center rounded-full bg-rail text-ink-2">
                    <Upload size={16} strokeWidth={1.75} aria-hidden="true" />
                  </span>
                  <p className="text-[13px] font-medium text-ink">
                    {m.bots_backup_dropzoneTitle()}
                  </p>
                  <p className="text-[12px] text-ink-3">{m.bots_backup_dropzoneHint()}</p>
                </button>
              ) : (
                <div className="flex items-center gap-3 rounded-xl border border-line bg-surface p-2.5">
                  <div className="grid size-8 shrink-0 place-items-center rounded-lg bg-accent/12 text-accent">
                    <FileArchive size={16} strokeWidth={1.75} aria-hidden="true" />
                  </div>
                  <div className="min-w-0 flex-1">
                    <p className="truncate text-[13px] font-medium text-ink">
                      {selectedFile.name}
                    </p>
                    <p className="text-[11.5px] text-ink-3 tabular-nums">
                      {formatBackupFileSize(selectedFile.size)}
                    </p>
                  </div>
                  <IconButton
                    label={m.bots_backup_removeFile()}
                    size="xs"
                    quiet
                    disabled={importing}
                    onClick={handleClearFile}
                  >
                    <X size={14} strokeWidth={1.75} aria-hidden="true" />
                  </IconButton>
                </div>
              )}

              {reviewed && allowOverwrite && (
                <Tabs value={importMode} onValueChange={handleModeChange}>
                  <TabsList variant="pill" className="grid w-full grid-cols-2">
                    <TabsTrigger value="create">{m.bots_backup_modeCreate()}</TabsTrigger>
                    <TabsTrigger value="overwrite">{m.bots_backup_modeOverwrite()}</TabsTrigger>
                  </TabsList>
                </Tabs>
              )}

              {previewing && (
                <InlineLoadingRow>{m.bots_backup_reading()}</InlineLoadingRow>
              )}

              {previewNotice}

              {preview && !previewing && (
                <>
                  {preview.locked && (
                    <div className="space-y-2.5 rounded-xl border border-line bg-surface p-3.5">
                      <div className="flex items-start gap-2.5">
                        <Lock
                          size={15}
                          className="mt-0.5 shrink-0 text-ink-2"
                          aria-hidden="true"
                        />
                        <div className="min-w-0">
                          <p className="text-[13px] font-medium text-ink">
                            {m.bots_backup_encryptedTitle()}
                          </p>
                          <p className="mt-0.5 text-[12px] text-ink-3">
                            {m.bots_backup_encryptedHint()}
                          </p>
                        </div>
                      </div>

                      <form
                        className="flex items-center gap-2"
                        onSubmit={(event) => {
                          event.preventDefault()
                          if (selectedFile && passphrase) {
                            void runPreview(selectedFile, importMode, passphrase)
                          }
                        }}
                      >
                        <div className="min-w-0 flex-1">
                          <SecretInput
                            value={passphrase}
                            onChange={setPassphrase}
                            placeholder={m.bots_backup_passphraseImportPlaceholder()}
                            disabled={previewing}
                            aria-label={m.bots_backup_passphraseLabel()}
                          />
                        </div>
                        <Button
                          type="submit"
                          variant="primary"
                          size="sm"
                          disabled={!passphrase || previewing}
                          loading={previewing}
                        >
                          {previewing
                            ? m.bots_backup_unlocking()
                            : m.bots_backup_unlock()}
                        </Button>
                      </form>
                    </div>
                  )}

                  {reviewed && (
                    <div className="space-y-2.5">
                      <p className="text-[12px] font-medium text-ink-3">
                        {m.bots_backup_selectSections()}
                      </p>

                      <div
                        role={isOverwrite && !busy ? 'button' : undefined}
                        aria-pressed={isOverwrite && !busy ? overwriteProfile : undefined}
                        tabIndex={isOverwrite && !busy ? 0 : undefined}
                        onClick={() => {
                          if (isOverwrite && !busy) {
                            setOverwriteProfile((prev) => !prev)
                          }
                        }}
                        onKeyDown={(event) => {
                          if (
                            isOverwrite &&
                            !busy &&
                            (event.key === 'Enter' || event.key === ' ')
                          ) {
                            event.preventDefault()
                            setOverwriteProfile((prev) => !prev)
                          }
                        }}
                        className={cn(
                          'flex items-center gap-3 rounded-xl border px-3 py-2.5 outline-none',
                          isOverwrite
                            ? overwriteProfile
                              ? 'cursor-pointer border-ink/40 bg-surface'
                              : 'cursor-pointer border-line bg-surface/60 hover:bg-hover-layer'
                            : 'border-line bg-surface/60',
                        )}
                      >
                        <Avatar
                          src={null}
                          name={profileName}
                          alt={profileName}
                          size="md"
                          shape="circle"
                        />
                        <div className="min-w-0 flex-1">
                          <p className="truncate text-[13px] font-medium text-ink">
                            {profileName}
                          </p>
                          <p className="text-[11px] text-ink-3">
                            {isOverwrite
                              ? m.bots_backup_overwriteProfileHint()
                              : m.bots_backup_profileHint()}
                            {reviewed.timezone && <> ({reviewed.timezone})</>}
                          </p>
                        </div>
                        {isOverwrite && (
                          <span
                            className={cn(
                              'grid size-4 shrink-0 place-items-center rounded-full border',
                              overwriteProfile
                                ? 'border-ink bg-ink text-page'
                                : 'border-line-strong',
                            )}
                          >
                            {overwriteProfile && <Check size={11} strokeWidth={2.5} aria-hidden="true" />}
                          </span>
                        )}
                      </div>

                      <BackupSectionCards
                        sections={sectionItems}
                        mode={isOverwrite ? 'strategy' : 'include'}
                        value={sectionStates}
                        onChange={changeSections}
                        disabled={busy}
                      />
                    </div>
                  )}
                </>
              )}
            </div>
          </DialogBody>
        )}

        {isMobile ? (
          <div className="shrink-0 space-y-2.5 border-t border-line bg-modal px-4 pt-3 pb-[calc(var(--safe-bottom)+12px)]">
            {importProgress}

            <Button
              type="button"
              variant="primary"
              size="lg"
              className="h-12 w-full rounded-xl text-[15.5px] font-medium"
              disabled={!canImport}
              loading={importing}
              onClick={requestImport}
            >
              {m.common_import()}
            </Button>
          </div>
        ) : (
          <DialogFooter className="flex-col items-stretch gap-3 sm:flex-col">
            {importProgress}

            <div className="flex items-center justify-end gap-2">
              <Button
                type="button"
                variant="ghost"
                size="sm"
                disabled={importing}
                onClick={close}
              >
                {m.common_cancel()}
              </Button>
              <Button
                type="button"
                variant="primary"
                size="sm"
                disabled={!canImport}
                loading={importing}
                onClick={requestImport}
              >
                {m.common_import()}
              </Button>
            </div>
          </DialogFooter>
        )}
      </DialogContent>
      <AlertDialog open={confirming} onOpenChange={setConfirming}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>{m.bots_backup_confirmOverwrite({ name: targetBotName ?? '' })}</AlertDialogTitle>
            <AlertDialogDescription>{m.bots_backup_overwriteEffects()}</AlertDialogDescription>
          </AlertDialogHeader>
          <ul className="max-h-48 overflow-auto text-sm text-ink-2">
            {overwriteProfile && <li>{m.bots_backup_overwriteProfileHint()}</li>}
            {BACKUP_SECTIONS.map(key => {
              const strategy = sectionStates[key]
              if (!strategy || strategy === 'skip') return null
              const note = key === 'settings' ? m.bots_backup_settingsEffect()
                : key === 'models' ? m.bots_backup_modelsEffect()
                : key === 'history' ? m.bots_backup_historyEffect()
                : key === 'workspace' ? m.bots_backup_filesEffect()
                : undefined
              return (
                <li key={key}>
                  {getBackupSectionLabel(key, m)}: {getBackupStrategyLabel(key, strategy, m)}
                  {note && <p>{note}</p>}
                </li>
              )
            })}
          </ul>
          <AlertDialogFooter>
            <AlertDialogCancel>{m.common_cancel()}</AlertDialogCancel>
            <AlertDialogAction disabled={!canImport} onClick={() => void handleImport()}>
              {m.bots_backup_applyOverwrite()}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </Dialog>
  )
}
