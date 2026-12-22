import { useState, type ComponentType } from 'react'
import { ChevronRight } from 'lucide-react'
import { UpgradeIcon } from '@memohai/icon/ui'
import { SettingsRow, useIsMobileViewport } from '@memohai/ui'
import { useMessages, type Messages } from '@/infra/i18n'
import { formatMetricBytes } from '@/shared/format'
import { ResourceLimitsDialog, type ContainerResourceLimitsLike, type ResourceLimitsDialogProps } from '../settings/container/ResourceLimitsDialog'

export interface ResourceLimitsRowProps {
  readonly dialog?: ComponentType<ResourceLimitsDialogProps>
  readonly label?: string
  readonly description?: string
  readonly sizeLabel?: string
  readonly botId: string
  readonly teamId?: string
  readonly limits: ContainerResourceLimitsLike | null
  readonly disabled: boolean
  readonly target?: string
  /** The Computer tab owns the rebuild confirmation a local backend needs. */
  readonly onRequiresRecreate?: () => void
}

function formatComputerSize(cpuMillicores: number | undefined, memoryBytes: number | undefined, m: Messages): string {
  const parts: string[] = []
  if (cpuMillicores) parts.push(m.bots_overview_runtimeCpuCores({ count: Number((cpuMillicores / 1000).toFixed(3)) }))
  if (memoryBytes) parts.push(formatMetricBytes(memoryBytes).replace(/\.0 /, ' '))
  return parts.join(' ')
}

export function ResourceLimitsRow({
  dialog: Dialog = ResourceLimitsDialog,
  label,
  description,
  sizeLabel,
  botId,
  teamId,
  limits,
  disabled,
  target,
  onRequiresRecreate,
}: ResourceLimitsRowProps) {
  const m = useMessages()
  const isMobile = useIsMobileViewport()
  const [open, setOpen] = useState(false)

  const desired = limits?.desired
  const size = (isMobile ? sizeLabel : undefined) ?? formatComputerSize(desired?.cpu_millicores, desired?.memory_bytes, m)

  return (
    <>
      <SettingsRow
        summary
        target={target}
        label={isMobile ? label ?? m.bots_overview_runtimeConfigure() : m.bots_overview_computerSpecs()}
        description={description}
        leading={isMobile && <UpgradeIcon size={17} strokeWidth={1.7} className="text-ink-2" aria-hidden />}
        disabled={disabled}
        onClick={() => setOpen(true)}
      >
        <span className="flex min-w-0 items-center gap-1.5 text-[13px] text-ink-2 tabular-nums">
          {size && <span className="truncate">{size}</span>}
          <ChevronRight size={15} strokeWidth={1.65} className="shrink-0 text-ink-3" aria-hidden />
        </span>
      </SettingsRow>

      <Dialog
        open={open}
        onOpenChange={setOpen}
        botId={botId}
        teamId={teamId}
        limits={limits}
        disabled={disabled}
        onSaved={({ requiresRecreate }) => {
          if (requiresRecreate) onRequiresRecreate?.()
        }}
      />
    </>
  )
}
