import { useQueryClient } from '@tanstack/react-query'
import {
  Button,
  Dialog,
  DialogBody,
  DialogContent,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  FieldStack,
  FormStack,
  Input,
} from '@memohai/ui'
import { useState, type FormEvent } from 'react'
import { toast } from 'sonner'
import {
  useCurrentTeamId,
  useDeleteModelMutation,
  useProviderTemplateQuery,
  videoCapabilityQueries,
} from '@/data'
import { useMessages } from '@/infra/i18n'
import { useRetainedValue } from '@/shared'
import { toastApiError } from '@/shared/feedback/toast-error'
import { NativePanel, settings } from '@/shared/settings/native-panel'
import { CapabilityProvider } from './CapabilityProvider'
import { mediaEditor, mediaModels } from './MediaModelList'
import { useNativeProvider } from './native-providers'
import { CreateModelDialog } from './CreateModelDialog'
import {
  type ProviderRecord,
  type VideoModelRecord,
  type VideoProviderMetaRecord,
  type VideoProviderRecord,
} from './gallery-sections'
import { useMediaProviderForm } from './useMediaProviderForm'

export type TemplateVideoProvider = VideoProviderRecord & {
  readonly provider_template_id?: string
}

export interface VideoDetailViewProps {
  readonly provider: TemplateVideoProvider
  readonly onProviderChange: (provider: TemplateVideoProvider) => void
  readonly onMaterialized: (provider: ProviderRecord) => void
  readonly onDeleted: () => void
  readonly onDirtyChange?: (dirty: boolean) => void
}

