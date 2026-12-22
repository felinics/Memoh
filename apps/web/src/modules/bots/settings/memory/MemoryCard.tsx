import { SettingsRow } from '@memohai/ui'
import { Pencil } from 'lucide-react'
import { useMessages } from '@/infra/i18n'
import { formatRelativeTime } from '@/shared/format'
import {
  getMemoryLayerLabel,
  memoryConfidence,
  memoryLayerOf,
  memoryTags,
  type MemoryItemLike,
} from './memory-helpers'

export interface MemoryCardProps {
  readonly item: MemoryItemLike
  readonly locale: string
  readonly first?: boolean
  readonly showScore?: boolean
  readonly showTimestamp?: boolean
  readonly onEdit?: (item: MemoryItemLike) => void
}

export function MemoryCard({
  item,
  locale,
  first,
  showScore = false,
  showTimestamp = true,
  onEdit,
}: MemoryCardProps) {
  const m = useMessages()
  const layer = memoryLayerOf(item)
  const confidence = memoryConfidence(item)
  const tags = memoryTags(item)
  const hasScore = showScore && typeof item.score === 'number' && Number.isFinite(item.score)
  const canEdit = Boolean(onEdit) && !item.synthetic

  return (
    <SettingsRow
      first={first}
      align="start"
      summary
      onClick={canEdit ? () => onEdit?.(item) : undefined}
    >
      <div className="min-w-0 flex-1">
        <p className="text-[13.5px] leading-[1.65] whitespace-pre-wrap text-ink [overflow-wrap:anywhere]">
          {item.memory}
        </p>
        <div className="mt-1.5 flex flex-wrap items-center gap-x-2 gap-y-0.5 text-[12px] text-ink-3 tabular-nums [overflow-wrap:anywhere]">
          <span className="text-ink-2">{getMemoryLayerLabel(layer, m)}</span>
          {confidence !== null && (
            <span>
              {m.bots_memory_confidence()}{' '}
              {confidence.toLocaleString(locale, { style: 'percent', maximumFractionDigits: 1 })}
            </span>
          )}
          {tags.map((tag, index) => (
            <span key={index}>#{tag}</span>
          ))}
          {hasScore && (
            <span>
              {m.bots_memory_relevance()} {item.score!.toFixed(2)}
            </span>
          )}
          {showTimestamp && item.created_at && (
            <span>{formatRelativeTime(item.created_at, { locale })}</span>
          )}
          {canEdit && (
            <Pencil
              size={13}
              strokeWidth={1.7}
              aria-hidden
              className="ml-auto shrink-0 opacity-0 group-hover/row:opacity-100 group-focus-visible/row:opacity-100"
            />
          )}
        </div>
      </div>
    </SettingsRow>
  )
}
