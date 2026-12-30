import { SectionToolbar } from './BotSectionNav'
import {
  BackendCard,
  BackendCardGrid,
  BackendCardGridSkeleton,
  Badge,
  Button,
  Checkbox,
  ConfirmPopover,
  EmptyState,
  RowLabel,
  SettingsRow,
  IconButton,
  SearchInput,
  SettingsSection,
  TargetScope,
  copyTextToClipboard,
  useUiTarget,
} from '@memohai/ui'
import {
  CheckSquare,
  ChevronRight,
  Download,
  Globe,
  Plus,
  Terminal,
  Trash2,
  Upload,
} from 'lucide-react'
import { useState } from 'react'
import { toast } from 'sonner'
import {
  useBatchDeleteBotMcpMutation,
  useBotMcpListQuery,
  useExportBotMcpMutation,
} from '@/data'
import { useMessages } from '@/infra/i18n'
import { ErrorCorrelation } from '@/shared/errors'
import { formatLocalizedApiError, toastApiError } from '@/shared/feedback/toast-error'
import { McpImportDialog } from './mcp/McpImportDialog'
import { McpServerDetailView } from './mcp/McpServerDetailView'
import { mcpCardSubtitle, normalizeMcpItem } from './mcp/types'

function downloadJsonFile(filename: string, payload: unknown): boolean {
  if (typeof document === 'undefined' || typeof URL === 'undefined' || typeof URL.createObjectURL !== 'function') {
    return false
  }
  const text = JSON.stringify(payload ?? { mcpServers: {} }, null, 2)
  const blob = new Blob([text], { type: 'application/json;charset=utf-8' })
  const url = URL.createObjectURL(blob)
  const anchor = document.createElement('a')
  anchor.href = url
  anchor.download = filename
  anchor.rel = 'noopener'
  document.body.appendChild(anchor)
  anchor.click()
  anchor.remove()
  setTimeout(() => URL.revokeObjectURL(url), 1000)
  return true
}

export interface McpSettingsPanelProps {
  readonly botId: string
  readonly teamId?: string
}

