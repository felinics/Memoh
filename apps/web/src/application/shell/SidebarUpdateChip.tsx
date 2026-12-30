import type { HostUpdateBridge, HostUpdateStatus } from '@memohai/core/host'
import { UpdateIcon } from '@memohai/icon/ui'
import { cn } from '@memohai/ui'
import { useRouter } from '@tanstack/react-router'
import { TriangleAlert } from 'lucide-react'
import { useState } from 'react'
import { applyDesktopUpdateState, useDesktopUpdates } from '@/infra/desktop-updates'
import { useMessages, type Messages } from '@/infra/i18n'
import { openSettingsOverlay, type SettingsOverlayRouterLike } from '@/shared/routing'

type VisibleStatus = Extract<HostUpdateStatus, 'downloading' | 'downloaded' | 'installing' | 'error'>

function toVisibleStatus(status: HostUpdateStatus | undefined): VisibleStatus | null {
  switch (status) {
    case 'downloading':
    case 'downloaded':
    case 'installing':
    case 'error':
      return status
    default:
      return null
  }
}

function resolveAccessibleLabel(
  status: VisibleStatus,
  progress: number | null,
  m: Messages,
): string {
  switch (status) {
    case 'installing':
      return m.about_installingUpdate()
    case 'downloading':
      return progress == null
        ? m.about_preparingUpdate()
        : m.about_downloadingUpdate({ progress: String(progress) })
    case 'downloaded':
      return m.about_restartToUpdate()
    case 'error':
      return m.about_desktopUpdateFailed()
  }
}

function resolvePillLabel(
  status: VisibleStatus,
  progress: number | null,
  m: Messages,
): string {
  switch (status) {
    case 'installing':
      return m.sidebar_updateChip_updating()
    case 'downloading':
      return progress == null
        ? m.sidebar_updateChip_updating()
        : `${Math.round(progress)}%`
    case 'downloaded':
      return m.sidebar_updateChip_restart()
    case 'error':
      return m.sidebar_updateChip_error()
  }
}

async function runUpdateChipAction(params: {
  readonly bridge: HostUpdateBridge
  readonly status: VisibleStatus
  readonly router: SettingsOverlayRouterLike
  readonly onFinally: () => void
}): Promise<void> {
  try {
    if (params.status === 'downloaded') {
      const next = await params.bridge.install()
      applyDesktopUpdateState(next)
    } else {
      openSettingsOverlay(params.router, 'about', 'updates')
    }
  } catch (error) {
    console.warn('update chip: action failed', error)
  } finally {
    params.onFinally()
  }
}

export interface SidebarUpdateChipProps {
  readonly compact?: boolean
  readonly className?: string
}

export function SidebarUpdateChip({ compact = false, className }: SidebarUpdateChipProps) {
  const m = useMessages()
  const router = useRouter()
  const { bridge, state } = useDesktopUpdates()
  const [pending, setPending] = useState(false)

  const status = toVisibleStatus(state?.status)
  if (!bridge || !status) return null

  const progress = state?.progress ?? null
  const accessibleLabel = resolveAccessibleLabel(status, progress, m)
  const label = resolvePillLabel(status, progress, m)
  const toneClass =
    status === 'error'
      ? 'bg-ink/10 text-ink-2 hover:bg-ink/15'
      : 'bg-accent text-accent-ink hover:bg-accent/90'

  function handleClick() {
    if (!bridge || !status || pending || status === 'installing') return
    setPending(true)
    void runUpdateChipAction({
      bridge,
      status,
      router,
      onFinally: () => setPending(false),
    })
  }

  return (
    <button
      type="button"
      inert={compact}
      aria-label={accessibleLabel}
      disabled={pending || status === 'installing'}
      onClick={handleClick}
      className={cn(
        'group relative flex h-6 min-w-6 shrink-0 cursor-pointer items-center rounded-full px-3 outline-none select-none transition-[background-color,color] duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] motion-reduce:transition-none focus-visible:ring-2 focus-visible:ring-ring disabled:cursor-default',
        toneClass,
        className,
      )}
    >
      <span className="grid grid-cols-[0fr] transition-[grid-template-columns] duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] motion-reduce:transition-none group-hover:grid-cols-[1fr] group-focus-visible:grid-cols-[1fr]">
        <span className="min-w-0 overflow-hidden">
          <span className="whitespace-nowrap text-[12px] leading-none font-medium">{label}</span>
        </span>
      </span>
      <span className="pointer-events-none absolute inset-0 flex items-center justify-center transition-opacity duration-[180ms] ease-[cubic-bezier(0.22,1,0.36,1)] motion-reduce:transition-none group-hover:opacity-0 group-focus-visible:opacity-0">
        {status === 'error' ? (
          <TriangleAlert strokeWidth={1.75} className="size-3" aria-hidden="true" />
        ) : (
          <UpdateIcon className="size-3" aria-hidden="true" />
        )}
      </span>
    </button>
  )
}
