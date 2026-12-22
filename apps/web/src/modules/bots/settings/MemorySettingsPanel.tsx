import {
  SearchInput,
  GroupedCard,
  Badge,
  Button,
  CalloutBanner,
  Dialog,
  DialogBody,
  DialogContent,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  EmptyState,
  FieldStack,
  FormStack,
  IconButton,
  InlineLoadingRow,
  Input,
  ActionMenu,
  Select,
  Skeleton,
  Spinner,
  cn,
} from '@memohai/ui'
import { useQueryClient } from '@tanstack/react-query'
import { Ellipsis, Network, RefreshCw, X } from 'lucide-react'
import { useEffect, useLayoutEffect, useRef, useState } from 'react'
import { toast } from 'sonner'
import {
  hasWorkspaceScope,
  memoryKeys,
  useBotMemoryQuery,
  useBotMemoryStatusQuery,
  useCompactBotMemoryMutation,
  useCreateBotMemoryMutation,
  useCurrentTeamId,
  useDeleteBotMemoryItemMutation,
  useIngestBotMemoryMutation,
  useSearchBotMemoryMutation,
  useUpdateBotMemoryMutation,
} from '@/data'
import { useLocale, useMessages } from '@/infra/i18n'
import { ErrorCorrelation } from '@/shared/errors'
import { formatLocalizedApiError, toastApiError } from '@/shared/feedback/toast-error'
import { formatLocalIsoDate, formatRelativeTime } from '@/shared/format'
import { useTargetOrchestrator } from '@/shared/targets'
import { BotPreferenceSwitch } from './BotPreferenceRow'
import { useBotPreferences } from './use-bot-preferences'
import { SectionToolbar } from './BotSectionNav'
import { MemoryAdvancedView } from './memory/MemoryAdvancedView'
import { MemoryCard } from './memory/MemoryCard'
import { MemoryEditorView } from './memory/MemoryEditorView'
import { MemoryGraph } from './memory/MemoryGraph'
import { truncateLabel } from './memory/memory-graph-helpers'
import {
  MEMORY_LAYERS,
  computeDecayDaysFromIso,
  computeLayerCounts,
  computeMemoryStats,
  getMemoryLayerLabel,
  groupMemoriesByDate,
  matchesSelectedGraphNode,
  memoryLayerOf,
  normalizeMemoryItems,
  type GraphNodeSelection,
  type MemoryDateGroup,
  type MemoryItemLike,
  type MemoryLayer,
  type MemoryStatusLike,
  type RawMemoryItemLike,
} from './memory/memory-helpers'

const MEMORY_RENDER_BATCH_SIZE = 30
const SEARCH_DEBOUNCE_MS = 300

interface IngestResultLike {
  readonly ingested?: number
}

interface SearchResponseLike {
  readonly results?: readonly RawMemoryItemLike[]
}

export interface MemorySettingsPanelProps {
  readonly advanced: boolean
  readonly onAdvancedChange: (open: boolean) => void
  readonly botId: string
  readonly teamId?: string
}

