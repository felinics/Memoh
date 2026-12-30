import { useState, type ReactNode } from 'react'
import {
  Boxes,
  ChevronDown,
  Clock,
  HardDrive,
  Link as LinkIcon,
  MessageCircle,
  MessageSquare,
  Paperclip,
  ShieldAlert,
  SlidersHorizontal,
  TriangleAlert,
} from 'lucide-react'
import { Badge, Checkbox, cn } from '@memohai/ui'
import { supportsBackupReplace } from '@/data'
import { useMessages } from '@/infra/i18n'
import {
  getBackupSectionLabel,
  getBackupStrategyLabel,
  type BackupSectionItem,
  type BackupSectionKey,
  type BackupSectionState,
} from './backup-types'

export interface BackupSectionCardsProps {
  readonly sections: readonly BackupSectionItem[]
  readonly mode: 'include' | 'strategy'
  readonly value: Readonly<Record<string, BackupSectionState>>
  readonly onChange: (next: Record<string, BackupSectionState>) => void
  readonly disabled?: boolean
  readonly emptyText?: string
}

function renderSectionIcon(key: BackupSectionKey): ReactNode {
  switch (key) {
    case 'settings':
      return <SlidersHorizontal size={15} strokeWidth={1.7} aria-hidden="true" />
    case 'models':
      return <Boxes size={15} strokeWidth={1.7} aria-hidden="true" />
    case 'acl':
      return <ShieldAlert size={15} strokeWidth={1.7} aria-hidden="true" />
    case 'channels':
      return <MessageSquare size={15} strokeWidth={1.7} aria-hidden="true" />
    case 'mcp':
      return <LinkIcon size={15} strokeWidth={1.7} aria-hidden="true" />
    case 'schedules':
      return <Clock size={15} strokeWidth={1.7} aria-hidden="true" />
    case 'history':
      return <MessageCircle size={15} strokeWidth={1.7} aria-hidden="true" />
    case 'assets':
      return <Paperclip size={15} strokeWidth={1.7} aria-hidden="true" />
    case 'workspace':
      return <HardDrive size={15} strokeWidth={1.7} aria-hidden="true" />
  }
}

function strategyOptionsFor(key: BackupSectionKey): readonly BackupSectionState[] {
  return !supportsBackupReplace(key)
    ? ['skip', 'merge']
    : ['skip', 'merge', 'replace']
}

function isSectionAvailable(item: BackupSectionItem): boolean {
  // count < 0 represents available with unknown count (e.g. workspace export).
  return item.available !== false && (item.count ?? 0) !== 0
}

