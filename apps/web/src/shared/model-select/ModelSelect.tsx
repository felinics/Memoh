import { Fragment, useEffect, useRef, useState, useSyncExternalStore } from 'react'
import { useVirtualizer } from '@tanstack/react-virtual'
import {
  BottomSheet,
  GroupedCard,
  Menu,
  MenuContent,
  MenuGroup,
  MenuGroupLabel,
  MenuItem,
  MenuLabel,
  MenuSeparator,
  MenuSubmenu,
  MenuSubmenuContent,
  MenuSubmenuTrigger,
  MenuTrigger,
  ScrollArea,
  SearchInput,
  SegmentedControl,
  SegmentedItem,
  SelectButton,
  Tooltip,
  cn,
  touchFeedback,
  useIsMobileViewport,
  type SelectButtonProps,
} from '@memohai/ui'
import { ArrowUpRight, Check } from 'lucide-react'
import { useModelsQuery, useProvidersQuery } from '@/data'
import { useMessages, type Messages } from '@/infra/i18n'
import {
  modelOptionEntries,
  type CustomReasoningOption,
  type ModelOptionEntry,
  type ModelSelectItem,
  type ModelSelectProvider,
  type ModelType,
} from './ModelOptions'
import { computeModelMenuWidth } from './model-menu-width'
import {
  REASONING_EFFORT_DISABLE,
  displayedEffort,
  formatReasoningEffortLabel,
  matchesModelSearch,
  selectableEfforts,
} from './reasoning-effort'

const UUID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i
const SEARCH_THRESHOLD = 20
const MOBILE_SEARCH_THRESHOLD = 6
const MOBILE_SEGMENTED_MAX_EFFORTS = 4
const NO_HOVER_MEDIA_QUERY = '(hover: none)'

function subscribeNoHover(onStoreChange: () => void): () => void {
  if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') {
    return () => {}
  }
  const mediaQueryList = window.matchMedia(NO_HOVER_MEDIA_QUERY)
  mediaQueryList.addEventListener('change', onStoreChange)
  return () => {
    mediaQueryList.removeEventListener('change', onStoreChange)
  }
}

function getNoHoverSnapshot(): boolean {
  if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') {
    return false
  }
  return window.matchMedia(NO_HOVER_MEDIA_QUERY).matches
}

function getNoHoverServerSnapshot(): boolean {
  return false
}

function useHasNoHover(): boolean {
  return useSyncExternalStore(
    subscribeNoHover,
    getNoHoverSnapshot,
    getNoHoverServerSnapshot,
  )
}

interface ResolvedEffortChoice {
  readonly value: string
  readonly label: string
  readonly description?: string
}

interface ModelProviderGroup {
  readonly key: string
  readonly label: string
  readonly options: ModelOptionEntry[]
}

type FlatMenuRow =
  | { readonly type: 'separator'; readonly key: string }
  | { readonly type: 'header'; readonly key: string; readonly label: string }
  | { readonly type: 'item'; readonly key: string; readonly option: ModelOptionEntry }

function normalizeCustomReasoningOptions(
  options: readonly CustomReasoningOption[] | undefined,
): ResolvedEffortChoice[] {
  if (!options) return []
  return options.flatMap((opt) => {
    const trimmed = opt.value.trim()
    if (!trimmed) return []
    return [
      {
        value: trimmed,
        label: opt.label.trim() || trimmed,
        description: opt.description?.trim() || undefined,
      },
    ]
  })
}

