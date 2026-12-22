import { Check } from 'lucide-react'
import { useId, useRef, useState, type KeyboardEvent, type ReactNode } from 'react'
import { BottomSheet } from './BottomSheet'
import { cn } from './cn'
import { menuLabelClass, menuRowClass, menuSeparatorClass } from './Menu'
import { Popover, PopoverContent, PopoverTrigger, type PopoverContentProps } from './Popover'
import { SearchInput } from './SearchInput'
import { ScrollArea } from './ScrollArea'
import { fieldSelectWidth, SelectButton, SelectClearButton, type SelectButtonProps } from './Select'
import { useUiLabels } from './ui-labels'
import { useIsMobileViewport } from './useIsMobileViewport'
import { touchFeedback } from './touch-feedback'

export interface SearchableSelectOption<T extends string = string> {
  readonly value: T
  readonly label: string
  readonly description?: string
  readonly icon?: ReactNode
  readonly trailing?: ReactNode
  readonly group?: string
  readonly groupLabel?: string
  readonly keywords?: readonly string[]
  readonly disabled?: boolean
}

export interface SearchableSelectGroup {
  readonly key: string
  readonly label: string
}

type FlatRow<T extends string> =
  | { readonly type: 'separator'; readonly key: string }
  | { readonly type: 'header'; readonly key: string; readonly group: SearchableSelectGroup }
  | {
      readonly type: 'item'
      readonly key: string
      readonly option: SearchableSelectOption<T>
      readonly posinset: number
    }

const SEPARATOR_ROW_HEIGHT = 11
const GROUP_ROW_HEIGHT = 28
const ITEM_ROW_HEIGHT = 34
const ITEM_DESC_ROW_HEIGHT = 50
const MOBILE_ITEM_ROW_HEIGHT = 48
const MOBILE_ITEM_DESC_ROW_HEIGHT = 60
const MOBILE_MAX_LIST_HEIGHT = 400
const VIRTUAL_OVERSCAN = 8
const AUTO_SEARCH_THRESHOLD = 10

export interface SearchableSelectProps<T extends string = string> {
  readonly options: readonly SearchableSelectOption<T>[]
  readonly value: T | '' | null | undefined
  readonly onValueChange: (value: T) => void
  readonly clearable?: boolean
  readonly onClear?: () => void
  readonly placeholder?: string
  readonly searchPlaceholder?: string
  readonly emptyText?: ReactNode
  readonly disabled?: boolean
  readonly invalid?: boolean
  readonly size?: SelectButtonProps['size']
  /** `'field'` renders an Input-matched control; `'quiet'` renders a transparent pill matching `Select`. */
  readonly variant?: SelectButtonProps['variant']
  /** `'auto'` shows the search field only when options reach 10+ items, matching Model Picker. */
  readonly searchable?: boolean | 'auto'
  readonly showGroupHeaders?: boolean
  readonly filterOption?: (option: SearchableSelectOption<T>, query: string) => boolean
  readonly renderOption?: (
    option: SearchableSelectOption<T>,
    state: { readonly selected: boolean; readonly highlighted: boolean },
  ) => ReactNode
  readonly renderValue?: (option: SearchableSelectOption<T> | undefined) => ReactNode
  readonly renderGroupLabel?: (group: SearchableSelectGroup) => ReactNode
  readonly side?: PopoverContentProps['side']
  readonly align?: PopoverContentProps['align']
  readonly popoverWidth?: string
  readonly popoverClassName?: string
  /** Max pixel height of the scrollable option list. Defaults to `280`. */
  readonly maxListHeight?: number
  /** Enables lightweight window virtualization once flattened rows exceed this count. Defaults to `60`. */
  readonly virtualizeThreshold?: number
  readonly id?: string
  readonly 'aria-label'?: string
  readonly className?: string
}

