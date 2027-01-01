import {
  Button,
  EmptyState,
  SearchInput,
  SettingsSection,
  TablePaginationBar,
} from '@memohai/ui'
import { Plus, Search } from 'lucide-react'
import { useState, type ReactNode } from 'react'
import { useMessages } from '@/infra/i18n'
import { CreateModelDialog } from './CreateModelDialog'
import type { ModelRecord } from './gallery-sections'
import { ImportModelsDialog } from './ImportModelsDialog'
import { ModelItemRow } from './ModelItemRow'

const PAGE_SIZE = 8

export interface ModelListSectionProps {
  readonly fallback?: ReactNode
  readonly providerId?: string
  readonly models: readonly ModelRecord[]
  readonly deleteModelLoading: boolean
  readonly remoteDisabled: boolean
  readonly layeredCatalog: boolean
  readonly clientType: string
  readonly onDelete: (id: string) => void
}

export function ModelListSection({
  fallback,
  providerId,
  models,
  deleteModelLoading,
  remoteDisabled,
  layeredCatalog,
  clientType,
  onDelete,
}: ModelListSectionProps) {
  const m = useMessages()
  const [searchQuery, setSearchQuery] = useState('')
  const [currentPage, setCurrentPage] = useState(1)
  const [modelDialogOpen, setModelDialogOpen] = useState(false)
  const [editingModel, setEditingModel] = useState<ModelRecord | null>(null)

  const searchVisible = models.length > 0

  const keyword = searchQuery.trim().toLowerCase()
  const filteredModels = keyword
    ? models.filter((model) => {
        const name = (model.name ?? '').toLowerCase()
        const modelId = (model.model_id ?? '').toLowerCase()
        return name.includes(keyword) || modelId.includes(keyword)
      })
    : models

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

  const canEdit = !!providerId && !layeredCatalog
  const editor = canEdit && (
    <CreateModelDialog
      open={modelDialogOpen}
      onOpenChange={setModelDialogOpen}
      providerId={providerId}
      clientType={clientType}
      editingModel={editingModel}
    />
  )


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

        {providerId && (
          <div className="ml-auto flex shrink-0 items-center gap-2 max-md:ml-0 max-md:w-full">
            <ImportModelsDialog
              disabled={remoteDisabled}
              providerId={providerId}
              size="md"
              mode={models.length > 0 ? 'refresh' : 'import'}
              className="max-md:h-10 max-md:flex-1"
            />

            {canEdit && (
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

      {layeredCatalog && (
        <p className="px-3.5 pb-3 text-sm text-ink-3">{m.models_layeredCatalogHint()}</p>
      )}
      {models.length > 0 ? (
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
                  remoteDisabled={remoteDisabled}
                  key={model.id}
                  model={model}
                  deleteLoading={deleteModelLoading}
                  readOnly={layeredCatalog}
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
          title={m.models_emptyTitle()}
        />
      )}
    </SettingsSection>
  )

  return (
    <>
      {content}
      {editor}
    </>
  )
}
