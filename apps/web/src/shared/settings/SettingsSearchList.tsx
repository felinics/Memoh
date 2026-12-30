import { SearchInput, ScrollArea, cn, touchFeedback, useIsMobileViewport } from '@memohai/ui'
import { useId, useRef, useState, type ReactNode } from 'react'
import { useMessages } from '@/infra/i18n'

interface SearchItem {
  readonly section: { readonly id: string; readonly label: string }
  readonly label: string
  readonly target?: string
  readonly subpath?: readonly string[]
}

interface SettingsSearchListProps<T extends SearchItem> {
  readonly query: string
  readonly onQueryChange: (query: string) => void
  readonly results: readonly T[]
  readonly onSelect: (item: T) => void
  readonly mobile?: boolean
  readonly header?: ReactNode
  readonly children: ReactNode
}

export function SettingsSearchList<T extends SearchItem>({
  query, onQueryChange, results, onSelect, mobile: mobileProp, header, children,
}: SettingsSearchListProps<T>) {
  const m = useMessages()
  const viewportMobile = useIsMobileViewport()
  const mobile = mobileProp ?? viewportMobile
  const listId = useId()
  const input = useRef<HTMLInputElement>(null)
  const [cursor, setCursor] = useState(0)
  const searching = Boolean(query.trim())
  const index = Math.min(cursor, results.length - 1)
  const optionId = (i: number) => listId + '-' + i

  function changeQuery(value: string) {
    setCursor(0)
    onQueryChange(value)
  }

  function select(result: T) {
    // On mobile, Back returns to the same results in the retained index.
    if (!mobile) changeQuery('')
    input.current?.blur()
    onSelect(result)
  }

  const control = (
    <SearchInput
      ref={input}
      shape="auto"
      className="md:gap-[11px] md:rounded-item md:px-[11px] md:text-[14px]"
      role="combobox"
      aria-autocomplete="list"
      aria-expanded={searching}
      aria-controls={searching ? listId : undefined}
      aria-activedescendant={index >= 0 ? optionId(index) : undefined}
      value={query}
      onValueChange={changeQuery}
      aria-label={m.settings_searchPlaceholder()}
      placeholder={m.settings_searchPlaceholder()}
      onKeyDown={(event) => {
        if (event.nativeEvent.isComposing || !query) return
        if (event.key === 'Escape') {
          event.preventDefault()
          event.stopPropagation()
          changeQuery('')
        } else if (event.key === 'Enter' && results[index]) {
          event.preventDefault()
          select(results[index])
        } else if ((event.key === 'ArrowDown' || event.key === 'ArrowUp') && results.length) {
          event.preventDefault()
          const next = (index + (event.key === 'ArrowDown' ? 1 : -1) + results.length) % results.length
          setCursor(next)
          document.getElementById(optionId(next))?.scrollIntoView({ block: 'nearest' })
        }
      }}
    />
  )

  const content = searching ? (
    <>
      <div id={listId} role="listbox" aria-label={m.settings_searchPlaceholder()} className="flex flex-col gap-0.5">
        {results.map((result, i) => (
          <button
            {...touchFeedback}
            key={result.target ?? [result.section.id, ...(result.subpath ?? [])].join('/')}
            id={optionId(i)}
            type="button"
            role="option"
            tabIndex={-1}
            aria-selected={index === i}
            onClick={() => select(result)}
            onPointerMove={(event) => { if (event.pointerType === 'mouse') setCursor(i) }}
            className={cn(
              'flex min-h-9 w-full flex-col justify-center rounded-item px-2.5 py-1.5 text-left text-[14px] text-ink pointer-fine:active:bg-press-layer max-md:min-h-11 max-md:text-[15px]',
              index === i && 'bg-rail-selected',
            )}
          >
            <span className="w-full break-words">{result.label}</span>
            {result.label !== result.section.label && (
              <span className="text-xs text-ink-2">{result.section.label}</span>
            )}
          </button>
        ))}
      </div>
      {!results.length && <p role="status" className="px-2.5 py-3 text-[13px] text-ink-2">{m.settings_searchEmpty()}</p>}
    </>
  ) : children

  if (mobile) return <>{header}{control}{content}</>
  return (
    <div className="flex h-full min-h-0 flex-col gap-2.5 pt-[var(--nav-inset)] [--nav-inset:calc(var(--radius-modal)-var(--radius-item)-1px)]">
      {header && <div className="shrink-0 px-[var(--nav-inset)]">{header}</div>}
      <div className="shrink-0 px-[var(--nav-inset)]">{control}</div>
      <ScrollArea
        key={searching ? 'results' : 'sections'}
        className="min-h-0 flex-1"
        viewportClassName="px-[var(--nav-inset)] pb-[var(--nav-inset)]"
        contentClassName="flex flex-col"
      >
        {content}
      </ScrollArea>
    </div>
  )
}