export function VideoDetailView({
  provider,
  onProviderChange,
  onMaterialized,
  onDeleted,
  onDirtyChange,
}: VideoDetailViewProps) {
  const m = useMessages()
  const native = useNativeProvider()
  const queryClient = useQueryClient()
  const { teamId } = useCurrentTeamId()

  const providerId = provider.id ?? ''
  const templateId = providerId ? '' : (provider.provider_template_id ?? '')

  const detailQuery = videoCapabilityQueries.useDetailQuery(providerId, {
    enabled: Boolean(providerId),
  })
  const metaQuery = videoCapabilityQueries.useMetaQuery()
  const providerModelsQuery = videoCapabilityQueries.useProviderModelsQuery(providerId, {
    enabled: Boolean(providerId),
  })
  const templateQuery = useProviderTemplateQuery(templateId, { enabled: Boolean(templateId) })

  const deleteModelMutation = useDeleteModelMutation()
  const importModelsMutation = videoCapabilityQueries.useImportModelsMutation()
  const updateModelMutation = videoCapabilityQueries.useUpdateModelMutation()

  const serverDetail = detailQuery.data as VideoProviderRecord | undefined
  const [importLoading, setImportLoading] = useState(false)
  const [createModelOpen, setCreateModelOpen] = useState(false)
  const [editingModel, setEditingModel] = useState<VideoModelRecord | null>(null)
  const displayEditingModel = useRetainedValue(editingModel)
  const [editingModelName, setEditingModelName] = useState('')
  const [modelSaveLoading, setModelSaveLoading] = useState(false)

  const metaList = (metaQuery.data ?? []) as VideoProviderMetaRecord[]
  const currentMeta = metaList.find((item) => item.provider === provider.client_type) ?? null

  const templateModels: VideoModelRecord[] = (templateQuery.data?.models ?? [])
    .filter((item) => Boolean(item.model_id?.trim()))
    .map((item) => ({
      model_id: item.model_id,
      name: item.name,
      provider_type: provider.client_type,
      config: { ...(item.config ?? {}) },
    }))

  const providerModels: VideoModelRecord[] = providerId
    ? ((providerModelsQuery.data as VideoModelRecord[] | undefined) ?? [])
    : templateModels

  async function invalidateVideoQueries(targetId?: string) {
    const idToUse = targetId ?? providerId
    await Promise.all([
      queryClient.invalidateQueries({ queryKey: videoCapabilityQueries.keys.list(teamId) }),
      queryClient.invalidateQueries({ queryKey: videoCapabilityQueries.keys.models(teamId) }),
      ...(idToUse
        ? [
            queryClient.invalidateQueries({
              queryKey: videoCapabilityQueries.keys.detail(teamId, idToUse),
            }),
            queryClient.invalidateQueries({
              queryKey: videoCapabilityQueries.keys.providerModels(teamId, idToUse),
            }),
          ]
        : []),
    ])
  }

  const editor = useMediaProviderForm({
    domain: 'video', provider, serverDetail, onMaterialized, onDirtyChange, onDeleted,
    schema: currentMeta?.config_schema, queries: [metaQuery, detailQuery],
    onProviderChange: next => onProviderChange(next as TemplateVideoProvider),
    importModels: id => importModelsMutation.mutateAsync({ id, body: undefined }),
    invalidate: invalidateVideoQueries,
  })

  async function handleImportModels() {
    if (!providerId || importLoading) return
    setImportLoading(true)
    try {
      const raw = await importModelsMutation.mutateAsync({ id: providerId, body: undefined })
      const summary =
        raw && typeof raw === 'object' && !Array.isArray(raw)
          ? (raw as { created?: number; skipped?: number })
          : undefined
      toast.success(
        m.video_importSuccess({
          created: String(summary?.created ?? 0),
          skipped: String(summary?.skipped ?? 0),
        }),
      )
      await Promise.all([
        invalidateVideoQueries(providerId),
        queryClient.invalidateQueries({ queryKey: videoCapabilityQueries.keys.meta(teamId) }),
      ])
    } catch (error) {
      toastApiError(error, m.video_importFailed())
    } finally {
      setImportLoading(false)
    }
  }

  function handleOpenModelEditor(model: VideoModelRecord) {
    if (!model.id) return
    setEditingModel(model)
    setEditingModelName(model.name && model.name !== model.model_id ? model.name : '')
  }

  async function handleSaveModel(event?: FormEvent) {
    event?.preventDefault()
    if (!editingModel?.id || modelSaveLoading || deleteModelMutation.isPending) return
    setModelSaveLoading(true)
    try {
      await updateModelMutation.mutateAsync({
        id: editingModel.id,
        body: {
          name: editingModelName.trim(),
          config: editingModel.config ?? {},
        },
      })
      toast.success(m.video_modelSaveSuccess())
      await invalidateVideoQueries(providerId)
      setEditingModel(current => current?.id === editingModel.id ? null : current)
    } catch (error) {
      toastApiError(error, m.common_saveFailed())
    } finally {
      setModelSaveLoading(false)
    }
  }

  async function handleDeleteModel(modelId: string) {
    if (!modelId || deleteModelMutation.isPending || modelSaveLoading) return
    try {
      await deleteModelMutation.mutateAsync({ id: modelId, providerId })
      setEditingModel(current => current?.id === modelId ? null : current)
      toast.success(m.common_deleteSuccess())
      await invalidateVideoQueries(providerId)
    } catch (error) {
      toastApiError(error, m.common_deleteFailed())
    }
  }

  const createModel = providerId && (
    <CreateModelDialog
      open={createModelOpen}
      onOpenChange={setCreateModelOpen}
      providerId={providerId}
      defaultType="video"
      hideType
      typeOptions={[{ value: 'video', label: m.sidebar_video() }]}
      onCreated={() => {
        void invalidateVideoQueries(providerId)
      }}
    />
  )

  if (native) {
    if (createModelOpen && providerId) return createModel
    if (editingModel?.id) {
      const busy = modelSaveLoading || deleteModelMutation.isPending
      const editor = mediaEditor(
        editingModel.id, editingModel.name || editingModel.model_id || '', () => setEditingModel(null), handleDeleteModel, busy,
      )
      return (
        <NativePanel
          name={editor.name} title={m.models_editModel()}
          onBack={() => { if (!busy) editor.onBack() }}
          loading={busy}
          groups={[
            settings.group(undefined,
              settings.field('name', m.models_displayName(), editingModelName, setEditingModelName,
                { hint: m.models_displayNamePlaceholder(), disabled: busy }),
              settings.info(m.models_model(), editingModel.model_id)),
          ]}
          footer={[
            { id: 'save', label: m.common_confirm(), tone: 'primary', run: handleSaveModel, disabled: busy },
            editor.remove,
          ]}
        />
      )
    }
  }

  const list = providerId ? providerModelsQuery : templateQuery
  const models = mediaModels({
    title: m.video_models(),
    empty: m.video_noModels(),
    importLabel: m.video_importModels(),
    models: providerModels, configured: Boolean(providerId), importing: importLoading,
    loading: list.isLoading, retry: list.isError ? () => void list.refetch() : undefined,
    onAdd: () => setCreateModelOpen(true), onImport: handleImportModels, onEdit: handleOpenModelEditor,
    deleting: deleteModelMutation.isPending, onDelete: handleDeleteModel,
  })
  return (
    <CapabilityProvider editor={editor} icon={provider.icon} models={models}>
      {createModel}

      <Dialog
        open={Boolean(editingModel)}
        onOpenChange={(nextOpen) => {
          if (!nextOpen) setEditingModel(null)
        }}
      >
        <DialogContent size="md" showClose>
          <form onSubmit={(event) => void handleSaveModel(event)}>
            <DialogHeader>
              <DialogTitle>{m.models_editModel()}</DialogTitle>
            </DialogHeader>

            <DialogBody>
              <FormStack>
                <FieldStack label={m.models_displayName()} htmlFor="video-model-name">
                  <Input
                    id="video-model-name"
                    type="text"
                    value={editingModelName}
                    placeholder={m.models_displayNamePlaceholder()}
                    onChange={(event) => setEditingModelName(event.target.value)}
                  />
                </FieldStack>

                <FieldStack label={m.models_model()} htmlFor="video-model-id">
                  <Input
                    id="video-model-id"
                    type="text"
                    value={displayEditingModel?.model_id ?? ''}
                    disabled
                  />
                </FieldStack>
              </FormStack>
            </DialogBody>

            <DialogFooter className="max-md:flex-col-reverse max-md:items-stretch max-md:gap-2">
              <Button
                type="button"
                variant="ghost"
                size="sm"
                className="max-md:h-11 max-md:w-full"
                disabled={modelSaveLoading}
                onClick={() => setEditingModel(null)}
              >
                {m.common_cancel()}
              </Button>
              <Button
                type="submit"
                variant="primary"
                size="sm"
                className="max-md:h-11 max-md:w-full"
                loading={modelSaveLoading}
                disabled={modelSaveLoading || !displayEditingModel?.id}
              >
                {m.common_confirm()}
              </Button>
            </DialogFooter>
          </form>
        </DialogContent>
      </Dialog>
    </CapabilityProvider>
  )
}
