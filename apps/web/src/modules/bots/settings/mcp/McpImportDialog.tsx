import {
  Button,
  Dialog,
  DialogBody,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  Textarea,
} from '@memohai/ui'
import { useState } from 'react'
import { toast } from 'sonner'
import { UserFacingError, useImportBotMcpMutation } from '@/data'
import { useMessages } from '@/infra/i18n'
import { ErrorCorrelation } from '@/shared/errors'
import { formatLocalizedApiError } from '@/shared/feedback/toast-error'
import type { McpImportServerEntry } from './types'

const DEFAULT_IMPORT_JSON = '{\n  "mcpServers": {\n    \n  }\n}'

interface ImportErrorState {
  readonly message: string
  readonly raw?: unknown
}

export interface McpImportDialogProps {
  readonly open: boolean
  readonly sessionKey: number
  readonly botId: string
  readonly teamId?: string
  readonly onOpenChange: (open: boolean) => void
  readonly onImported: () => void
}

interface McpImportDialogInnerProps {
  readonly botId: string
  readonly teamId?: string
  readonly onClose: () => void
  readonly onImported: () => void
}

function McpImportDialogInner({
  botId,
  teamId,
  onClose,
  onImported,
}: McpImportDialogInnerProps) {
  const m = useMessages()
  const importMcp = useImportBotMcpMutation()
  const [jsonText, setJsonText] = useState(DEFAULT_IMPORT_JSON)
  const [importError, setImportError] = useState<ImportErrorState | null>(null)

  function handleFormat() {
    try {
      const formatted = JSON.stringify(JSON.parse(jsonText), null, 2)
      setJsonText(formatted)
      setImportError(null)
    } catch {
      setImportError({ message: m.mcp_importErrorJson() })
    }
  }

  async function handleImport() {
    setImportError(null)
    try {
      const parsed: unknown = JSON.parse(jsonText)
      if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) {
        throw new UserFacingError(m.mcp_importErrorFormat())
      }
      const record = parsed as Record<string, unknown>
      const body =
        'mcpServers' in record && record.mcpServers !== undefined
          ? { mcpServers: record.mcpServers as Record<string, McpImportServerEntry> }
          : { mcpServers: record as Record<string, McpImportServerEntry> }

      await importMcp.mutateAsync({ botId, teamId, body })
      toast.success(m.mcp_importSuccess())
      onImported()
      onClose()
    } catch (error) {
      if (error instanceof SyntaxError) {
        setImportError({ message: m.mcp_importErrorJson() })
      } else {
        const view = formatLocalizedApiError(error, m.mcp_importErrorFormat())
        setImportError({ message: view.message, raw: error })
      }
    }
  }

  return (
    <>
      <DialogHeader>
        <DialogTitle>{m.mcp_importSandbox()}</DialogTitle>
        <DialogDescription>{m.mcp_importHint()}</DialogDescription>
      </DialogHeader>

      <DialogBody>
        <div className="flex flex-col gap-2">
          <Textarea
            value={jsonText}
            readOnly={importMcp.isPending}
            spellCheck={false}
            rows={14}
            invalid={Boolean(importError)}
            aria-label={m.mcp_importSandbox()}
            onChange={(event) => {
              setJsonText(event.target.value)
              if (importError) setImportError(null)
            }}
            className="min-h-[300px] resize-y font-mono"
          />
          {importError && (
            <div className="space-y-1">
              <p role="alert" className="text-[12.5px] text-danger">
                {importError.message}
              </p>
              {importError.raw !== undefined && (
                <ErrorCorrelation error={importError.raw} compact />
              )}
            </div>
          )}
        </div>
      </DialogBody>

      <DialogFooter className="items-center justify-between gap-2">
        <Button
          variant="secondary"
          size="sm"
          disabled={importMcp.isPending}
          onClick={handleFormat}
        >
          {m.common_format()}
        </Button>
        <div className="flex items-center gap-2">
          <Button
            variant="ghost"
            size="sm"
            disabled={importMcp.isPending}
            onClick={onClose}
          >
            {m.common_cancel()}
          </Button>
          <Button
            variant="primary"
            size="sm"
            disabled={!jsonText.trim()}
            loading={importMcp.isPending}
            onClick={() => {
              void handleImport()
            }}
          >
            {m.mcp_blindImport()}
          </Button>
        </div>
      </DialogFooter>
    </>
  )
}

export function McpImportDialog({
  open,
  sessionKey,
  botId,
  teamId,
  onOpenChange,
  onImported,
}: McpImportDialogProps) {
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent size="3xl" showClose>
        <McpImportDialogInner
          key={sessionKey}
          botId={botId}
          teamId={teamId}
          onClose={() => onOpenChange(false)}
          onImported={onImported}
        />
      </DialogContent>
    </Dialog>
  )
}