function buildPinnedGroups(
  allOptions: readonly ModelOptionEntry[],
  filteredOptions: readonly ModelOptionEntry[],
  pinnedValue: string,
): ModelProviderGroup[] {
  const groups = new Map<string, ModelProviderGroup>()
  for (const opt of filteredOptions) {
    const existing = groups.get(opt.groupKey)
    if (existing) {
      existing.options.push(opt)
    } else {
      groups.set(opt.groupKey, {
        key: opt.groupKey,
        label: opt.groupLabel,
        options: [opt],
      })
    }
  }

  const list = Array.from(groups.values())
  const pinned = pinnedValue
    ? allOptions.find((item) => item.value === pinnedValue)
    : undefined
  if (!pinned) return list

  list.sort((a, b) => Number(b.key === pinned.groupKey) - Number(a.key === pinned.groupKey))
  const activeGroup = list.find((group) => group.key === pinned.groupKey)
  if (activeGroup) {
    activeGroup.options.sort(
      (a, b) => Number(b.value === pinned.value) - Number(a.value === pinned.value),
    )
  }
  return list
}

function flattenGroups(
  groups: readonly ModelProviderGroup[],
  showGroupLabels: boolean,
): FlatMenuRow[] {
  const rows: FlatMenuRow[] = []
  groups.forEach((group, groupIndex) => {
    if (showGroupLabels && groupIndex > 0) {
      rows.push({ type: 'separator', key: `sep:${group.key || groupIndex}` })
    }
    if (showGroupLabels && group.label) {
      rows.push({ type: 'header', key: `hdr:${group.key || groupIndex}`, label: group.label })
    }
    for (const option of group.options) {
      rows.push({ type: 'item', key: `item:${option.value}`, option })
    }
  })
  return rows
}

function resolveOptionEfforts(
  option: ModelOptionEntry,
  showReasoning: boolean,
  customOptions: readonly ResolvedEffortChoice[],
  anyNativeReasoning: boolean,
  activeValue: string,
  m: Messages,
): readonly ResolvedEffortChoice[] {
  if (!showReasoning) return []
  const nativeEfforts = selectableEfforts(option.reasoning)
  if (nativeEfforts.length > 0) {
    return nativeEfforts.map((effort) => ({
      value: effort,
      label: formatReasoningEffortLabel(effort, m),
    }))
  }
  if (
    customOptions.length > 0
    && !option.value.startsWith('agent:')
    && (!anyNativeReasoning || option.value === activeValue)
  ) {
    return customOptions
  }
  return []
}

function resolveRowEffortValue(
  option: ModelOptionEntry,
  effortChoices: readonly ResolvedEffortChoice[],
  customOptions: readonly ResolvedEffortChoice[],
  reasoningEffort: string,
): string {
  if (effortChoices.length === 0) return ''
  if (selectableEfforts(option.reasoning).length > 0) {
    return displayedEffort(reasoningEffort, option.reasoning)
  }
  if (customOptions.length > 0) {
    return reasoningEffort
  }
  return ''
}

function formatEffortChoiceLabel(
  effortValue: string,
  choices: readonly ResolvedEffortChoice[],
  m: Messages,
): string {
  if (!effortValue) return ''
  const matched = choices.find((opt) => opt.value === effortValue)
  if (matched) return matched.label
  return formatReasoningEffortLabel(effortValue, m)
}

function VirtualizedModelList({
  rows,
  searchTerm,
  renderRow,
}: {
  readonly rows: readonly FlatMenuRow[]
  readonly searchTerm: string
  readonly renderRow: (row: FlatMenuRow) => React.ReactNode
}) {
  const [scrollElement, setScrollElement] = useState<HTMLDivElement | null>(null)

  // eslint-disable-next-line react-hooks/incompatible-library -- TanStack Virtual reads mutable scroll measurements outside React.
  const virtualizer = useVirtualizer({
    count: rows.length,
    getScrollElement: () => scrollElement,
    estimateSize: (index) => {
      const row = rows[index]
      if (!row) return 34
      if (row.type === 'separator') return 9
      if (row.type === 'header') return 28
      return 34
    },
    overscan: 6,
  })

  useEffect(() => {
    virtualizer.scrollToOffset(0)
  }, [searchTerm, virtualizer])

  const virtualItems = virtualizer.getVirtualItems()

  return (
    <ScrollArea
      viewportRef={setScrollElement}
      className="max-h-[320px]"
    >
      <div
        className="relative w-full"
        style={{ height: `${virtualizer.getTotalSize()}px` }}
      >
        {virtualItems.map((virtualRow) => {
          const row = rows[virtualRow.index]
          if (!row) return null
          return (
            <div
              key={row.key}
              data-index={virtualRow.index}
              className="absolute top-0 left-0 w-full"
              style={{ transform: `translateY(${virtualRow.start}px)` }}
            >
              {renderRow(row)}
            </div>
          )
        })}
      </div>
    </ScrollArea>
  )
}

