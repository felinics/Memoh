import {
  Button,
  Dialog,
  DialogBody,
  DialogContent,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@memohai/ui'
import { FileInput, RefreshCw } from 'lucide-react'
import { useState } from 'react'
import { toast } from 'sonner'
import { useMessages } from '@/infra/i18n'
import { toastApiError } from '@/shared/feedback/toast-error'
import { useSyncProviderMutation } from '@/data'
import { appliedCatalogRefresh } from './useProviderModelCatalog'

export interface ImportModelsDialogProps {
  readonly disabled: boolean
  readonly providerId: string
  readonly mode?: 'import' | 'refresh'
  readonly size?: 'xs' | 'sm' | 'md'
  readonly className?: string
}

export function ImportModelsDialog({
  disabled,
  providerId,
  mode = 'import',
  size = 'sm',
  className,
}: ImportModelsDialogProps) {
  const m = useMessages()
  const [open, setOpen] = useState(false)
  const { mutateAsync, isPending } = useSyncProviderMutation()

  const isRefresh = mode === 'refresh'

  async function handleConfirm() {
    if (disabled) return
    try {
      const result = await mutateAsync({ id: providerId })
      // A preview leaves the catalog unchanged and the dialog open.
      const data = appliedCatalogRefresh(result)
      if (!data) return
      toast.success(
        isRefresh
          ? m.models_refreshSuccess({
              created: String(data.created ?? 0),
              updated: String(data.updated ?? 0),
            })
          : m.models_importSuccess({
              created: String(data.created ?? 0),
              skipped: String(data.skipped ?? 0),
            }),
      )
      setOpen(false)
    } catch (error) {
      toastApiError(error, isRefresh ? m.models_refreshFailed() : m.models_importFailed())
    }
  }

  return (
    <>
      <Button
        variant="secondary"
        size={size}
        className={className}
        leadingIcon={
          isRefresh ? (
            <RefreshCw size={14} strokeWidth={1.75} aria-hidden="true" />
          ) : (
            <FileInput size={14} strokeWidth={1.75} aria-hidden="true" />
          )
        }
        disabled={disabled}
        onClick={() => setOpen(true)}
      >
        {isRefresh ? m.models_refreshModels() : m.models_importModels()}
      </Button>

      <Dialog open={open} onOpenChange={setOpen}>
        <DialogContent size="sm" showClose>
          <DialogHeader>
            <DialogTitle>
              {isRefresh ? m.models_refreshModels() : m.models_importModels()}
            </DialogTitle>
          </DialogHeader>

          <DialogBody>
            <div className="flex flex-col gap-3">
              {isRefresh && <p className="text-[12.5px] leading-relaxed text-ink-3">{m.models_refreshConfirmHint()}</p>}
            </div>
          </DialogBody>

          <DialogFooter>
            <Button
              variant="ghost"
              size="sm"
              disabled={isPending}
              onClick={() => setOpen(false)}
            >
              {m.common_cancel()}
            </Button>
            <Button
              variant="primary"
              size="sm"
              disabled={disabled}
              loading={isPending}
              onClick={() => void handleConfirm()}
            >
              {isRefresh ? m.models_refreshModels() : m.common_import()}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </>
  )
}