function buildFlatRows<T extends string>(
  options: readonly SearchableSelectOption<T>[],
  showGroupHeaders: boolean,
): FlatRow<T>[] {
  const groupMap = new Map<string, { group: SearchableSelectGroup; items: SearchableSelectOption<T>[] }>()
  for (const opt of options) {
    const groupKey = opt.group ?? '__ungrouped__'
    let bucket = groupMap.get(groupKey)
    if (!bucket) {
      bucket = {
        group: { key: groupKey, label: opt.groupLabel ?? opt.group ?? '' },
        items: [],
      }
      groupMap.set(groupKey, bucket)
    }
    bucket.items.push(opt)
  }

  const rows: FlatRow<T>[] = []
  let posinset = 0
  let groupIndex = 0
  for (const { group, items } of groupMap.values()) {
    if (groupIndex > 0) {
      rows.push({ type: 'separator', key: `sep:${group.key}` })
    }
    if (showGroupHeaders && group.label) {
      rows.push({ type: 'header', key: `header:${group.key}`, group })
    }
    for (const option of items) {
      posinset += 1
      rows.push({ type: 'item', key: option.value, option, posinset })
    }
    groupIndex += 1
  }
  return rows
}

export function selectOptionSearchText(option: SearchableSelectOption): string {
  return [
    option.label,
    option.value,
    option.description,
    option.groupLabel,
    option.group,
    ...(option.keywords ?? []),
  ]
    .filter((part): part is string => Boolean(part))
    .join(' ')
}

function defaultFilter<T extends string>(option: SearchableSelectOption<T>, rawQuery: string): boolean {
  const query = rawQuery.trim().toLowerCase()
  return !query || selectOptionSearchText(option).toLowerCase().includes(query)
}

function findNextSelectableIndex<T extends string>(
  rows: readonly FlatRow<T>[],
  from: number,
  step: 1 | -1,
): number {
  const len = rows.length
  if (len === 0) return -1
  let idx = from
  for (let count = 0; count < len; count += 1) {
    idx = (idx + step + len) % len
    const row = rows[idx]
    if (row && row.type === 'item' && !row.option.disabled) {
      return idx
    }
  }
  return -1
}

function findEdgeSelectableIndex<T extends string>(
  rows: readonly FlatRow<T>[],
  edge: 'first' | 'last',
): number {
  if (edge === 'first') {
    for (let i = 0; i < rows.length; i += 1) {
      const row = rows[i]
      if (row && row.type === 'item' && !row.option.disabled) return i
    }
    return -1
  }
  for (let i = rows.length - 1; i >= 0; i -= 1) {
    const row = rows[i]
    if (row && row.type === 'item' && !row.option.disabled) return i
  }
  return -1
}

