import {
  Button,
  Dialog,
  DialogBody,
  DialogContent,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  RadioGroup,
  RadioGroupItem,
} from '@memohai/ui'
import { FileInput, RefreshCw } from 'lucide-react'
import { useState } from 'react'
import { toast } from 'sonner'
import { useMessages } from '@/infra/i18n'
import { toastApiError } from '@/shared/feedback/toast-error'
import { NativePanel, settings } from '@/shared/settings/native-panel'
import { appliedCatalogRefresh, useProviderModelCatalog } from './useProviderModelCatalog'

export interface ImportModelsDialogProps {
  readonly disabled: boolean
  readonly providerId: string
  readonly mode?: 'import' | 'refresh'
  readonly clientType?: string
  readonly source?: string
  readonly size?: 'xs' | 'sm' | 'md'
  readonly className?: string
  readonly onNativeClose?: () => void
}

export function ImportModelsDialog({
  disabled,
  providerId,
  mode = 'import',
  clientType,
  source,
  size = 'sm',
  className,
  onNativeClose,
}: ImportModelsDialogProps) {
  const m = useMessages()
  const [open, setOpen] = useState(false)
  const [origin, setOrigin] = useState<'catalog' | 'endpoint'>('catalog')
  const { importProviderModels, isPending } = useProviderModelCatalog()

  const isRefresh = mode === 'refresh'

  async function handleConfirm() {
    if (disabled) return
    try {
      const result = await importProviderModels(
        {
          id: providerId,
          client_type: clientType,
          metadata: source ? { source } : {},
        },
        { fromEndpoint: origin === 'endpoint' },
      )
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
      onNativeClose?.()
    } catch (error) {
      toastApiError(error, isRefresh ? m.models_refreshFailed() : m.models_importFailed())
    }
  }

  if (onNativeClose) {
    const title = isRefresh ? m.models_refreshModels() : m.models_importModels()
    return (
      <NativePanel
        name={`providers/import/${providerId}`} title={title}
        onBack={() => { if (!isPending) onNativeClose() }}
        loading={isPending}
        groups={[settings.group(undefined,
          Boolean(source) && settings.choice('origin', title, origin, [
            { value: 'catalog', label: m.models_importFromCatalog() },
            { value: 'endpoint', label: m.models_importFromEndpoint() },
          ] as const, setOrigin, { disabled: isPending }),
          isRefresh && settings.info(m.models_refreshConfirmHint()))]}
        footer={[{ id: 'confirm', label: isRefresh ? title : m.common_import(), tone: 'primary', run: handleConfirm, disabled: disabled || isPending }]}
      />
    )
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
        onClick={() => {
          setOrigin('catalog')
          setOpen(true)
        }}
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
              {source && (
                <RadioGroup<'catalog' | 'endpoint'>
                  value={origin}
                  onValueChange={setOrigin}
                >
                  <RadioGroupItem
                    value="catalog"
                    card
                    label={m.models_importFromCatalog()}
                  />
                  <RadioGroupItem
                    value="endpoint"
                    card
                    label={m.models_importFromEndpoint()}
                  />
                </RadioGroup>
              )}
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
