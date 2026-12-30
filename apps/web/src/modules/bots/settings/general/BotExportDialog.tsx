import { useEffect, useRef, useState } from 'react'
import { toast } from 'sonner'
import {
  Button,
  CalloutBanner,
  Dialog,
  DialogBody,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  FieldStack,
  InlineLoadingRow,
  SecretInput,
} from '@memohai/ui'
import { exportBotBackup, useBotBackupSummaryQuery, useCurrentTeamId, useWorkspaceSessionKey } from '@/data'
import { downloadBlob } from '@/infra/browser-host'
import { useMessages } from '@/infra/i18n'
import { ErrorCorrelation } from '@/shared/errors'
import { BackupSectionCards } from './BackupSectionCards'
import {
  BACKUP_SECTIONS,
  type BackupSectionItem,
  type BackupSectionState,
} from './backup-types'

export interface BotExportDialogProps {
  readonly botId: string
  readonly botName?: string
  readonly teamId?: string
  readonly open: boolean
  readonly onOpenChange: (open: boolean) => void
}

function buildExportFilename(botName: string | undefined, botId: string): string {
  const safeName = (botName || botId)
    .trim()
    .replace(/[^A-Za-z0-9_-]+/g, '-')
    .replace(/^-+|-+$/g, '')
  const timestamp = new Date().toISOString().replaceAll(':', '-')
  return `bot-${safeName || botId}-${timestamp}.memoh.zip`
}

export function BotExportDialog(props: BotExportDialogProps) {
  const scope = useWorkspaceSessionKey()
  const { teamId } = useCurrentTeamId()
  if (!props.open) return null
  const target = { botId: props.botId, teamId: props.teamId ?? teamId, scope }
  return (
    <ExportSession
      key={JSON.stringify([target, props.botName])}
      {...target}
      botName={props.botName}
      onOpenChange={props.onOpenChange}
    />
  )
}

function ExportSession({
  botId,
  botName,
  teamId,
  scope,
  onOpenChange,
}: Omit<BotExportDialogProps, 'open'> & { teamId: string; scope: string }) {
  const m = useMessages()
  const target = { botId, teamId, scope }
  const summaryQuery = useBotBackupSummaryQuery(target, botName)
  const [sectionOverrides, setSectionOverrides] = useState<Record<string, BackupSectionState>>({})
  const [passphrase, setPassphrase] = useState('')
  const [exporting, setExporting] = useState(false)
  const request = useRef<AbortController | null>(null)
  useEffect(() => () => request.current?.abort(), [])

  const byKey = new Map(
    (summaryQuery.data?.sections ?? []).map((section) => [section.key, section]),
  )

  const sectionItems: BackupSectionItem[] = BACKUP_SECTIONS.map((key) => {
    const raw = byKey.get(key)
    const count = raw?.count ?? 0
    return {
      key,
      count,
      items: raw?.items ?? [],
      sensitive: raw?.sensitive ?? false,
      available: count !== 0,
    }
  })

  const effectiveStates: Record<string, BackupSectionState> = {}
  for (const item of sectionItems) {
    if (!item.available) {
      effectiveStates[item.key] = 'skip'
    } else if (item.key in sectionOverrides) {
      effectiveStates[item.key] = sectionOverrides[item.key] ?? 'skip'
    } else {
      effectiveStates[item.key] = 'merge'
    }
  }

  const selectedSections = BACKUP_SECTIONS.filter(
    (key) => effectiveStates[key] && effectiveStates[key] !== 'skip',
  )
  const canExport = !exporting && summaryQuery.isSuccess && !summaryQuery.isFetching && selectedSections.length > 0

  function close() {
    request.current?.abort()
    onOpenChange(false)
  }

  async function handleExport() {
    if (!canExport || !summaryQuery.data || request.current) return
    const controller = new AbortController()
    request.current = controller
    setExporting(true)
    try {
      const result = await exportBotBackup(target, summaryQuery.data, {
        sections: selectedSections,
        passphrase: passphrase || undefined,
      }, controller.signal)
      if (controller.signal.aborted) return
      downloadBlob(buildExportFilename(summaryQuery.data.name, botId), result.blob)
      if (!result.unchanged) toast.warning(m.bots_backup_checkStatus())
      if (result.missingWorkspace) toast.warning(m.bots_backup_noWorkspace())
      else toast.success(m.bots_backup_exportSuccess())
      close()
    } catch {
      if (!controller.signal.aborted) toast.error(m.bots_backup_unconfirmedExport())
    } finally {
      if (!controller.signal.aborted) setExporting(false)
      request.current = null
    }
  }

  return (
    <Dialog open onOpenChange={(value) => { if (!value) close() }}>
      <DialogContent size="lg" showClose>
        <DialogHeader>
          <DialogTitle>{m.bots_backup_exportTitle()}</DialogTitle>
          <DialogDescription>{m.bots_backup_exportDescription()}</DialogDescription>
        </DialogHeader>

        <DialogBody divided>
          <div className="space-y-4">
            <div className="space-y-2">
              <p className="text-[12px] font-medium text-ink-3">
                {m.bots_backup_selectSectionsExport()}
              </p>

              {summaryQuery.isPending || summaryQuery.isFetching ? (
                <InlineLoadingRow>{m.common_loading()}</InlineLoadingRow>
              ) : summaryQuery.isError ? (
                <CalloutBanner
                  tone="danger"
                  title={m.bots_backup_exportFailed()}
                  description={m.bots_backup_unconfirmedExport()}
                  details={<ErrorCorrelation error={summaryQuery.error} compact />}
                  action={
                    <Button
                      type="button"
                      variant="secondary"
                      size="xs"
                      onClick={() => {
                        void summaryQuery.refetch()
                      }}
                    >
                      {m.common_retry()}
                    </Button>
                  }
                />
              ) : (
                <BackupSectionCards
                  sections={sectionItems}
                  mode="include"
                  value={effectiveStates}
                  onChange={setSectionOverrides}
                  disabled={exporting}
                  emptyText={m.bots_backup_noData()}
                />
              )}
            </div>

            <FieldStack
              label={m.bots_backup_passphraseLabel()}
              htmlFor={`backup-export-passphrase-${botId}`}
              help={m.bots_backup_passphraseExportHint()}
            >
              <SecretInput
                id={`backup-export-passphrase-${botId}`}
                value={passphrase}
                onChange={setPassphrase}
                placeholder={m.bots_backup_passphrasePlaceholder()}
                disabled={exporting}
              />
            </FieldStack>
          </div>
        </DialogBody>

        <DialogFooter>
          <Button
            type="button"
            variant="ghost"
            size="sm"
            onClick={close}
          >
            {m.common_cancel()}
          </Button>
          <Button
            type="button"
            variant="primary"
            size="sm"
            disabled={!canExport}
            loading={exporting}
            onClick={() => {
              void handleExport()
            }}
          >
            {m.bots_backup_exportBot()}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