export function SearchableSelect<T extends string = string>({
  options,
  value,
  onValueChange,
  clearable = false,
  onClear,
  placeholder,
  searchPlaceholder,
  emptyText,
  disabled = false,
  invalid = false,
  size = 'md',
  variant = 'field',
  searchable = 'auto',
  showGroupHeaders = true,
  filterOption,
  renderOption,
  renderValue,
  renderGroupLabel,
  side = 'bottom',
  align = variant === 'quiet' ? 'end' : 'start',
  popoverWidth,
  popoverClassName,
  maxListHeight = 280,
  virtualizeThreshold = 60,
  id,
  'aria-label': ariaLabel,
  className,
}: SearchableSelectProps<T>) {
  const labels = useUiLabels()
  const isMobile = useIsMobileViewport()
  const listboxId = useId()
  const searchInputRef = useRef<HTMLInputElement>(null)
  const listViewportRef = useRef<HTMLDivElement>(null)
  const listboxRef = useRef<HTMLDivElement>(null)

  const itemRowHeight = isMobile ? MOBILE_ITEM_ROW_HEIGHT : ITEM_ROW_HEIGHT
  const itemDescRowHeight = isMobile ? MOBILE_ITEM_DESC_ROW_HEIGHT : ITEM_DESC_ROW_HEIGHT
  const effectiveMaxListHeight = isMobile ? Math.max(maxListHeight, MOBILE_MAX_LIST_HEIGHT) : maxListHeight

  const [open, setOpen] = useState(false)
  const [query, setQuery] = useState('')
  const [highlightedIndex, setHighlightedIndex] = useState(-1)
  const [scrollTop, setScrollTop] = useState(0)

  const selectedOption =
    value !== undefined && value !== null && value !== ''
      ? options.find((opt) => opt.value === value)
      : undefined

  const showSearchInput =
    searchable === true || (searchable === 'auto' && options.length >= AUTO_SEARCH_THRESHOLD)
  const matcher = filterOption ?? defaultFilter
  const filteredOptions =
    showSearchInput && query.trim()
      ? options.filter((opt) => matcher(opt, query))
      : options

  const rows = buildFlatRows(filteredOptions, showGroupHeaders)

  const optionCount = filteredOptions.length
  const virtualized = rows.length > virtualizeThreshold

  // Precompute prefix offsets for virtualized lists
  const rowOffsets: number[] = []
  let totalHeight = 0
  if (virtualized) {
    for (const row of rows) {
      rowOffsets.push(totalHeight)
      if (row.type === 'separator') {
        totalHeight += SEPARATOR_ROW_HEIGHT
      } else if (row.type === 'header') {
        totalHeight += GROUP_ROW_HEIGHT
      } else {
        totalHeight += row.option.description ? itemDescRowHeight : itemRowHeight
      }
    }
  }

  // Only show active highlight when the user hovers or navigates by keyboard / search query
  const validHighlightedIndex =
    highlightedIndex >= 0 &&
    highlightedIndex < rows.length &&
    rows[highlightedIndex]?.type === 'item' &&
    !rows[highlightedIndex].option.disabled
      ? highlightedIndex
      : query.trim()
        ? findEdgeSelectableIndex(rows, 'first')
        : -1

  function scrollRowIntoView(index: number) {
    const viewport = listViewportRef.current
    if (!viewport || index < 0 || index >= rows.length) return
    if (virtualized) {
      const top = rowOffsets[index] ?? 0
      const row = rows[index]
      const height =
        row?.type === 'separator'
          ? SEPARATOR_ROW_HEIGHT
          : row?.type === 'header'
            ? GROUP_ROW_HEIGHT
            : row?.option.description
              ? itemDescRowHeight
              : itemRowHeight
      if (top < viewport.scrollTop) {
        viewport.scrollTop = top
        setScrollTop(top)
      } else if (top + height > viewport.scrollTop + viewport.clientHeight) {
        const nextTop = Math.max(0, top + height - viewport.clientHeight)
        viewport.scrollTop = nextTop
        setScrollTop(nextTop)
      }
    } else {
      const el = viewport.querySelector<HTMLElement>(`[data-row-index="${index}"]`)
      el?.scrollIntoView({ block: 'nearest' })
    }
  }

  function handleOpenChange(nextOpen: boolean) {
    setOpen(nextOpen)
    if (nextOpen) {
      setQuery('')
      setScrollTop(0)
      setHighlightedIndex(-1)
      if (listViewportRef.current) {
        listViewportRef.current.scrollTop = 0
      }
    }
  }

  function handleQueryChange(nextQuery: string) {
    setQuery(nextQuery)
    setScrollTop(0)
    setHighlightedIndex(-1)
    if (listViewportRef.current) {
      listViewportRef.current.scrollTop = 0
    }
  }

  function selectOption(option: SearchableSelectOption<T>) {
    if (option.disabled) return
    if (option.value !== value) onValueChange(option.value)
    setOpen(false)
  }

  function handleSearchKeyDown(event: KeyboardEvent<HTMLElement>) {
    if (event.nativeEvent.isComposing || event.keyCode === 229) return
    if (event.key === 'ArrowDown') {
      event.preventDefault()
      const next =
        validHighlightedIndex < 0
          ? findEdgeSelectableIndex(rows, 'first')
          : findNextSelectableIndex(rows, validHighlightedIndex, 1)
      if (next >= 0) {
        setHighlightedIndex(next)
        scrollRowIntoView(next)
      }
    } else if (event.key === 'ArrowUp') {
      event.preventDefault()
      const prev =
        validHighlightedIndex < 0
          ? findEdgeSelectableIndex(rows, 'last')
          : findNextSelectableIndex(rows, validHighlightedIndex, -1)
      if (prev >= 0) {
        setHighlightedIndex(prev)
        scrollRowIntoView(prev)
      }
    } else if (event.key === 'Home') {
      event.preventDefault()
      const first = findEdgeSelectableIndex(rows, 'first')
      if (first >= 0) {
        setHighlightedIndex(first)
        scrollRowIntoView(first)
      }
    } else if (event.key === 'End') {
      event.preventDefault()
      const last = findEdgeSelectableIndex(rows, 'last')
      if (last >= 0) {
        setHighlightedIndex(last)
        scrollRowIntoView(last)
      }
    } else if (event.key === 'Enter' || (!showSearchInput && event.key === ' ')) {
      const current = rows[validHighlightedIndex]
      if (current && current.type === 'item' && !current.option.disabled) {
        event.preventDefault()
        selectOption(current.option)
      }
    } else if (event.key === 'Escape') {
      event.preventDefault()
      setOpen(false)
    }
  }

  // Determine visible slice for virtual mode
  let startIdx = 0
  let endIdx = rows.length
  if (virtualized && rows.length > 0) {
    let low = 0
    let high = rows.length - 1
    while (low < high) {
      const mid = (low + high) >> 1
      if ((rowOffsets[mid] ?? 0) < scrollTop) {
        low = mid + 1
      } else {
        high = mid
      }
    }
    startIdx = Math.max(0, low - VIRTUAL_OVERSCAN)
    const bottomEdge = scrollTop + effectiveMaxListHeight
    let end = low
    while (end < rows.length && (rowOffsets[end] ?? 0) < bottomEdge) {
      end += 1
    }
    endIdx = Math.min(rows.length, end + VIRTUAL_OVERSCAN)
  }

  const visibleRows = virtualized ? rows.slice(startIdx, endIdx) : rows
  const hasSelection = Boolean(selectedOption) || Boolean(value)
  const canClear = Boolean(clearable && hasSelection && !disabled && onClear)

  function renderFlatRow(row: FlatRow<T>, index: number) {
    if (row.type === 'separator') {
      return (
        <div
          key={row.key}
          role="separator"
          data-row-index={index}
          className={virtualized ? 'flex items-center px-2' : menuSeparatorClass}
          style={
            virtualized
              ? {
                  position: 'absolute',
                  top: 0,
                  left: 0,
                  right: 0,
                  height: SEPARATOR_ROW_HEIGHT,
                  transform: `translateY(${rowOffsets[index]}px)`,
                }
              : undefined
          }
        >
          {virtualized && <div className="h-px w-full bg-line" />}
        </div>
      )
    }

    if (row.type === 'header') {
      return (
        <div
          key={row.key}
          data-row-index={index}
          className={cn(menuLabelClass, 'truncate')}
          style={
            virtualized
              ? {
                  position: 'absolute',
                  top: 0,
                  left: 0,
                  right: 0,
                  height: GROUP_ROW_HEIGHT,
                  transform: `translateY(${rowOffsets[index]}px)`,
                }
              : undefined
          }
        >
          {renderGroupLabel ? renderGroupLabel(row.group) : row.group.label}
        </div>
      )
    }

    const { option, posinset: pos } = row
    const isSelected = option.value === value
    const isHighlighted = index === validHighlightedIndex

    return (
      <button
        {...touchFeedback}
        key={row.key}
        id={`${listboxId}-opt-${index}`}
        data-row-index={index}
        type="button"
        role="option"
        tabIndex={-1}
        aria-selected={isSelected}
        aria-disabled={option.disabled || undefined}
        aria-setsize={optionCount}
        aria-posinset={pos}
        disabled={option.disabled}
        data-highlighted={isHighlighted ? '' : undefined}
        onPointerMove={() => {
          if (!option.disabled && highlightedIndex !== index) {
            setHighlightedIndex(index)
          }
        }}
        onClick={() => selectOption(option)}
        style={
          virtualized
            ? {
                position: 'absolute',
                top: 0,
                left: 0,
                right: 0,
                height: option.description ? itemDescRowHeight : itemRowHeight,
                transform: `translateY(${rowOffsets[index]}px)`,
              }
            : undefined
        }
        className={cn(
          menuRowClass,
          isMobile && 'min-h-[48px] rounded-[12px] px-3 text-[15px]',
          option.description && (isMobile ? 'h-auto min-h-[60px] py-2' : 'h-auto min-h-[46px] py-1.5'),
          'data-[highlighted]:bg-hover-soft disabled:pointer-events-none disabled:opacity-45',
        )}
      >
        {renderOption ? (
          renderOption(option, { selected: isSelected, highlighted: isHighlighted })
        ) : (
          <>
            {option.icon && <span className="flex shrink-0 items-center text-ink-2">{option.icon}</span>}
            <span className="min-w-0 flex-1">
              <span className="block truncate">{option.label}</span>
              {option.description && (
                <span className="block truncate text-[12px] leading-snug text-ink-3">
                  {option.description}
                </span>
              )}
            </span>
            {option.trailing && (
              <span className="flex shrink-0 items-center text-[12px] text-ink-3 tabular-nums">
                {option.trailing}
              </span>
            )}
            {isSelected && (
              <Check size={14} strokeWidth={1.75} className="shrink-0 text-ink-2" aria-hidden="true" />
            )}
          </>
        )}
      </button>
    )
  }

  const triggerValue = renderValue ? renderValue(selectedOption) : selectedOption ? (
    <span className="flex min-w-0 items-center gap-2">
      {selectedOption.icon && <span className="flex shrink-0 items-center">{selectedOption.icon}</span>}
      <span className="truncate">{selectedOption.label}</span>
    </span>
  ) : value

  const trigger = (
    <SelectButton
      {...(id && { id })}
      disabled={disabled}
      aria-label={ariaLabel ?? placeholder}
      variant={variant}
      size={size}
      invalid={invalid}
      clearable={canClear}
      placeholder={placeholder}
      sheet={isMobile ? { open, onOpen: () => handleOpenChange(true) } : undefined}
    >
      {triggerValue}
    </SelectButton>
  )
  const list = (
    <ScrollArea
      overscroll="y"
      viewportRef={listViewportRef}
      onScroll={virtualized ? (event) => setScrollTop(event.currentTarget.scrollTop) : undefined}
      className={isMobile ? 'min-h-0 flex-1' : undefined}
      viewportStyle={{ maxHeight: effectiveMaxListHeight }}
    >
      <div
        id={listboxId}
        role="listbox"
        ref={listboxRef}
        tabIndex={showSearchInput ? -1 : 0}
        aria-label={ariaLabel ?? placeholder}
        aria-activedescendant={!showSearchInput && validHighlightedIndex >= 0
          ? `${listboxId}-opt-${validHighlightedIndex}`
          : undefined}
        onKeyDown={showSearchInput ? undefined : handleSearchKeyDown}
        onPointerLeave={() => setHighlightedIndex(-1)}
        className="outline-none"
      >
        {rows.length === 0 ? (
          <div
            className="px-3 py-6 text-center text-[13px] text-ink-3 max-md:py-8 max-md:text-[14px]"
            onClickCapture={(event) => {
              if (event.target instanceof Element && event.target.closest('a,button')) {
                queueMicrotask(() => handleOpenChange(false))
              }
            }}
          >
            {emptyText ?? labels.emptySearch}
          </div>
        ) : virtualized ? (
          <div style={{ height: totalHeight, position: 'relative', width: '100%' }}>
            {visibleRows.map((row, offset) => renderFlatRow(row, startIdx + offset))}
          </div>
        ) : (
          visibleRows.map((row, idx) => renderFlatRow(row, idx))
        )}
      </div>
    </ScrollArea>
  )

  const wrapperClass = cn('relative inline-flex min-w-0 max-w-full items-center', variant === 'field' && 'w-full', className)
  const clearButton = canClear && onClear && <SelectClearButton label={labels.clear} onClear={onClear} />

  const search = showSearchInput && (
    <SearchInput
      ref={searchInputRef}
      variant={isMobile ? 'field' : 'menu'}
      className={isMobile ? 'mb-2' : undefined}
      role="combobox"
      aria-autocomplete="list"
      aria-expanded={open}
      aria-controls={listboxId}
      aria-activedescendant={
        validHighlightedIndex >= 0 ? `${listboxId}-opt-${validHighlightedIndex}` : undefined
      }
      value={query}
      onValueChange={handleQueryChange}
      onKeyDown={handleSearchKeyDown}
      placeholder={searchPlaceholder ?? labels.searchPlaceholder}
    />
  )

  if (isMobile) {
    return (
      <div className={wrapperClass}>
        {trigger}
        {clearButton}

        <BottomSheet
          open={open && !disabled}
          onOpenChange={handleOpenChange}
          title={ariaLabel ?? placeholder}
          initialFocus={showSearchInput ? false : listboxRef}
          contentClassName="overflow-hidden px-3 pb-3"
        >
          {search}
          {list}
        </BottomSheet>
      </div>
    )
  }

  return (
    <div className={wrapperClass}>
      <Popover open={open} onOpenChange={handleOpenChange}>
        <PopoverTrigger id={id} disabled={disabled} render={trigger} />

        <PopoverContent
          side={side}
          align={align}
          initialFocus={showSearchInput ? searchInputRef : listboxRef}
          width={popoverWidth ?? fieldSelectWidth}
          className={cn('max-w-[calc(100vw-24px)]', popoverClassName)}
        >
          {search}
          {showSearchInput && <div role="separator" className={menuSeparatorClass} />}
          {list}
        </PopoverContent>
      </Popover>

      {clearButton}
    </div>
  )
}