function McpSettingsContent({ botId, teamId }: McpSettingsPanelProps) {
  const m = useMessages()
  const mcpQuery = useBotMcpListQuery(botId, { teamId })
  const exportMcp = useExportBotMcpMutation()
  const batchDeleteMcp = useBatchDeleteBotMcpMutation()
  const { ref: listTargetRef, targetProps: listTargetProps } = useUiTarget<HTMLDivElement>(
    'bot.mcp.list',
    { absolute: true },
  )

  const [view, setView] = useState<'list' | 'detail'>('list')
  const [selectedId, setSelectedId] = useState('')
  const [detailSeq, setDetailSeq] = useState(0)
  const [searchText, setSearchText] = useState('')
  const [importOpen, setImportOpen] = useState(false)
  const [importSessionKey, setImportSessionKey] = useState(0)
  const [selecting, setSelecting] = useState(false)
  const [selectedIds, setSelectedIds] = useState<ReadonlySet<string>>(() => new Set())

  const items = (mcpQuery.data?.items ?? []).map(normalizeMcpItem)
  const orderedItems = [...items].sort(
    (a, b) => Number(Boolean(b.is_active)) - Number(Boolean(a.is_active)),
  )

  const keyword = searchText.trim().toLowerCase()
  const filteredItems = keyword
    ? orderedItems.filter((item) => (item.name || '').toLowerCase().includes(keyword))
    : orderedItems

  const validItemIds = new Set(items.map((item) => item.id))
  const activeSelectedIds = Array.from(selectedIds).filter((id) => validItemIds.has(id))
  const selectedCount = activeSelectedIds.length
  const allFilteredSelected =
    filteredItems.length > 0 && filteredItems.every((item) => selectedIds.has(item.id))

  const selectedServer = selectedId
    ? (items.find((item) => item.id === selectedId) ?? null)
    : null

  const showDetail =
    view === 'detail' && (selectedId === '' || selectedServer !== null)

  const loadError = mcpQuery.error ?? null
  const loadErrorDetail = loadError ? formatLocalizedApiError(loadError, '', { m }).message : ''

  function handleOpenServer(id: string) {
    setSelectedId(id)
    setDetailSeq((prev) => prev + 1)
    setView('detail')
  }

  function handleOpenCreate() {
    setSelectedId('')
    setDetailSeq((prev) => prev + 1)
    setView('detail')
  }

  function handleBackToList() {
    setSelectedId('')
    setView('list')
  }

  async function handleDetailCreated(id: string) {
    await mcpQuery.refetch()
    setSelectedId(id)
  }

  function handleDetailDeleted() {
    setSelectedId('')
    setView('list')
    void mcpQuery.refetch()
  }

  function handleStartImport() {
    setImportSessionKey((prev) => prev + 1)
    setImportOpen(true)
  }

  async function handleExportMcp() {
    if (exportMcp.isPending) return
    try {
      const exported = await exportMcp.mutateAsync({ botId, teamId })
      const downloaded = downloadJsonFile('mcp-servers.json', exported)
      if (!downloaded) {
        const copied = await copyTextToClipboard(JSON.stringify(exported ?? { mcpServers: {} }, null, 2))
        if (copied) {
          toast.success(m.common_copied())
        } else {
          toast.error(m.mcp_exportFailed())
        }
      }
    } catch (error) {
      toastApiError(error, m.mcp_exportFailed())
    }
  }

  function handleToggleSelectMode() {
    setSelecting((prev) => {
      if (prev) {
        setSelectedIds(new Set())
      }
      return !prev
    })
  }

  function handleToggleItemSelection(id: string) {
    setSelectedIds((prev) => {
      const next = new Set(prev)
      if (next.has(id)) {
        next.delete(id)
      } else {
        next.add(id)
      }
      return next
    })
  }

  function handleToggleSelectAllFiltered() {
    setSelectedIds((prev) => {
      const next = new Set(prev)
      if (allFilteredSelected) {
        for (const item of filteredItems) {
          next.delete(item.id)
        }
      } else {
        for (const item of filteredItems) {
          next.add(item.id)
        }
      }
      return next
    })
  }

  async function handleBatchDelete() {
    if (activeSelectedIds.length === 0 || batchDeleteMcp.isPending) return
    try {
      await batchDeleteMcp.mutateAsync({
        botId,
        teamId,
        body: { ids: activeSelectedIds },
      })
      setSelectedIds(new Set())
      setSelecting(false)
      toast.success(m.common_deleteSuccess())
    } catch (error) {
      toastApiError(error, m.common_deleteFailed())
    }
  }

  return (
    <>
      {!showDetail && (
        <SectionToolbar>
          {items.length > 0 && (
            <IconButton
              label={selecting ? m.common_cancelSelection() : m.chat_selectSessions()}
              size="md"
              onClick={handleToggleSelectMode}
              className={
                selecting
                  ? 'border border-accent bg-selected text-ink'
                  : 'border border-card-border bg-surface text-ink-2 hover:border-card-border-hover hover:bg-hover-layer hover:text-ink'
              }
            >
              <CheckSquare size={15} strokeWidth={1.75} aria-hidden="true" />
            </IconButton>
          )}
          {items.length > 0 && (
            <IconButton
              label={m.common_export()}
              size="md"
              disabled={exportMcp.isPending}
              onClick={() => {
                void handleExportMcp()
              }}
              className="border border-card-border bg-surface text-ink-2 hover:border-card-border-hover hover:bg-hover-layer hover:text-ink"
            >
              <Download size={15} strokeWidth={1.75} aria-hidden="true" />
            </IconButton>
          )}
          <IconButton
            label={m.common_import()}
            size="md"
            onClick={handleStartImport}
            className="border border-card-border bg-surface text-ink-2 hover:border-card-border-hover hover:bg-hover-layer hover:text-ink"
          >
            <Upload size={15} strokeWidth={1.75} aria-hidden="true" />
          </IconButton>
        </SectionToolbar>
      )}
      {showDetail ? (
        <McpServerDetailView
          key={`${botId}:${detailSeq}`}
          botId={botId}
          teamId={teamId}
          server={selectedServer}
          onBack={handleBackToList}
          onCreated={(id) => {
            void handleDetailCreated(id)
          }}
          onChanged={() => {
            void mcpQuery.refetch()
          }}
          onDeleted={handleDetailDeleted}
        />
      ) : (
        <div ref={listTargetRef} {...listTargetProps} className="space-y-5">
          {items.length > 0 && (
            <div className="flex flex-wrap items-center gap-2">
              <SearchInput
                value={searchText}
                placeholder={m.mcp_searchServers()}
                aria-label={m.mcp_searchServers()}
                onValueChange={setSearchText}
                className="min-w-0 flex-1"
              />
              <Button
                variant="primary"
                size="sm"
                className="max-md:h-10"
                leadingIcon={<Plus size={14} strokeWidth={1.85} aria-hidden="true" />}
                onClick={handleOpenCreate}
              >
                {m.mcp_addNew()}
              </Button>
            </div>
          )}

          {selecting && items.length > 0 && (
            <div className="flex flex-wrap items-center justify-between gap-2 rounded-2xl border border-card-border bg-surface px-3.5 py-2">
              <div className="flex items-center gap-3">
                <Checkbox
                  checked={allFilteredSelected}
                  indeterminate={selectedCount > 0 && !allFilteredSelected}
                  label={m.bots_files_selectAll()}
                  onCheckedChange={handleToggleSelectAllFiltered}
                />
                <span className="text-[12.5px] text-ink-3">
                  {m.common_batchSelected({ count: selectedCount })}
                </span>
              </div>
              <div className="flex items-center gap-2">
                <Button
                  variant="ghost"
                  size="sm"
                  onClick={handleToggleSelectMode}
                >
                  {m.common_cancelSelection()}
                </Button>
                <ConfirmPopover
                  destructive
                  title={m.common_batchDelete()}
                  description={m.common_batchDeleteConfirm({ count: selectedCount })}
                  confirmLabel={m.common_delete()}
                  cancelLabel={m.common_cancel()}
                  disabled={selectedCount === 0 || batchDeleteMcp.isPending}
                  loading={batchDeleteMcp.isPending}
                  onConfirm={handleBatchDelete}
                  trigger={
                    <Button
                      variant="danger"
                      size="sm"
                      disabled={selectedCount === 0}
                      loading={batchDeleteMcp.isPending}
                      leadingIcon={<Trash2 size={13.5} strokeWidth={1.8} aria-hidden="true" />}
                    >
                      {m.common_batchDelete()}
                    </Button>
                  }
                />
              </div>
            </div>
          )}

          {mcpQuery.isLoading && items.length === 0 ? (
            <BackendCardGridSkeleton count={4} />
          ) : loadError && items.length === 0 ? (
            <SettingsSection>
              <SettingsRow stack="sm">
                <div className="min-w-0 flex-1 space-y-1">
                  <RowLabel text={m.common_loadFailed()} sub={loadErrorDetail} />
                  <ErrorCorrelation error={loadError} compact />
                </div>
                <Button
                  variant="secondary"
                  size="sm"
                  onClick={() => {
                    void mcpQuery.refetch()
                  }}
                >
                  {m.common_retry()}
                </Button>
              </SettingsRow>
            </SettingsSection>
          ) : filteredItems.length > 0 ? (
            <BackendCardGrid>
              {filteredItems.map((item) => {
                const isSelected = selectedIds.has(item.id)
                return (
                  <BackendCard
                    key={item.id}
                    name={item.name || m.mcp_unnamedServer()}
                    subtitle={mcpCardSubtitle(item) || undefined}
                    enabled={item.is_active}
                    leading={
                      selecting ? (
                        <span
                          className="flex size-10 items-center justify-center"
                          onClick={(event) => event.stopPropagation()}
                        >
                          <Checkbox
                            checked={isSelected}
                            aria-label={m.bots_files_selectItem({ name: item.name || m.mcp_unnamedServer() })}
                            onCheckedChange={() => handleToggleItemSelection(item.id)}
                          />
                        </span>
                      ) : (
                        <span className="flex size-10 items-center justify-center rounded-full bg-rail text-ink-2">
                          {item.type === 'stdio' ? (
                            <Terminal size={18} strokeWidth={1.7} aria-hidden="true" />
                          ) : (
                            <Globe size={18} strokeWidth={1.7} aria-hidden="true" />
                          )}
                        </span>
                      )
                    }
                    trailing={
                      selecting ? undefined : (
                        <span className="flex shrink-0 items-center gap-2">
                          {item.is_active && item.status === 'error' && (
                            <Badge variant="danger" size="sm">
                              {m.mcp_statusError()}
                            </Badge>
                          )}
                          <ChevronRight
                            size={16}
                            strokeWidth={1.65}
                            className="shrink-0 text-ink-3"
                            aria-hidden="true"
                          />
                        </span>
                      )
                    }
                    onClick={() => {
                      if (selecting) {
                        handleToggleItemSelection(item.id)
                      } else {
                        handleOpenServer(item.id)
                      }
                    }}
                  />
                )
              })}
            </BackendCardGrid>
          ) : items.length > 0 ? (
            <SettingsSection>
              <EmptyState title={m.common_noData()} />
            </SettingsSection>
          ) : (
            <SettingsSection>
              <EmptyState
                title={m.mcp_emptyTitle()}
                action={
                  <Button
                    variant="primary"
                    size="sm"
                    leadingIcon={<Plus size={14} strokeWidth={1.85} aria-hidden="true" />}
                    onClick={handleOpenCreate}
                  >
                    {m.mcp_addNew()}
                  </Button>
                }
              />
            </SettingsSection>
          )}
        </div>
      )}

      <McpImportDialog
        open={importOpen}
        sessionKey={importSessionKey}
        botId={botId}
        teamId={teamId}
        onOpenChange={setImportOpen}
        onImported={() => {
          void mcpQuery.refetch()
        }}
      />
    </>
  )
}

export function McpSettingsPanel({ botId, teamId }: McpSettingsPanelProps) {
  return (
    <TargetScope prefix="bot.mcp">
      <McpSettingsContent key={botId} botId={botId} teamId={teamId} />
    </TargetScope>
  )
}
