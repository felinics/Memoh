import {
  Button,
  EmptyState,
  IconButton,
  InlineLoadingRow,
  SearchInput,
  SettingsSection,
  Spinner,
  TablePaginationBar,
} from '@memohai/ui'
import { Plus, RefreshCw, Search } from 'lucide-react'
import { useState, type ReactNode } from 'react'
import { useMessages } from '@/infra/i18n'
import { NativePanel, settings, type NativeGroup, type NativePanelProps } from '@/shared/settings/native-panel'
import { CreateModelDialog } from './CreateModelDialog'
import type { ModelRecord } from './gallery-sections'
import { ImportModelsDialog } from './ImportModelsDialog'
import { ModelItemRow } from './ModelItemRow'

const PAGE_SIZE = 8

export interface ModelListSectionProps {
  readonly fallback?: ReactNode
  readonly nativePage?: NativePanelProps
  readonly nativeFallback?: NativeGroup
  readonly providerId?: string
  readonly models: readonly ModelRecord[] | undefined
  readonly deleteModelLoading: boolean
  readonly managed?: boolean
  readonly catalogManaged?: boolean
  readonly clientType?: string
  readonly syncModelsLoading?: boolean
  readonly source?: string
  readonly preview?: boolean
  readonly previewLoading?: boolean
  readonly previewError?: boolean
  readonly ensureProviderId?: () => Promise<string>
  readonly onDelete: (id: string) => void
  readonly onSync: () => void
  readonly onCreated?: (modelId: string) => void
  readonly onAddClosed?: () => void
}