export interface ModelSelectProps {
  readonly value: string
  readonly onValueChange: (value: string) => void
  /** Model type filter. Omit when passing a pre-filtered custom `models` list. */
  readonly modelType?: ModelType
  /** Optional custom model catalog; auto-fetches enabled models via `useModelsQuery` when omitted. */
  readonly models?: readonly ModelSelectItem[]
  /** Optional custom provider list; auto-fetches via `useProvidersQuery` when omitted. */
  readonly providers?: readonly ModelSelectProvider[]
  /** When auto-fetching `models`, restrict to enabled models only. Defaults to `true`. */
  readonly onlyEnabled?: boolean
  readonly teamId?: string
  readonly placeholder?: string
  readonly noneLabel?: string
  readonly onManageModels?: () => void
  readonly showReasoning?: boolean
  readonly reasoningEffort?: string
  readonly onReasoningEffortChange?: (effort: string) => void
  readonly onModelAndEffortChange?: (value: string, effort: string) => void
  readonly reasoningOptions?: readonly CustomReasoningOption[]
  readonly popoverAlign?: 'start' | 'center' | 'end'
  readonly popoverWidth?: string
  readonly size?: SelectButtonProps['size']
  readonly variant?: SelectButtonProps['variant']
  readonly invalid?: boolean
  readonly disabled?: boolean
  readonly id?: string
  readonly 'aria-label'?: string
  readonly className?: string
}

