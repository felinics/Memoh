import { Fragment, useEffect, useImperativeHandle, useRef, useState, useSyncExternalStore, type Ref } from 'react'
import { useVirtualizer } from '@tanstack/react-virtual'
import {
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
  SelectChevron,
  Tooltip,
  cn,
  toolbarSelectClass,
  useIsMobileViewport,
  touchFeedback,
} from '@memohai/ui'
import { useRouter } from '@tanstack/react-router'
import { Check } from 'lucide-react'
import { useMessages } from '@/infra/i18n'
import { openSettingsOverlay } from '@/shared/routing'
import { useChatPicker } from '@/shared/routing/mobile-layer'
import {
  displayedEffort,
  formatReasoningEffortLabel,
  matchesModelSearch,
} from '@/shared/model-select/reasoning-effort'
import {
  getModelEffortChoices,
  type ChatModelOption,
  type ChatModelSelection,
} from './useChatModelSelection'
import { ComposerMenu, type ComposerAnchor } from './ComposerMenu'
import { computeModelMenuWidth } from '@/shared/model-select/model-menu-width'

const SEARCH_THRESHOLD = 20
export const MOBILE_SEARCH_THRESHOLD = 6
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

interface ModelProviderGroup {
  readonly key: string
  readonly label: string
  readonly models: ChatModelOption[]
}

type FlatMenuRow =
  | { readonly type: 'separator'; readonly key: string }
  | { readonly type: 'header'; readonly key: string; readonly label: string }
  | { readonly type: 'item'; readonly key: string; readonly model: ChatModelOption }

export function buildPinnedGroups(
  allModels: readonly ChatModelOption[],
  filteredModels: readonly ChatModelOption[],
  pinnedModelId: string,
): ModelProviderGroup[] {
  const groups = new Map<string, ModelProviderGroup>()
  for (const model of filteredModels) {
    const key = model.providerId
    const existing = groups.get(key)
    if (existing) {
      existing.models.push(model)
    } else {
      groups.set(key, {
        key,
        label: model.providerName,
        models: [model],
      })
    }
  }

  const list = Array.from(groups.values())
  const pinned = pinnedModelId
    ? allModels.find((item) => item.id === pinnedModelId)
    : undefined
  if (!pinned) return list

  list.sort((a, b) => Number(b.key === pinned.providerId) - Number(a.key === pinned.providerId))
  const activeGroup = list.find((group) => group.key === pinned.providerId)
  if (activeGroup) {
    activeGroup.models.sort(
      (a, b) => Number(b.id === pinned.id) - Number(a.id === pinned.id),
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
    for (const model of group.models) {
      rows.push({ type: 'item', key: `item:${model.id}`, model })
    }
  })
  return rows
}