export function ModelListSection({
  fallback,
  nativePage,
  nativeFallback,
  providerId,
  models,
  deleteModelLoading,
  managed = false,
  catalogManaged = false,
  clientType,
  syncModelsLoading = false,
  source,
  preview = false,
  previewLoading = false,
  previewError = false,
  ensureProviderId,
  onDelete,
  onSync,
  onCreated,
  onAddClosed,
}: ModelListSectionProps) {
  const m = useMessages()
  const [searchQuery, setSearchQuery] = useState('')
  const [currentPage, setCurrentPage] = useState(1)
  const [modelId, setModelId] = useState<string>()
  const [importOpen, setImportOpen] = useState(false)
  const [modelDialogOpen, setModelDialogOpen] = useState(false)
  const [editingModel, setEditingModel] = useState<ModelRecord | null>(null)

  const allModels = models ?? []
  const searchVisible = allModels.length > 0

  const availableModels =
    managed || catalogManaged
      ? allModels.filter(
          (model) =>
            (model.config as Record<string, unknown> | undefined)?.catalog_available !== false,
        )
      : allModels

  const keyword = searchQuery.trim().toLowerCase()
  const filteredModels = keyword
    ? availableModels.filter((model) => {
        const name = (model.name ?? '').toLowerCase()
        const modelId = (model.model_id ?? '').toLowerCase()
        return name.includes(keyword) || modelId.includes(keyword)
      })
    : availableModels

  const totalPages = Math.max(1, Math.ceil(filteredModels.length / PAGE_SIZE))
  const safePage = Math.min(currentPage, totalPages)
  const pageStartIndex = (safePage - 1) * PAGE_SIZE
  const displayedModels = filteredModels.slice(pageStartIndex, pageStartIndex + PAGE_SIZE)
  const pageStart = filteredModels.length === 0 ? 0 : pageStartIndex + 1
  const pageEnd = Math.min(safePage * PAGE_SIZE, filteredModels.length)

  function handleSearchChange(next: string) {
    setSearchQuery(next)
    setCurrentPage(1)
  }

  function handleOpenCreate() {
    setEditingModel(null)
    setModelDialogOpen(true)
  }

  function handleOpenEdit(model: ModelRecord) {
    setEditingModel(model)
    setModelDialogOpen(true)
  }

  const editor = (
    <CreateModelDialog
      open={modelDialogOpen}
      onOpenChange={setModelDialogOpen}
      providerId={providerId}
      ensureProviderId={ensureProviderId}
      clientType={clientType}
      editingModel={editingModel}
      onCreated={onCreated}
      onClosed={onAddClosed}
    />
  )

  if (nativePage) {
    if (modelDialogOpen) return editor
    if (importOpen && providerId && !managed) {
      return (
        <ImportModelsDialog
          providerId={providerId} mode={allModels.length ? 'refresh' : 'import'}
          clientType={clientType} source={source} onNativeClose={() => setImportOpen(false)}
        />
      )
    }
    const selected = modelId && availableModels.find(model => model.id === modelId)
    if (selected && !preview) {
      return (
        <ModelItemRow
          key={selected.id} model={selected} deleteLoading={deleteModelLoading} managed={managed}
          onEdit={handleOpenEdit} onDelete={onDelete} onNativeBack={() => setModelId(undefined)}
        />
      )
    }
    const canConfigure = Boolean(providerId || ensureProviderId)
    const modelsGroup = nativeFallback ?? settings.group(m.models_title(),
      searchVisible && settings.field('searchModels', m.models_searchModelPlaceholder(), searchQuery,
        handleSearchChange, { format: 'search' }),
      canConfigure && managed && settings.action('sync', m.common_refresh(), onSync, { disabled: syncModelsLoading }),
      Boolean(providerId) && !managed && settings.action('import',
        allModels.length ? m.models_refreshModels() : m.models_importModels(), () => setImportOpen(true), { tone: 'link' }),
      canConfigure && !managed && settings.action('add', m.models_addModel(), handleOpenCreate, { tone: 'link' }),
      previewLoading && settings.info(m.models_sourcePreviewLoading()),
      !previewLoading && !searchVisible && settings.info(
        previewError ? m.models_sourcePreviewFailed() : m.models_emptyTitle(),
        previewError ? m.models_sourcePreviewFailedDescription() : managed ? m.models_managedEmptyDescription()
          : providerId ? m.models_emptyDescription() : m.models_draftEmptyDescription()),
      !previewLoading && searchVisible && !filteredModels.length && settings.info(m.models_searchNoResults()),
      ...filteredModels.map(model => {
        const title = model.name?.trim() || model.model_id || ''
        const description = title !== model.model_id ? model.model_id : undefined
        if (preview || !model.id) return settings.info(title, description, { value: model.type })
        return settings.action(`model:${model.id}`, title, () => setModelId(model.id), {
          tone: 'link', description, value: model.enable !== false ? m.common_enabled() : m.common_disabled(),
        })
      }))
    return <NativePanel {...nativePage} groups={[...nativePage.groups, modelsGroup]} />
  }

  const content = fallback ?? (
    <SettingsSection title={m.models_title()}>
      <div className="flex flex-wrap items-center gap-2 p-3.5 max-md:flex-col max-md:items-stretch max-md:gap-2.5 max-md:p-4">
        {searchVisible && (
          <SearchInput
            value={searchQuery}
            placeholder={m.models_searchModelPlaceholder()}
            onValueChange={handleSearchChange}
            className="min-w-[160px] flex-1 max-md:w-full max-md:min-w-0"
          />
        )}

        {(providerId || ensureProviderId) && (
          <div className="ml-auto flex shrink-0 items-center gap-2 max-md:ml-0 max-md:w-full">
            {providerId && !managed ? (
              <ImportModelsDialog
                providerId={providerId}
                size="md"
                mode={allModels.length > 0 ? 'refresh' : 'import'}
                clientType={clientType}
                source={source}
                className="max-md:h-10 max-md:flex-1"
              />
            ) : managed ? (
              <IconButton
                label={m.common_refresh()}
                size="lg"
                disabled={syncModelsLoading}
                onClick={onSync}
                className="max-md:ml-auto max-md:size-10"
              >
                {syncModelsLoading ? (
                  <Spinner size="sm" />
                ) : (
                  <RefreshCw size={14} strokeWidth={1.75} aria-hidden="true" />
                )}
              </IconButton>
            ) : null}

            {!managed && (
              <Button
                variant="primary"
                size="md"
                className="max-md:h-10 max-md:flex-1"
                leadingIcon={<Plus size={14} strokeWidth={1.75} aria-hidden="true" />}
                onClick={handleOpenCreate}
              >
                {m.models_addModel()}
              </Button>
            )}
          </div>
        )}
      </div>

      {previewLoading ? (
        <InlineLoadingRow surface="card-row">{m.models_sourcePreviewLoading()}</InlineLoadingRow>
      ) : allModels.length > 0 ? (
        filteredModels.length === 0 ? (
          <EmptyState
            size="sm"
            icon={<Search size={18} strokeWidth={1.65} aria-hidden="true" />}
            title={m.models_searchNoResults()}
          />
        ) : (
          <>
            <div className="pb-1">
              {displayedModels.map((model, index) => (
                <ModelItemRow
                  key={model.id || `${model.provider_id ?? 'preview'}:${model.model_id ?? index}`}
                  model={model}
                  deleteLoading={deleteModelLoading}
                  managed={managed}
                  preview={preview}
                  last={index === displayedModels.length - 1}
                  onEdit={handleOpenEdit}
                  onDelete={onDelete}
                />
              ))}
            </div>

            {totalPages > 1 && (
              <div className="border-t border-line">
                <TablePaginationBar
                  mode="offset"
                  page={safePage}
                  pageSize={PAGE_SIZE}
                  total={filteredModels.length}
                  summary={m.models_showingCount({
                    count: `${pageStart}-${pageEnd}`,
                    total: String(filteredModels.length),
                  })}
                  onPageChange={setCurrentPage}
                />
              </div>
            )}
          </>
        )
      ) : (
        <EmptyState
          size="sm"
          title={previewError ? m.models_sourcePreviewFailed() : m.models_emptyTitle()}
          description={
            previewError
              ? m.models_sourcePreviewFailedDescription()
              : managed
                ? m.models_managedEmptyDescription()
                : providerId
                  ? m.models_emptyDescription()
                  : m.models_draftEmptyDescription()
          }
        />
      )}
    </SettingsSection>
  )

  // A draft gets an ID while Add Model is open. Loading its model list
  // must not unmount the dialog or discard a failed submission.
  return (
    <>
      {content}
      {editor}
    </>
  )
}