export function ModelSelect({
  value,
  onValueChange,
  modelType,
  models: providedModels,
  providers: providedProviders,
  onlyEnabled = true,
  teamId,
  placeholder,
  noneLabel,
  onManageModels,
  showReasoning = false,
  reasoningEffort = '',
  onReasoningEffortChange,
  onModelAndEffortChange,
  reasoningOptions,
  popoverAlign,
  popoverWidth,
  size = 'md',
  variant = 'field',
  invalid = false,
  disabled = false,
  id,
  'aria-label': ariaLabel,
  className,
}: ModelSelectProps) {
  const m = useMessages()
  const isMobile = useIsMobileViewport()
  const hasNoHover = useHasNoHover()
  const [open, setOpen] = useState(false)
  const [searchTerm, setSearchTerm] = useState('')
  const [pinnedValue, setPinnedValue] = useState('')
  const [tooltipsEnabled, setTooltipsEnabled] = useState(false)
  const lastPointerTypeRef = useRef('')

  const modelsQuery = useModelsQuery({
    enabled: providedModels === undefined,
    teamId,
  })
  const providersQuery = useProvidersQuery({
    enabled: providedProviders === undefined,
    teamId,
  })

  const resolvedModels: readonly ModelSelectItem[] =
    providedModels
    ?? (modelsQuery.data ?? []).filter((item) => (!onlyEnabled || item.enable !== false))
  const resolvedProviders: readonly ModelSelectProvider[] =
    providedProviders ?? (providersQuery.data ?? [])

  const allOptions = modelOptionEntries(resolvedModels, resolvedProviders, modelType)
  const customEffortChoices = normalizeCustomReasoningOptions(reasoningOptions)
  const anyNativeReasoning = allOptions.some((opt) => selectableEfforts(opt.reasoning).length > 0)

  const matchedOption = value
    ? allOptions.find((item) => item.value === value)
    : undefined

  const isUnavailableSelection = Boolean(
    value && !matchedOption && (resolvedModels.length > 0 || UUID_RE.test(value)),
  )

  const modelLabel = matchedOption
    ? matchedOption.label
    : isUnavailableSelection
      ? m.common_unavailableOption()
      : value || noneLabel || ''

  const noneOption: ModelOptionEntry | undefined = noneLabel
    ? {
        value: '',
        label: noneLabel,
        modelId: '',
        groupKey: '',
        groupLabel: '',
        keywords: [noneLabel],
        providerId: '',
      }
    : undefined

  const activeEntry = matchedOption ?? (value === '' ? noneOption : undefined)
  const activeEffortChoices = activeEntry
    ? resolveOptionEfforts(
        activeEntry,
        showReasoning,
        customEffortChoices,
        anyNativeReasoning,
        value,
        m,
      )
    : []
  const activeEffortValue = activeEntry
    ? resolveRowEffortValue(activeEntry, activeEffortChoices, customEffortChoices, reasoningEffort)
    : ''
  const triggerEffortLabel =
    !isUnavailableSelection
    && showReasoning
    && modelLabel
    && activeEffortValue
    && activeEffortValue !== REASONING_EFFORT_DISABLE
      ? formatEffortChoiceLabel(activeEffortValue, activeEffortChoices, m)
      : ''

  const manageOnly = Boolean(onManageModels) && !noneLabel && allOptions.length === 0

  // Decide search visibility on the unfiltered catalog so typing never hides the search box.
  const showSearch = allOptions.length >= (isMobile ? MOBILE_SEARCH_THRESHOLD + 1 : SEARCH_THRESHOLD)
  const effectiveSearch = showSearch ? searchTerm.trim() : ''

  const filteredOptions = effectiveSearch
    ? allOptions.filter((opt) =>
        matchesModelSearch(effectiveSearch, [
          opt.label,
          opt.modelId,
          opt.description,
          opt.groupLabel,
          ...opt.keywords,
        ]),
      )
    : allOptions

  const providerCount = new Set(allOptions.map((item) => item.groupKey)).size
  const showGroupLabels = providerCount > 1

  const modelGroups = buildPinnedGroups(allOptions, filteredOptions, pinnedValue)
  const flatRows = flattenGroups(modelGroups, showGroupLabels)

  const desktopMenuWidthPx = isMobile || popoverWidth
    ? 0
    : computeModelMenuWidth({
        items: [
          ...(noneOption
            ? [
                {
                  displayName: noneOption.label,
                  effortLabel:
                    value === '' && triggerEffortLabel ? triggerEffortLabel : undefined,
                },
              ]
            : []),
          ...allOptions.map((opt) => {
            const choices = resolveOptionEfforts(
              opt,
              showReasoning,
              customEffortChoices,
              anyNativeReasoning,
              value,
              m,
            )
            const rowEffort = resolveRowEffortValue(opt, choices, customEffortChoices, reasoningEffort)
            return {
              displayName: opt.label,
              effortLabel: rowEffort ? formatEffortChoiceLabel(rowEffort, choices, m) : undefined,
            }
          }),
          ...(onManageModels
            ? [
                {
                  displayName: manageOnly
                    ? `${m.bots_settings_noModel()}  ${m.common_manage()}`
                    : m.bots_settings_manageWorkspaceModels(),
                },
              ]
            : []),
        ],
        groupLabels: showGroupLabels
          ? Array.from(new Set(allOptions.map((item) => item.groupLabel).filter(Boolean)))
          : [],
      })

  function handleOpenChange(nextOpen: boolean) {
    setOpen(nextOpen)
    setTooltipsEnabled(false)
    if (nextOpen) {
      setPinnedValue(value)
      setSearchTerm('')
    } else {
      lastPointerTypeRef.current = ''
      setSearchTerm('')
    }
  }

  function handleMenuPointerMove(event: React.PointerEvent) {
    if (!hasNoHover && event.pointerType === 'mouse' && !tooltipsEnabled) {
      setTooltipsEnabled(true)
    }
  }

  function handleMenuKeyDown(event: React.KeyboardEvent) {
    if (
      tooltipsEnabled
      && (
        event.key === 'ArrowDown'
        || event.key === 'ArrowUp'
        || event.key === 'ArrowLeft'
        || event.key === 'ArrowRight'
        || event.key === 'Home'
        || event.key === 'End'
        || event.key === 'Tab'
      )
    ) {
      setTooltipsEnabled(false)
    }
  }

  function commitModel(nextValue: string) {
    if (nextValue !== value) {
      onValueChange(nextValue)
    }
  }

  function commitModelAndEffort(nextValue: string, effort: string) {
    if (nextValue !== value && onModelAndEffortChange) {
      onModelAndEffortChange(nextValue, effort)
      return
    }
    if (nextValue !== value) {
      onValueChange(nextValue)
    }
    onReasoningEffortChange?.(effort)
  }

  function wrapTooltip(description: string | undefined, key: string, element: React.ReactElement) {
    if (!description) return element
    return (
      <Tooltip
        key={key}
        label={description}
        side="right"
        sideOffset={12}
        disabled={hasNoHover || !tooltipsEnabled}
        className="max-w-80 whitespace-pre-wrap text-left leading-relaxed"
        render={element}
      />
    )
  }

  function renderOptionRow(option: ModelOptionEntry) {
    const isActive = value === option.value
    const effortChoices = resolveOptionEfforts(
      option,
      showReasoning,
      customEffortChoices,
      anyNativeReasoning,
      value,
      m,
    )

    if (effortChoices.length === 0) {
      return wrapTooltip(
        option.description,
        option.value || '__none__',
        <MenuItem
          key={option.value || '__none__'}
          checked={isActive}
          onClick={() => commitModel(option.value)}
        >
          {option.label}
        </MenuItem>,
      )
    }

    const rowEffort = resolveRowEffortValue(option, effortChoices, customEffortChoices, reasoningEffort)
    const rowEffortLabel = formatEffortChoiceLabel(rowEffort, effortChoices, m)

    const triggerEl = (
      <MenuSubmenuTrigger
        checked={isActive}
        openOnHover={!hasNoHover}
        onPointerDown={(event) => {
          lastPointerTypeRef.current = event.pointerType
        }}
        onKeyDown={() => {
          lastPointerTypeRef.current = ''
        }}
        onClick={() => {
          if (hasNoHover || lastPointerTypeRef.current === 'touch') return
          commitModel(option.value)
          handleOpenChange(false)
        }}
      >
        <span className="inline-flex max-w-full min-w-0 items-baseline gap-1.5">
          <span className="truncate">{option.label}</span>
          {rowEffortLabel && (
            <span className="shrink-0 text-ink-3">{rowEffortLabel}</span>
          )}
        </span>
      </MenuSubmenuTrigger>
    )

    return (
      <MenuSubmenu key={option.value || '__none__'}>
        {option.description ? (
          <Tooltip
            label={option.description}
            side="left"
            sideOffset={12}
            disabled={hasNoHover || !tooltipsEnabled}
            className="max-w-80 whitespace-pre-wrap text-left leading-relaxed"
            render={triggerEl}
          />
        ) : (
          triggerEl
        )}
        <MenuSubmenuContent
          width="w-[152px]"
          onPointerMove={handleMenuPointerMove}
          onKeyDown={handleMenuKeyDown}
        >
          <MenuLabel>{m.v15_chat_thinkingEffort()}</MenuLabel>
          {effortChoices.map((choice) =>
            wrapTooltip(
              choice.description,
              choice.value,
              <MenuItem
                key={choice.value}
                checked={rowEffort === choice.value}
                onClick={() => commitModelAndEffort(option.value, choice.value)}
              >
                {choice.label}
              </MenuItem>,
            ),
          )}
        </MenuSubmenuContent>
      </MenuSubmenu>
    )
  }

  function renderFlatRow(row: FlatMenuRow) {
    if (row.type === 'separator') return <MenuSeparator />
    if (row.type === 'header') {
      return <MenuLabel className="truncate">{row.label}</MenuLabel>
    }
    return renderOptionRow(row.option)
  }

  const triggerTitle = triggerEffortLabel
    ? `${modelLabel} ${triggerEffortLabel}`
    : modelLabel || placeholder

  const label = ariaLabel ?? placeholder ?? m.chat_modelOverride()
  const trigger = (
    <SelectButton
      {...(id && { id })}
      disabled={disabled}
      aria-label={label}
      variant={variant}
      size={size}
      invalid={invalid}
      placeholder={placeholder}
      className={className}
      title={triggerTitle}
      sheet={isMobile ? { open, onOpen: () => handleOpenChange(true) } : undefined}
    >
      {!modelLabel ? null : isUnavailableSelection ? (
        <span className="text-ink-3">{modelLabel}</span>
      ) : (
        <span className="inline-flex max-w-full min-w-0 items-baseline gap-1.5">
          <span className="truncate">{modelLabel}</span>
          {triggerEffortLabel && (
            <span className="shrink-0 text-ink-3">{triggerEffortLabel}</span>
          )}
        </span>
      )}
    </SelectButton>
  )

  const search = showSearch && (
    <SearchInput
      variant={isMobile ? 'field' : 'menu'}
      className={isMobile ? 'mb-2 w-full shrink-0' : undefined}
      placeholder={m.bots_settings_searchModel()}
      value={searchTerm}
      onValueChange={setSearchTerm}
      onKeyDown={(event) => {
        if (isMobile) return
        if (event.key === 'Escape' || event.key === 'Tab' || event.key === 'ArrowDown' || event.key === 'ArrowUp') return
        event.stopPropagation()
        if (event.nativeEvent.isComposing) return
        if (event.key === 'Enter' && effectiveSearch) {
          const firstOption = modelGroups[0]?.options[0]
          if (firstOption) {
            event.preventDefault()
            commitModel(firstOption.value)
            handleOpenChange(false)
          }
        }
      }}
    />
  )

  if (isMobile) {
    const useSegmentedEffort =
      activeEffortChoices.length >= 2 && activeEffortChoices.length <= MOBILE_SEGMENTED_MAX_EFFORTS

    return (
      <>
        {trigger}
        <BottomSheet
          open={open && !disabled}
          onOpenChange={handleOpenChange}
          title={label}
        >
          {search}

          <div className="shrink-0 space-y-2">
            {showReasoning && activeEntry && activeEffortChoices.length > 0 && (
              <section>
                <h3 className="px-3 pt-1.5 pb-1 text-[12.5px] font-medium text-ink-3">
                  {m.v15_chat_thinkingEffort()}
                </h3>
                {useSegmentedEffort ? (
                  <SegmentedControl
                    label={m.v15_chat_thinkingEffort()}
                    className="flex w-full [&_[data-segment-item]]:h-(--phone-hit-target) [&_[data-segment-item]]:flex-1"
                  >
                    {activeEffortChoices.map((choice) => (
                      <SegmentedItem
                        key={choice.value}
                        active={activeEffortValue === choice.value}
                        onClick={() => commitModelAndEffort(activeEntry.value, choice.value)}
                      >
                        {choice.label}
                      </SegmentedItem>
                    ))}
                  </SegmentedControl>
                ) : (
                  <GroupedCard
                    role="radiogroup"
                    aria-label={m.v15_chat_thinkingEffort()}
                    mobile
                    dividerInset="1rem"
                  >
                    {activeEffortChoices.map((choice) => {
                      const isSelectedEffort = activeEffortValue === choice.value
                      return (
                        <button
                          {...touchFeedback}
                          key={choice.value}
                          type="button"
                          role="radio"
                          aria-checked={isSelectedEffort}
                          onClick={() => commitModelAndEffort(activeEntry.value, choice.value)}
                          className="relative flex min-h-[var(--phone-row-min-height,48px)] w-full items-center justify-between gap-3 px-4 py-2.5 text-left text-[15px] text-ink outline-none"
                        >
                          <span className={cn('truncate', isSelectedEffort && 'font-medium')}>
                            {choice.label}
                          </span>
                          {isSelectedEffort && (
                            <Check size={18} strokeWidth={2} className="shrink-0 text-ink" aria-hidden="true" />
                          )}
                        </button>
                      )
                    })}
                  </GroupedCard>
                )}
              </section>
            )}

            {noneOption && !effectiveSearch && (
              <button
                {...touchFeedback}
                type="button"
                onClick={() => {
                  commitModel('')
                  handleOpenChange(false)
                }}
                aria-pressed={value === ''}
                className={cn(
                  'menu-item flex min-h-(--phone-row-min-height) w-full items-center justify-between gap-3 px-3 py-2 text-left outline-none select-none pointer-fine:active:bg-press focus-visible:bg-press',
                  value === '' && 'bg-selected',
                )}
              >
                <span className={cn('truncate text-[15px] leading-snug text-ink', value === '' && 'font-medium')}>
                  {noneOption.label}
                </span>
                {value === '' && (
                  <Check size={18} strokeWidth={2} className="shrink-0 text-ink" aria-hidden="true" />
                )}
              </button>
            )}

            {allOptions.length === 0 ? (
              !manageOnly && (
                <div className="py-6 text-center text-[14px] text-ink-3">
                  {m.bots_settings_noModel()}
                </div>
              )
            ) : modelGroups.length === 0 ? (
              <div className="py-6 text-center text-[14px] text-ink-3">
                {m.bots_settings_noModel()}
              </div>
            ) : (
              modelGroups.map((group) => (
                <section key={group.key || '__default__'}>
                  {showGroupLabels && group.label && (
                    <h3 className="truncate px-3 pt-1.5 pb-1 text-[12.5px] font-medium text-ink-3">
                      {group.label}
                    </h3>
                  )}
                  <div>
                    {group.options.map((opt) => {
                      const isActive = value === opt.value
                      return (
                        <button
                          {...touchFeedback}
                          key={opt.value}
                          type="button"
                          onClick={() => {
                            commitModel(opt.value)
                            handleOpenChange(false)
                          }}
                          aria-pressed={isActive}
                          className={cn(
                            'menu-item flex min-h-(--phone-row-min-height) w-full items-center justify-between gap-3 px-3 py-2 text-left outline-none select-none pointer-fine:active:bg-press focus-visible:bg-press',
                            isActive && 'bg-selected',
                          )}
                        >
                          <span className="min-w-0 flex-1">
                            <span
                              className={cn(
                                'block truncate text-[15px] leading-snug text-ink',
                                isActive && 'font-medium',
                              )}
                            >
                              {opt.label}
                            </span>
                            {opt.description && (
                              <span className="mt-0.5 line-clamp-2 block text-[12.5px] leading-snug text-ink-3">
                                {opt.description}
                              </span>
                            )}
                          </span>
                          {isActive && (
                            <Check size={18} strokeWidth={2} className="shrink-0 text-ink" aria-hidden="true" />
                          )}
                        </button>
                      )
                    })}
                  </div>
                </section>
              ))
            )}

            {onManageModels && (
              <div className={cn(!manageOnly && 'border-t border-line pt-2')}>
                <button
                  {...touchFeedback}
                  type="button"
                  onClick={() => {
                    handleOpenChange(false)
                    onManageModels()
                  }}
                  className="menu-item flex min-h-(--phone-row-min-height) w-full items-center justify-between gap-3 px-3 py-2 text-left text-[14.5px] text-ink-2 outline-none select-none pointer-fine:active:bg-press focus-visible:bg-press"
                >
                  {manageOnly && <span className="min-w-0">{m.bots_settings_noModel()}</span>}
                  <span className={cn('flex items-center gap-1', manageOnly ? 'shrink-0 text-ink' : 'w-full justify-between')}>
                    {manageOnly ? m.common_manage() : m.bots_settings_manageWorkspaceModels()}
                    <ArrowUpRight size={15} strokeWidth={1.65} className="shrink-0" aria-hidden="true" />
                  </span>
                </button>
              </div>
            )}
          </div>
        </BottomSheet>
      </>
    )
  }

  return (
    <Menu open={open} onOpenChange={handleOpenChange}>
      <MenuTrigger id={id} disabled={disabled} render={trigger} />

      <MenuContent
        align={popoverAlign ?? (variant === 'quiet' ? 'end' : 'start')}
        sideOffset={6}
        width={popoverWidth}
        onPointerMove={handleMenuPointerMove}
        onKeyDown={handleMenuKeyDown}
        style={
          popoverWidth
            ? undefined
            : { width: `min(max(var(--anchor-width, 0px), ${desktopMenuWidthPx}px), calc(100vw - 32px))` }
        }
      >
        {!manageOnly && (
          <>
            {search}
            {showSearch && <MenuSeparator />}

            {noneOption && !effectiveSearch && (
              <>
                {renderOptionRow(noneOption)}
                {allOptions.length > 0 && <MenuSeparator />}
              </>
            )}

            {allOptions.length === 0 ? (
              !noneOption && (
                <div className="px-2.5 py-2 text-[13px] text-ink-3">
                  {m.bots_settings_noModel()}
                </div>
              )
            ) : flatRows.length === 0 ? (
              <div className="px-2.5 py-4 text-center text-[13px] text-ink-3">
                {m.bots_settings_noModel()}
              </div>
            ) : showSearch ? (
              <VirtualizedModelList
                rows={flatRows}
                searchTerm={effectiveSearch}
                renderRow={renderFlatRow}
              />
            ) : showGroupLabels ? (
              <ScrollArea className="max-h-[320px]">
                {modelGroups.map((group, index) => (
                  <Fragment key={group.key || '__default__'}>
                    {index > 0 && <MenuSeparator />}
                    <MenuGroup>
                      {group.label && (
                        <MenuGroupLabel className="truncate">{group.label}</MenuGroupLabel>
                      )}
                      {group.options.map(renderOptionRow)}
                    </MenuGroup>
                  </Fragment>
                ))}
              </ScrollArea>
            ) : (
              <ScrollArea className="max-h-[320px]">
                {modelGroups[0]?.options.map(renderOptionRow)}
              </ScrollArea>
            )}
          </>
        )}

        {onManageModels && (
          <>
            {!manageOnly && <MenuSeparator />}
            <MenuItem
              aria-label={manageOnly ? [m.bots_settings_noModel(), m.bots_settings_manageWorkspaceModels()].join(', ') : undefined}
              onClick={() => {
                handleOpenChange(false)
                onManageModels()
              }}
              className="text-ink-2 hover:text-ink"
            >
              <span className="flex w-full items-center justify-between gap-2">
                {manageOnly ? (
                  <>
                    <span className="min-w-0 truncate">{m.bots_settings_noModel()}</span>
                    <span className="inline-flex shrink-0 items-center gap-1 text-ink">
                      {m.common_manage()}
                      <ArrowUpRight size={14} strokeWidth={1.65} className="shrink-0" aria-hidden="true" />
                    </span>
                  </>
                ) : (
                  <>
                    <span className="min-w-0 truncate">{m.bots_settings_manageWorkspaceModels()}</span>
                    <ArrowUpRight size={14} strokeWidth={1.65} className="shrink-0" aria-hidden="true" />
                  </>
                )}
              </span>
            </MenuItem>
          </>
        )}
      </MenuContent>
    </Menu>
  )
}