export interface ModelSelectorProps {
  readonly anchor: ComposerAnchor
  readonly openMenuRef?: Ref<() => void>
  readonly selection: ChatModelSelection
  readonly disabled?: boolean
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

export function ModelSelector({
  anchor,
  openMenuRef,
  selection,
  disabled = false,
}: ModelSelectorProps) {
  const m = useMessages()
  const isMobile = useIsMobileViewport()
  const hasNoHover = useHasNoHover()
  const { models, activeModel, activeEffort, isLoading } = selection
  const router = useRouter()
  const needsModel = models.length === 0 && !isLoading && !selection.isError
  const [menuOpen, setMenuOpen] = useChatPicker('models', isMobile)
  const [searchTerm, setSearchTerm] = useState('')
  const [pinnedModelId, setPinnedModelId] = useState('')
  const [tooltipsEnabled, setTooltipsEnabled] = useState(false)
  const lastPointerTypeRef = useRef('')
  useImperativeHandle(openMenuRef, () => () => needsModel ? addModel() : handleOpenChange(true))

  const activeEffortLabel = activeEffort ? formatReasoningEffortLabel(activeEffort, m) : ''
  const triggerModelName = activeModel?.displayName || m.chat_modelDefault()

  // Count the unfiltered catalog so typing never hides the search box under the caret.
  const showSearch = models.length >= (isMobile ? MOBILE_SEARCH_THRESHOLD + 1 : SEARCH_THRESHOLD)
  const effectiveSearch = showSearch ? searchTerm.trim() : ''

  const filteredModels = effectiveSearch
    ? models.filter((model) =>
        matchesModelSearch(effectiveSearch, [
          model.displayName,
          model.modelSlug,
          model.description,
          model.providerName,
        ]),
      )
    : models

  // Keep provider headings whenever the full catalog spans multiple providers.
  const providerCount = new Set(models.map((item) => item.providerId)).size
  const showGroupLabels = providerCount > 1

  const modelGroups = buildPinnedGroups(models, filteredModels, pinnedModelId)
  const flatRows = flattenGroups(modelGroups, showGroupLabels)

  const desktopMenuWidthPx = isMobile
    ? 0
    : computeModelMenuWidth({
        items: models.map((model) => {
          const hasEfforts = getModelEffortChoices(model).length > 0
          const rowEffort = !hasEfforts
            ? ''
            : activeModel?.id === model.id
              ? activeEffort
              : displayedEffort(activeEffort, model.reasoning)
          return {
            displayName: model.displayName,
            effortLabel: rowEffort ? formatReasoningEffortLabel(rowEffort, m) : undefined,
          }
        }),
        groupLabels: showGroupLabels
          ? Array.from(new Set(models.map((item) => item.providerName).filter(Boolean)))
          : [],
      })

  function addModel() {
    openSettingsOverlay(router, 'providers')
  }

  function handleOpenChange(nextOpen: boolean) {
    setMenuOpen(nextOpen)
    setTooltipsEnabled(false)
    if (nextOpen) {
      setPinnedModelId(activeModel?.id ?? '')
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

  function wrapDescriptionTooltip(model: ChatModelOption, element: React.ReactElement) {
    if (!model.description) return element
    return (
      <Tooltip
        key={model.id}
        label={model.description}
        side="right"
        sideOffset={12}
        disabled={hasNoHover || !tooltipsEnabled}
        className="max-w-80 whitespace-pre-wrap text-left leading-relaxed"
        render={element}
      />
    )
  }

  function renderModelRow(model: ChatModelOption) {
    const isActive = activeModel?.id === model.id
    const effortChoices = getModelEffortChoices(model)
    const hasEfforts = effortChoices.length > 0

    if (!hasEfforts) {
      return wrapDescriptionTooltip(
        model,
        <MenuItem
          key={model.id}
          checked={isActive}
          onClick={() => selection.selectModel(model.id)}
        >
          {model.displayName}
        </MenuItem>,
      )
    }

    const rowEffort = isActive
      ? activeEffort
      : displayedEffort(activeEffort, model.reasoning)
    const rowEffortLabel = rowEffort ? formatReasoningEffortLabel(rowEffort, m) : ''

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
          selection.selectModel(model.id)
          handleOpenChange(false)
        }}
      >
        <span className="inline-flex max-w-full min-w-0 items-baseline gap-1.5">
          <span className="truncate">{model.displayName}</span>
          {rowEffortLabel && (
            <span className="shrink-0 text-ink-3">{rowEffortLabel}</span>
          )}
        </span>
      </MenuSubmenuTrigger>
    )

    return (
      <MenuSubmenu key={model.id}>
        {model.description ? (
          <Tooltip
            label={model.description}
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
          {effortChoices.map((effort) => (
            <MenuItem
              key={effort}
              checked={rowEffort === effort}
              onClick={() => selection.selectModel(model.id, effort)}
            >
              {formatReasoningEffortLabel(effort, m)}
            </MenuItem>
          ))}
        </MenuSubmenuContent>
      </MenuSubmenu>
    )
  }

  function renderFlatRow(row: FlatMenuRow) {
    if (row.type === 'separator') return <MenuSeparator />
    if (row.type === 'header') {
      return <MenuLabel className="truncate">{row.label}</MenuLabel>
    }
    return renderModelRow(row.model)
  }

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
          const firstModel = modelGroups[0]?.models[0]
          if (firstModel) {
            event.preventDefault()
            selection.selectModel(firstModel.id)
            handleOpenChange(false)
          }
        }
      }}
    />
  )

  if (needsModel) {
    return (
      <button {...touchFeedback} type="button" disabled={disabled} className={toolbarSelectClass()} onClick={addModel}>
        {m.models_addModel()}
      </button>
    )
  }

  if (isMobile) {
    const activeEffortChoices = activeModel ? getModelEffortChoices(activeModel) : []
    const useSegmentedEffort =
      activeEffortChoices.length >= 2 && activeEffortChoices.length <= MOBILE_SEGMENTED_MAX_EFFORTS

    return (
      <ComposerMenu
        anchor={anchor}
        align="end"
        open={menuOpen}
        onOpenChange={handleOpenChange}
        label={m.chat_modelOverride()}
        disabled={disabled || (isLoading && models.length === 0)}
        triggerClassName="min-w-0 w-auto max-w-full shrink gap-1 px-2 text-[14px]"
        trigger={
          <>
            <span className="truncate text-ink">{triggerModelName}</span>
            {activeEffortLabel && <span className="shrink-0 text-[12px] text-ink-3">{activeEffortLabel}</span>}
            <SelectChevron />
          </>
        }
      >
        {search}

        <div className="shrink-0 space-y-2">
          {activeModel && activeEffortChoices.length > 0 && (
            <section>
              <h3 className="px-3 pt-1.5 pb-1 text-[12.5px] font-medium text-ink-3">
                {m.v15_chat_thinkingEffort()}
              </h3>
              {useSegmentedEffort ? (
                <SegmentedControl
                  label={m.v15_chat_thinkingEffort()}
                  className="flex w-full [&_[data-segment-item]]:h-(--phone-hit-target) [&_[data-segment-item]]:flex-1"
                >
                  {activeEffortChoices.map((effort) => (
                    <SegmentedItem
                      key={effort}
                      active={activeEffort === effort}
                      onClick={() => selection.selectModel(activeModel.id, effort)}
                    >
                      {formatReasoningEffortLabel(effort, m)}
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
                  {activeEffortChoices.map((effort) => {
                    const isSelectedEffort = activeEffort === effort
                    return (
                      <button
                        {...touchFeedback}
                        key={effort}
                        type="button"
                        role="radio"
                        aria-checked={isSelectedEffort}
                        onClick={() => selection.selectModel(activeModel.id, effort)}
                        className="relative flex min-h-[var(--phone-row-min-height,48px)] w-full items-center justify-between gap-3 px-4 py-2.5 text-left text-[15px] text-ink outline-none"
                      >
                        <span className={cn('truncate', isSelectedEffort && 'font-medium')}>
                          {formatReasoningEffortLabel(effort, m)}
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

          {models.length === 0 ? (
            <div className="py-6 text-center text-[14px] text-ink-3">
              {isLoading ? m.common_loading() : m.chat_noModels()}
            </div>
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
                  {group.models.map((model) => {
                    const isActive = activeModel?.id === model.id
                    return (
                      <button
                        {...touchFeedback}
                        key={model.id}
                        type="button"
                        onClick={() => {
                          selection.selectModel(model.id)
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
                            {model.displayName}
                          </span>
                          {model.description && (
                            <span className="mt-0.5 line-clamp-2 block text-[12.5px] leading-snug text-ink-3">
                              {model.description}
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
        </div>
      </ComposerMenu>
    )
  }

  return (
    <Menu open={menuOpen} onOpenChange={handleOpenChange}>
      <MenuTrigger
        render={
          <button
            {...touchFeedback}
            type="button"
            disabled={disabled || (isLoading && models.length === 0)}
            aria-label={m.chat_modelOverride()}
            className={toolbarSelectClass()}
          />
        }
      >
        <span className="flex min-w-0 items-baseline gap-1.5 truncate">
          <span className="truncate">{triggerModelName}</span>
          {activeEffortLabel && (
            <span className="shrink-0 text-ink-3">{activeEffortLabel}</span>
          )}
        </span>
        <SelectChevron />
      </MenuTrigger>

      <MenuContent
        align="end"
        sideOffset={8}
        onPointerMove={handleMenuPointerMove}
        onKeyDown={handleMenuKeyDown}
        style={{ width: `min(${desktopMenuWidthPx}px, calc(100vw - 32px))` }}
      >
        {search}
        {showSearch && <MenuSeparator />}

        {models.length === 0 ? (
          <div className="px-2.5 py-2 text-[13px] text-ink-3">
            {isLoading ? m.common_loading() : m.chat_noModels()}
          </div>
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
                  {group.models.map(renderModelRow)}
                </MenuGroup>
              </Fragment>
            ))}
          </ScrollArea>
        ) : (
          <ScrollArea className="max-h-[320px]">
            {modelGroups[0]?.models.map(renderModelRow)}
          </ScrollArea>
        )}
      </MenuContent>
    </Menu>
  )
}