function MemorySettingsContent({ botId, teamId, advanced, onAdvancedChange }: MemorySettingsPanelProps) {
  const m = useMessages()
  const { locale } = useLocale()
  const queryClient = useQueryClient()
  const { teamId: activeTeamId } = useCurrentTeamId()
  const resolvedTeamId = teamId ?? activeTeamId

  const preferences = useBotPreferences(botId, teamId)
  const memoriesQuery = useBotMemoryQuery(botId, undefined, { teamId })
  const statusQuery = useBotMemoryStatusQuery(botId, { teamId })

  const createMemory = useCreateBotMemoryMutation()
  const updateMemory = useUpdateBotMemoryMutation()
  const deleteMemory = useDeleteBotMemoryItemMutation()
  const searchMemory = useSearchBotMemoryMutation()
  const compactMemory = useCompactBotMemoryMutation()
  const ingestMemory = useIngestBotMemoryMutation()

  const [todayIso] = useState(() => formatLocalIsoDate(new Date()))
  const [maxDecayDateIso] = useState(() => {
    const yesterday = new Date()
    yesterday.setDate(yesterday.getDate() - 1)
    return formatLocalIsoDate(yesterday)
  })
  const [compactOpen, setCompactOpen] = useState(false)
  const [compactRatio, setCompactRatio] = useState('0.5')
  const [compactDecayDate, setCompactDecayDate] = useState('')

  const [editorOpen, setEditorOpen] = useState(false)
  const detail = advanced ? 'advanced' : editorOpen ? 'editor' : null
  const [editingItem, setEditingItem] = useState<MemoryItemLike | null>(null)
  const menuTrigger = useRef<HTMLButtonElement>(null)
  const list = useRef<HTMLDivElement>(null)
  const previousPosition = useRef<{ top: number; trigger: HTMLElement | null } | null>(null)

  function openDetail(next: 'advanced' | 'editor') {
    const viewport = list.current?.closest('[data-target-scroll-container]')
    previousPosition.current = {
      top: viewport?.scrollTop ?? 0,
      trigger: document.activeElement instanceof HTMLElement && list.current?.contains(document.activeElement)
        ? document.activeElement
        : menuTrigger.current,
    }
    if (next === 'advanced') onAdvancedChange(true)
    else setEditorOpen(true)
  }

  function closeDetail() {
    setEditingItem(null)
    if (advanced) onAdvancedChange(false)
    else setEditorOpen(false)
  }

  useLayoutEffect(() => {
    const viewport = list.current?.closest('[data-target-scroll-container]')
    if (!viewport || !previousPosition.current) return
    if (detail) {
      viewport.scrollTop = 0
      if (detail === 'advanced') {
        viewport
          .querySelector<HTMLElement>('[data-slot="settings-detail-back"]')
          ?.focus({ preventScroll: true })
      }
    } else {
      viewport.scrollTop = previousPosition.current.top
      const { trigger } = previousPosition.current
      const focusTarget = trigger?.isConnected ? trigger : menuTrigger.current
      focusTarget?.focus({ preventScroll: true })
      previousPosition.current = null
    }
  }, [detail])

  const graphTargeted = useTargetOrchestrator()?.activeTarget === 'bot.memory.graph'
  const [wasGraphTargeted, setWasGraphTargeted] = useState(graphTargeted)
  const [showGraph, setShowGraph] = useState(graphTargeted)
  if (wasGraphTargeted !== graphTargeted) {
    setWasGraphTargeted(graphTargeted)
    if (graphTargeted) setShowGraph(true)
  }

  const [selectedNode, setSelectedNode] = useState<GraphNodeSelection | null>(null)
  const [activeLayer, setActiveLayer] = useState<MemoryLayer>('all')
  const [visibleMemoryCount, setVisibleMemoryCount] = useState(MEMORY_RENDER_BATCH_SIZE)

  const [searchInput, setSearchInput] = useState('')
  const [searchQuery, setSearchQuery] = useState('')
  const [searchResults, setSearchResults] = useState<readonly MemoryItemLike[]>([])
  const [isSearching, setIsSearching] = useState(false)

  const searchTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null)
  const searchSeqRef = useRef(0)
  const loadMoreSentinelRef = useRef<HTMLDivElement | null>(null)

  useEffect(() => {
    return () => {
      if (searchTimerRef.current !== null) {
        clearTimeout(searchTimerRef.current)
        searchTimerRef.current = null
      }
    }
  }, [])

  const memories = normalizeMemoryItems(memoriesQuery.data?.results, { requireId: true })
  const memoryStatus: MemoryStatusLike | null = statusQuery.data ?? null
  const stats = computeMemoryStats(memories)

  const canSemanticCompact = memoryStatus?.compact?.semantic === true
  const showDegradedBanner = Boolean(
    memoryStatus && (memoryStatus.degraded === true || memoryStatus.pgvector?.ok === false),
  )

  const nodeFilteredMemories = selectedNode
    ? memories.filter((item) => matchesSelectedGraphNode(item, selectedNode))
    : memories

  const layerCounts = computeLayerCounts(nodeFilteredMemories)
  const filteredMemories =
    activeLayer === 'all'
      ? nodeFilteredMemories
      : nodeFilteredMemories.filter((item) => memoryLayerOf(item) === activeLayer)

  const allGroups = groupMemoriesByDate(filteredMemories, locale, todayIso)
  const filteredMemoryCount = filteredMemories.length

  const visibleGroups: MemoryDateGroup[] = []
  let remaining = visibleMemoryCount
  for (const group of allGroups) {
    if (remaining <= 0) break
    const sliced = group.items.slice(0, remaining)
    if (sliced.length > 0) {
      visibleGroups.push({ ...group, items: sliced })
      remaining -= sliced.length
    }
  }

  const searchActive = isSearching || searchQuery.trim().length > 0
  const hasMoreVisibleMemories = !searchActive && visibleMemoryCount < filteredMemoryCount

  useEffect(() => {
    const sentinel = loadMoreSentinelRef.current
    if (!sentinel || !hasMoreVisibleMemories || typeof IntersectionObserver === 'undefined') {
      return
    }
    const observer = new IntersectionObserver(
      (entries) => {
        if (!entries[0]?.isIntersecting) return
        setVisibleMemoryCount((prev) => Math.min(prev + MEMORY_RENDER_BATCH_SIZE, filteredMemoryCount))
      },
      {
        rootMargin: '0px 0px 420px 0px',
        threshold: 0,
      },
    )
    observer.observe(sentinel)
    return () => {
      observer.disconnect()
    }
  }, [hasMoreVisibleMemories, filteredMemoryCount])

  function invalidateAllMemoryViews(refreshSearch = true) {
    if (hasWorkspaceScope(resolvedTeamId)) {
      void Promise.all([
        queryClient.invalidateQueries({ queryKey: memoryKeys.botList(resolvedTeamId, botId) }),
        queryClient.invalidateQueries({ queryKey: memoryKeys.botGraph(resolvedTeamId, botId) }),
        queryClient.invalidateQueries({ queryKey: memoryKeys.botStatus(resolvedTeamId, botId) }),
        queryClient.invalidateQueries({ queryKey: memoryKeys.botUsage(resolvedTeamId, botId) }),
      ])
    }
    if (refreshSearch && searchQuery.trim()) {
      void executeSearch(searchQuery)
    }
  }

  function handleSelectLayer(layer: MemoryLayer) {
    setActiveLayer(layer)
    setVisibleMemoryCount(MEMORY_RENDER_BATCH_SIZE)
  }

  function handleSelectGraphNode(node: GraphNodeSelection | null) {
    if (node) {
      clearSearch()
      setActiveLayer('all')
    }
    setSelectedNode(node)
    setVisibleMemoryCount(MEMORY_RENDER_BATCH_SIZE)
  }

  async function executeSearch(rawQuery: string) {
    const trimmed = rawQuery.trim()
    setSearchQuery(trimmed)
    if (!trimmed) {
      searchSeqRef.current += 1
      setSearchResults([])
      setIsSearching(false)
      return
    }

    const requestSeq = searchSeqRef.current + 1
    searchSeqRef.current = requestSeq
    setIsSearching(true)
    try {
      const data = (await searchMemory.mutateAsync({
        botId: botId.trim(),
        teamId,
        body: { query: trimmed, limit: 20 },
      })) as SearchResponseLike | undefined
      if (searchSeqRef.current !== requestSeq) return
      setSearchResults(normalizeMemoryItems(data?.results, { requireId: false }))
    } catch (error) {
      if (searchSeqRef.current !== requestSeq) return
      toastApiError(error, m.bots_memory_searchFailed())
      setSearchResults([])
    } finally {
      if (searchSeqRef.current === requestSeq) {
        setIsSearching(false)
      }
    }
  }

  function handleSearchInputChange(nextValue: string) {
    searchSeqRef.current += 1
    setSearchInput(nextValue)
    if (searchTimerRef.current !== null) {
      clearTimeout(searchTimerRef.current)
      searchTimerRef.current = null
    }
    if (!nextValue.trim()) {
      clearSearch()
      return
    }
    setIsSearching(true)
    searchTimerRef.current = setTimeout(() => {
      searchTimerRef.current = null
      void executeSearch(nextValue)
    }, SEARCH_DEBOUNCE_MS)
  }

  function resetFilters() {
    clearSearch()
    setSelectedNode(null)
    handleSelectLayer('all')
    setShowGraph(false)
  }

  function clearSearch() {
    if (searchTimerRef.current !== null) {
      clearTimeout(searchTimerRef.current)
      searchTimerRef.current = null
    }
    searchSeqRef.current += 1
    setSearchInput('')
    setSearchQuery('')
    setSearchResults([])
    setIsSearching(false)
  }

  async function handleCompact() {
    if (!canSemanticCompact || compactMemory.isPending) return
    const ratio = Number.parseFloat(compactRatio)
    const decayDays = computeDecayDaysFromIso(compactDecayDate || undefined, new Date())
    try {
      await compactMemory.mutateAsync({
        botId,
        teamId,
        body: {
          ratio: Number.isFinite(ratio) ? ratio : 0.5,
          ...(decayDays ? { decay_days: decayDays } : {}),
        },
      })
      toast.success(m.bots_memory_compactSuccess())
      setCompactOpen(false)
      invalidateAllMemoryViews()
    } catch (error) {
      toastApiError(error, m.bots_memory_compactFailed())
    }
  }

  async function handleIngest() {
    if (ingestMemory.isPending) return
    try {
      const data = (await ingestMemory.mutateAsync({
        botId: botId.trim(),
        teamId,
        body: undefined,
      })) as IngestResultLike | undefined
      toast.success(m.bots_memory_ingestSuccess({ n: data?.ingested ?? 0 }))
      invalidateAllMemoryViews()
    } catch (error) {
      toastApiError(error, m.bots_memory_ingestFailed())
    }
  }

  function openNewMemory() {
    setEditingItem(null)
    openDetail('editor')
  }

  function openEditMemory(item: MemoryItemLike) {
    if (item.synthetic || !item.id || item.id.startsWith('search-')) return
    setEditingItem(item)
    openDetail('editor')
  }

  async function handleSaveMemory(text: string) {
    if (editingItem && (editingItem.synthetic || editingItem.id.startsWith('search-'))) {
      return
    }
    try {
      if (editingItem) {
        await updateMemory.mutateAsync({
          botId,
          teamId,
          memoryId: editingItem.id,
          body: { memory: text },
        })
      } else {
        await createMemory.mutateAsync({
          botId,
          teamId,
          body: { message: text },
        })
      }
      toast.success(m.bots_memory_saveSuccess())
      closeDetail()
      invalidateAllMemoryViews()
    } catch (error) {
      toastApiError(error, m.common_saveFailed())
    }
  }

  async function handleDeleteMemory(memoryId: string) {
    if (!memoryId || memoryId.startsWith('search-')) return
    try {
      await deleteMemory.mutateAsync({ botId, teamId, memoryId })
      if (memories.length === 1) resetFilters()
      toast.success(m.bots_memory_deleteSuccess())
      closeDetail()
      invalidateAllMemoryViews(memories.length > 1)
    } catch (error) {
      toastApiError(error, m.bots_memory_deleteFailed())
    }
  }

  const compactRatioOptions = [
    { value: '0.8', label: m.bots_memory_compactRatioLight() },
    { value: '0.5', label: m.bots_memory_compactRatioMedium() },
    { value: '0.3', label: m.bots_memory_compactRatioAggressive() },
  ]

  const isColdLoading = memoriesQuery.isLoading && memories.length === 0

  const hasEntries = memories.length > 0
  const lastUpdate = stats.lastUpdatedAt && formatRelativeTime(stats.lastUpdatedAt, { locale })

  return (
    <>
      <div ref={list} hidden={Boolean(detail)}>
        {!detail && (
          <SectionToolbar>
            <ActionMenu
              trigger={
                <IconButton ref={menuTrigger} label={m.chat_actions_more()} size="md" tip={false}>
                  <Ellipsis size={18} strokeWidth={1.9} aria-hidden />
                </IconButton>
              }
              content={{ align: 'end' }}
              items={[
                { id: 'new', label: m.bots_memory_newMemory(), onSelect: openNewMemory },
                canSemanticCompact && hasEntries && {
                  id: 'compact',
                  label: m.bots_memory_compact(),
                  disabled: compactMemory.isPending,
                  onSelect: () => setCompactOpen(true),
                },
                { id: 'advanced', label: m.bots_memory_advanced_entryTitle(), onSelect: () => openDetail('advanced') },
              ]}
            />
          </SectionToolbar>
        )}

        {canSemanticCompact && hasEntries && (
          <Dialog open={compactOpen} onOpenChange={setCompactOpen}>
            <DialogContent size="sm" showClose>
              <DialogHeader>
                <DialogTitle>{m.bots_memory_compact()}</DialogTitle>
              </DialogHeader>
              <DialogBody>
                <FormStack>
                  <FieldStack label={m.bots_memory_compactRatio()}>
                    <Select
                      variant="field"
                      size="sm"
                      label={m.bots_memory_compactRatio()}
                      value={compactRatio}
                      onValueChange={setCompactRatio}
                      options={compactRatioOptions}
                    />
                  </FieldStack>

                  <FieldStack
                    label={
                      <>
                        {m.bots_memory_compactDecayDate()}{' '}
                        <span className="font-normal text-ink-3">({m.common_optional()})</span>
                      </>
                    }
                  >
                    <Input
                      type="date"
                      size="sm"
                      value={compactDecayDate}
                      onValueChange={setCompactDecayDate}
                      max={maxDecayDateIso}
                      aria-label={m.bots_memory_compactDecayDate()}
                      trailing={
                        compactDecayDate ? (
                          <IconButton
                            label={m.common_clear()}
                            size="xs"
                            quiet
                            tip={false}
                            onClick={() => setCompactDecayDate('')}
                          >
                            <X size={12} strokeWidth={1.75} aria-hidden="true" />
                          </IconButton>
                        ) : undefined
                      }
                    />
                  </FieldStack>
                </FormStack>
              </DialogBody>
              <DialogFooter>
                <Button
                  variant="ghost"
                  size="xs"
                  disabled={compactMemory.isPending}
                  onClick={() => setCompactOpen(false)}
                >
                  {m.common_cancel()}
                </Button>
                <Button
                  variant="primary"
                  size="xs"
                  loading={compactMemory.isPending}
                  onClick={() => {
                    void handleCompact()
                  }}
                >
                  {m.common_confirm()}
                </Button>
              </DialogFooter>
            </DialogContent>
          </Dialog>
        )}

        <div className="space-y-4">
          <BotPreferenceSwitch
            preferences={preferences}
            field="memory_enabled"
            label={m.bots_settings_memory()}
            description={m.bots_settings_memoryDescription()}
          />

          {showDegradedBanner && (
            <CalloutBanner
              tone="warning"
              title={m.bots_memory_degradedTitle()}
              description={m.bots_memory_degradedDesc()}
              action={
                <Button
                  variant="secondary"
                  size="xs"
                  loading={ingestMemory.isPending}
                  leadingIcon={<RefreshCw size={13} strokeWidth={1.7} aria-hidden="true" />}
                  onClick={() => {
                    void handleIngest()
                  }}
                >
                  {m.bots_memory_ingestAction()}
                </Button>
              }
            />
          )}

          {hasEntries && (
            <div className="space-y-3">
              <SearchInput
                onClear={clearSearch}
                trailing={!searchInput && isSearching ? <Spinner size="xs" /> : undefined}
                value={searchInput}
                onValueChange={handleSearchInputChange}
                onKeyDown={(event) => {
                  if (event.nativeEvent.isComposing || event.keyCode === 229) return
                  if (event.key === 'Enter') {
                    event.preventDefault()
                    if (searchTimerRef.current !== null) {
                      clearTimeout(searchTimerRef.current)
                      searchTimerRef.current = null
                    }
                    void executeSearch(searchInput)
                  }
                }}
                aria-label={m.bots_memory_searchPlaceholder()}
                placeholder={m.bots_memory_searchPlaceholder()}
              />

              <div className="flex min-h-8 items-center justify-between gap-2">
                {searchActive ? (
                  <span className="min-w-0 text-[12.5px] text-ink-2" role="status">
                    {m.bots_memory_searchResults()} {!isSearching && searchResults.length}
                  </span>
                ) : (
                  <Select<MemoryLayer>
                    label={m.bots_memory_title()}
                    value={activeLayer}
                    onValueChange={handleSelectLayer}
                    align="start"
                    className="text-left"
                    display={
                      <span className="flex items-center gap-1.5">
                        <span className="truncate">{getMemoryLayerLabel(activeLayer, m)}</span>
                        <span
                          className="shrink-0 text-ink-3 tabular-nums"
                          title={m.bots_memory_totalCount() + ' ' + stats.totalCount}
                        >
                          {layerCounts[activeLayer]}
                          {(selectedNode || activeLayer !== 'all') && <span> / {stats.totalCount}</span>}
                        </span>
                      </span>
                    }
                    options={MEMORY_LAYERS.map((layer) => ({
                      value: layer,
                      label: getMemoryLayerLabel(layer, m),
                      trailing: String(layerCounts[layer]),
                    }))}
                  />
                )}
                <button
                  type="button"
                  aria-pressed={showGraph}
                  onClick={() => setShowGraph(!showGraph)}
                  className={cn(
                    'flex h-7 shrink-0 items-center gap-1.5 rounded-full px-2.5 text-[13px] outline-none select-none focus-visible:ring-2 focus-visible:ring-accent',
                    showGraph ? 'bg-selected text-ink' : 'text-ink-2 hover:bg-hover hover:text-ink',
                  )}
                >
                  <Network size={14} strokeWidth={1.65} aria-hidden />
                  {m.memory_graphTitle()}
                </button>
              </div>
            </div>
          )}

          {showGraph && (
            <MemoryGraph
              botId={botId}
              teamId={teamId}
              selectedNode={searchActive ? null : selectedNode}
              onSelectNode={handleSelectGraphNode}
            />
          )}

          {!searchActive && selectedNode && (
            <div className="flex items-center gap-2 px-0.5">
              <Badge variant="accent" size="sm" className="max-w-full gap-1.5">
                <span className="truncate">{truncateLabel(selectedNode.caption, 36)}</span>
                <span className="opacity-70 tabular-nums">{nodeFilteredMemories.length}</span>
                <button
                  type="button"
                  aria-label={m.common_clear()}
                  onClick={() => handleSelectGraphNode(null)}
                  className="inline-flex items-center rounded-full hover:opacity-80"
                >
                  <X size={11.5} strokeWidth={2} aria-hidden="true" />
                </button>
              </Badge>
            </div>
          )}

          {isColdLoading ? (
            <Skeleton className="h-44 w-full rounded-2xl" />
          ) : memoriesQuery.isError && memories.length === 0 ? (
            <CalloutBanner
              tone="danger"
              title={m.common_loadFailed()}
              description={
                formatLocalizedApiError(memoriesQuery.error, m.common_loadFailed(), { m }).message
              }
              details={<ErrorCorrelation error={memoriesQuery.error} compact />}
              action={
                <Button
                  variant="secondary"
                  size="xs"
                  onClick={() => {
                    void memoriesQuery.refetch()
                  }}
                >
                  {m.common_retry()}
                </Button>
              }
            />
          ) : !hasEntries ? null : searchActive ? (
            <section>
              {isSearching && searchResults.length === 0 ? (
                <InlineLoadingRow size="md" surface="card-row">
                  {m.common_loading()}
                </InlineLoadingRow>
              ) : searchResults.length === 0 ? (
                <EmptyState size="sm" description={m.bots_memory_noResults()} />
              ) : (
                <GroupedCard>
                  {searchResults.map((item, index) => (
                    <MemoryCard
                      key={item.id}
                      item={item}
                      locale={locale}
                      first={index === 0}
                      showScore={typeof item.score === 'number'}
                      showTimestamp
                      onEdit={item.synthetic ? undefined : openEditMemory}
                    />
                  ))}
                </GroupedCard>
              )}
            </section>
          ) : visibleGroups.length === 0 ? (
            <section>
              <EmptyState
                size="sm"
                description={m.bots_memory_noResults()}
                action={
                  selectedNode || activeLayer !== 'all' ? (
                    <Button
                      variant="secondary"
                      size="xs"
                      onClick={() => {
                        setSelectedNode(null)
                        setActiveLayer('all')
                        setVisibleMemoryCount(MEMORY_RENDER_BATCH_SIZE)
                      }}
                    >
                      {m.common_clear()}
                    </Button>
                  ) : undefined
                }
              />
            </section>
          ) : (
            <div className="space-y-4">
              {visibleGroups.map((group, groupIndex) => (
                <section key={group.date}>
                  <div className="flex flex-wrap items-baseline justify-between gap-x-2 gap-y-1 pt-1">
                    <h3 className="text-[13px] font-semibold text-ink">{group.label}</h3>
                    {groupIndex === 0 && lastUpdate && !selectedNode && activeLayer === 'all' && (
                      <span className="text-[12px] text-ink-3">
                        {m.bots_memory_lastUpdated()} {lastUpdate}
                      </span>
                    )}
                  </div>
                  <GroupedCard className="mt-2">
                    {group.items.map((item, index) => (
                      <MemoryCard
                        key={item.id}
                        item={item}
                        locale={locale}
                        first={index === 0}
                        showTimestamp={false}
                        onEdit={openEditMemory}
                      />
                    ))}
                  </GroupedCard>
                </section>
              ))}

              {hasMoreVisibleMemories && (
                <div className="flex flex-col items-center gap-2 pt-1">
                  <div ref={loadMoreSentinelRef} aria-hidden="true" className="h-px w-full" />
                  <Button
                    variant="secondary"
                    size="xs"
                    onClick={() =>
                      setVisibleMemoryCount((prev) =>
                        Math.min(prev + MEMORY_RENDER_BATCH_SIZE, filteredMemoryCount),
                      )
                    }
                  >
                    {m.chat_showMore()}
                  </Button>
                </div>
              )}
            </div>
          )}
        </div>
      </div>
      {detail === 'advanced' && (
        <MemoryAdvancedView
          onBack={closeDetail}
          botId={botId}
          teamId={teamId}
          memoryStatus={memoryStatus}
          statusLoading={statusQuery.isLoading}
          onSynced={invalidateAllMemoryViews}
          onCleared={() => {
            resetFilters()
            invalidateAllMemoryViews(false)
          }}
        />
      )}
      {detail === 'editor' && (
        <MemoryEditorView
          onClose={closeDetail}
          editingItem={editingItem}
          saving={createMemory.isPending || updateMemory.isPending}
          deleting={deleteMemory.isPending}
          onSave={handleSaveMemory}
          onDelete={handleDeleteMemory}
        />
      )}
    </>
  )
}

export function MemorySettingsPanel(props: MemorySettingsPanelProps) {
  return <MemorySettingsContent key={props.botId} {...props} />
}
