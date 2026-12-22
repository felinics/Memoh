import { InlineCopyText, cn } from '@memohai/ui'
import { useState } from 'react'
import { apiErrorCorrelation } from '@/data'
import { useMessages } from '@/infra/i18n'

export interface ErrorCorrelationProps {
  /** Platform or data-plane error object containing `request_id` / `trace_id`. */
  readonly error?: unknown
  /** Direct override for Request ID if already extracted. */
  readonly requestId?: string | null
  /** Direct override for Trace ID if already extracted. */
  readonly traceId?: string | null
  /** Compact inline style for tight callouts or banners. */
  readonly compact?: boolean
  readonly className?: string
}

export function ErrorCorrelation({
  error,
  requestId,
  traceId,
  compact = false,
  className,
}: ErrorCorrelationProps) {
  const m = useMessages()
  const extracted = error !== undefined && error !== null ? apiErrorCorrelation(error) : {}
  const resolvedRequestId = requestId?.trim() || extracted.requestId || ''
  const resolvedTraceId = traceId?.trim() || extracted.traceId || ''
  const id = resolvedRequestId || resolvedTraceId
  const label = resolvedRequestId ? m.common_requestId() : m.common_traceId()

  const [copyFailedForId, setCopyFailedForId] = useState<string | null>(null)

  if (!id) return null

  const copyFailed = copyFailedForId === id

  return (
    <div
      data-slot="error-correlation"
      className={cn(
        'min-w-0 text-ink-3',
        compact ? 'text-[12px] leading-snug' : 'text-[12.5px] leading-relaxed',
        className,
      )}
    >
      <div className="flex min-w-0 flex-wrap items-center gap-x-1.5 gap-y-0.5">
        <span className="shrink-0">{label}</span>
        <InlineCopyText
          value={id}
          truncate={false}
          copyLabel={`${m.common_copyErrorId()}: ${id}`}
          copiedLabel={m.common_copied()}
          onCopyResult={(ok) => setCopyFailedForId(ok ? null : id)}
        >
          {id}
        </InlineCopyText>
      </div>
      {copyFailed && (
        <span role="status" className="mt-0.5 block text-[11.5px] text-danger">
          {m.common_copyFailed()}
        </span>
      )}
    </div>
  )
}