export function BackupSectionCards({
  sections,
  mode,
  value,
  onChange,
  disabled = false,
  emptyText,
}: BackupSectionCardsProps) {
  const m = useMessages()
  const [expanded, setExpanded] = useState<Record<string, boolean>>({})
  const emptyLabel = emptyText || m.bots_backup_notInBackup()

  function stateOf(key: BackupSectionKey): BackupSectionState {
    return value[key] ?? 'skip'
  }

  function updateSectionState(item: BackupSectionItem, nextState: BackupSectionState) {
    if (disabled || !isSectionAvailable(item)) return
    onChange({
      ...value,
      [item.key]: nextState,
    })
  }

  function toggleInclude(item: BackupSectionItem) {
    const current = stateOf(item.key)
    updateSectionState(item, current === 'skip' ? 'merge' : 'skip')
  }

  function toggleExpanded(key: BackupSectionKey) {
    setExpanded((prev) => ({
      ...prev,
      [key]: !prev[key],
    }))
  }

  return (
    <div className="space-y-2">
      {sections.map((item) => {
        const available = isSectionAvailable(item)
        const currentState = stateOf(item.key)
        const isIncluded = currentState !== 'skip'
        const hasDetail = (item.items?.length ?? 0) > 0
        const isExpanded = Boolean(expanded[item.key])
        const showCount = item.key !== 'settings' && (item.count ?? 0) > 0
        const label = getBackupSectionLabel(item.key, m)

        return (
          <div
            key={item.key}
            className={cn(
              'overflow-hidden rounded-xl border',
              !available
                ? 'border-line/50 bg-rail/40 opacity-50'
                : mode === 'include' && isIncluded
                  ? 'border-ink/40 bg-surface'
                  : 'border-line bg-surface/60',
            )}
          >
            <div className="flex items-center gap-3 px-3 py-2.5">
              <div
                role={mode === 'include' && available && !disabled ? 'button' : undefined}
                tabIndex={mode === 'include' && available && !disabled ? 0 : undefined}
                onClick={() => {
                  if (mode === 'include') toggleInclude(item)
                }}
                onKeyDown={(event) => {
                  if (mode === 'include' && (event.key === 'Enter' || event.key === ' ')) {
                    event.preventDefault()
                    toggleInclude(item)
                  }
                }}
                className={cn(
                  'flex min-w-0 flex-1 items-center gap-3 outline-none',
                  mode === 'include' && available && !disabled && 'cursor-pointer',
                )}
              >
                <div className="grid size-8 shrink-0 place-items-center rounded-lg border border-line bg-rail text-ink-2">
                  {renderSectionIcon(item.key)}
                </div>

                <div className="min-w-0 flex-1">
                  <div className="flex flex-wrap items-center gap-1.5">
                    <span className="text-[13px] font-medium text-ink">{label}</span>
                    {showCount && (
                      <span className="text-[11.5px] text-ink-3 tabular-nums">
                        ×{item.count}
                      </span>
                    )}
                    {item.sensitive && (
                      <TriangleAlert
                        size={12}
                        className="shrink-0 text-status-warning"
                        aria-hidden="true"
                      />
                    )}
                    {item.conflict && (
                      <Badge variant="warning" size="xs">
                        {m.bots_backup_conflict()}
                      </Badge>
                    )}
                  </div>

                  {item.sensitive && (
                    <p className="text-[11px] text-status-warning">
                      {m.bots_backup_sensitiveHint()}
                    </p>
                  )}

                  {mode === 'strategy' ? (
                    <p className="text-[11px] text-ink-3 tabular-nums">
                      {available ? (
                        <>
                          {m.bots_backup_countBackup({ n: item.count ?? 0 })}
                          {(item.targetCount ?? 0) > 0 && (
                            <>, {m.bots_backup_countCurrent({ n: item.targetCount ?? 0 })}</>
                          )}
                        </>
                      ) : (
                        item.unavailableReason || emptyLabel
                      )}
                    </p>
                  ) : (
                    !available && (
                      <p className="text-[11px] text-ink-3">{item.unavailableReason || emptyLabel}</p>
                    )
                  )}
                </div>
              </div>

              {mode === 'strategy' && available && (
                <div className="flex shrink-0 items-center gap-0.5 rounded-lg border border-line bg-rail p-0.5">
                  {strategyOptionsFor(item.key).map((option) => (
                    <button
                      key={option}
                      type="button"
                      disabled={disabled}
                      onClick={() => updateSectionState(item, option)}
                      className={cn(
                        'rounded-md px-2 py-0.5 text-[11px] font-medium outline-none',
                        currentState === option
                          ? 'bg-ink text-page'
                          : 'text-ink-2 hover:bg-hover hover:text-ink',
                      )}
                    >
                      {getBackupStrategyLabel(item.key, option, m)}
                    </button>
                  ))}
                </div>
              )}

              {hasDetail && (
                <button
                  type="button"
                  aria-label={m.bots_backup_toggleDetails()}
                  aria-expanded={isExpanded}
                  onClick={(event) => {
                    event.stopPropagation()
                    toggleExpanded(item.key)
                  }}
                  className="grid size-6 shrink-0 place-items-center rounded-md text-ink-3 outline-none hover:bg-hover hover:text-ink focus-visible:ring-2 focus-visible:ring-accent"
                >
                  <ChevronDown
                    size={14}
                    className={cn('transition-transform duration-150', isExpanded && 'rotate-180')}
                    aria-hidden="true"
                  />
                </button>
              )}

              {mode === 'include' && available && (
                <Checkbox
                  checked={isIncluded}
                  disabled={disabled}
                  aria-label={label}
                  onCheckedChange={(checked) => {
                    updateSectionState(item, checked ? 'merge' : 'skip')
                  }}
                />
              )}
            </div>

            {isExpanded && hasDetail && (
              <div className="max-h-36 space-y-0.5 overflow-y-auto border-t border-line bg-rail/50 px-3 py-2">
                {item.items?.map((entry, index) => (
                  <div
                    key={`${item.key}-${index}`}
                    className="truncate font-mono text-[11px] text-ink-2"
                    title={entry}
                  >
                    {entry}
                  </div>
                ))}
              </div>
            )}
          </div>
        )
      })}
    </div>
  )
}
