import { InlineCopyText, cn } from '@memohai/ui'
import { useState } from 'react'
import { apiErrorCorrelation } from '@/data'
import { useMessages } from '@/infra/i18n'

export interface ErrorCorrelationProps {
  readonly error?: unknown
  readonly className?: string
}

export function ErrorCorrelation({
  error,
  className,
}: ErrorCorrelationProps) {
  const m = useMessages()
  const { requestId, traceId } = apiErrorCorrelation(error)
  const id = requestId || traceId
  const label = requestId ? m.common_requestId() : m.common_traceId()

  const [copyFailedForId, setCopyFailedForId] = useState<string | null>(null)

  if (!id) return null

  const copyFailed = copyFailedForId === id

  return (
    <div
      data-slot="error-correlation"
      className={cn('min-w-0 text-[12px] leading-snug text-ink-3', className)}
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
