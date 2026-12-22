import { Button } from '@memohai/ui'
import { lazy, useState, type ComponentType } from 'react'
import { toast } from 'sonner'
import { isChunkLoadError, reloadCurrentPage, withStylesheetRecovery } from '@/infra/chunk-recovery'
import { getMessages, useMessages } from '@/infra/i18n'
import { hasPendingPageChanges } from '@/infra/page-leave'
import { captureException } from '@/infra/sentry'

export interface PanelRetryProps {
  onRetry: () => void
  retrying: boolean
}

export function PanelLoadFailure({ onRetry, retrying }: PanelRetryProps) {
  const m = useMessages()

  function handleReload() {
    if (hasPendingPageChanges()) {
      toast.error(m.chat_panelLoad_saveBeforeReload())
      return
    }
    reloadCurrentPage()
  }

  return (
    <div role="alert" className="flex h-full flex-col items-center justify-center gap-3 p-6 text-sm text-ink-2">
      <p>{m.common_loadFailed()}</p>
      <div className="flex items-center gap-2">
        <Button variant="secondary" size="sm" loading={retrying} onClick={onRetry}>
          {m.common_retry()}
        </Button>
        <Button variant="ghost" size="sm" onClick={handleReload}>
          {m.chat_panelLoad_reloadPage()}
        </Button>
      </div>
    </div>
  )
}

// React.lazy remembers a failed import. Retry the loader itself without
// unmounting the workspace or discarding other tabs' unsaved changes.
export function lazyPanel<P extends object>(
  loader: () => Promise<{ default: ComponentType<P> }>,
  LoadFailure?: ComponentType<P & PanelRetryProps>,
) {
  const fetchModule = withStylesheetRecovery(loader)
  type PanelModule = Awaited<ReturnType<typeof fetchModule>>
  let resolved: PanelModule | null = null
  let pending: Promise<PanelModule> | null = null

  function load() {
    pending ??= fetchModule().then((mod) => {
      resolved = mod
      return mod
    }).finally(() => { pending = null })
    return pending
  }

  function RetryPanel(props: P) {
    const [loaded, setLoaded] = useState(() => resolved)
    const [retrying, setRetrying] = useState(false)
    if (loaded) return <loaded.default {...props} />

    async function onRetry() {
      setRetrying(true)
      try {
        setLoaded(await load())
      } catch (error) {
        captureException(error)
        toast.error(getMessages().common_loadFailed())
      } finally {
        setRetrying(false)
      }
    }

    return LoadFailure
      ? <LoadFailure {...props} onRetry={onRetry} retrying={retrying} />
      : <PanelLoadFailure onRetry={onRetry} retrying={retrying} />
  }

  const Lazy = lazy(async () => {
    try {
      return await load()
    } catch (error) {
      if (!isChunkLoadError(error)) throw error
      captureException(error)
      return { default: RetryPanel }
    }
  })

  function Panel(props: P) {
    // Keep the component identity stable when a preload finishes mid-render.
    const [Preloaded] = useState(() => resolved?.default)
    return Preloaded ? <Preloaded {...props} /> : <Lazy {...props} />
  }

  return Object.assign(Panel, {
    preload() {
      if (!resolved) void load().catch(() => {})
    },
  })
}
