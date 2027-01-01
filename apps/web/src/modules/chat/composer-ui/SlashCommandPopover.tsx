import { Zap } from 'lucide-react'
import { ScrollArea, cn, touchFeedback } from '@memohai/ui'
import { useMessages, type Messages } from '@/infra/i18n'

export interface SlashCommandItem {
  readonly id: string
  readonly name: string
  readonly label: string
  readonly description?: string
  readonly insertText: string
}

export function extractSlashQuery(draft: string): string | null {
  if (!draft.startsWith('/')) return null
  const match = /^\/([^\s]*)$/.exec(draft)
  return match ? match[1]! : null
}

export interface BuildSlashCommandItemsParams {
  readonly modelName: string
  readonly m: Messages
}

export function buildSlashCommandItems({
  modelName,
  m,
}: BuildSlashCommandItemsParams): SlashCommandItem[] {
  function quick(name: string, description: string): SlashCommandItem {
    return {
      id: 'quick:' + name,
      name,
      label: '/' + name,
      description,
      insertText: '/' + name,
    }
  }
  return [
    quick('clear', m.chat_slash_newDescription()),
    quick('new', m.chat_slash_newDescription()),
    quick('help', m.chat_slash_helpDescription()),
    quick('model', m.chat_slash_modelDescription({ model: modelName })),
  ]
}

export function filterSlashCommandItems(
  items: readonly SlashCommandItem[],
  query: string,
): SlashCommandItem[] {
  const normalized = query.trim().toLowerCase()
  if (!normalized) return [...items]

  const prefixMatches: SlashCommandItem[] = []
  const substringMatches: SlashCommandItem[] = []

  for (const item of items) {
    const nameLower = item.name.toLowerCase()
    const descLower = (item.description ?? '').toLowerCase()
    if (nameLower.startsWith(normalized) || (item.id === 'quick:model' && normalized === 'models')) {
      prefixMatches.push(item)
    } else if (nameLower.includes(normalized) || descLower.includes(normalized)) {
      substringMatches.push(item)
    }
  }

  return [...prefixMatches, ...substringMatches]
}

export interface SlashCommandPopoverProps {
  readonly open: boolean
  readonly items: readonly SlashCommandItem[]
  readonly activeIndex: number
  readonly onActiveIndexChange: (index: number) => void
  readonly onSelect: (item: SlashCommandItem) => void
}

export function SlashCommandPopover({
  open,
  items,
  activeIndex,
  onActiveIndexChange,
  onSelect,
}: SlashCommandPopoverProps) {
  const m = useMessages()
  if (!open) return null

  return (
    <div
      role="listbox"
      aria-label={m.chat_slash_quickActions()}
      onMouseDown={(event) => event.preventDefault()}
      className="absolute inset-x-0 bottom-full z-30 mb-2 overflow-hidden rounded-2xl border border-menu-border bg-raised shadow-[var(--menu-shadow)] max-md:static"
    >
      <ScrollArea className="max-h-[260px] max-md:max-h-none">
        <div className="p-1.5">
          {items.length === 0 ? (
            <div className="px-2.5 py-2 text-[12.5px] text-ink-3">{m.chat_slash_noResults()}</div>
          ) : (
            <div>
              <div className="px-2.5 py-1 text-[11px] font-medium tracking-wide text-ink-3 select-none">
                {m.chat_slash_quickActions()}
              </div>
              {items.map((item, index) => {
                const isActive = index === activeIndex
                return (
                  <button
                    {...touchFeedback}
                    key={item.id}
                    type="button"
                    role="option"
                    aria-selected={isActive}
                    onMouseEnter={() => onActiveIndexChange(index)}
                    onClick={() => onSelect(item)}
                    className={cn(
                      'flex w-full items-center gap-2.5 rounded-xl px-2.5 py-1.5 text-left outline-none transition-colors max-md:min-h-(--phone-hit-target)',
                      isActive ? 'bg-selected text-ink' : 'text-ink-2 hover:bg-hover-soft hover:text-ink',
                    )}
                  >
                    <Zap size={13.5} strokeWidth={1.75} className="shrink-0 text-ink-3" aria-hidden="true" />
                    <span className="shrink-0 font-mono text-[13px] font-medium text-ink">
                      {item.label}
                    </span>
                    {item.description && (
                      <span className="min-w-0 flex-1 truncate text-[12.5px] text-ink-3">
                        {item.description}
                      </span>
                    )}
                  </button>
                )
              })}
            </div>
          )}
        </div>
      </ScrollArea>
    </div>
  )
}
