import { ExternalLink, RefreshCw } from 'lucide-react'
import type { ReactNode } from 'react'
import { useDeviceCodeCountdown } from './useDeviceCodeCountdown'
import { Button } from './Button'
import { cn } from './cn'
import { copyTextToClipboard } from './useCopyFeedback'

export interface DeviceCodePanelProps {
  /** One-time user code displayed verbatim (upstream hyphen grouping preserved). */
  readonly code: string
  /** Official verification URL returned by the server. */
  readonly verificationUri: string
  /** Optional ISO timestamp / epoch ms / Date; omit when the flow does not expire. */
  readonly expiresAt?: string | number | Date | null
  /** Contextual instruction or anti-phishing guidance rendered above the code. */
  readonly hint?: ReactNode
  readonly copyAndOpenLabel?: string
  readonly retryLabel?: string
  readonly expiredLabel?: string
  readonly formatExpiresIn?: (mmss: string) => string
  readonly retryLoading?: boolean
  readonly onRetry?: () => void
  /**
   * Custom URL opener (e.g. `HostBridge.openExternal`) invoked synchronously after initiating copy.
   * Defaults to `window.open(url, '_blank', 'noopener,noreferrer')`.
   */
  readonly onOpenUrl?: (url: string) => void
  /** Callback invoked once the asynchronous clipboard write resolves (`true` = copied). */
  readonly onCopyResult?: (copied: boolean) => void
  readonly className?: string
}

/**
 * RFC 8628 Device Authorization panel: centered large code, live visibility-aware countdown,
 * single-gesture copy-then-open action (initiates clipboard write while focused, then opens URL
 * synchronously without awaiting), and expired retry state.
 */
export function DeviceCodePanel({
  code,
  verificationUri,
  expiresAt,
  hint,
  copyAndOpenLabel = 'Copy code and open',
  retryLabel = 'Get a new code',
  expiredLabel = 'Code expired',
  formatExpiresIn = (mmss) => `Expires in ${mmss}`,
  retryLoading = false,
  onRetry,
  onOpenUrl,
  onCopyResult,
  className,
}: DeviceCodePanelProps) {
  const { expired, remainingLabel } = useDeviceCodeCountdown(expiresAt)

  function handleCopyAndOpen() {
    const trimmedCode = code.trim()
    const trimmedUrl = verificationUri.trim()
    if (!trimmedCode || !trimmedUrl) return

    // Initiate clipboard copy BEFORE opening the external window while this document still holds focus,
    // and never await it so opening remains synchronous inside the user gesture.
    void copyTextToClipboard(trimmedCode).then((copied) => {
      onCopyResult?.(copied)
    })

    if (onOpenUrl) {
      onOpenUrl(trimmedUrl)
    } else if (typeof window !== 'undefined') {
      window.open(trimmedUrl, '_blank', 'noopener,noreferrer')
    }
  }

  return (
    <div
      data-slot="device-code-panel"
      className={cn(
        'flex flex-col items-center gap-4 rounded-card border border-card-border bg-surface px-5 py-6 text-center',
        className,
      )}
    >
      {hint && <p className="max-w-md text-[13px] leading-relaxed text-ink-2">{hint}</p>}

      <div
        className={cn(
          'font-mono text-[28px] leading-none font-medium tracking-[0.18em] select-all',
          expired ? 'text-ink-3 line-through' : 'text-ink',
        )}
      >
        {code}
      </div>

      {!expired ? (
        <Button
          type="button"
          variant="secondary"
          onClick={handleCopyAndOpen}
          trailingIcon={<ExternalLink size={14} strokeWidth={1.75} aria-hidden="true" />}
        >
          {copyAndOpenLabel}
        </Button>
      ) : (
        <Button
          type="button"
          variant="secondary"
          loading={retryLoading}
          disabled={!onRetry}
          onClick={onRetry}
          leadingIcon={<RefreshCw size={14} strokeWidth={1.75} aria-hidden="true" />}
        >
          {retryLabel}
        </Button>
      )}

      {remainingLabel && (
        <p
          className={cn(
            'text-[12.5px] tabular-nums',
            expired ? 'text-danger' : 'text-ink-3',
          )}
        >
          {expired ? expiredLabel : formatExpiresIn(remainingLabel)}
        </p>
      )}
    </div>
  )
}
